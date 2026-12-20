package operationv2

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/kubeclipper/kubeclipper/pkg/component"
	"github.com/kubeclipper/kubeclipper/pkg/component/utils"
	delivery "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/models/cluster"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/k8s"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	opvalidation "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/validation"
)

const UpgradeFormat = "rolling-v1"

func digest(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

type upgradeNodes map[string]*v1.Node

func (nodes upgradeNodes) GetNodeEx(_ context.Context, name, _ string) (*v1.Node, error) {
	n := nodes[name]
	if n == nil {
		return nil, fmt.Errorf("node %s outside upgrade", name)
	}
	return n, nil
}

// UpgradeInputs is shared by admission and publication. Conversion uses the
// same node snapshot, so a replacement cannot slip between planning and CAS.
type UpgradeInputs struct {
	Metadata *component.ExtraMetadata
	Nodes    upgradeNodes
}

func ReadUpgradeInputs(ctx context.Context, c *v1.Cluster, store cluster.Operator) (*UpgradeInputs, error) {
	regs, err := utils.GetClusterCRIRegistriesWithContext(ctx, c, store)
	if err != nil {
		return nil, err
	}
	// GetClusterCRIRegistriesWithContext also resolves the image repository
	// (including its private prefix), which is not persisted on Cluster.
	if c.ResolvedImageRegistry == "" || !slices.EqualFunc(regs, c.Status.Registries, func(a, b v1.RegistrySpec) bool { return reflect.DeepEqual(a, b) }) {
		return nil, fmt.Errorf("complete CRI registry synchronization before upgrading")
	}
	c.Complete()
	m := utils.NewMetadata(c)
	in := &UpgradeInputs{Metadata: m, Nodes: upgradeNodes{}}
	hosts := map[string]bool{}
	for i, ref := range append(slices.Clone(c.Masters), c.Workers...) {
		n, err := store.GetNodeEx(ctx, ref.ID, "")
		if err != nil {
			return nil, err
		}
		item := component.Node{ID: n.Name, IPv4: n.Status.Ipv4DefaultIP, NodeIPv4: n.Status.NodeIpv4DefaultIP, Arch: n.Status.NodeInfo.Arch, Region: n.Labels[common.LabelTopologyRegion], Hostname: n.Status.NodeInfo.Hostname}
		if n.UID == "" || !n.DeletionTimestamp.IsZero() || hosts[item.Hostname] || len(validation.IsDNS1123Subdomain(item.Hostname)) > 0 || item.Arch == "" {
			return nil, fmt.Errorf("invalid upgrade node %q", ref.ID)
		}
		if len(m.Masters) > 0 && (item.Region != m.Masters[0].Region || item.Arch != m.Masters[0].Arch) {
			return nil, fmt.Errorf("inconsistent upgrade node region or architecture")
		}
		hosts[item.Hostname] = true
		in.Nodes[ref.ID] = n
		if i < len(c.Masters) {
			m.Masters = append(m.Masters, item)
		} else {
			m.Workers = append(m.Workers, item)
		}
	}
	if len(m.Masters) == 0 {
		return nil, fmt.Errorf("upgrade requires a master")
	}
	return in, nil
}

func (in *UpgradeInputs) Build(ctx context.Context, c *v1.Cluster, u *v1.UpgradeStatus) (*operations.Operation, error) {
	if u.Format != UpgradeFormat || c.KubernetesVersion != u.SourceVersion || c.Status.PackagePlan == nil {
		return nil, fmt.Errorf("upgrade source or format changed")
	}
	plan, err := delivery.DecodeResolvedArtifactPlan(u.TargetPlan)
	if err != nil || plan == nil || plan.KubernetesVersion != u.TargetVersion || plan.Arch != in.Metadata.Masters[0].Arch {
		return nil, fmt.Errorf("invalid upgrade target plan")
	}
	m := in.Metadata
	m.KubeVersion = u.TargetVersion
	m.ImageRegistry = c.ResolvedImageRegistry
	m.OperationID = u.OperationName
	stepper := &k8s.Upgrade{SingleNodeMaintenance: u.SingleNodeMaintenance}
	stepper.InitStepper(m, c)
	if err = stepper.Validate(); err != nil {
		return nil, err
	}
	if err = stepper.InitSteps(component.WithResolvedArtifactPlan(component.WithExtraMetadata(ctx, *m), plan)); err != nil {
		return nil, err
	}
	p := &v1.Operation{}
	p.Name = u.OperationName
	p.Labels = map[string]string{common.LabelClusterName: c.Name, common.LabelTopologyRegion: m.Masters[0].Region, common.LabelTimeoutSeconds: u.Timeout, common.LabelOperationAction: v1.OperationUpgradeCluster, common.LabelOperationSponsor: u.Sponsor, common.LabelUpgradeVersion: u.TargetVersion}
	p.Steps = stepper.GetInstallSteps()
	for i, s := range p.Steps {
		if len(s.Nodes) == 0 || in.Nodes[s.Nodes[0].ID] == nil {
			return nil, fmt.Errorf("missing target for %s", s.Name)
		}
		p.Steps[i].ID = digest([]any{p.Name, i, in.Nodes[s.Nodes[0].ID].UID})[:32]
	}
	op, err := FromCoreOperation(ctx, p, c, in.Nodes)
	if err != nil {
		return nil, err
	}
	op.Annotations[common.AnnotationUpgradePackagePlan] = string(u.TargetPlan.Raw)
	if errs := opvalidation.ValidateOperation(op); len(errs) != 0 {
		return nil, errs.ToAggregate()
	}
	base := digest(c.Status.PackagePlan)
	steps := digest(op.Spec.Steps)
	input := digest([]any{u.Format, u.Timeout, u.SingleNodeMaintenance, c.UID, c.ImageRegistry, c.ContainerRuntime, c.Status.Registries, c.Masters, c.Workers, m.GetAllNodes(), u.TargetPlan, base, steps})
	if base == "" || steps == "" || input == "" {
		return nil, fmt.Errorf("cannot fingerprint upgrade inputs")
	}
	if u.InputDigest != "" {
		if u.InputDigest != input || u.BasePlanDigest != base || u.StepsDigest != steps {
			return nil, fmt.Errorf("reserved upgrade inputs changed; cancel pending upgrade and submit again")
		}
	} else {
		u.InputDigest, u.BasePlanDigest, u.StepsDigest = input, base, steps
		for i, n := range m.GetAllNodes() {
			u.Nodes = append(u.Nodes, v1.UpgradeNodeStatus{UID: string(in.Nodes[n.ID].UID), Hostname: n.Hostname, Master: i < len(m.Masters)})
		}
	}
	return op, nil
}

func MatchesUpgrade(c *v1.Cluster, op *operations.Operation) bool {
	u := c.Status.Upgrade
	return u != nil && u.Format == UpgradeFormat && c.DeletionTimestamp.IsZero() && c.UID == op.Spec.TargetRef.UID && c.Name == op.Spec.TargetRef.Name &&
		u.OperationName == op.Name && (u.OperationUID == "" || u.OperationUID == string(op.UID)) && op.Spec.Action == v1.OperationUpgradeCluster &&
		u.SourceVersion == c.KubernetesVersion && u.BasePlanDigest == digest(c.Status.PackagePlan) && u.TargetVersion == op.Labels[common.LabelUpgradeVersion] &&
		u.TargetPlan != nil && digest(u.TargetPlan) == digest(json.RawMessage(op.Annotations[common.AnnotationUpgradePackagePlan])) && u.StepsDigest == digest(op.Spec.Steps) &&
		u.Timeout == fmt.Sprint(int64(op.Spec.Timeout.Seconds()))
}

// ReserveUpgrade writes only the intent. If the response is lost or a peer
// wins the CAS, compare the winning plan using its own deterministic step IDs.
func ReserveUpgrade(ctx context.Context, store ComponentClusters, c *v1.Cluster, in *UpgradeInputs, u *v1.UpgradeStatus) (*v1.UpgradeStatus, error) {
	conflict := func(message string) error {
		return apierrors.NewConflict(v1.Resource("clusters"), c.Name, fmt.Errorf("%s", message))
	}
	if c.Status.Phase != v1.ClusterRunning || c.Status.Upgrade != nil || c.ResourceVersion == "" || !c.DeletionTimestamp.IsZero() {
		return nil, conflict("cluster not available for upgrade")
	}
	desired := c.DeepCopy()
	desired.Status.Upgrade = u
	desired.Status.Phase = v1.ClusterUpgrading
	if raw, err := json.Marshal(desired); err != nil || len(raw) > 1024*1024 {
		return nil, conflict("upgrade reservation exceeds Cluster size budget")
	}
	if _, err := store.UpdateCluster(ctx, desired); err == nil {
		return u, nil
	}
	readCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	current, err := store.GetClusterEx(readCtx, c.Name, "")
	if err != nil {
		return nil, fmt.Errorf("upgrade admission unknown; query cluster and operation %s", u.OperationName)
	}
	winner := current.Status.Upgrade
	if current.UID != c.UID || !current.DeletionTimestamp.IsZero() || winner == nil || current.Status.Phase != v1.ClusterUpgrading || winner.TargetVersion != u.TargetVersion || winner.Timeout != u.Timeout || winner.SingleNodeMaintenance != u.SingleNodeMaintenance {
		return nil, conflict("upgrade reservation changed")
	}
	check := *u
	check.OperationName = winner.OperationName
	check.InputDigest = ""
	check.Nodes = nil
	snapshot := c.DeepCopy()
	snapshot.ResolvedImageRegistry = in.Metadata.ImageRegistry
	snapshot.Complete()
	if _, err = in.Build(readCtx, snapshot, &check); err != nil || check.InputDigest != winner.InputDigest {
		return nil, conflict("upgrade inputs changed")
	}
	return winner, nil
}
