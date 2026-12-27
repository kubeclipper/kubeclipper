/*
 *
 *  * Copyright 2021 KubeClipper Authors.
 *  *
 *  * Licensed under the Apache License, Version 2.0 (the "License");
 *  * you may not use this file except in compliance with the License.
 *  * You may obtain a copy of the License at
 *  *
 *  *     http://www.apache.org/licenses/LICENSE-2.0
 *  *
 *  * Unless required by applicable law or agreed to in writing, software
 *  * distributed under the License is distributed on an "AS IS" BASIS,
 *  * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *  * See the License for the specific language governing permissions and
 *  * limitations under the License.
 *
 */

package v1

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	platformyaml "sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/pkg/membership"

	"github.com/kubeclipper/kubeclipper/pkg/authorization/authorizer"
	"github.com/kubeclipper/kubeclipper/pkg/component/utils"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/kubeclipper/kubeclipper/pkg/controller/cronbackupcontroller"

	"github.com/emicklei/go-restful"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/robfig/cron/v3"
	"go.uber.org/zap"
	coordinationv1 "k8s.io/api/coordination/v1"
	apimachineryErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	r "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/util/retry"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	clusterproxy "github.com/kubeclipper/kubeclipper/pkg/apis/proxy"
	"github.com/kubeclipper/kubeclipper/pkg/authentication/auth"
	"github.com/kubeclipper/kubeclipper/pkg/client/clientrest"
	"github.com/kubeclipper/kubeclipper/pkg/clustermanage"
	"github.com/kubeclipper/kubeclipper/pkg/clusteroperation"
	"github.com/kubeclipper/kubeclipper/pkg/component"
	componentutils "github.com/kubeclipper/kubeclipper/pkg/component/utils"
	componentvalidation "github.com/kubeclipper/kubeclipper/pkg/component/validation"
	"github.com/kubeclipper/kubeclipper/pkg/controller"
	"github.com/kubeclipper/kubeclipper/pkg/controller-runtime/client"
	"github.com/kubeclipper/kubeclipper/pkg/controller/cloudprovidercontroller"
	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/logger"
	"github.com/kubeclipper/kubeclipper/pkg/models/cluster"
	"github.com/kubeclipper/kubeclipper/pkg/models/core"
	"github.com/kubeclipper/kubeclipper/pkg/models/lease"
	operationv2store "github.com/kubeclipper/kubeclipper/pkg/models/operationv2"
	"github.com/kubeclipper/kubeclipper/pkg/models/platform"
	operationv2builder "github.com/kubeclipper/kubeclipper/pkg/operationv2"
	"github.com/kubeclipper/kubeclipper/pkg/query"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/k8s"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	operationvalidation "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/validation"
	apirequest "github.com/kubeclipper/kubeclipper/pkg/server/request"
	"github.com/kubeclipper/kubeclipper/pkg/server/restplus"
	bs "github.com/kubeclipper/kubeclipper/pkg/simple/backupstore"
	"github.com/kubeclipper/kubeclipper/pkg/simple/generic"
	"github.com/kubeclipper/kubeclipper/pkg/utils/certs"
	"github.com/kubeclipper/kubeclipper/pkg/utils/netutil"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
	"github.com/kubeclipper/kubeclipper/pkg/utils/strutil"
)

var (
	allowedDeleteStatus = sets.NewString(string(v1.ClusterInstallFailed), string(v1.ClusterRunning), string(v1.ClusterUpgradeFailed),
		string(v1.ClusterRestoreFailed), string(v1.ClusterTerminateFailed), string(v1.ClusterUpdateFailed))
)

type handler struct {
	dnsEnabled       bool
	authz            authorizer.Authorizer
	genericConfig    *generic.ServerRunOptions
	preflightClient  *http.Client
	clusterOperator  cluster.Operator
	leaseOperator    lease.Operator
	operationV2Store operationv2store.Store
	platformOperator platform.Operator
	coreOperator     core.Operator
	deliveryIndexer  RegistryPackageInventoryIndexer
	tokenOperator    auth.TokenManagementInterface
}

const (
	ParameterMsg               = "msg"
	ParameterToken             = "token"
	ParameterCols              = "cols"
	ParameterRows              = "rows"
	resourceExistCheckerHeader = "X-CHECK-EXIST"
)

var (
	ErrNodesRegionDifferent = errors.New("nodes belongs to different region")
)

func newHandler(conf *generic.ServerRunOptions, clusterOperator cluster.Operator, leaseOperator lease.Operator,
	operationV2Store operationv2store.Store, platformOperator platform.Operator, coreOperator core.Operator,
	tokenOperator auth.TokenManagementInterface) *handler {
	return &handler{
		genericConfig:    conf,
		clusterOperator:  clusterOperator,
		operationV2Store: operationV2Store,
		platformOperator: platformOperator,
		leaseOperator:    leaseOperator,
		coreOperator:     coreOperator,
		deliveryIndexer:  nil,
		tokenOperator:    tokenOperator,
	}
}

func (h *handler) createOperationV2(
	ctx context.Context,
	clusterObject *v1.Cluster,
	plan *v1.Operation,
) error {
	converted, err := operationv2builder.FromCoreOperation(ctx, plan, clusterObject, h.clusterOperator)
	if err != nil {
		return err
	}
	_, err = h.operationV2Store.CreateOperation(ctx, converted)
	return err
}

func (h *handler) admitComponentOperation(ctx context.Context, clusterObject *v1.Cluster, plan *v1.Operation) (*v1.Cluster, error) {
	op, err := operationv2builder.FromCoreOperation(ctx, plan, clusterObject, h.clusterOperator)
	if err != nil {
		return nil, err
	}
	if attachErr := operationv2builder.AttachComponentPlan(clusterObject, op); attachErr != nil {
		return nil, attachErr
	}
	updated, err := h.clusterOperator.UpdateCluster(ctx, clusterObject)
	if err == nil {
		return updated, nil
	}
	return h.readComponentAdmission(clusterObject, op, err)
}

func (h *handler) readComponentAdmission(clusterObject *v1.Cluster, op *operations.Operation, updateErr error) (*v1.Cluster, error) {
	// The write may have committed even if the request was canceled or its
	// response was lost. Check the stable reservation using a fresh context.
	const readbackTimeout = 5 * time.Second
	readCtx, cancel := context.WithTimeout(context.Background(), readbackTimeout)
	defer cancel()
	current, readErr := h.clusterOperator.GetClusterEx(readCtx, clusterObject.Name, "")
	if readErr == nil && current.UID == clusterObject.UID &&
		current.Annotations[operationv2builder.ComponentOwnerAnnotation] == op.Name &&
		current.Annotations[operationv2builder.ComponentPlanAnnotation] == clusterObject.Annotations[operationv2builder.ComponentPlanAnnotation] {
		return current, nil
	}
	if readErr == nil && current.UID == clusterObject.UID {
		published, opErr := h.operationV2Store.GetOperation(readCtx, op.Name, "")
		if opErr == nil && operationv2builder.SameComponentPlan(published, op) {
			return current, nil
		}
		if opErr != nil && !apimachineryErrors.IsNotFound(opErr) {
			return nil, fmt.Errorf("component admission result unknown: update: %w; operation readback: %w", updateErr, opErr)
		}
	}
	if readErr != nil {
		return nil, fmt.Errorf("component admission result unknown: update: %w; readback: %w", updateErr, readErr)
	}
	return nil, updateErr
}

func (h *handler) ListClusters(request *restful.Request, response *restful.Response) {
	q := query.ParseQueryParameter(request)
	if q.Watch {
		h.watchCluster(request, response, q)
		return
	}

	if clientrest.IsInformerRawQuery(request.Request) {
		result, err := h.clusterOperator.ListClusters(request.Request.Context(), q)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		if !internalClusterRead(request.Request) {
			for i := range result.Items {
				result.Items[i] = *clusterReadResponse(&result.Items[i])
			}
		}
		_ = response.WriteHeaderAndEntity(http.StatusOK, result)
	} else {
		result, err := h.clusterOperator.ListClusterEx(request.Request.Context(), q)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		for i, item := range result.Items {
			result.Items[i] = clusterReadResponse(item.(*v1.Cluster))
		}
		_ = response.WriteHeaderAndEntity(http.StatusOK, result)
	}
}

func (h *handler) DescribeCluster(request *restful.Request, response *restful.Response) {
	name := request.PathParameter(query.ParameterName)
	resourceVersion := request.QueryParameter(query.ParameterResourceVersion)
	c, err := h.clusterOperator.GetClusterEx(request.Request.Context(), name, resourceVersion)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}

	if !internalClusterRead(request.Request) {
		c = clusterReadResponse(c)
	}
	_ = response.WriteHeaderAndEntity(http.StatusOK, c)
}

func (h *handler) AddOrRemoveNodes(request *restful.Request, response *restful.Response) {
	pn := &clusteroperation.PatchNodes{}
	if err := request.ReadEntity(pn); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}
	// cluster name in path
	clu := request.PathParameter("name")
	timeoutSecs := v1.DefaultOperationTimeoutSecs
	if v := request.QueryParameter("timeout"); v != "" {
		timeoutSecs = v
	}

	dryRun := query.GetBoolValueWithDefault(request, query.ParamDryRun, false)
	ctx := request.Request.Context()
	c, err := h.clusterOperator.GetClusterEx(ctx, clu, "0")
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}
	if rejectHARecoveryMutation(request, response, c) {
		return
	}
	if c.Status.Upgrade != nil {
		restplus.HandleConflict(response, request, fmt.Errorf("cluster has an unresolved upgrade %s; recover the original operation", c.Status.Upgrade.OperationName))
		return
	}
	// backing up old masters and workers
	nodeSet := c.GetAllNodes()

	operationType := v1.OperationAddNodes
	if pn.Operation == clusteroperation.NodesOperationRemove {
		operationType = v1.OperationRemoveNodes
	}
	operationList, err := h.operationV2Store.ListOperations(ctx, c.UID, "")
	if err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}
	executable := true
	for i := range operationList.Items {
		if operationList.Items[i].Spec.Action == operationType && !operationList.Items[i].Status.Phase.IsTerminal() {
			executable = clusteroperation.SupportConcurrent(operationType)
			break
		}
	}
	if !executable {
		restplus.HandleBadRequest(response, request, fmt.Errorf("%s does not support concurrent execution", operationType))
		return
	}

	if err = pn.MakeCompare(c); err != nil {
		if errors.Is(err, clusteroperation.ErrInvalidNodesOperation) || errors.Is(err, clusteroperation.ErrInvalidNodesRole) ||
			errors.Is(err, clusteroperation.ErrInvalidNodesTopology) {
			restplus.HandleBadRequest(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}

	// Get workers node information must be called before pn.MakeCompare, in order to ensure pn.Nodes = extraMeta.Workers.
	// Replace cluster worker nodes with nodes to be operated.
	nodes, err := h.getNodeInfo(ctx, pn.Nodes, false)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	pn.ConvertNodes = nodes

	if len(nodes) == 0 {
		err = fmt.Errorf("nodes is already in use")
		if pn.Operation == clusteroperation.NodesOperationRemove {
			err = fmt.Errorf("nodes is already removed")
		}
		restplus.HandleBadRequest(response, request, err)
		return
	}

	for _, n := range nodes {
		switch pn.Operation {
		case clusteroperation.NodesOperationAdd:
			if n.Disable {
				restplus.HandleBadRequest(response, request, fmt.Errorf("this node(%s) is disabled", n.IPv4))
				return
			}
			if n.Role != "" || nodeSet.Has(n.ID) {
				restplus.HandleBadRequest(response, request, fmt.Errorf("this node(%s) is already in use", n.IPv4))
				return
			}
			if n.Region != c.Labels[common.LabelTopologyRegion] {
				restplus.HandleBadRequest(response, request, fmt.Errorf("the node(%s) belongs to different region", n.IPv4))
				return
			}
		case clusteroperation.NodesOperationRemove:
			if !nodeSet.Has(n.ID) {
				restplus.HandleBadRequest(response, request, fmt.Errorf("the node(%s) is not part of this cluster and cannot be removed", n.IPv4))
				return
			}
		}
	}

	// Add-node operations are materialized later by the cluster controller. Reuse
	// the package plan selected when the cluster was created/upgraded; resolving
	// again here could select a different digest or architecture.
	if pn.Operation == clusteroperation.NodesOperationAdd {
		pn.ResolvedArtifactPlan, err = deliveryapis.DecodeResolvedArtifactPlan(c.Status.PackagePlan)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		if pn.ResolvedArtifactPlan == nil {
			restplus.HandleBadRequest(response, request, fmt.Errorf("cluster package plan is not initialized"))
			return
		}
		if pn.ResolvedArtifactPlan.KubernetesVersion == "" || pn.ResolvedArtifactPlan.KubernetesVersion != c.KubernetesVersion {
			restplus.HandleBadRequest(response, request, fmt.Errorf(
				"cluster package plan version %q does not match cluster version %q",
				pn.ResolvedArtifactPlan.KubernetesVersion, c.KubernetesVersion,
			))
			return
		}
		if pn.ResolvedArtifactPlan.Arch == "" {
			restplus.HandleBadRequest(response, request, fmt.Errorf("cluster package plan architecture is not initialized"))
			return
		}
		for _, node := range nodes {
			if node.Arch == "" {
				restplus.HandleBadRequest(response, request, fmt.Errorf("node %q architecture is not reported", node.ID))
				return
			}
			if node.Arch != pn.ResolvedArtifactPlan.Arch {
				restplus.HandleBadRequest(response, request, fmt.Errorf(
					"node %q architecture %q does not match cluster package plan architecture %q",
					node.ID, node.Arch, pn.ResolvedArtifactPlan.Arch,
				))
				return
			}
		}
	}

	if !dryRun {
		for _, node := range pn.Nodes {
			_, err = MarkToOriginNode(ctx, h.clusterOperator, node.ID)
			if err != nil {
				restplus.HandleInternalError(response, request, err)
				return
			}
		}
		pendingOperation, err := buildPendingOperation(operationType, buildOperationSponsor(h.genericConfig), timeoutSecs, c.ResourceVersion, pn)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}

		c.Status.Phase = v1.ClusterUpdating
		c.PendingOperations = append(c.PendingOperations, pendingOperation)
		if c, err = h.clusterOperator.UpdateCluster(ctx, c); err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
	}

	_ = response.WriteHeaderAndEntity(http.StatusOK, c)
}

// ConvertNodes flips existing cluster nodes between the master and worker
// roles (2.2-04). The converted nodes stay in the cluster; a promotion joins
// them into the control plane, a demotion resets and rejoins them as workers.
func (h *handler) ConvertNodes(request *restful.Request, response *restful.Response) {
	pcn := &clusteroperation.PatchConvertNodes{}
	if err := request.ReadEntity(pcn); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}
	if err := pcn.Validate(); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}
	// cluster name in path
	clu := request.PathParameter("name")
	timeoutSecs := v1.DefaultOperationTimeoutSecs
	if v := request.QueryParameter("timeout"); v != "" {
		timeoutSecs = v
	}

	dryRun := query.GetBoolValueWithDefault(request, query.ParamDryRun, false)
	ctx := request.Request.Context()
	c, err := h.clusterOperator.GetClusterEx(ctx, clu, "0")
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}

	if rejectHARecoveryMutation(request, response, c) {
		return
	}
	if c.Status.Upgrade != nil {
		restplus.HandleConflict(response, request, fmt.Errorf("cluster has an unresolved upgrade %s; recover the original operation", c.Status.Upgrade.OperationName))
		return
	}
	// the conversion mutates etcd membership and the apiserver set, so it must
	// not overlap any in-flight node topology operation (add/remove/convert)
	operationList, err := h.operationV2Store.ListOperations(ctx, c.UID, "")
	if err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}
	for i := range operationList.Items {
		switch operationList.Items[i].Spec.Action {
		case v1.OperationAddNodes, v1.OperationRemoveNodes, v1.OperationConvertNodes:
			if !operationList.Items[i].Status.Phase.IsTerminal() {
				restplus.HandleBadRequest(response, request, fmt.Errorf(
					"operation %s is still in flight, node role conversion must wait until it settles",
					operationList.Items[i].Name))
				return
			}
		}
	}

	if err = pcn.MakeCompare(c); err != nil {
		if errors.Is(err, clusteroperation.ErrInvalidNodesOperation) || errors.Is(err, clusteroperation.ErrInvalidNodesRole) ||
			errors.Is(err, clusteroperation.ErrInvalidNodesTopology) || errors.Is(err, clusteroperation.ErrZeroNode) {
			restplus.HandleBadRequest(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}

	// validate the resolved node objects: disabled agents cannot execute steps,
	// and the resolved info rides in ExtraData for the operation builder
	converted, err := h.getNodeInfo(ctx, pcn.Nodes, false)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	for _, n := range converted {
		if n.Disable {
			restplus.HandleBadRequest(response, request, fmt.Errorf("this node(%s) is disabled", n.IPv4))
			return
		}
	}
	pcn.ConvertNodes = converted

	if !dryRun {
		pendingOperation, err := buildPendingOperation(v1.OperationConvertNodes, buildOperationSponsor(h.genericConfig), timeoutSecs, c.ResourceVersion, pcn)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}

		c.Status.Phase = v1.ClusterUpdating
		c.PendingOperations = append(c.PendingOperations, pendingOperation)
		if c, err = h.clusterOperator.UpdateCluster(ctx, c); err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
	}

	_ = response.WriteHeaderAndEntity(http.StatusOK, c)
}

