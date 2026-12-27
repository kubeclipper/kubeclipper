package v1

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"

	"github.com/emicklei/go-restful"

	serverrequest "github.com/kubeclipper/kubeclipper/pkg/server/request"
	"github.com/kubeclipper/kubeclipper/pkg/server/restplus"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	userapi "k8s.io/apiserver/pkg/authentication/user"

	"github.com/kubeclipper/kubeclipper/pkg/component"
	componentutils "github.com/kubeclipper/kubeclipper/pkg/component/utils"
	"github.com/kubeclipper/kubeclipper/pkg/operationv2"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	core "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/k8s"
	bs "github.com/kubeclipper/kubeclipper/pkg/simple/backupstore"
)

const (
	haRecoveryTimeoutSeconds = "2700"
	clusterRecoveryRoot      = "/var/lib/kube-restore"
)

func (h *handler) admitHARecovery(
	ctx context.Context, c *core.Cluster, b *core.Backup, nodes []core.Node, plan *core.Operation, dryRun bool,
) error {
	if operationv2.RecoveryReserved(c) || len(c.PendingOperations) != 0 || !c.DeletionTimestamp.IsZero() ||
		(c.Status.Phase != core.ClusterRunning && c.Status.Phase != core.ClusterRestoreFailed) {
		return apierrors.NewConflict(core.Resource("clusters"), c.Name, fmt.Errorf("cluster is not ready to reserve HA recovery"))
	}
	if b.Status.ClusterBackupStatus != core.ClusterBackupAvailable || b.UID == "" || b.Labels[common.LabelClusterName] != c.Name {
		return apierrors.NewBadRequest("HA recovery requires an available backup belonging to this cluster")
	}
	point, err := h.clusterOperator.GetBackupPoint(ctx, b.BackupPointName, "")
	if err != nil {
		return err
	}
	if pointErr := validateBackupPoint(point); pointErr != nil {
		return apierrors.NewBadRequest(pointErr.Error())
	}
	if planErr := buildHARecovery(ctx, c, b, point, nodes, plan); planErr != nil {
		return apierrors.NewBadRequest(planErr.Error())
	}
	if dryRun {
		return nil
	}
	return h.storeHARecovery(ctx, c, plan)
}

func (h *handler) storeHARecovery(ctx context.Context, c *core.Cluster, plan *core.Operation) error {
	active, err := h.operationV2Store.ListOperations(ctx, c.UID, "")
	if err != nil {
		return err
	}
	for i := range active.Items {
		op := &active.Items[i]
		if !op.Status.Phase.IsTerminal() || op.Spec.RetryGeneration != op.Status.ObservedRetryGeneration {
			return apierrors.NewConflict(core.Resource("clusters"), c.Name, fmt.Errorf("another operation is active"))
		}
	}
	converted, err := operationv2.FromCoreOperation(ctx, plan, c, h.clusterOperator)
	if err != nil {
		return err
	}
	current := c.DeepCopy()
	if freezeErr := operationv2.FreezeRecoveryPlan(current, converted); freezeErr != nil {
		return freezeErr
	}
	// The cluster controller publishes this frozen plan even if the API process
	// exits after reserving the cluster.
	_, err = h.clusterOperator.UpdateCluster(ctx, current)
	return err
}

func buildHARecovery(
	ctx context.Context, c *core.Cluster, b *core.Backup, point *core.BackupPoint, nodes []core.Node, plan *core.Operation,
) error {
	metadata, masters, err := recoveryMembers(c, b, nodes)
	if err != nil {
		return err
	}
	restore := filepath.Join(clusterRecoveryRoot, c.Name)
	batch := &k8s.HARecoveryPlan{
		ID: plan.Labels[common.LabelRecoveryName], ClusterUID: string(c.UID),
		BackupName: b.Name, BackupUID: string(b.UID), BackupPointUID: string(point.UID),
		Masters: masters,
		Recovery: k8s.Recovery{
			StoreType: point.StorageType, RestoreDir: restore, BackupFileName: b.Status.FileName,
			BackupFileSize: b.Status.BackupFileSize, BackupFileMD5: b.Status.BackupFileMD5,
			FileDir: k8s.FileDir{
				EtcdDataDir: c.Etcd.DataDir, ManifestsYaml: k8s.KubeManifestsDir,
				TmpEtcdDataDir: filepath.Join(restore, "etcd"), TmpStaticYaml: filepath.Join(restore, "manifests"),
			},
		},
	}
	if point.StorageType == bs.FSStorage {
		batch.Recovery.BackupPointRootDir = point.FsConfig.BackupRootDir
	}
	for _, member := range masters {
		batch.Recovery.NodeNameList = append(batch.Recovery.NodeNameList, member.Hostname)
		batch.Recovery.NodeIPList = append(batch.Recovery.NodeIPList, member.IP)
	}
	steps, err := batch.Steps(ctx, metadata, componentutils.UnwrapNodeList(metadata.Masters))
	if err != nil {
		return err
	}
	plan.Steps = steps
	plan.Labels[common.LabelTimeoutSeconds] = haRecoveryTimeoutSeconds
	return nil
}