// defaultWatchTimeout mirrors the apiserver convention of randomizing the
// watch timeout between MinTimeoutSeconds and 2×MinTimeoutSeconds so that
// concurrent watchers do not reconnect in lockstep. The float result must be
// scaled by time.Second: converting the raw seconds float to time.Duration
// yields a nanosecond-scale timeout that closes the watch stream immediately
// (the R7 N9 root cause).
func defaultWatchTimeout(q *query.Query) time.Duration {
	if q.TimeoutSeconds != nil {
		return time.Duration(*q.TimeoutSeconds) * time.Second
	}
	return time.Duration(float64(query.MinTimeoutSeconds)*(rand.Float64()+1.0)) * time.Second
}

func (h *handler) watchCluster(req *restful.Request, resp *restful.Response, q *query.Query) {
	timeout := defaultWatchTimeout(q)

	watcher, err := h.clusterOperator.WatchClusters(req.Request.Context(), q)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}
	if !internalClusterRead(req.Request) {
		watcher = watch.Filter(watcher, func(event watch.Event) (watch.Event, bool) {
			if cached, ok := event.Object.(runtime.CacheableObject); ok {
				event.Object = cached.GetObject()
			}
			if cluster, ok := event.Object.(*v1.Cluster); ok {
				event.Object = clusterReadResponse(cluster)
			}
			return event, true
		})
	}
	restplus.ServeWatch(watcher, v1.SchemeGroupVersion.WithKind("Cluster"), req, resp, timeout)
}

func (h *handler) DeleteCluster(request *restful.Request, response *restful.Response) {
	name := request.PathParameter("name")
	var timeoutSecs string
	if v := request.QueryParameter("timeout"); v != "" {
		timeoutSecs = v
	} else {
		timeoutSecs = v1.DefaultOperationTimeoutSecs
	}
	if err := validateOperationTimeout(timeoutSecs); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}
	dryRun := query.GetBoolValueWithDefault(request, query.ParamDryRun, false)
	force := query.GetBoolValueWithDefault(request, query.ParameterForce, false)
	c, err := h.clusterOperator.GetClusterEx(request.Request.Context(), name, "0")
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}

	if rejectHARecoveryMutation(request, response, c) {
		return
	}
	if c.Status.Upgrade != nil {
		restplus.HandleConflict(response, request, fmt.Errorf("cluster has an unresolved upgrade %s; recover the original operation", c.Status.Upgrade.OperationName))
		return
	}
	if _, ok := c.Labels[common.LabelClusterProviderName]; ok {
		restplus.HandleBadRequest(response, request, errors.New("can't delete cluster which belongs to provider"))
		return
	}
	var reservedName string
	if c.Status.Phase == v1.ClusterTerminating {
		active, reserved, stateErr := h.clusterDeletionState(request.Request.Context(), c)
		if stateErr != nil {
			restplus.HandleInternalError(response, request, stateErr)
			return
		}
		if active {
			response.WriteHeader(http.StatusOK)
			return
		}
		reservedName = reserved
	} else if !allowedDeleteStatus.Has(string(c.Status.Phase)) {
		restplus.HandleBadRequest(response, request, fmt.Errorf("can't delete cluster when cluster is %s", c.Status.Phase))
		return
	}

	q := query.New()
	q.LabelSelector = fmt.Sprintf("%s=%s", common.LabelClusterName, c.Name)
	backups, err := h.clusterOperator.ListBackupEx(request.Request.Context(), q)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	if backups.TotalCount > 0 {
		restplus.HandleBadRequest(response, request, fmt.Errorf("before deleting the cluster, please delete the cluster backup file first"))
		return
	}

	if force {
		// Force delete releases the cluster from the platform without running
		// the uninstall operation: the cluster finalizer chain clears node
		// occupation labels, cron backups and operation history, while
		// host-side cleanup (kubeadm reset etc.) is left to the operator.
		// This is the escape hatch for clusters whose uninstall operation
		// cannot be built or keeps failing.
		logger.Warn("force delete cluster, skip uninstall operation", zap.String("cluster", name))
		if !dryRun {
			if err = h.clusterOperator.DeleteCluster(request.Request.Context(), name, c.UID); err != nil {
				restplus.HandleInternalError(response, request, err)
				return
			}
		}
		response.WriteHeader(http.StatusOK)
		return
	}

	extraMeta, err := h.getClusterNodeMetadata(request.Request.Context(), c, false)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) || err == ErrNodesRegionDifferent {
			restplus.HandleBadRequest(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}

	extraMeta.OperationType = v1.OperationDeleteCluster
	op, err := h.parseOperationFromCluster(extraMeta, c, v1.ActionUninstall)
	if err != nil {
		// The cluster phase is untouched here, so the request stays retryable.
		restplus.HandleBadRequest(response, request, fmt.Errorf("build cluster uninstall operation: %w", err))
		return
	}
	op.Labels[common.LabelTimeoutSeconds] = timeoutSecs
	op.Labels[common.LabelOperationAction] = v1.OperationDeleteCluster
	op.Labels[common.LabelOperationSponsor] = buildOperationSponsor(h.genericConfig)
	if reservedName != "" {
		op.Name = reservedName
	}
	converted, err := operationv2builder.FromCoreOperation(request.Request.Context(), op, c, h.clusterOperator)
	if err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}
	if errs := operationvalidation.ValidateOperation(converted); len(errs) != 0 {
		restplus.HandleBadRequest(response, request, errs.ToAggregate())
		return
	}
	if !dryRun {
		err = h.submitClusterDeletion(request.Request.Context(), c, converted)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
	}
	response.WriteHeader(http.StatusOK)
}

func (h *handler) CreateClusters(request *restful.Request, response *restful.Response) {
	headers := request.Request.Header.Values(v1.PreflightConfirmationHeader)
	if len(headers) > 1 || (len(headers) == 1 && !v1.ValidPreflightConfirmation(headers[0])) {
		restplus.HandleBadRequest(response, request, fmt.Errorf("invalid %s", v1.PreflightConfirmationHeader))
		return
	}
	c := v1.Cluster{}
	if err := request.ReadEntity(&c); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}
	c.Status.Upgrade = nil
	c.Annotations = componentReservedAnnotations(nil, c.Annotations)

	if c.Labels[common.LabelBackupPoint] != "" {
		_, err := h.clusterOperator.GetBackupPointEx(request.Request.Context(), c.Labels[common.LabelBackupPoint], "0")
		if err != nil {
			if apimachineryErrors.IsNotFound(err) {
				restplus.HandleBadRequest(response, request, err)
				return
			}
			restplus.HandleInternalError(response, request, err)
			return
		}
	}

	dryRun := query.GetBoolValueWithDefault(request, query.ParamDryRun, false)
	timeoutSecs := v1.DefaultOperationTimeoutSecs
	if v := request.QueryParameter("timeout"); v != "" {
		timeoutSecs = v
	}
	c.Status = v1.ClusterStatus{}
	if c.CNI.Calico != nil && c.CNI.Calico.IPv4AutoDetection == "" {
		cm, e := h.coreOperator.GetConfigMap(request.Request.Context(), membership.DefaultsName)
		if e != nil && !apimachineryErrors.IsNotFound(e) {
			restplus.HandleInternalError(response, request, e)
			return
		}
		if e == nil && cm != nil {
			var defaults membership.Defaults
			if err := platformyaml.Unmarshal([]byte(cm.Data[membership.DefaultsKey]), &defaults); err != nil {
				restplus.HandleInternalError(response, request, err)
				return
			}
			c.CNI.Calico.IPv4AutoDetection = defaults.Networking.CalicoIPDetect
		}
	}
	if err := utils.CompleteClusterImageRegistry(request.Request.Context(), &c, h.clusterOperator); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}
	// validate node exist
	extraMeta, err := h.getClusterNodeMetadata(request.Request.Context(), &c, false)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) || err == ErrNodesRegionDifferent {
			restplus.HandleBadRequest(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}

	if err := h.createClusterCheck(request.Request.Context(), &c); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}
	// TODO: This logic has been implemented in the clusterController
	extraMeta.OperationType = v1.OperationCreateCluster
	op, err := h.parseOperationFromCluster(extraMeta, &c, v1.ActionInstall)
	if err != nil {
		var resolverErr *deliveryapis.ResolverError
		if errors.As(err, &resolverErr) {
			// Delivery policy rejections (unsupported Kubernetes version,
			// component choice or constraint violation) are client mistakes:
			// answer with a readable 400 instead of a 500.
			restplus.HandleBadRequest(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}

	report, err := h.runClusterPreflight(request.Request.Context(), &c, extraMeta)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	visible, err := previewCluster(&c)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	confirmation, err := createConfirmation(visible, extraMeta, report, timeoutSecs)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	preview := v1.ClusterCreatePreview{Cluster: *visible, Preflight: &report, Confirmation: confirmation}
	if dryRun {
		if writeErr := response.WriteHeaderAndEntity(http.StatusOK, preview); writeErr != nil {
			logger.Errorf("write cluster preflight preview: %v", writeErr)
		}
		return
	}
	acceptWarnings := query.GetBoolValueWithDefault(request, v1.AcceptPreflightWarningsParam, false)
	if !report.AllowsCreate(true) || (acceptWarnings && len(headers) == 0) {
		rejectClusterPreflight(response, preview, http.StatusUnprocessableEntity)
		return
	}
	if len(headers) == 1 && headers[0] != confirmation.HeaderValue() {
		rejectClusterPreflight(response, preview, http.StatusConflict)
		return
	}
	if !report.AllowsCreate(acceptWarnings) {
		rejectClusterPreflight(response, preview, http.StatusUnprocessableEntity)
		return
	}

	c.Status.Phase = v1.ClusterInstalling
	_, err = h.clusterOperator.CreateCluster(context.TODO(), &c)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}

	op.Labels[common.LabelTimeoutSeconds] = timeoutSecs
	op.Labels[common.LabelOperationAction] = v1.OperationCreateCluster
	op.Labels[common.LabelOperationSponsor] = buildOperationSponsor(h.genericConfig)
	err = h.createOperationV2(context.TODO(), &c, op)
	if err != nil {
		// The cluster object is already persisted. Leaving it Installing
		// would make it undeletable (Installing is not an allowed delete
		// status); mark it failed so the user can delete the leftovers.
		// Re-read on each attempt: the cluster controller may have updated
		// the object (e.g. adding the finalizer) in between.
		if updErr := h.markClusterInstallFailed(context.TODO(), c.Name); updErr != nil {
			logger.Error("compensate cluster phase to InstallFailed failed",
				zap.String("cluster", c.Name), zap.Error(updErr))
		}
		restplus.HandleInternalError(response, request, err)
		return
	}

	_ = response.WriteHeaderAndEntity(http.StatusOK, c)
}

// setClusterPhase re-reads the cluster and moves it to the given phase,
// retrying on conflict. A whole-object replace of a stale snapshot would
// otherwise clobber concurrent controller updates, notably the cluster
// finalizer, and turn the deferred delete below into an unclean hard delete.
func (h *handler) setClusterPhase(ctx context.Context, name string, phase v1.ClusterPhase) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		fresh, getErr := h.clusterOperator.GetClusterEx(ctx, name, "0")
		if getErr != nil {
			return getErr
		}
		if fresh.Status.Phase == phase || !fresh.ObjectMeta.DeletionTimestamp.IsZero() {
			return nil
		}
		fresh = fresh.DeepCopy()
		fresh.Status.Phase = phase
		_, updErr := h.clusterOperator.UpdateCluster(ctx, fresh)
		return updErr
	})
}

// markClusterInstallFailed best-effort moves a freshly created cluster out of
// Installing when its install operation could not be created, so the cluster
// is deletable instead of stuck as an undeletable zombie.
func (h *handler) markClusterInstallFailed(ctx context.Context, name string) error {
	return h.setClusterPhase(ctx, name, v1.ClusterInstallFailed)
}

func (h *handler) UpdateClusters(request *restful.Request, response *restful.Response) {
	name := request.PathParameter("name")
	c := v1.Cluster{}
	if err := request.ReadEntity(&c); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}

	// validate external access labels
	if ip, ok := c.Labels[common.LabelExternalIP]; ok {
		if !netutil.IsValidIP(ip) {
			restplus.HandleBadRequest(response, request, fmt.Errorf("invalid external IP: %s", ip))
			return
		}
	}
	if domain, ok := c.Labels[common.LabelExternalDomain]; ok {
		if err := netutil.IsValidDomain(domain); err != nil {
			restplus.HandleBadRequest(response, request, fmt.Errorf("invalid external domain: %s: %s", domain, err))
			return
		}
	}
	if port, ok := c.Labels[common.LabelExternalPort]; ok {
		if err := netutil.IsValidPortStr(port); err != nil {
			restplus.HandleBadRequest(response, request, err)
			return
		}
	}
	if port, ok := c.Labels[common.LabelExternalDomainPort]; ok {
		if err := netutil.IsValidPortStr(port); err != nil {
			restplus.HandleBadRequest(response, request, err)
			return
		}
	}

	clu, err := h.clusterOperator.GetCluster(request.Request.Context(), name)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}
	if c.UID != "" && c.UID != clu.UID {
		restplus.HandleConflict(response, request, fmt.Errorf("cluster identity changed"))
		return
	}
	if c.ResourceVersion != "" && c.ResourceVersion != clu.ResourceVersion {
		restplus.HandleConflict(response, request, fmt.Errorf("cluster resourceVersion changed"))
		return
	}
	if rejectHARecoveryMutation(request, response, clu) {
		return
	}
	if clu.Status.Upgrade != nil {
		restplus.HandleConflict(response, request, fmt.Errorf("cluster has an unresolved upgrade %s; recover the original operation", clu.Status.Upgrade.OperationName))
		return
	}
	if c.ImageRegistry != clu.ImageRegistry {
		restplus.HandleBadRequest(response, request, fmt.Errorf("cluster imageRegistry cannot be changed"))
		return
	}
	dryRun := query.GetBoolValueWithDefault(request, query.ParamDryRun, false)
	if !dryRun {
		// update fields
		clu.Labels = c.Labels
		clu.Annotations = componentReservedAnnotations(clu.Annotations, c.Annotations)
		clu.ContainerRuntime.Registries = c.ContainerRuntime.Registries
		if _, err = utils.GetClusterCRIRegistriesWithContext(request.Request.Context(), clu, h.clusterOperator); err != nil {
			restplus.HandleBadRequest(response, request, err)
			return
		}
		_, err = h.clusterOperator.UpdateCluster(request.Request.Context(), clu)
		if apimachineryErrors.IsConflict(err) {
			restplus.HandleConflict(response, request, err)
			return
		}
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
	}

	response.WriteHeader(http.StatusOK)
}

func componentReservedAnnotations(existing, requested map[string]string) map[string]string {
	result := make(map[string]string, len(requested)+2)
	maps.Copy(result, requested)
	for _, key := range []string{operationv2builder.ComponentOwnerAnnotation, operationv2builder.ComponentPlanAnnotation,
		operationv2builder.ComponentErrorAnnotation, operationv2builder.RecoveryPlanAnnotation,
		operationv2builder.RecoveryPublishedAnnotation, operationv2builder.RecoveryHoldAnnotation} {
		delete(result, key)
		if value, ok := existing[key]; ok {
			result[key] = value
		}
	}
	return result
}

func (h *handler) UpdateClusterCertification(request *restful.Request, response *restful.Response) {
	cluName := request.PathParameter(query.ParameterName)
	ctx := request.Request.Context()
	dryRun := query.GetBoolValueWithDefault(request, query.ParamDryRun, false)
	timeoutSecs := v1.DefaultOperationTimeoutSecs
	if v := request.QueryParameter("timeout"); v != "" {
		timeoutSecs = v
	}
	c, err := h.clusterOperator.GetCluster(ctx, cluName)
	if err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}

	if rejectHARecoveryMutation(request, response, c) {
		return
	}
	if c.Status.Upgrade != nil {
		restplus.HandleConflict(response, request, fmt.Errorf("recover cluster upgrade %s first", c.Status.Upgrade.OperationName))
		return
	}
	extraMeta, err := h.getClusterNodeMetadata(ctx, c, false)
	if err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}
	op, err := h.parseUpdateCertOperation(c, extraMeta)
	if err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}

	op.Name = uuid.New().String()
	op.Labels = map[string]string{
		common.LabelClusterName:      c.Name,
		common.LabelTimeoutSeconds:   timeoutSecs,
		common.LabelOperationAction:  v1.OperationUpdateCertification,
		common.LabelOperationSponsor: buildOperationSponsor(h.genericConfig),
	}
	c.Status.Phase = v1.ClusterUpdating
	if !dryRun {
		err = h.createOperationV2(ctx, c, op)
		if err != nil {
			restplus.HandleBadRequest(response, request, err)
			return
		}
		_, err = h.clusterOperator.UpdateCluster(ctx, c)
		if err != nil {
			restplus.HandleBadRequest(response, request, err)
			return
		}
	}

	_ = response.WriteHeaderAndEntity(http.StatusOK, c)
}

// UpgradeClusterExtension re-installs the k8s-extension package on a running
// cluster without a full node operation: the standalone entry for 2.6-11. The
// steps are built from the cluster's own packagePlan snapshot, so the
// operation cannot drift to a different artifact than the cluster was created
// with, and other clusters' plans are untouched (R29).
func (h *handler) UpgradeClusterExtension(request *restful.Request, response *restful.Response) {
	name := request.PathParameter(query.ParameterName)
	ctx := request.Request.Context()
	clu, err := h.clusterOperator.GetClusterEx(ctx, name, "")
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}
	if clu.Status.Phase != v1.ClusterRunning {
		restplus.HandleBadRequest(response, request, fmt.Errorf(
			"cluster %q is %s; the extension can only be upgraded on a running cluster", name, clu.Status.Phase))
		return
	}

	extraMeta, err := h.getClusterMetadata(ctx, clu, false)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) || errors.Is(err, ErrNodesRegionDifferent) {
			restplus.HandleBadRequest(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}
	plan, err := deliveryapis.DecodeResolvedArtifactPlan(clu.Status.PackagePlan)
	if err != nil {
		restplus.HandleBadRequest(response, request, fmt.Errorf("cluster package plan is not initialized: %v", err))
		return
	}

	ctx = component.WithExtraMetadata(ctx, *extraMeta)
	ctx = component.WithResolvedArtifactPlan(ctx, plan)
	ext := k8s.Extension{}
	steps, err := ext.InitStepper(clu).InstallStepsWithContext(ctx, componentutils.UnwrapNodeList(extraMeta.GetAllNodes()))
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	if len(steps) == 0 {
		restplus.HandleBadRequest(response, request, errors.New("the current operation steps is empty and cannot be performed"))
		return
	}

	op := &v1.Operation{
		ObjectMeta: metav1.ObjectMeta{
			Name: uuid.New().String(),
			Labels: map[string]string{
				common.LabelClusterName:      name,
				common.LabelTopologyRegion:   extraMeta.Masters[0].Region,
				common.LabelTimeoutSeconds:   v1.DefaultOperationTimeoutSecs,
				common.LabelOperationAction:  v1.OperationUpgradeExtension,
				common.LabelOperationSponsor: buildOperationSponsor(h.genericConfig),
			},
		},
		Steps: steps,
	}

	if _, err := h.admitComponentOperation(ctx, clu.DeepCopy(), op); err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	_ = response.WriteHeaderAndEntity(http.StatusOK, op)
}

func (h *handler) GetKubeConfig(request *restful.Request, response *restful.Response) {
	name := request.PathParameter(query.ParameterName)
	proxyMode := strings.ToLower(request.QueryParameter("proxy")) == "true"

	ctx := request.Request.Context()
	clu, err := h.clusterOperator.GetCluster(ctx, name)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}

	var (
		kubeConfigData []byte
	)
	if proxyMode {
		kubeConfigData, err = h.getProxyKubeConfig(ctx, name)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
	} else {
		if len(clu.KubeConfig) > 0 {
			kubeConfigData = clu.KubeConfig
			if _, err := response.Write(kubeConfigData); err != nil {
				return
			}
			return
		}
		extraMeta, err := h.getClusterMetadata(ctx, clu, false)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}

		if clu.Annotations != nil && clu.Annotations[common.AnnotationActualName] != "" {
			extraMeta.ClusterName = clu.Annotations[common.AnnotationActualName]
		}

		masters, err := extraMeta.Masters.AvailableKubeMasters()
		if err != nil {
			// The control plane is not answering yet (still installing) or
			// currently down: a transient state, not an internal failure (R26).
			if errors.Is(err, component.ErrNoReachableMaster) {
				restplus.HandlerErrorWithCustomCode(response, request, http.StatusServiceUnavailable, http.StatusServiceUnavailable,
					http.StatusText(http.StatusServiceUnavailable), err)
				return
			}
			restplus.HandleInternalError(response, request, err)
			return
		}
		var externalAddress string
		if clu.Labels != nil {
			externalAddress = clu.Labels[common.LabelExternalIP]
		}

		_ = masters
		_ = externalAddress
		// The cluster exists but its kubeconfig is not available yet (still
		// installing, or the control plane is unreachable): that is a
		// transient state, not an internal failure (R25).
		restplus.HandlerErrorWithCustomCode(response, request, http.StatusServiceUnavailable, http.StatusServiceUnavailable,
			http.StatusText(http.StatusServiceUnavailable), fmt.Errorf("cluster kubeconfig is not ready"))
		return
	}

	if _, err := response.Write(kubeConfigData); err != nil {
		return
	}
}

func (h *handler) getProxyKubeConfig(ctx context.Context, clusterName string) ([]byte, error) {
	// TODO: get CA from kc server config
	var serverCA []byte

	scheme := "http"
	port := h.genericConfig.InsecurePort
	if h.genericConfig.SecurePort != 0 {
		scheme = "https"
		port = h.genericConfig.SecurePort
	}
	// FIXME floatIP or domain?
	host := fmt.Sprintf("%s:%d", h.genericConfig.BindAddress, port)

	serverURL := fmt.Sprintf("%s://%s%s%s", scheme, host, clusterproxy.ProxyHandlerPrefix, clusterName)
	user, ok := apirequest.UserFrom(ctx)
	if !ok {
		return nil, fmt.Errorf("not get user info")
	}

	token, err := h.tokenOperator.IssueTo(user)
	if err != nil {
		return nil, fmt.Errorf("issue token:%w", err)
	}

	kubecfg := CreateWithToken(serverURL, clusterName, user.GetName(), serverCA, token.AccessToken)
	// skip all tls verify
	for _, c := range kubecfg.Clusters {
		if strings.HasPrefix(strings.ToLower(c.Server), "https") {
			c.InsecureSkipTLSVerify = true
			c.TLSServerName = options.KCServerAltName
		}
	}

	buf, err := clientcmd.Write(*kubecfg)
	if err != nil {
		return nil, err
	}
	return buf, nil
}

func (h *handler) ListNodes(request *restful.Request, response *restful.Response) {
	q := query.ParseQueryParameter(request)
	if q.Watch {
		h.watchNodes(request, response, q)
		return
	}

	if clientrest.IsInformerRawQuery(request.Request) {
		result, err := h.clusterOperator.ListNodes(request.Request.Context(), q)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		// response.PrettyPrint(false)
		_ = response.WriteHeaderAndEntity(http.StatusOK, result)
	} else {
		result, err := h.clusterOperator.ListNodesEx(request.Request.Context(), q)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		_ = response.WriteHeaderAndEntity(http.StatusOK, result)
	}
}

func (h *handler) CreateNode(request *restful.Request, response *restful.Response) {
	node := &v1.Node{}
	if err := request.ReadEntity(node); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}
	if node.Name == "" {
		restplus.HandleBadRequest(response, request, fmt.Errorf("node metadata.name is required"))
		return
	}
	if requestUser, ok := apirequest.UserFrom(request.Request.Context()); ok && strings.HasPrefix(requestUser.GetName(), "system:kc-agent:") {
		agentID := strings.TrimPrefix(requestUser.GetName(), "system:kc-agent:")
		if node.Name != agentID {
			restplus.HandleForbidden(response, request, fmt.Errorf("agent %q cannot register Node %q", agentID, node.Name))
			return
		}
	}
	// Bind the SSH address to the installer-signed identity. Do not trust
	// an agent-supplied annotation or substitute a detected Kubernetes IP.
	if u, ok := apirequest.UserFrom(request.Request.Context()); ok && strings.HasPrefix(u.GetName(), "system:kc-agent:") {
		delete(node.Annotations, membership.Management)
		if tls := request.Request.TLS; tls != nil && len(tls.PeerCertificates) > 0 {
			cert := tls.PeerCertificates[0]
			if cert.Subject.CommonName == u.GetName() && len(cert.IPAddresses) == 1 {
				if node.Annotations == nil {
					node.Annotations = map[string]string{}
				}
				node.Annotations[membership.Management] = cert.IPAddresses[0].String()
			}
		}
	}
	created, err := h.clusterOperator.CreateNode(request.Request.Context(), node)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	if err := response.WriteHeaderAndEntity(http.StatusCreated, created); err != nil {
		return
	}
}

func (h *handler) UpdateNodeStatus(request *restful.Request, response *restful.Response) {
	name := request.PathParameter(query.ParameterName)
	incoming := &v1.Node{}
	if err := request.ReadEntity(incoming); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}
	if incoming.Name != name || incoming.ResourceVersion == "" {
		restplus.HandleBadRequest(response, request, fmt.Errorf("node name and resourceVersion are required and must match the URL"))
		return
	}
	if requestUser, ok := apirequest.UserFrom(request.Request.Context()); ok && strings.HasPrefix(requestUser.GetName(), "system:kc-agent:") {
		agentID := strings.TrimPrefix(requestUser.GetName(), "system:kc-agent:")
		if name != agentID {
			restplus.HandleForbidden(response, request, fmt.Errorf("agent %q cannot update Node %q", agentID, name))
			return
		}
	}
	current, err := h.clusterOperator.GetNodeEx(request.Request.Context(), name, "")
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	if current.UID != incoming.UID || current.ResourceVersion != incoming.ResourceVersion {
		restplus.HandleConflict(response, request, fmt.Errorf("node UID or resourceVersion changed"))
		return
	}
	current.Status = incoming.Status
	updated, err := h.clusterOperator.UpdateNode(request.Request.Context(), current)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	if err := response.WriteHeaderAndEntity(http.StatusOK, updated); err != nil {
		return
	}
}

func (h *handler) DescribeNode(request *restful.Request, response *restful.Response) {
	name := request.PathParameter(query.ParameterName)
	// Same identity boundary as register/status-update: an agent may only
	// read its own Node. The shared agent ClusterRole grants cluster-wide
	// "get" on nodes (a ClusterRole cannot be name-scoped per agent), so the
	// handler enforces the boundary; without it any agent could read every
	// other node's full data (R21).
	if requestUser, ok := apirequest.UserFrom(request.Request.Context()); ok && strings.HasPrefix(requestUser.GetName(), "system:kc-agent:") {
		agentID := strings.TrimPrefix(requestUser.GetName(), "system:kc-agent:")
		if name != agentID {
			restplus.HandleForbidden(response, request, fmt.Errorf("agent %q cannot access Node %q", agentID, name))
			return
		}
	}
	resourceVersion := strutil.StringDefaultIfEmpty("0", request.QueryParameter(query.ParameterResourceVersion))
	c, err := h.clusterOperator.GetNodeEx(request.Request.Context(), name, resourceVersion)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}

	_ = response.WriteHeaderAndEntity(http.StatusOK, c)
}

func (h *handler) DisableNode(request *restful.Request, response *restful.Response) {
	h.setNodeDisabled(request, response, true)
}

func (h *handler) EnableNode(request *restful.Request, response *restful.Response) {
	h.setNodeDisabled(request, response, false)
}

func (h *handler) setNodeDisabled(request *restful.Request, response *restful.Response, disabled bool) {
	name := request.PathParameter(query.ParameterName)
	ctx := request.Request.Context()
	resourceVersion := request.QueryParameter(query.ParameterResourceVersion)
	var updated *v1.Node
	var rejected bool
	update := func() error {
		node, err := h.clusterOperator.GetNodeEx(ctx, name, resourceVersion)
		if err != nil {
			return err
		}
		if err := h.syncNodeDisable(node, disabled); err != nil {
			rejected = true
			return err
		}
		updated, err = h.clusterOperator.UpdateNode(ctx, node)
		return err
	}

	var err error
	if resourceVersion == "" {
		// Agent status updates can race with the label change. Read the latest
		// Node and recheck availability on every attempt.
		err = retry.RetryOnConflict(retry.DefaultBackoff, update)
	} else {
		err = update()
	}
	switch {
	case err == nil:
		_ = response.WriteHeaderAndEntity(http.StatusOK, updated)
	case rejected:
		restplus.HandleBadRequest(response, request, err)
	case apimachineryErrors.IsNotFound(err):
		restplus.HandleNotFound(response, request, err)
	case apimachineryErrors.IsConflict(err):
		restplus.HandleBadRequest(response, request, fmt.Errorf("the node %s has been modified; please apply "+
			"your changes to the latest version and try again", name))
	default:
		restplus.HandleInternalError(response, request, err)
	}
}

func (h *handler) syncNodeDisable(node *v1.Node, reqDisable bool) error {
	_, nodeDisable := node.Labels[common.LabelNodeDisable]
	if reqDisable == nodeDisable {
		return fmt.Errorf("the node %s is already disable:%v", node.Name, nodeDisable)
	}
	// 1.only can disable/enable idle node.
	_, inCluster := node.Labels[common.LabelNodeRole]
	if inCluster {
		return fmt.Errorf("node %s are in used,cannot disable/enable", node.Name)
	}
	// 2. cannot enable unknown state node.
	if !reqDisable {
		_, condition := controller.GetNodeCondition(&node.Status, v1.NodeReady)
		if condition != nil && condition.Status == v1.ConditionUnknown {
			return fmt.Errorf("node %s state are %s,cannot enable", node.Name, v1.ConditionUnknown)
		}
	}
	// 3.update node label
	if reqDisable {
		if node.Labels == nil {
			node.Labels = map[string]string{}
		}
		node.Labels[common.LabelNodeDisable] = "true"
	} else {
		delete(node.Labels, common.LabelNodeDisable)
	}

	return nil
}

// DeleteNode delete node record from etcd,only called by kcctl now.
func (h *handler) DeleteNode(request *restful.Request, response *restful.Response) {
	name := request.PathParameter(query.ParameterName)
	resourceVersion := strutil.StringDefaultIfEmpty("0", request.QueryParameter(query.ParameterResourceVersion))
	ctx := request.Request.Context()
	_, err := h.clusterOperator.GetNodeEx(ctx, name, resourceVersion)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}

	if uid := request.QueryParameter("uid"); uid != "" {
		op, ok := h.clusterOperator.(interface {
			DeleteNodeBound(context.Context, string, string) error
		})
		if !ok {
			restplus.HandleInternalError(response, request, fmt.Errorf("conditional node deletion unavailable"))
			return
		}
		err = op.DeleteNodeBound(ctx, name, uid)
	} else {
		err = h.clusterOperator.DeleteNode(ctx, name)
	}
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}
	response.WriteHeader(http.StatusOK)
}

func (h *handler) watchNodes(req *restful.Request, resp *restful.Response, q *query.Query) {
	timeout := defaultWatchTimeout(q)

	watcher, err := h.clusterOperator.WatchNodes(req.Request.Context(), q)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}
	restplus.ServeWatch(watcher, v1.SchemeGroupVersion.WithKind("Node"), req, resp, timeout)
}

// TODO: it will be deprecated in the future
func (h *handler) getClusterMetadata(ctx context.Context, c *v1.Cluster, skipNodeNotFound bool) (*component.ExtraMetadata, error) {
	registry, err := utils.ResolveClusterImageRegistry(ctx, c, h.clusterOperator)
	if err != nil {
		return nil, err
	}
	c.ResolvedImageRegistry = registry.ImageRepository()
	return h.getClusterNodeMetadata(ctx, c, skipNodeNotFound)
}