func recoveryMembers(c *core.Cluster, b *core.Backup, nodes []core.Node) (*component.ExtraMetadata, []k8s.RecoveryMaster, error) {
	if len(nodes) != len(c.Masters)+len(c.Workers) || len(nodes) != len(b.ClusterNodes) {
		return nil, nil, fmt.Errorf("registered recovery nodes do not match cluster assignments")
	}
	byID := make(map[string]*core.Node, len(nodes))
	addresses := make(map[string]bool, len(nodes))
	for i := range nodes {
		node := &nodes[i]
		ip := node.Status.Ipv4DefaultIP
		if ip == "" || byID[node.Name] != nil || addresses[ip] {
			return nil, nil, fmt.Errorf("duplicate or missing registered recovery node identity")
		}
		byID[node.Name] = node
		addresses[ip] = true
	}
	metadata := &component.ExtraMetadata{
		ClusterName: c.Name, ClusterStatus: c.Status.Phase, CNI: c.CNI.Type,
		CNINamespace: c.CNI.Namespace, ControlPlaneStatus: c.Status.ControlPlaneHealth,
	}
	var masters []k8s.RecoveryMaster
	for i := range c.Masters {
		node, err := takeRecoveryNode(byID, &c.Masters[i], c.Name, k8s.NodeRoleMaster, b.ClusterNodes)
		if err != nil {
			return nil, nil, err
		}
		metadata.Masters = append(metadata.Masters, node)
		masters = append(masters, k8s.RecoveryMaster{
			ID: node.ID, UID: node.UID, Hostname: node.Hostname, IP: node.IPv4, Region: node.Region,
		})
	}
	for i := range c.Workers {
		node, err := takeRecoveryNode(byID, &c.Workers[i], c.Name, k8s.NodeRoleWorker, b.ClusterNodes)
		if err != nil {
			return nil, nil, err
		}
		metadata.Workers = append(metadata.Workers, node)
	}
	if len(byID) != 0 {
		return nil, nil, fmt.Errorf("unexpected registered nodes in recovery topology")
	}
	return metadata, masters, nil
}

func takeRecoveryNode(
	nodes map[string]*core.Node, assignment *core.WorkerNode, cluster, role string, backupNodes map[string]string,
) (component.Node, error) {
	node, ok := nodes[assignment.ID]
	if !ok {
		return component.Node{}, fmt.Errorf("assigned recovery node %q is missing", assignment.ID)
	}
	host, ip := node.Status.NodeInfo.Hostname, node.Status.Ipv4DefaultIP
	region := node.Labels[common.LabelTopologyRegion]
	if node.UID == "" || !node.DeletionTimestamp.IsZero() ||
		node.Labels[common.LabelClusterName] != cluster || node.Labels[common.LabelNodeRole] != role ||
		region == "" || region != assignment.Labels[common.LabelTopologyRegion] || host == "" || ip == "" || backupNodes[ip] != host {
		return component.Node{}, fmt.Errorf("node %q does not match the assigned recovery topology or backup", assignment.ID)
	}
	delete(nodes, assignment.ID)
	return component.Node{
		ID: node.Name, UID: string(node.UID), Hostname: host, IPv4: ip, NodeIPv4: node.Status.NodeIpv4DefaultIP, Region: region,
	}, nil
}

func rejectHARecoveryMutation(req *restful.Request, resp *restful.Response, c *core.Cluster) bool {
	if !operationv2.RecoveryReserved(c) {
		return false
	}
	restplus.HandleConflict(resp, req, fmt.Errorf("cluster has an unresolved HA recovery"))
	return true
}

// An explicit administrative acknowledgement clears the admission only after
// the operator has independently reconciled every node and fenced its writers.
func (h *handler) confirmHARecovery(req *restful.Request, resp *restful.Response, c *core.Cluster, dryRun bool) {
	ctx := req.Request.Context()
	user, ok := serverrequest.UserFrom(ctx)
	if !ok || !slices.Contains(user.GetGroups(), userapi.SystemPrivilegedGroup) {
		restplus.HandleForbidden(resp, req, fmt.Errorf("HA recovery confirmation requires a privileged operator"))
		return
	}
	uid := c.Annotations[operationv2.RecoveryPublishedAnnotation]
	if uid == "" || req.QueryParameter("confirmHARecovery") != uid || c.Status.Phase != core.ClusterRestoreFailed {
		restplus.HandleConflict(resp, req, fmt.Errorf("HA recovery requires explicit confirmation of the failed operation UID"))
		return
	}
	reservation, _, err := operationv2.FrozenRecovery(c)
	if err != nil || reservation == nil {
		restplus.HandleConflict(resp, req, fmt.Errorf("missing HA recovery reservation"))
		return
	}
	op, err := h.operationV2Store.GetOperation(ctx, reservation.Name, "")
	if err != nil || string(op.UID) != uid || !op.Status.Phase.IsTerminal() {
		restplus.HandleConflict(resp, req, fmt.Errorf("HA recovery operation is not terminal"))
		return
	}
	if taskErr := h.ensureHARecoveryTasksTerminal(ctx, op.UID); taskErr != nil {
		restplus.HandleConflict(resp, req, taskErr)
		return
	}
	if !dryRun {
		next := c.DeepCopy()
		delete(next.Annotations, operationv2.RecoveryHoldAnnotation)
		delete(next.Annotations, operationv2.RecoveryPublishedAnnotation)
		delete(next.Annotations, operationv2.RecoveryPlanAnnotation)
		next.Status.Phase = core.ClusterRunning
		if _, err := h.clusterOperator.UpdateCluster(ctx, next); err != nil {
			restplus.HandleConflict(resp, req, err)
			return
		}
	}
	resp.WriteHeader(http.StatusOK)
}

func (h *handler) ensureHARecoveryTasksTerminal(ctx context.Context, uid types.UID) error {
	tasks, err := h.operationV2Store.ListTasksByOperationUID(ctx, uid, "")
	if err != nil {
		return err
	}
	for i := range tasks.Items {
		if !tasks.Items[i].Status.Phase.IsTerminal() {
			return fmt.Errorf("HA recovery still has an active task")
		}
	}
	return nil
}