// Operations such as deletion and certificate renewal only need node metadata.
func (h *handler) getClusterNodeMetadata(ctx context.Context, c *v1.Cluster, skipNodeNotFound bool) (*component.ExtraMetadata, error) {
	c.Complete()
	meta := utils.NewMetadata(c)

	if c.Annotations != nil {
		_, ok := c.Annotations[common.AnnotationOnlyInstallKubernetesComp]
		if ok {
			meta.OnlyInstallKubernetesComp = true
		}
	}

	meta.Addons = append(meta.Addons, c.Addons...)

	masters, err := h.getNodeInfo(ctx, c.Masters, skipNodeNotFound)
	if err != nil {
		return nil, err
	}
	meta.Masters = append(meta.Masters, masters...)
	workers, err := h.getNodeInfo(ctx, c.Workers, skipNodeNotFound)
	if err != nil {
		return nil, err
	}
	meta.Workers = append(meta.Workers, workers...)
	err = h.regionCheck(meta.Masters, meta.Workers)
	if err != nil {
		return nil, err
	}
	return meta, nil
}

func (h *handler) regionCheck(master, worker []component.Node) error {
	list := sets.NewString()
	for _, node := range master {
		list.Insert(node.Region)
	}
	for _, node := range worker {
		list.Insert(node.Region)
	}
	if list.Len() > 1 {
		return ErrNodesRegionDifferent
	}
	return nil
}

func (h *handler) getNodeInfo(ctx context.Context, nodes v1.WorkerNodeList, skipNodeNotFound bool) ([]component.Node, error) {
	var meta []component.Node
	for _, node := range nodes {
		n, err := h.clusterOperator.GetNodeEx(ctx, node.ID, "0")
		if err != nil {
			if skipNodeNotFound && apimachineryErrors.IsNotFound(err) {
				continue
			}
			return nil, err
		}
		item := component.Node{
			UID:      string(n.UID),
			ID:       n.Name,
			IPv4:     n.Status.Ipv4DefaultIP,
			NodeIPv4: n.Status.NodeIpv4DefaultIP,
			Arch:     n.Status.NodeInfo.Arch,
			Region:   n.Labels[common.LabelTopologyRegion],
			Hostname: n.Status.NodeInfo.Hostname,
			Role:     n.Labels[common.LabelNodeRole],
		}
		_, item.Disable = n.Labels[common.LabelNodeDisable]
		meta = append(meta, item)
	}

	return meta, nil
}

func (h *handler) ListRegions(request *restful.Request, response *restful.Response) {
	q := query.ParseQueryParameter(request)
	if q.Watch {
		h.watchRegions(request, response, q)
		return
	}
	if clientrest.IsInformerRawQuery(request.Request) {
		result, err := h.clusterOperator.ListRegions(request.Request.Context(), q)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		_ = response.WriteHeaderAndEntity(http.StatusOK, result)
	} else {
		result, err := h.clusterOperator.ListRegionEx(request.Request.Context(), q)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		_ = response.WriteHeaderAndEntity(http.StatusOK, result)
	}
}

func (h *handler) watchRegions(req *restful.Request, resp *restful.Response, q *query.Query) {
	timeout := defaultWatchTimeout(q)

	watcher, err := h.clusterOperator.WatchRegions(req.Request.Context(), q)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}
	restplus.ServeWatch(watcher, v1.SchemeGroupVersion.WithKind("Region"), req, resp, timeout)
}

func (h *handler) DescribeRegion(request *restful.Request, response *restful.Response) {
	name := request.PathParameter(query.ParameterName)
	resourceVersion := strutil.StringDefaultIfEmpty("0", request.QueryParameter(query.ParameterResourceVersion))
	c, err := h.clusterOperator.GetRegionEx(request.Request.Context(), name, resourceVersion)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}
	_ = response.WriteHeaderAndEntity(http.StatusOK, c)
}

func (h *handler) createClusterCheck(ctx context.Context, c *v1.Cluster) error {
	// A cluster created from a template records the source in
	// kubeclipper.io/templateRef; the template must exist at create time so
	// the reference is meaningful for template deletion protection (R29).
	// Checked first: it validates the request's own reference, independent of
	// the payload body the later checks look at.
	if ref := c.Annotations[common.AnnotationTemplateRef]; ref != "" {
		if _, err := h.clusterOperator.GetTemplate(ctx, ref); err != nil {
			if apimachineryErrors.IsNotFound(err) {
				return fmt.Errorf("cluster template %q not found", ref)
			}
			return err
		}
	}
	if c.Networking.IPFamily == v1.IPFamilyDualStack {
		if len(c.Networking.Pods.CIDRBlocks) < 2 {
			return fmt.Errorf("the cluster is enabled in dual-stack mode, requiring both ipv4 and ipv6")
		}
	}
	// Reject malformed or overlapping pod/service subnets before any object
	// is created; R6/R7 showed they used to slip through and leave the
	// cluster stuck in Installing.
	if err := netutil.ValidateSubnetOverlap(c.Networking.Pods.CIDRBlocks, c.Networking.Services.CIDRBlocks); err != nil {
		return fmt.Errorf("invalid cluster networking: %v", err)
	}
	if len(c.Masters) == 0 {
		return fmt.Errorf("cluster must have one master node")
	}
	requestedNodes := sets.NewString()
	for _, nodes := range []v1.WorkerNodeList{c.Masters, c.Workers} {
		for _, node := range nodes {
			if requestedNodes.Has(node.ID) {
				return fmt.Errorf("duplicate node %q in master/worker lists", node.ID)
			}
			requestedNodes.Insert(node.ID)
		}
	}

	// The Docker CRI entry was removed (dockershim has no supported Kubernetes
	// release and the OCI delivery matrix only ships containerd); reject it here
	// with a readable 400 instead of failing later at operation build.
	if !v1.AllowedCRIType.Has(c.ContainerRuntime.Type) {
		if c.ContainerRuntime.Type == "docker" {
			return fmt.Errorf("Docker CRI is not supported, use containerd")
		}
		return fmt.Errorf("unsupported cri type %q, support %v now", c.ContainerRuntime.Type, v1.AllowedCRIType.List())
	}

	if c.ImageRegistry == "" {
		return fmt.Errorf("imageRegistry must reference a Registry object")
	}

	cluInfo, err := h.clusterOperator.GetClusterEx(ctx, c.Name, "0")
	if err != nil && !apimachineryErrors.IsNotFound(err) {
		return err
	}
	if cluInfo != nil {
		return fmt.Errorf("cluster %s already exists", c.Name)
	}

	// check if the node is already in use
	nodeList, err := h.clusterOperator.ListNodes(ctx, &query.Query{
		Pagination:           query.NoPagination(),
		ResourceVersion:      "0",
		Watch:                false,
		LabelSelector:        fmt.Sprintf("!%s,!%s", common.LabelNodeRole, common.LabelNodeDisable),
		ResourceVersionMatch: query.ResourceVersionMatchNotOlderThan,
	})
	if err != nil {
		return fmt.Errorf("failed to list node: %s", err.Error())
	}

	freeNodes := sets.NewString()
	for _, node := range nodeList.Items {
		freeNodes.Insert(node.Name)
	}
	cluNodes := sets.NewString()
	for _, node := range append(c.Masters, c.Workers...) {
		cluNodes.Insert(node.ID)
	}

	if !freeNodes.HasAll(cluNodes.List()...) {
		return fmt.Errorf("some nodes in used or disabled")
	}

	// A pod or service range covering the node network breaks routing once
	// the CNI applies (R9 probe: pods=172.16.131.0/24 covering the node LAN
	// was accepted). Compare against the requesting nodes' addresses.
	requested := sets.NewString()
	for _, node := range append(c.Masters, c.Workers...) {
		requested.Insert(node.ID)
	}
	hosts := make([]netutil.HostAddress, 0, len(nodeList.Items))
	seenIPs := sets.NewString()
	for _, node := range nodeList.Items {
		if !requested.Has(node.Name) {
			continue
		}
		ip := node.Status.NodeIpv4DefaultIP
		if ip == "" {
			ip = node.Status.Ipv4DefaultIP
		}
		if ip == "" || seenIPs.Has(ip) {
			continue
		}
		seenIPs.Insert(ip)
		hosts = append(hosts, netutil.HostAddress{Name: node.Name, IP: ip})
	}
	if err := netutil.ValidateCIDRHostConflict("pod", c.Networking.Pods.CIDRBlocks, hosts); err != nil {
		return fmt.Errorf("invalid cluster networking: %v", err)
	}
	if err := netutil.ValidateCIDRHostConflict("service", c.Networking.Services.CIDRBlocks, hosts); err != nil {
		return fmt.Errorf("invalid cluster networking: %v", err)
	}
	return nil
}

func (h *handler) ListBackupsWithCluster(request *restful.Request, response *restful.Response) {
	// cluster name in path
	clusterName := request.PathParameter("name")
	ctx := request.Request.Context()
	cluster, err := h.clusterOperator.GetClusterEx(ctx, clusterName, "0")
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}

	q := query.ParseQueryParameter(request)
	labels := []string{fmt.Sprintf("%s=%s", common.LabelClusterName, cluster.Name)} // always select by cluster name
	q.LabelSelector = strings.Join(labels, ",")
	result, err := h.clusterOperator.ListBackupEx(ctx, q)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}

	_ = response.WriteHeaderAndEntity(http.StatusOK, result)
}

func (h *handler) ListBackups(request *restful.Request, response *restful.Response) {
	q := query.ParseQueryParameter(request)
	if q.Watch {
		h.watchBackups(request, response, q)
		return
	}
	if clientrest.IsInformerRawQuery(request.Request) {
		result, err := h.clusterOperator.ListBackups(request.Request.Context(), q)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		_ = response.WriteHeaderAndEntity(http.StatusOK, result)
	} else {
		result, err := h.clusterOperator.ListBackupEx(request.Request.Context(), q)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		_ = response.WriteHeaderAndEntity(http.StatusOK, result)
	}
}

func (h *handler) DescribeBackup(request *restful.Request, response *restful.Response) {
	name := request.PathParameter(query.ParameterName)
	backup, err := h.findBackup(request.Request.Context(), name)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}
	_ = response.WriteHeaderAndEntity(http.StatusOK, backup)
}

// findBackup looks up a backup by its globally unique name. Unlike the
// cluster-scoped endpoints that query by (cluster, name), the describe route
// carries the full backup name only; the previous implementation passed the
// resourceVersion into GetBackupEx as the name, so every existing backup was
// reported as NotFound.
func (h *handler) findBackup(ctx context.Context, name string) (*v1.Backup, error) {
	backups, err := h.clusterOperator.ListBackups(ctx, query.New())
	if err != nil {
		return nil, err
	}
	for i := range backups.Items {
		if backups.Items[i].Name == name {
			return &backups.Items[i], nil
		}
	}
	return nil, apimachineryErrors.NewNotFound(v1.Resource("backup"), name)
}

func (h *handler) watchBackups(req *restful.Request, resp *restful.Response, q *query.Query) {
	timeout := defaultWatchTimeout(q)

	watcher, err := h.clusterOperator.WatchBackups(req.Request.Context(), q)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}
	restplus.ServeWatch(watcher, v1.SchemeGroupVersion.WithKind("Backup"), req, resp, timeout)
}

func (h *handler) CreateBackup(request *restful.Request, response *restful.Response) {
	backup := &v1.Backup{}
	if err := request.ReadEntity(backup); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}

	dryRun := query.GetBoolValueWithDefault(request, query.ParamDryRun, false)
	// cluster name in path
	clusterName := request.PathParameter("name")
	ctx := request.Request.Context()
	c, err := h.clusterOperator.GetClusterEx(ctx, clusterName, "")
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}

	stableName, digest, err := backupRequestIdentity(c.UID, request.Request.Header.Get(backupIdempotencyHeader), backup)
	if err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}
	if stableName != "" && !dryRun {
		existing, replayErr := h.replayBackup(ctx, clusterName, stableName, digest, c.UID)
		if replayErr != nil {
			restplus.HandleError(response, request, replayErr)
			return
		}
		if existing != nil {
			response.Header().Set("X-Operation-Name", existing.Labels[common.LabelOperationName])
			if err = response.WriteHeaderAndEntity(http.StatusOK, existing); err != nil {
				logger.Errorf("write backup replay response: %v", err)
			}
			return
		}
	}

	if c.Status.Phase != v1.ClusterRunning {
		restplus.HandleConflict(response, request, fmt.Errorf("cluster %s current is %s, can't back up",
			c.Name, c.Status.Phase))
		return
	}

	// check the backup point exist or not
	if c.Labels[common.LabelBackupPoint] == "" {
		restplus.HandleBadRequest(response, request, fmt.Errorf("no backup point specified"))
		return
	}

	point, err := h.clusterOperator.GetBackupPoint(ctx, c.Labels[common.LabelBackupPoint], "0")
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleBadRequest(response, request, fmt.Errorf("backup point not found"))
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}

	if err = validateBackupPoint(point); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}

	randNum := r.String(6)
	backup.Name = fmt.Sprintf("%s-%s-%s", c.Name, backup.Name, randNum)
	if stableName != "" {
		backup.Name = stableName
	}
	backup.Status = v1.BackupStatus{KubernetesVersion: c.KubernetesVersion, FileName: backup.Name}
	backup.BackupPointName = c.Labels[common.LabelBackupPoint]
	backup.Annotations = map[string]string{
		common.AnnotationDescription:               backup.Annotations[common.AnnotationDescription],
		operationv2builder.BackupRequestAnnotation: digest,
	}
	if _, ok := backup.Annotations[common.AnnotationDescription]; !ok {
		backup.Annotations[common.AnnotationDescription] = ""
	}

	if len(c.Masters) == 0 {
		restplus.HandleBadRequest(response, request, fmt.Errorf("cluster has no master nodes"))
		return
	}

	// check preferred node in cluster
	if backup.PreferredNode == "" {
		backup.PreferredNode = c.Masters[0].ID
	}
	if len(c.Masters.Intersect(v1.WorkerNode{
		ID: backup.PreferredNode,
	})) == 0 {
		restplus.HandleBadRequest(response, request, fmt.Errorf("the node %s not a master node", backup.PreferredNode))
		return
	}

	q := query.New()
	q.LabelSelector = fmt.Sprintf("%s=%s", common.LabelClusterName, c.Name)
	nodeList, err := h.clusterOperator.ListNodes(context.TODO(), q)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}

	if backup.PreferredNode != "" {
		_, err := h.clusterOperator.GetNodeEx(ctx, backup.PreferredNode, "0")
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
	}
	// create operation
	op := &v1.Operation{}
	op.Name = uuid.New().String()
	if stableName != "" {
		op.Name = stableName
	}
	op.Labels = make(map[string]string)
	op.Labels[common.LabelOperationAction] = v1.OperationBackupCluster
	op.Labels[common.LabelOperationSponsor] = buildOperationSponsor(h.genericConfig)
	op.Labels[common.LabelTimeoutSeconds] = strconv.Itoa(v1.DefaultBackupTimeoutSec)
	op.Labels[common.LabelClusterName] = c.Name
	op.Labels[common.LabelBackupName] = backup.Name
	op.Labels[common.LabelTopologyRegion] = c.Masters[0].Labels[common.LabelTopologyRegion]
	// add backup
	backup.Labels = make(map[string]string)
	backup.Labels[common.LabelClusterName] = c.Name
	backup.Labels[common.LabelOperationName] = op.Name
	backup.Labels[common.LabelTimeoutSeconds] = strconv.Itoa(v1.DefaultBackupTimeoutSec)
	backup.ClusterNodes = make(map[string]string)
	for _, node := range nodeList.Items {
		backup.ClusterNodes[node.Status.Ipv4DefaultIP] = node.Status.NodeInfo.Hostname
	}

	op.Steps, err = h.parseActBackupSteps(c, backup, v1.ActionInstall)
	if err != nil {
		if errors.Is(err, component.ErrNoReachableMaster) {
			restplus.HandleError(response, request, apimachineryErrors.NewServiceUnavailable(err.Error()))
		} else {
			restplus.HandleInternalError(response, request, err)
		}
		return
	}
	converted, err := operationv2builder.FromCoreOperation(ctx, op, c, h.clusterOperator)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	if err = operationv2builder.AttachBackupPlan(backup, converted); err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	if !dryRun {
		backup, err = h.persistBackupAdmission(ctx, backup)
		if err != nil {
			restplus.HandleError(response, request, err)
			return
		}
	}
	response.Header().Set("X-Operation-Name", op.Name)
	_ = response.WriteHeaderAndEntity(http.StatusOK, backup)
}

func (h *handler) DeleteBackup(request *restful.Request, response *restful.Response) {
	// cluster name in path
	clusterName := request.PathParameter("cluster")
	ctx := request.Request.Context()
	dryRun := query.GetBoolValueWithDefault(request, query.ParamDryRun, false)
	c, err := h.clusterOperator.GetClusterEx(ctx, clusterName, "0")
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}

	// backup name in path
	backupName := request.PathParameter("backup")
	b, err := h.clusterOperator.GetBackupEx(ctx, clusterName, backupName)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}

	if b.PreferredNode != "" {
		_, err = h.clusterOperator.GetNodeEx(ctx, b.PreferredNode, "0")
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
	}
	// create operation
	op := &v1.Operation{}
	op.Name = uuid.New().String()
	op.Labels = make(map[string]string)
	op.Labels[common.LabelOperationAction] = v1.OperationDeleteBackup
	op.Labels[common.LabelTimeoutSeconds] = strconv.Itoa(v1.DefaultBackupTimeoutSec)
	op.Labels[common.LabelOperationSponsor] = buildOperationSponsor(h.genericConfig)
	op.Labels[common.LabelClusterName] = c.Name
	op.Labels[common.LabelBackupName] = b.Name
	op.Labels[common.LabelTopologyRegion] = c.Masters[0].Labels[common.LabelTopologyRegion]

	if b.Status.ClusterBackupStatus == v1.ClusterBackupRestoring || b.Status.ClusterBackupStatus == v1.ClusterBackupCreating {
		restplus.HandleBadRequest(response, request, fmt.Errorf("backup is %s now, can't delete", b.Status.ClusterBackupStatus))
		return
	}

	if !dryRun {
		// A committed deletion task is reused: a repeated request while the
		// cleanup operation is still running must not create duplicate side
		// effects; a terminal-failed operation falls through to a fresh retry
		// attempt.
		if h.activeDeletionOp(ctx, b) != nil {
			response.WriteHeader(http.StatusOK)
			return
		}
		c, err = h.clusterOperator.GetCluster(ctx, clusterName)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		// build the backup steps instance
		op.Steps, err = h.parseActBackupSteps(c, b, v1.ActionUninstall)
		if err != nil {
			logger.Errorf("delete backup step parse failed: %s", err.Error())
			restplus.HandleInternalError(response, request, err)
			return
		}
		if err = h.createOperationV2(context.TODO(), c, op); err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		if err = h.commitBackupDeletion(context.TODO(), b, op.Name); err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
	}
	response.WriteHeader(http.StatusOK)
}

// activeDeletionOp looks up the committed deletion operation of b and returns
// it while it is still running, so a repeated delete request reuses the same
// task instead of creating duplicate cleanup side effects.
func (h *handler) activeDeletionOp(ctx context.Context, b *v1.Backup) *operations.Operation {
	opName := b.Labels[common.LabelDeleteOperationName]
	if opName == "" {
		return nil
	}
	prev, err := h.operationV2Store.GetOperation(ctx, opName, "0")
	if err != nil || prev.Status.Phase.IsTerminal() {
		return nil
	}
	return prev
}

// commitBackupDeletion moves the backup into the deleting state with the
// cleanup operation recorded, but keeps the record itself: the backup
// controller removes it only after the storage cleanup succeeds, so a failed
// cleanup keeps the record, the error and the retry association instead of
// orphaning the storage file.
func (h *handler) commitBackupDeletion(ctx context.Context, b *v1.Backup, opName string) error {
	if b.Labels == nil {
		b.Labels = make(map[string]string)
	}
	b.Labels[common.LabelDeleteOperationName] = opName
	b.Status.ClusterBackupStatus = v1.ClusterBackupDeleting
	_, err := h.clusterOperator.UpdateBackup(ctx, b)
	return err
}

func (h *handler) UpdateBackup(request *restful.Request, response *restful.Response) {
	b := &v1.Backup{}
	if err := request.ReadEntity(b); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}

	// cluster name in path
	clusterName := request.PathParameter("cluster")
	ctx := request.Request.Context()

	// backup name in path
	backupName := request.PathParameter("backup")
	backup, err := h.clusterOperator.GetBackupEx(ctx, clusterName, backupName)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}

	// only description can be modified
	backup.Annotations[common.AnnotationDescription] = b.Annotations[common.AnnotationDescription]

	backup, err = h.clusterOperator.UpdateBackup(ctx, backup)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	_ = response.WriteHeaderAndEntity(http.StatusOK, backup)
}

func (h *handler) CreateRecovery(request *restful.Request, response *restful.Response) {
	r := &v1.Recovery{}
	if err := request.ReadEntity(r); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}

	dryRun := query.GetBoolValueWithDefault(request, query.ParamDryRun, false)
	// cluster name in path
	clusterName := request.PathParameter("cluster")
	ctx := request.Request.Context()

	c, err := h.clusterOperator.GetClusterEx(ctx, clusterName, "0")
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}

	if operationv2builder.RecoveryReserved(c) {
		restplus.HandleConflict(response, request, fmt.Errorf("cluster has an unresolved HA recovery"))
		return
	}
	if c.Status.Upgrade != nil {
		restplus.HandleConflict(response, request, fmt.Errorf("recover cluster upgrade %s first", c.Status.Upgrade.OperationName))
		return
	}
	q := query.New()
	q.LabelSelector = fmt.Sprintf("%s=%s", common.LabelClusterName, c.Name)
	nodeList, err := h.clusterOperator.ListNodes(context.TODO(), q)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}

	b, err := h.clusterOperator.GetBackup(ctx, clusterName, r.UseBackupName)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}

	// Recovery needs a completed backup. A deleting/delete-failed record
	// must be resolved first (retry the cleanup or keep the backup).
	switch b.Status.ClusterBackupStatus {
	case v1.ClusterBackupCreating, v1.ClusterBackupRestoring,
		v1.ClusterBackupDeleting, v1.ClusterBackupDeleteFailed, v1.ClusterBackupError:
		restplus.HandleBadRequest(response, request,
			fmt.Errorf("backup %s is %s now, can't recovery", b.Name, b.Status.ClusterBackupStatus))
		return
	}

	for _, node := range nodeList.Items {
		val, ok := b.ClusterNodes[node.Status.Ipv4DefaultIP]
		if !ok {
			restplus.HandleInternalError(response, request,
				fmt.Errorf("the current node IP(%s) is not included in the backup file information(%v)",
					node.Status.Ipv4DefaultIP, b.ClusterNodes))
			return
		}
		if val != node.Status.NodeInfo.Hostname {
			restplus.HandleInternalError(response, request,
				fmt.Errorf("the current node Hostname(%s) is not included in the backup file information(%v)",
					node.Status.NodeInfo.Hostname, b.ClusterNodes))
			return
		}
	}

	switch c.Status.Phase {
	case v1.ClusterRestoring, v1.ClusterBackingUp,
		v1.ClusterTerminating, v1.ClusterUpdating, v1.ClusterInstalling:
		restplus.HandleInternalError(response, request,
			fmt.Errorf("cluster %s current is %s, can't recovery",
				c.Name, c.Status.Phase))
		return
	}

	rName := uuid.New().String()
	oName := uuid.New().String()

	// create operation
	o := &v1.Operation{}
	o.Name = oName
	o.Labels = make(map[string]string)
	o.Labels[common.LabelOperationAction] = v1.OperationRecoverCluster
	o.Labels[common.LabelTimeoutSeconds] = strconv.Itoa(v1.DefaultRecoveryTimeoutSec)
	o.Labels[common.LabelOperationSponsor] = buildOperationSponsor(h.genericConfig)
	o.Labels[common.LabelClusterName] = c.Name
	o.Labels[common.LabelRecoveryName] = rName
	if len(c.Masters) == 0 {
		restplus.HandleBadRequest(response, request, fmt.Errorf("cluster has no assigned master"))
		return
	}
	o.Labels[common.LabelTopologyRegion] = c.Masters[0].Labels[common.LabelTopologyRegion]
	r.Name = rName
	r.Labels = map[string]string{
		common.LabelClusterName: c.Name, common.LabelOperationName: oName,
		common.LabelTimeoutSeconds: strconv.Itoa(v1.DefaultRecoveryTimeoutSec),
	}
	if len(c.Masters) > 1 {
		if admissionErr := h.admitHARecovery(ctx, c, b, nodeList.Items, o, dryRun); admissionErr != nil {
			if apimachineryErrors.IsConflict(admissionErr) {
				restplus.HandleConflict(response, request, admissionErr)
			} else if apimachineryErrors.IsBadRequest(admissionErr) {
				restplus.HandleBadRequest(response, request, admissionErr)
			} else {
				restplus.HandleInternalError(response, request, admissionErr)
			}
			return
		}
		r.Labels[common.LabelTimeoutSeconds] = haRecoveryTimeoutSeconds
		if writeErr := response.WriteHeaderAndEntity(http.StatusOK, r); writeErr != nil {
			logger.Warn("write HA recovery admission response", zap.Error(writeErr))
		}
		return
	}

	c.Status.Phase = v1.ClusterRestoring
	restoreDir := filepath.Join(clusterRecoveryRoot, c.Name)
	steps, err := h.recoveryStepsFromNodes(c, b, restoreDir, v1.ActionInstall, nodeList.Items)
	if err != nil {
		restplus.HandleInternalError(response, request, fmt.Errorf("recovery failed: %v", err))
		return
	}
	o.Steps = steps

	if !dryRun {
		if c, err = h.clusterOperator.UpdateCluster(ctx, c); err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
	}

	if !dryRun {
		err := h.createOperationV2(context.TODO(), c, o)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		// update backup operation label
		b.Labels[common.LabelOperationName] = oName
		if _, err = h.clusterOperator.UpdateBackup(context.TODO(), b); err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
	}

	_ = response.WriteHeaderAndEntity(http.StatusOK, r)
}

func (h *handler) InstallOrUninstallPlugins(request *restful.Request, response *restful.Response) {
	pcs := &PatchComponents{}
	if err := request.ReadEntity(pcs); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}
	clusterName := request.PathParameter("cluster")
	dryRun := query.GetBoolValueWithDefault(request, query.ParamDryRun, false)
	timeoutSecs := v1.DefaultOperationTimeoutSecs
	if v := request.QueryParameter("timeout"); v != "" {
		timeoutSecs = v
	}

	ctx := request.Request.Context()
	if err := validateOperationTimeout(timeoutSecs); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}
	clu, err := h.clusterOperator.GetClusterEx(ctx, clusterName, "")
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}
	if rejectHARecoveryMutation(request, response, clu) {
		return
	}
	if !dryRun && clu.Status.Phase != v1.ClusterRunning {
		restplus.HandleBadRequest(response, request, fmt.Errorf(
			"cluster %q is %s; components can only be changed on a running cluster", clusterName, clu.Status.Phase))
		return
	}
	clu = clu.DeepCopy()

	// We need IP addresses of all master nodes later.
	extraMeta, err := h.getClusterMetadata(ctx, clu, false)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) || err == ErrNodesRegionDifferent {
			restplus.HandleBadRequest(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}
	if err = pcs.checkComponents(clu); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}
	action, operationAction := v1.ActionInstall, v1.OperationInstallComponents
	if pcs.Uninstall {
		action = v1.ActionUninstall
		operationAction = v1.OperationUninstallComponents
	}
	op, err := h.parseOperationFromComponent(ctx, extraMeta, pcs.Addons, clu, action)
	if err != nil {
		// A component config the caller can fix (bad storage class name,
		// namespace or mode) is a 400, not a server failure (R25).
		if errors.Is(err, componentvalidation.ErrInvalidComponentConfig) {
			restplus.HandleBadRequest(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}
	// The current component does not support uninstallation, so the steps will be empty
	if len(op.Steps) == 0 {
		restplus.HandleBadRequest(response, request, errors.New("the current operation steps is empty and cannot be performed"))
		return
	}

	op.Labels[common.LabelTimeoutSeconds] = timeoutSecs
	op.Labels[common.LabelOperationAction] = operationAction
	op.Labels[common.LabelOperationSponsor] = buildOperationSponsor(h.genericConfig)

	if !dryRun {
		// Record the desired registry state alongside the component reservation.
		var statusRegistry []v1.RegistrySpec
		statusRegistry, err = utils.GetClusterCRIRegistries(clu, h.clusterOperator)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		criStep, err := h.getCRIRegistriesStep(ctx, clu, statusRegistry)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		if criStep != nil {
			op.Steps = append(op.Steps[:1], op.Steps...)
			op.Steps[0] = *criStep
			clu.Status.RegistryTargetHash, err = utils.RegistryTargetHash(statusRegistry)
			if err != nil {
				restplus.HandleInternalError(response, request, err)
				return
			}
			clu.Status.RegistryOperation = op.Name
		}
		clu, err = pcs.addOrRemoveComponentFromCluster(clu)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		clu, err = h.admitComponentOperation(ctx, clu, op)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		response.Header().Set("X-Operation-Name", op.Name)

	}

	_ = response.WriteHeaderAndEntity(http.StatusOK, clu)
}

func (h *handler) ResetClusterStatus(request *restful.Request, response *restful.Response) {
	dryRun := query.GetBoolValueWithDefault(request, query.ParamDryRun, false)
	cluName := request.PathParameter(query.ParameterName)
	clu, err := h.clusterOperator.GetClusterEx(request.Request.Context(), cluName, "0")
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}

	if operationv2builder.RecoveryReserved(clu) {
		h.confirmHARecovery(request, response, clu, dryRun)
		return
	}
	if u := clu.Status.Upgrade; u != nil && u.Stage == "Reserved" && u.OperationUID == "" && request.QueryParameter("cancelUpgrade") == u.OperationName {
		if _, readErr := h.operationV2Store.GetOperation(request.Request.Context(), u.OperationName, ""); !apimachineryErrors.IsNotFound(readErr) {
			if readErr != nil {
				restplus.HandleInternalError(response, request, readErr)
			} else {
				restplus.HandleConflict(response, request, fmt.Errorf("cancel published operation %s instead", u.OperationName))
			}
			return
		}
		if !dryRun {
			clu.Status.Upgrade = nil
			clu.Status.Phase = v1.ClusterRunning
			if _, err = h.clusterOperator.UpdateCluster(request.Request.Context(), clu); err != nil {
				restplus.HandleConflict(response, request, err)
				return
			}
		}
		response.WriteHeader(http.StatusOK)
		return
	}
	if clu.Status.Phase == v1.ClusterUpgradeFailed && operationv2builder.UpgradeUnchanged(clu.Status.Upgrade) {
		clu.Status.Upgrade = nil
	}
	if clu.Status.Upgrade != nil {
		restplus.HandleConflict(response, request, fmt.Errorf("cluster has an unresolved upgrade %s; recover the original operation", clu.Status.Upgrade.OperationName))
		return
	}
	switch clu.Status.Phase {
	case v1.ClusterInstalling, v1.ClusterInstallFailed,
		v1.ClusterUpdating, v1.ClusterUpdateFailed,
		v1.ClusterUpgrading, v1.ClusterUpgradeFailed,
		v1.ClusterBackingUp, v1.ClusterRestoring, v1.ClusterRestoreFailed,
		v1.ClusterTerminating, v1.ClusterTerminateFailed:
		if dryRun {
			response.WriteHeader(http.StatusOK)
			return
		}
		clu.Status.Phase = v1.ClusterRunning
		_, err := h.clusterOperator.UpdateCluster(request.Request.Context(), clu)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		response.WriteHeader(http.StatusOK)
	default:
		restplus.HandleBadRequest(response, request,
			fmt.Errorf("not supported reset %s status", clu.Status.Phase))
		return
	}
}

func (h *handler) ListLeases(request *restful.Request, response *restful.Response) {
	q := query.ParseQueryParameter(request)
	if q.Watch {
		h.watchLeases(request, response, q)
		return
	}
	if clientrest.IsInformerRawQuery(request.Request) {
		result, err := h.leaseOperator.ListLeases(request.Request.Context(), q)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		_ = response.WriteHeaderAndEntity(http.StatusOK, result)
		return
	}
	response.WriteHeader(http.StatusOK)
}

func (h *handler) CreateLease(request *restful.Request, response *restful.Response) {
	leaseObj := &coordinationv1.Lease{}
	if err := request.ReadEntity(leaseObj); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}
	if !allowLease(request.Request.Context(), leaseObj.Namespace, leaseObj.Name) {
		restplus.HandleForbidden(response, request, fmt.Errorf("lease access denied"))
		return
	}
	created, err := h.leaseOperator.CreateLease(request.Request.Context(), leaseObj)
	if err != nil {
		if apimachineryErrors.IsAlreadyExists(err) {
			restplus.HandleConflict(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}
	if err := response.WriteHeaderAndEntity(http.StatusCreated, created); err != nil {
		return
	}
}

func (h *handler) UpdateLease(request *restful.Request, response *restful.Response) {
	leaseObj := &coordinationv1.Lease{}
	if err := request.ReadEntity(leaseObj); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}
	leaseObj.Name = request.PathParameter(query.ParameterName)
	if !allowLease(request.Request.Context(), leaseObj.Namespace, leaseObj.Name) {
		restplus.HandleForbidden(response, request, fmt.Errorf("lease access denied"))
		return
	}
	updated, err := h.leaseOperator.UpdateLease(request.Request.Context(), leaseObj)
	if err != nil {
		if apimachineryErrors.IsConflict(err) {
			restplus.HandleConflict(response, request, err)
			return
		}
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}
	if err := response.WriteHeaderAndEntity(http.StatusOK, updated); err != nil {
		return
	}
}

func (h *handler) watchLeases(req *restful.Request, resp *restful.Response, q *query.Query) {
	timeout := defaultWatchTimeout(q)

	watcher, err := h.leaseOperator.WatchLease(req.Request.Context(), q)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}
	restplus.ServeWatch(watcher, v1.SchemeGroupVersion.WithKind("Lease"), req, resp, timeout)
}

func (h *handler) DescribeLease(request *restful.Request, response *restful.Response) {
	name := request.PathParameter(query.ParameterName)
	resourceVersion := request.QueryParameter(query.ParameterResourceVersion)
	namespace := request.QueryParameter("namespace")
	if !allowLease(request.Request.Context(), namespace, name) {
		restplus.HandleForbidden(response, request, fmt.Errorf("lease access denied"))
		return
	}
	var (
		c   *coordinationv1.Lease
		err error
	)
	if namespace == "" {
		c, err = h.leaseOperator.GetLease(request.Request.Context(), name, resourceVersion)
	} else {
		c, err = h.leaseOperator.GetLeaseWithNamespaceEx(request.Request.Context(), name, namespace, resourceVersion)
	}
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}
	_ = response.WriteHeaderAndEntity(http.StatusOK, c)
}

// ---- domain

func (h *handler) ListDomains(request *restful.Request, response *restful.Response) {
	q := query.ParseQueryParameter(request)

	if q.Watch {
		h.watchDomain(request, response, q)
		return
	}

	if clientrest.IsInformerRawQuery(request.Request) {
		result, err := h.clusterOperator.ListDomains(request.Request.Context(), q)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		for i := range result.Items {
			result.Items[i] = *h.visibleDNSDomain(request.Request.Context(), &result.Items[i])
		}
		_ = response.WriteHeaderAndEntity(http.StatusOK, result)
		return
	}
	result, err := h.clusterOperator.ListDomainsEx(request.Request.Context(), q)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	for i, item := range result.Items {
		if domain, ok := item.(*v1.Domain); ok {
			result.Items[i] = h.visibleDNSDomain(request.Request.Context(), domain)
		}
	}
	_ = response.WriteHeaderAndEntity(http.StatusOK, result)
}

func (h *handler) watchDomain(req *restful.Request, resp *restful.Response, q *query.Query) {
	timeout := defaultWatchTimeout(q)

	watcher, err := h.clusterOperator.WatchDomain(req.Request.Context(), q)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}
	filtered := watch.Filter(watcher, func(event watch.Event) (watch.Event, bool) {
		if cached, ok := event.Object.(runtime.CacheableObject); ok {
			event.Object = cached.GetObject()
		}
		if domain, ok := event.Object.(*v1.Domain); ok {
			event.Object = h.visibleDNSDomain(req.Request.Context(), domain)
		}
		return event, true
	})
	restplus.ServeWatch(filtered, v1.SchemeGroupVersion.WithKind("Domain"), req, resp, timeout)
}

var (
	upGrader = websocket.Upgrader{
		ReadBufferSize:  1024,
		WriteBufferSize: 1024 * 1024 * 10,
		CheckOrigin: func(r *http.Request) bool {
			return true
		},
	}
)

type SSHCredential struct {
	Username []byte `json:"username"`
	Password []byte `json:"password"`
	Port     int    `json:"port"`
}

func (h *handler) SSHToPod(request *restful.Request, response *restful.Response) {
	clusterName := request.PathParameter(query.ParameterName)
	clientcfg, clientset, err := h.getCluster(clusterName)
	if err != nil {
		restplus.HandleError(response, request, err)
		return
	}

	// find kubectl pod by label
	list, err := clientset.CoreV1().Pods("kube-system").List(
		request.Request.Context(),
		metav1.ListOptions{
			LabelSelector: "k8s-app=kc-kubectl",
		},
	)
	if err != nil {
		logger.Errorf("kubectl console, find kubectl pod failed: %v", err)
		restplus.HandleInternalError(response, request, err)
		return
	}
	const terminalContainer = "kc-kubectl"
	for i := range list.Items {
		pod := &list.Items[i]
		if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning {
			continue
		}
		if slices.ContainsFunc(pod.Status.ContainerStatuses, func(status corev1.ContainerStatus) bool {
			return status.Name == terminalContainer && status.Ready
		}) {
			h.execPod(request, response, clientcfg, pod.Namespace, pod.Name, terminalContainer, []string{"sh", "-c", sshutils.MagicExecShell})
			return
		}
	}

	restplus.HandlerErrorWithCustomCode(response, request, http.StatusServiceUnavailable, http.StatusServiceUnavailable,
		http.StatusText(http.StatusServiceUnavailable), errors.New("cluster terminal pod is not ready"))
}

func parseCommand(c string) []string {
	if c == "" {
		return []string{"sh", "-c", sshutils.MagicExecShell}
	}
	parts := strings.Split(c, " ")
	cmd := parts[0:0]
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			cmd = append(cmd, p)
		}
	}
	return cmd
}

func (h *handler) ExecPod(request *restful.Request, response *restful.Response) {
	clusterName := request.PathParameter(query.ParameterName)
	namespace := request.PathParameter("namespace")
	pod := request.PathParameter("pod")
	container := request.QueryParameter("container")
	command := parseCommand(request.QueryParameter("command"))

	clientcfg, clientset, err := h.getCluster(clusterName)
	if err != nil {
		restplus.HandleError(response, request, err)
		return
	}

	// find kubectl pod by label
	po, err := clientset.CoreV1().Pods(namespace).Get(
		request.Request.Context(),
		pod,
		metav1.GetOptions{},
	)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		logger.Errorf("kubectl console, find kubectl pod failed: %v", err)
		restplus.HandleInternalError(response, request, err)
		return
	}
	if po.Status.Phase != corev1.PodRunning {
		restplus.HandleBadRequest(response, request, fmt.Errorf("pod %s is not running", pod))
		return
	}

	if container != "" {
		found := false
		for _, c := range po.Spec.Containers {
			if c.Name == container {
				found = true
				break
			}
		}
		if !found {
			restplus.HandleBadRequest(response, request, fmt.Errorf("container %s not found", container))
			return
		}
	} else {
		if len(po.Spec.Containers) != 1 {
			restplus.HandleBadRequest(response, request, fmt.Errorf("pod %s has more than one container", pod))
			return
		}
	}
	h.execPod(request, response, clientcfg, namespace, pod, container, command)
}

func (h *handler) SSHToNode(request *restful.Request, response *restful.Response) {
	var (
		priKey  []byte
		setting = &v1.PlatformSetting{}
	)
	nodeName := request.PathParameter(query.ParameterName)
	msg := request.QueryParameter("msg")
	cols := query.GetIntValueWithDefault(request, ParameterCols, 150)
	rows := query.GetIntValueWithDefault(request, ParameterRows, 35)

	wsConn, err := upGrader.Upgrade(response.ResponseWriter, request.Request, nil)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	defer wsConn.Close()

	closeWithReason := func(code int, reason string) {
		message := websocket.FormatCloseMessage(code, reason)
		if err := wsConn.WriteControl(websocket.CloseMessage, message, time.Now().Add(time.Second)); err != nil {
			logger.Debugf("write SSH terminal close frame: %v", err)
		}
	}
	err = wsConn.SetReadDeadline(time.Now().Add(60 * time.Second))
	if err != nil {
		logger.Errorf("%s", err)
	}
	wsConn.SetPongHandler(func(appData string) error {
		logger.Debug("in pong handler...")
		return wsConn.SetReadDeadline(time.Now().Add(60 * time.Second))
	})

	node, err := h.clusterOperator.GetNodeEx(request.Request.Context(), nodeName, "0")
	if err != nil {
		closeWithReason(4000, "BadRequest: parameter error")
		return
	}
	credential, err := decodeMsgToSSH(msg)
	if err != nil {
		closeWithReason(4000, "BadRequest: parameter error")
		return
	}
	setting, err = h.platformOperator.GetPlatformSetting(request.Request.Context())
	if err != nil {
		closeWithReason(4000, "BadRequest: parameter error")
		return
	}
	if setting == nil {
		closeWithReason(4000, "BadRequest: parameter error")
		return
	}
	if setting.Terminal.PrivateKey != "" {
		priKey, err = base64.StdEncoding.DecodeString(setting.Terminal.PrivateKey)
		if err != nil {
			closeWithReason(4000, "BadRequest: parameter error")
			return
		}
	} else {
		closeWithReason(4000, "BadRequest: parameter error")
		return
	}

	credential.Username, err = certs.RsaDecrypt(credential.Username, priKey)
	if err != nil {
		closeWithReason(4000, "BadRequest: parameter error")
		return
	}
	credential.Password, err = certs.RsaDecrypt(credential.Password, priKey)
	if err != nil {
		closeWithReason(4000, "BadRequest: parameter error")
		return
	}
	sshClient, err := sshutils.NewSSHClient(string(credential.Username), string(credential.Password), node.Status.Ipv4DefaultIP, credential.Port)
	if err != nil {
		closeWithReason(4001, "username or password incorrect")
		return
	}
	defer sshClient.Close()

	sshConn, err := sshutils.NewLoginSSHWSSession(cols, rows, sshClient, wsConn)
	if err != nil {
		closeWithReason(4002, "ssh connection failed")
		return
	}
	defer sshConn.Close()

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	go func() {
		for {
			select {
			case <-ticker.C:
				if err := wsConn.WriteControl(websocket.PingMessage, nil, time.Now().Add(10*time.Second)); err != nil {
					sshConn.Close()
					return
				}
			case <-sshConn.Done():
				return
			}
		}
	}()

	sshConn.Start()
	select {
	case <-sshConn.Done():
	case <-request.Request.Context().Done():
	}
}

func decodeMsgToSSH(msg string) (*SSHCredential, error) {
	c := &SSHCredential{}
	decoded, err := base64.StdEncoding.DecodeString(msg)
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(decoded, c)
	if err != nil {
		return nil, err
	}
	return c, nil
}

func (h *handler) ListTemplates(request *restful.Request, response *restful.Response) {
	q := query.ParseQueryParameter(request)
	if q.Watch {
		h.watchTemplates(request, response, q)
		return
	}
	templates, err := h.clusterOperator.ListTemplatesEx(request.Request.Context(), q)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	_ = response.WriteHeaderAndEntity(http.StatusOK, templates)
}

func (h *handler) watchTemplates(req *restful.Request, resp *restful.Response, q *query.Query) {
	timeout := defaultWatchTimeout(q)

	watcher, err := h.clusterOperator.WatchTemplates(req.Request.Context(), q)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}
	restplus.ServeWatch(watcher, v1.SchemeGroupVersion.WithKind("Template"), req, resp, timeout)
}

func (h *handler) DescribeTemplate(request *restful.Request, response *restful.Response) {
	templateName := request.PathParameter(query.ParameterName)
	template, err := h.clusterOperator.GetTemplateEx(request.Request.Context(), templateName, "0")
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
		} else {
			restplus.HandleInternalError(response, request, err)
		}
		return
	}
	_ = response.WriteHeaderAndEntity(http.StatusOK, template)
}

func (h *handler) CreateTemplate(request *restful.Request, response *restful.Response) {
	template := &v1.Template{}
	err := request.ReadEntity(template)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}

	ok, err := h.checkTemplateExist(request.Request.Context(), template.Annotations[common.AnnotationDisplayName])
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}

	if ok {
		restplus.HandleBadRequest(response, request, fmt.Errorf("template '%s' already exists", template.Annotations[common.AnnotationDisplayName]))
		return
	}

	template.ObjectMeta.GenerateName = "tmpl-"
	template, err = h.clusterOperator.CreateTemplate(request.Request.Context(), template)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	_ = response.WriteHeaderAndEntity(http.StatusCreated, template)
}

func (h *handler) UpdateTemplate(request *restful.Request, response *restful.Response) {
	template := &v1.Template{}
	err := request.ReadEntity(template)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	templateName := request.PathParameter(query.ParameterName)
	if templateName != template.Name {
		restplus.HandleBadRequest(response, request, fmt.Errorf("template name not match"))
		return
	}
	template, err = h.clusterOperator.UpdateTemplate(request.Request.Context(), template)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
		} else {
			restplus.HandleInternalError(response, request, err)
		}
		return
	}
	_ = response.WriteHeaderAndEntity(http.StatusOK, template)
}

func (h *handler) DeleteTemplate(request *restful.Request, response *restful.Response) {
	templateName := request.PathParameter(query.ParameterName)
	// Clusters record their source template in kubeclipper.io/templateRef;
	// deleting a referenced template would orphan that provenance (R29).
	clusters, err := h.clusterOperator.ListClusters(request.Request.Context(), query.New())
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	referencing := make([]string, 0, 1)
	for i := range clusters.Items {
		if clusters.Items[i].Annotations[common.AnnotationTemplateRef] == templateName {
			referencing = append(referencing, clusters.Items[i].Name)
		}
	}
	if len(referencing) > 0 {
		restplus.HandleBadRequest(response, request, fmt.Errorf(
			"cluster template %q is referenced by clusters %s; delete or recreate them without the template first",
			templateName, strings.Join(referencing, ", ")))
		return
	}
	err = h.clusterOperator.DeleteTemplate(request.Request.Context(), templateName)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
		} else {
			restplus.HandleInternalError(response, request, err)
		}
		return
	}
	response.WriteHeader(http.StatusOK)
}

func (h *handler) CheckTemplateExists(request *restful.Request, response *restful.Response) {
	q := query.ParseQueryParameter(request)

	displayName := q.FieldSelector
	exists, err := h.checkTemplateExist(request.Request.Context(), displayName)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	if exists {
		response.Header().Set(resourceExistCheckerHeader, "true")
		return
	}
	response.Header().Set(resourceExistCheckerHeader, "false")
	response.WriteHeader(http.StatusOK)
}

func (h *handler) checkTemplateExist(ctx context.Context, name string) (bool, error) {
	templates, err := h.clusterOperator.ListTemplates(ctx, query.New())
	if err != nil {
		return false, err
	}
	for _, template := range templates.Items {
		if template.Annotations[common.AnnotationDisplayName] == name {
			return true, nil
		}
	}
	return false, nil
}

func (h *handler) DescribeBackupPoint(request *restful.Request, response *restful.Response) {
	name := request.PathParameter(query.ParameterName)
	resourceVersion := strutil.StringDefaultIfEmpty("0", request.QueryParameter(query.ParameterResourceVersion))
	result, err := h.clusterOperator.GetBackupPointEx(request.Request.Context(), name, resourceVersion)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}
	_ = response.WriteHeaderAndEntity(http.StatusOK, result)
}

func (h *handler) ListBackupPoints(request *restful.Request, response *restful.Response) {
	q := query.ParseQueryParameter(request)
	ctx := request.Request.Context()

	if q.Watch {
		h.watchBackupPoints(request, response, q)
		return
	}
	if clientrest.IsInformerRawQuery(request.Request) {
		result, err := h.clusterOperator.ListBackupPoints(ctx, q)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		_ = response.WriteHeaderAndEntity(http.StatusOK, result)
	} else {
		result, err := h.clusterOperator.ListBackupPointEx(ctx, q)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		_ = response.WriteHeaderAndEntity(http.StatusOK, result)
	}
}

func (h *handler) watchBackupPoints(req *restful.Request, resp *restful.Response, q *query.Query) {
	timeout := defaultWatchTimeout(q)

	watcher, err := h.clusterOperator.WatchBackupPoints(req.Request.Context(), q)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}
	restplus.ServeWatch(watcher, v1.SchemeGroupVersion.WithKind("BackupPoint"), req, resp, timeout)
}

func (h *handler) CreateBackupPoint(request *restful.Request, response *restful.Response) {
	bp := new(v1.BackupPoint)
	if err := request.ReadEntity(bp); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}

	bp.StorageType = strings.ToLower(bp.StorageType)
	if err := validateBackupPoint(bp); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}

	createdBp, err := h.clusterOperator.CreateBackupPoint(request.Request.Context(), bp)
	if err != nil {
		if apimachineryErrors.IsAlreadyExists(err) {
			restplus.HandleBadRequest(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}
	_ = response.WriteHeaderAndEntity(http.StatusOK, createdBp)
}

func (h *handler) DeleteBackupPoint(request *restful.Request, response *restful.Response) {
	name := request.PathParameter(query.ParameterName)
	q := query.ParseQueryParameter(request)
	clusters, err := h.clusterOperator.ListClusters(request.Request.Context(), &query.Query{
		Pagination:      query.NoPagination(),
		ResourceVersion: "0",
		LabelSelector:   common.LabelBackupPoint,
		FieldSelector:   "",
	})
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	if clus := h.checkBackupPointInUseByCluster(clusters, name); len(clus) > 0 {
		restplus.HandleInternalError(response, request, fmt.Errorf("backup point is in use by clusters %v, please update cluster first", clus))
		return
	}
	backups, err := h.clusterOperator.ListBackups(request.Request.Context(), q)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}
	if ok := h.checkBackupPointInUseByBackup(backups, name); ok {
		restplus.HandleInternalError(response, request, errors.New("backup point is in use, please delete backup first"))
		return
	}
	err = h.clusterOperator.DeleteBackupPoint(request.Request.Context(), name)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			logger.Debug("backup point has already not exist when delete", zap.String("backupPoint", name))
			response.WriteHeader(http.StatusOK)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}
	response.WriteHeader(http.StatusOK)
}

func (h *handler) UpdateBackupPoint(req *restful.Request, resp *restful.Response) {
	bp := &v1.BackupPoint{}
	if err := req.ReadEntity(bp); err != nil {
		restplus.HandleBadRequest(resp, req, err)
		return
	}

	name := req.PathParameter(query.ParameterName)
	resourceVersion := strutil.StringDefaultIfEmpty("0", req.QueryParameter(query.ParameterResourceVersion))
	obp, err := h.clusterOperator.GetBackupPointEx(req.Request.Context(), name, resourceVersion)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}

	if bp.StorageType != "" && bp.StorageType != obp.StorageType {
		restplus.HandleBadRequest(resp, req,
			fmt.Errorf("backup point storage type is immutable, cannot change %q to %q", obp.StorageType, bp.StorageType))
		return
	}

	if bp.StorageType == bs.FSStorage && obp.StorageType == bs.FSStorage && bp.S3Config == nil {
		// only fs backup point description can be modified
		obp.Description = bp.Description
	}

	if bp.StorageType == bs.S3Storage && obp.StorageType == bs.S3Storage && bp.FsConfig == nil {
		// S3 settings (endpoint/bucket/region/ssl included) are fully
		// updatable; the previous implementation only copied the access keys,
		// silently dropping endpoint changes while still returning 200.
		obp.S3Config = bp.S3Config
		obp.Description = bp.Description
	}

	// The merged object is what gets persisted, so it — not the request body —
	// must pass the same validation as creation; otherwise an update could
	// store an endpoint the S3 client only rejects at backup time.
	if err := validateBackupPoint(obp); err != nil {
		restplus.HandleBadRequest(resp, req, err)
		return
	}

	_, err = h.clusterOperator.UpdateBackupPoint(req.Request.Context(), obp)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}

	_ = resp.WriteHeaderAndEntity(http.StatusOK, obp)
}

func (h *handler) DescribeCronBackup(request *restful.Request, response *restful.Response) {
	name := request.PathParameter(query.ParameterName)
	resourceVersion := strutil.StringDefaultIfEmpty("0", request.QueryParameter(query.ParameterResourceVersion))
	result, err := h.clusterOperator.GetCronBackupEx(request.Request.Context(), name, resourceVersion)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}
	_ = response.WriteHeaderAndEntity(http.StatusOK, result)
}

func (h *handler) ListCronBackups(request *restful.Request, response *restful.Response) {
	q := query.ParseQueryParameter(request)
	if q.Watch {
		h.watchCronBackups(request, response, q)
		return
	}
	if clientrest.IsInformerRawQuery(request.Request) {
		result, err := h.clusterOperator.ListCronBackups(request.Request.Context(), q)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		_ = response.WriteHeaderAndEntity(http.StatusOK, result)
	} else {
		result, err := h.clusterOperator.ListCronBackupEx(request.Request.Context(), q)
		if err != nil {
			restplus.HandleInternalError(response, request, err)
			return
		}
		_ = response.WriteHeaderAndEntity(http.StatusOK, result)
	}
}

func (h *handler) watchCronBackups(req *restful.Request, resp *restful.Response, q *query.Query) {
	timeout := defaultWatchTimeout(q)

	watcher, err := h.clusterOperator.WatchCronBackups(req.Request.Context(), q)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}
	restplus.ServeWatch(watcher, v1.SchemeGroupVersion.WithKind("CronBackup"), req, resp, timeout)
}

func (h *handler) CreateCronBackup(request *restful.Request, response *restful.Response) {
	cb := &v1.CronBackup{}
	if err := request.ReadEntity(cb); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}

	if cb.Spec.RunAt != nil {
		if cb.Spec.RunAt.Time.Add(3 * time.Second).Before(time.Now()) {
			restplus.HandleBadRequest(response, request, fmt.Errorf("the specified run time should be later than the current time"))
			return
		}
	}

	ok, err := h.checkCronBackupExist(request.Request.Context(), cb.Name, cb.Spec.ClusterName)
	if err != nil {
		restplus.HandleInternalError(response, request, err)
		return
	}

	if ok {
		restplus.HandleBadRequest(response, request, fmt.Errorf("cron backup '%s' of '%s' already exists", cb.Name, cb.Spec.ClusterName))
		return
	}

	if cb.Labels == nil {
		cb.Labels = map[string]string{}
	}
	cb.Labels[common.LabelCronBackupEnable] = ""
	createdCB, err := h.clusterOperator.CreateCronBackup(request.Request.Context(), cb)
	if err != nil && !apimachineryErrors.IsAlreadyExists(err) {
		restplus.HandleInternalError(response, request, err)
		return
	}
	_ = response.WriteHeaderAndEntity(http.StatusOK, createdCB)
}

func (h *handler) checkCronBackupExist(ctx context.Context, name, cluster string) (bool, error) {
	q := &query.Query{
		Pagination: query.NoPagination(),
		FuzzySearch: map[string]string{
			"name":    name,
			"cluster": cluster,
		},
	}
	cronBackups, err := h.clusterOperator.ListCronBackupEx(ctx, q)
	if err != nil {
		return false, err
	}

	if cronBackups.TotalCount > 0 {
		return true, nil
	}
	return false, nil
}

func (h *handler) DeleteCronBackup(request *restful.Request, response *restful.Response) {
	name := request.PathParameter(query.ParameterName)
	err := h.clusterOperator.DeleteCronBackup(request.Request.Context(), name)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			logger.Debug("cronBackup not exist when delete", zap.String("cronBackup", name))
			response.WriteHeader(http.StatusOK)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}
	response.WriteHeader(http.StatusOK)
}

func (h *handler) UpdateCronBackup(req *restful.Request, resp *restful.Response) {
	cb := &v1.CronBackup{}
	if err := req.ReadEntity(cb); err != nil {
		restplus.HandleBadRequest(resp, req, err)
		return
	}
	name := req.PathParameter(query.ParameterName)
	resourceVersion := strutil.StringDefaultIfEmpty("0", req.QueryParameter(query.ParameterResourceVersion))
	ocb, err := h.clusterOperator.GetCronBackupEx(req.Request.Context(), name, resourceVersion)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}

	if cb.Spec.RunAt != nil {
		// disposable performed cron backup cannot be edited
		if cb.Status.LastSuccessfulTime != nil {
			if after := metav1.NewTime(time.Now()).After(cb.Status.LastSuccessfulTime.Time); after {
				reason := fmt.Errorf("disposable performed cron backup cannot be edited")
				restplus.HandlerErrorWithCustomCode(resp, req, http.StatusExpectationFailed, 417, "edit cron backup failed", reason)
				return
			}
		}
		ocb.Spec.RunAt = cb.Spec.RunAt
		ocb.Status.NextScheduleTime = cb.Spec.RunAt
	}

	if cb.Spec.Schedule != "" {
		now := func() time.Time {
			return time.Now()
		}
		Schedule := cronbackupcontroller.ParseSchedule(cb.Spec.Schedule, now())
		// update the next schedule time
		s, _ := cron.NewParser(4 | 8 | 16 | 32 | 64).Parse(Schedule)
		nextRunAt := metav1.NewTime(s.Next(time.Now()))
		ocb.Status.NextScheduleTime = &nextRunAt
	}
	ocb.Spec.Schedule = cb.Spec.Schedule
	ocb.Spec.MaxBackupNum = cb.Spec.MaxBackupNum
	_, err = h.clusterOperator.UpdateCronBackup(req.Request.Context(), ocb)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}
	_ = resp.WriteHeaderAndEntity(http.StatusOK, ocb)
}

func (h *handler) EnableCronBackup(req *restful.Request, resp *restful.Response) {
	name := req.PathParameter(query.ParameterName)
	ctx := req.Request.Context()
	resourceVersion := strutil.StringDefaultIfEmpty("0", req.QueryParameter(query.ParameterResourceVersion))
	cronBackup, err := h.clusterOperator.GetCronBackupEx(ctx, name, resourceVersion)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(resp, req, err)
			return
		}
		restplus.HandleInternalError(resp, req, err)
		return
	}

	if _, ok := cronBackup.Labels[common.LabelCronBackupEnable]; ok {
		restplus.HandleBadRequest(resp, req, fmt.Errorf("the cronbackup %s is already enable:%v", cronBackup.Name, cronBackup.Labels[common.LabelCronBackupEnable]))
	}
	delete(cronBackup.Labels, common.LabelCronBackupDisable)
	cronBackup.Labels[common.LabelCronBackupEnable] = ""
	updateCronBackup, err := h.clusterOperator.UpdateCronBackup(ctx, cronBackup)
	if err != nil {
		if apimachineryErrors.IsConflict(err) {
			restplus.HandleBadRequest(resp, req, fmt.Errorf("the cronBackup %s has been modified; please apply "+
				"your changes to the latest version and try again", cronBackup.Name))
		}
		restplus.HandleInternalError(resp, req, err)
		return
	}
	_ = resp.WriteHeaderAndEntity(http.StatusOK, updateCronBackup)
}

func (h *handler) DisableCronBackup(req *restful.Request, resp *restful.Response) {
	name := req.PathParameter(query.ParameterName)
	ctx := req.Request.Context()
	resourceVersion := strutil.StringDefaultIfEmpty("0", req.QueryParameter(query.ParameterResourceVersion))
	cronBackup, err := h.clusterOperator.GetCronBackupEx(ctx, name, resourceVersion)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(resp, req, err)
			return
		}
		restplus.HandleInternalError(resp, req, err)
		return
	}

	if _, ok := cronBackup.Labels[common.LabelCronBackupDisable]; ok {
		restplus.HandleBadRequest(resp, req, fmt.Errorf("the cronbackup %s is already disable:%v", cronBackup.Name, cronBackup.Labels[common.LabelCronBackupDisable]))
	}
	delete(cronBackup.Labels, common.LabelCronBackupEnable)
	cronBackup.Labels[common.LabelCronBackupDisable] = ""
	updateCronBackup, err := h.clusterOperator.UpdateCronBackup(ctx, cronBackup)
	if err != nil {
		if apimachineryErrors.IsConflict(err) {
			restplus.HandleBadRequest(resp, req, fmt.Errorf("the cronbackup %s has been modified; please apply "+
				"your changes to the latest version and try again", updateCronBackup.Name))
		}
		restplus.HandleInternalError(resp, req, err)
		return
	}
	_ = resp.WriteHeaderAndEntity(http.StatusOK, updateCronBackup)
}

func (h *handler) ListBackupsWithCronBackup(req *restful.Request, resp *restful.Response) {
	var result []v1.Backup
	// cronBackup name in path
	cronBackupName := req.PathParameter(query.ParameterName)
	ctx := req.Request.Context()
	cronBackup, err := h.clusterOperator.GetCronBackupEx(ctx, cronBackupName, "0")
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(resp, req, err)
			return
		}
		restplus.HandleInternalError(resp, req, err)
		return
	}
	q := query.ParseQueryParameter(req)

	backupList, err := h.clusterOperator.ListBackups(ctx, q)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}
	for _, b := range backupList.Items {
		if len(b.GetOwnerReferences()) != 0 {
			if b.GetOwnerReferences()[0].UID == cronBackup.UID {
				result = append(result, b)
			}
		}
	}

	_ = resp.WriteHeaderAndEntity(http.StatusOK, result)
}

func (h *handler) ListConfigMaps(req *restful.Request, resp *restful.Response) {
	q := query.ParseQueryParameter(req)
	if q.Watch {
		h.watchConfigMap(req, resp, q)
		return
	}
	if clientrest.IsInformerRawQuery(req.Request) {
		result, err := h.coreOperator.ListConfigMaps(req.Request.Context(), q)
		if err != nil {
			restplus.HandleInternalError(resp, req, err)
			return
		}
		_ = resp.WriteHeaderAndEntity(http.StatusOK, result)
	} else {
		result, err := h.coreOperator.ListConfigMapsEx(req.Request.Context(), q)
		if err != nil {
			restplus.HandleInternalError(resp, req, err)
			return
		}
		_ = resp.WriteHeaderAndEntity(http.StatusOK, result)
	}
}

func (h *handler) DescribeConfigMap(req *restful.Request, resp *restful.Response) {
	name := req.PathParameter(query.ParameterName)
	resourceVersion := strutil.StringDefaultIfEmpty("0", req.QueryParameter(query.ParameterResourceVersion))
	c, err := h.coreOperator.GetConfigMapEx(req.Request.Context(), name, resourceVersion)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(resp, req, err)
			return
		}
		restplus.HandleInternalError(resp, req, err)
		return
	}
	_ = resp.WriteHeaderAndEntity(http.StatusOK, c)
}

func (h *handler) CreateConfigMap(req *restful.Request, resp *restful.Response) {
	cm := &v1.ConfigMap{}
	err := req.ReadEntity(cm)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}
	cm, err = h.coreOperator.CreateConfigMap(req.Request.Context(), cm)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}
	_ = resp.WriteHeaderAndEntity(http.StatusCreated, cm)
}

func (h *handler) UpdateConfigMap(req *restful.Request, resp *restful.Response) {
	name := req.PathParameter("name")
	cm := &v1.ConfigMap{}
	if err := req.ReadEntity(cm); err != nil {
		restplus.HandleBadRequest(resp, req, err)
		return
	}
	dryRun := query.GetBoolValueWithDefault(req, query.ParamDryRun, false)

	if name != cm.Name {
		restplus.HandleBadRequest(resp, req, errors.New("name in url path not same with body"))
		return
	}

	_, err := h.coreOperator.GetConfigMapEx(req.Request.Context(), name, "0")
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleBadRequest(resp, req, err)
			return
		}
		restplus.HandleInternalError(resp, req, err)
		return
	}

	// TODO: check configmap Immutable

	if !dryRun {
		cm, err = h.coreOperator.UpdateConfigMap(req.Request.Context(), cm)
		if err != nil {
			restplus.HandleInternalError(resp, req, err)
			return
		}
	}
	_ = resp.WriteHeaderAndEntity(http.StatusOK, cm)
}

func (h *handler) DeleteConfigMap(req *restful.Request, resp *restful.Response) {
	name := req.PathParameter("name")
	dryRun := query.GetBoolValueWithDefault(req, query.ParamDryRun, false)
	_, err := h.coreOperator.GetConfigMapEx(req.Request.Context(), name, "0")
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleBadRequest(resp, req, err)
			return
		}
		restplus.HandleInternalError(resp, req, err)
		return
	}
	if !dryRun {
		err = h.coreOperator.DeleteConfigMap(req.Request.Context(), name)
		if err != nil {
			restplus.HandleInternalError(resp, req, err)
			return
		}
	}
	resp.WriteHeader(http.StatusOK)
}

func (h *handler) watchConfigMap(req *restful.Request, resp *restful.Response, q *query.Query) {
	timeout := defaultWatchTimeout(q)

	watcher, err := h.coreOperator.WatchConfigMaps(req.Request.Context(), q)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}
	restplus.ServeWatch(watcher, v1.SchemeGroupVersion.WithKind("ConfigMap"), req, resp, timeout)
}

func (h *handler) ListCloudProviders(req *restful.Request, resp *restful.Response) {
	q := query.ParseQueryParameter(req)
	if q.Watch {
		h.watchCloudProvider(req, resp, q)
		return
	}
	if clientrest.IsInformerRawQuery(req.Request) {
		result, err := h.clusterOperator.ListCloudProviders(req.Request.Context(), q)
		if err != nil {
			restplus.HandleInternalError(resp, req, err)
			return
		}
		for i := range result.Items {
			result.Items[i] = *h.cloudProviderReadResponse(req.Request, &result.Items[i])
		}
		_ = resp.WriteHeaderAndEntity(http.StatusOK, result)
	} else {
		result, err := h.clusterOperator.ListCloudProvidersEx(req.Request.Context(), q)
		if err != nil {
			restplus.HandleInternalError(resp, req, err)
			return
		}
		for i, item := range result.Items {
			result.Items[i] = h.cloudProviderReadResponse(req.Request, item.(*v1.CloudProvider))
		}
		_ = resp.WriteHeaderAndEntity(http.StatusOK, result)
	}
}

func (h *handler) DescribeCloudProvider(req *restful.Request, resp *restful.Response) {
	name := req.PathParameter(query.ParameterName)
	resourceVersion := strutil.StringDefaultIfEmpty("0", req.QueryParameter(query.ParameterResourceVersion))
	c, err := h.clusterOperator.GetCloudProviderEx(req.Request.Context(), name, resourceVersion)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(resp, req, err)
			return
		}
		restplus.HandleInternalError(resp, req, err)
		return
	}
	_ = resp.WriteHeaderAndEntity(http.StatusOK, h.cloudProviderReadResponse(req.Request, c))
}

func (h *handler) PreCheckCloudProvider(req *restful.Request, resp *restful.Response) {
	cp := &v1.CloudProvider{}
	err := req.ReadEntity(cp)
	if err != nil {
		restplus.HandleBadRequest(resp, req, err)
		return
	}

	provider, err := clustermanage.GetProvider(clustermanage.Operator{ClusterReader: h.clusterOperator, CloudProviderReader: h.clusterOperator}, *cp)
	if err != nil {
		restplus.HandleBadRequest(resp, req, err)
		return
	}
	check, err := provider.PreCheck(req.Request.Context())
	if err != nil {
		restplus.HandleBadRequest(resp, req, err)
		return
	}
	if !check {
		restplus.HandleBadRequest(resp, req, errors.New("preCheck failed"))
		return
	}

	resp.WriteHeader(http.StatusOK)
}

func (h *handler) CreateCloudProvider(req *restful.Request, resp *restful.Response) {
	cp := &v1.CloudProvider{}
	ctx := req.Request.Context()
	if err := req.ReadEntity(cp); err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}
	if err := h.providerValidate(req.Request.Context(), cp); err != nil {
		restplus.HandleBadRequest(resp, req, err)
		return
	}

	provider, err := clustermanage.GetProvider(clustermanage.Operator{ClusterReader: h.clusterOperator, CloudProviderReader: h.clusterOperator}, *cp)
	if err != nil {
		restplus.HandleBadRequest(resp, req, err)
		return
	}
	check, err := provider.PreCheck(ctx)
	if err != nil {
		restplus.HandleBadRequest(resp, req, fmt.Errorf("preCheck connect failed: %v", err))
		return
	}
	if !check {
		restplus.HandleBadRequest(resp, req, errors.New("preCheck failed"))
		return
	}

	cp, err = h.clusterOperator.CreateCloudProvider(req.Request.Context(), cp)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}

	_ = resp.WriteHeaderAndEntity(http.StatusCreated, cp)
}

func (h *handler) providerValidate(ctx context.Context, cp *v1.CloudProvider) error {
	if cp.SSH.PrivateKey != "" && cp.SSH.Password != "" {
		return errors.New("can't specify both password and privateKey")
	}
	return nil
}

func (h *handler) UpdateCloudProvider(req *restful.Request, resp *restful.Response) {
	name := req.PathParameter("name")
	cp := &v1.CloudProvider{}
	if err := req.ReadEntity(cp); err != nil {
		restplus.HandleBadRequest(resp, req, err)
		return
	}

	if err := h.providerValidate(req.Request.Context(), cp); err != nil {
		restplus.HandleBadRequest(resp, req, err)
		return
	}

	dryRun := query.GetBoolValueWithDefault(req, query.ParamDryRun, false)

	if name != cp.Name {
		restplus.HandleBadRequest(resp, req, errors.New("name in url path not same with body"))
		return
	}

	oldCP, err := h.clusterOperator.GetCloudProviderEx(req.Request.Context(), name, "0")
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleBadRequest(resp, req, err)
			return
		}
		restplus.HandleInternalError(resp, req, err)
		return
	}

	if !dryRun {
		cp.Status = oldCP.Status // ignore status update from client
		cp, err = h.clusterOperator.UpdateCloudProvider(req.Request.Context(), cp)
		if err != nil {
			restplus.HandleInternalError(resp, req, err)
			return
		}
	}
	_ = resp.WriteHeaderAndEntity(http.StatusOK, cp)
}

func (h *handler) SyncCloudProvider(req *restful.Request, resp *restful.Response) {
	name := req.PathParameter("name")
	dryRun := query.GetBoolValueWithDefault(req, query.ParamDryRun, false)
	cp, err := h.clusterOperator.GetCloudProviderEx(req.Request.Context(), name, "0")
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleBadRequest(resp, req, err)
			return
		}
		restplus.HandleInternalError(resp, req, err)
		return
	}

	if !dryRun {
		conditionReady := cloudprovidercontroller.NewCondition(v1.CloudProviderReady, v1.ConditionFalse, v1.CloudProviderSyncing, "user triggered sync")
		cloudprovidercontroller.SetCondition(&cp.Status, *conditionReady)
		// update annotation to trigger sync
		if cp.Annotations == nil {
			cp.Annotations = make(map[string]string)
		}
		cp.Annotations[common.AnnotationProviderSyncTime] = time.Now().Format(time.RFC3339)
		_, err = h.clusterOperator.UpdateCloudProvider(req.Request.Context(), cp)
		if err != nil {
			restplus.HandleInternalError(resp, req, err)
			return
		}
	}
	resp.WriteHeader(http.StatusOK)
}

func (h *handler) DeleteCloudProvider(req *restful.Request, resp *restful.Response) {
	name := req.PathParameter("name")
	dryRun := query.GetBoolValueWithDefault(req, query.ParamDryRun, false)
	_, err := h.clusterOperator.GetCloudProviderEx(req.Request.Context(), name, "0")
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleBadRequest(resp, req, err)
			return
		}
		restplus.HandleInternalError(resp, req, err)
		return
	}
	if !dryRun {
		err = h.clusterOperator.DeleteCloudProvider(req.Request.Context(), name)
		if err != nil {
			restplus.HandleInternalError(resp, req, err)
			return
		}
	}
	resp.WriteHeader(http.StatusOK)
}

func (h *handler) watchCloudProvider(req *restful.Request, resp *restful.Response, q *query.Query) {
	timeout := defaultWatchTimeout(q)

	watcher, err := h.clusterOperator.WatchCloudProviders(req.Request.Context(), q)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}
	watcher = watch.Filter(watcher, func(event watch.Event) (watch.Event, bool) {
		if cached, ok := event.Object.(runtime.CacheableObject); ok {
			event.Object = cached.GetObject()
		}
		if provider, ok := event.Object.(*v1.CloudProvider); ok {
			event.Object = h.cloudProviderReadResponse(req.Request, provider)
		}
		return event, true
	})
	restplus.ServeWatch(watcher, v1.SchemeGroupVersion.WithKind("CloudProvider"), req, resp, timeout)
}

func (h *handler) CreateRegistry(req *restful.Request, resp *restful.Response) {
	reg := &v1.Registry{}
	err := req.ReadEntity(reg)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}
	if err = h.registryValidate(req.Request.Context(), reg); err != nil {
		restplus.HandleBadRequest(resp, req, err)
		return
	}

	reg, err = h.clusterOperator.CreateRegistry(req.Request.Context(), reg)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}
	regClean := strutil.HiddenPassword(*reg)
	_ = resp.WriteHeaderAndEntity(http.StatusCreated, &regClean)
}

func (h *handler) UpdateRegistry(req *restful.Request, resp *restful.Response) {
	name := req.PathParameter("name")
	reg := &v1.Registry{}
	if err := req.ReadEntity(reg); err != nil {
		restplus.HandleBadRequest(resp, req, err)
		return
	}

	if err := h.registryValidate(req.Request.Context(), reg); err != nil {
		restplus.HandleBadRequest(resp, req, err)
		return
	}

	dryRun := query.GetBoolValueWithDefault(req, query.ParamDryRun, false)

	if name != reg.Name {
		restplus.HandleBadRequest(resp, req, errors.New("name in url path not same with body"))
		return
	}

	oldReg, err := h.clusterOperator.GetRegistryEx(req.Request.Context(), name, "0")
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleBadRequest(resp, req, err)
			return
		}
		restplus.HandleInternalError(resp, req, err)
		return
	}
	if reg.RegistryAuth != nil && reg.RegistryAuth.Password == strutil.SensitiveData {
		if oldReg.RegistryAuth == nil || oldReg.RegistryAuth.Password == "" {
			restplus.HandleBadRequest(resp, req, errors.New("registry has no existing password to preserve"))
			return
		}
		reg.RegistryAuth.Password = oldReg.RegistryAuth.Password
	}

	// A changed spec invalidates the deploy digest, including password-only edits
	// that subsequent API reads will hide.
	if !reflect.DeepEqual(reg.RegistrySpec, oldReg.RegistrySpec) {
		delete(reg.Annotations, v1.RegistrySeedConfigDigestAnnotation)
	}

	if !dryRun {
		reg, err = h.clusterOperator.UpdateRegistry(req.Request.Context(), reg)
		if err != nil {
			restplus.HandleInternalError(resp, req, err)
			return
		}
	}
	visible := strutil.HiddenPassword(*reg)
	if writeErr := resp.WriteHeaderAndEntity(http.StatusOK, &visible); writeErr != nil {
		logger.Errorf("write registry update response: %v", writeErr)
	}
}

func (h *handler) DescribeRegistry(req *restful.Request, resp *restful.Response) {
	name := req.PathParameter(query.ParameterName)
	resourceVersion := strutil.StringDefaultIfEmpty("0", req.QueryParameter(query.ParameterResourceVersion))
	reg, err := h.clusterOperator.GetRegistryEx(req.Request.Context(), name, resourceVersion)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(resp, req, err)
			return
		}
		restplus.HandleInternalError(resp, req, err)
		return
	}
	regClean := strutil.HiddenPassword(*reg)
	_ = resp.WriteHeaderAndEntity(http.StatusOK, &regClean)
}

func (h *handler) ListRegistry(req *restful.Request, resp *restful.Response) {
	q := query.ParseQueryParameter(req)
	ctx := req.Request.Context()

	if q.Watch {
		h.watchRegistries(req, resp, q)
		return
	}
	if clientrest.IsInformerRawQuery(req.Request) {
		result, err := h.clusterOperator.ListRegistries(ctx, q)
		if err != nil {
			restplus.HandleInternalError(resp, req, err)
			return
		}
		visible := *result
		visible.Items = slices.Clone(result.Items)
		for i := range visible.Items {
			visible.Items[i] = strutil.HiddenPassword(visible.Items[i])
		}
		if writeErr := resp.WriteHeaderAndEntity(http.StatusOK, &visible); writeErr != nil {
			logger.Errorf("write registry list response: %v", writeErr)
		}
	} else {
		result, err := h.clusterOperator.ListRegistriesEx(ctx, q)
		if err != nil {
			restplus.HandleInternalError(resp, req, err)
			return
		}
		_ = resp.WriteHeaderAndEntity(http.StatusOK, result)
	}
}

func (h *handler) watchRegistries(req *restful.Request, resp *restful.Response, q *query.Query) {
	timeout := defaultWatchTimeout(q)

	watcher, err := h.clusterOperator.WatchRegistries(req.Request.Context(), q)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}
	filtered := watch.Filter(watcher, func(event watch.Event) (watch.Event, bool) {
		if cached, ok := event.Object.(runtime.CacheableObject); ok {
			event.Object = cached.GetObject()
		}
		if registry, ok := event.Object.(*v1.Registry); ok {
			visible := strutil.HiddenPassword(*registry)
			event.Object = &visible
		}
		return event, true
	})
	restplus.ServeWatch(filtered, v1.SchemeGroupVersion.WithKind("Registry"), req, resp, timeout)
}

func (h *handler) DeleteRegistry(req *restful.Request, resp *restful.Response) {
	name := req.PathParameter("name")
	dryRun := query.GetBoolValueWithDefault(req, query.ParamDryRun, false)
	_, err := h.clusterOperator.GetRegistryEx(req.Request.Context(), name, "0")
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleBadRequest(resp, req, err)
			return
		}
		restplus.HandleInternalError(resp, req, err)
		return
	}
	if !dryRun {
		err = h.clusterOperator.DeleteRegistry(req.Request.Context(), name)
		if err != nil {
			restplus.HandleInternalError(resp, req, err)
			return
		}
	}
	resp.WriteHeader(http.StatusOK)
}

func (h *handler) registryValidate(_ context.Context, cp *v1.Registry) error {
	if err := cp.ValidateImageRepository(); err != nil {
		return err
	}
	if cp.Scheme == "" {
		return fmt.Errorf("scheme cannot be empty")
	}
	if cp.Scheme != "http" && cp.Scheme != "https" {
		return fmt.Errorf("scheme must be http or https")
	}
	if cp.Host == "" {
		return fmt.Errorf("scheme must be http or https")
	}
	if cp.CA != "" {
		p, _ := pem.Decode([]byte(cp.CA))
		if p == nil {
			return fmt.Errorf("invalidate certificate")
		}
	}
	if cp.RegistryAuth != nil {
		userEmpty := cp.RegistryAuth.Username == ""
		passEmpty := cp.RegistryAuth.Password == ""

		if userEmpty != passEmpty {
			return fmt.Errorf("username and password must both be empty or both be non-empty")
		}
	}

	return nil
}

func (h *handler) getCluster(clusterName string) (*rest.Config, *kubernetes.Clientset, error) {
	clu, err := h.clusterOperator.GetCluster(context.TODO(), clusterName)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			return nil, nil, restful.ServiceError{
				Code:    http.StatusBadRequest,
				Message: fmt.Sprintf("cluster %s not exists", clusterName),
				Header:  nil,
			}
		}
		logger.Errorf("get cluster %s failed: %v", clusterName, err)
		return nil, nil, err
	}
	if clu.KubeConfig == nil {
		return nil, nil, restful.ServiceError{
			Code:    http.StatusBadRequest,
			Message: fmt.Sprintf("cluster %s clientset not init", clusterName),
			Header:  nil,
		}
	}

	return client.FromKubeConfig(clu.KubeConfig)
}

func (h *handler) execPod(
	request *restful.Request,
	response *restful.Response,
	rc *rest.Config,
	namespace,
	pod,
	container string,
	cmd []string) {
	wsConn, err := upGrader.Upgrade(response.ResponseWriter, request.Request, nil)
	if err != nil {
		logger.Errorf("upgrade err: %v", err)
		return
	}
	session := &sshutils.TerminalSession{
		Conn:     wsConn,
		SizeChan: make(chan remotecommand.TerminalSize),
	}
	t := sshutils.NewTerminaler(rc)
	err = t.StartProcess(namespace, pod, container, cmd, session)
	if err != nil {
		logger.Errorf("start process err: %v", err)
		session.Close(2, err.Error())
		return
	}
	session.Close(1, "Process exited")
}
