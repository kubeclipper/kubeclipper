package operationv2

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"

	agent "github.com/kubeclipper/kubeclipper/pkg/agent/operationv2"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	core "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/k8s"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/operations/validation"
)

const (
	RecoveryPlanAnnotation      = "kubeclipper.io/ha-recovery-plan"
	RecoveryPublishedAnnotation = "kubeclipper.io/ha-recovery-operation-uid"
	RecoveryHoldAnnotation      = "kubeclipper.io/ha-recovery-cutover-uid"
)

func RecoveryReserved(c *core.Cluster) bool {
	return c.Annotations[RecoveryPlanAnnotation] != "" || c.Annotations[RecoveryHoldAnnotation] != ""
}

// ParseRecoveryCommand recognizes only a standalone, strict recovery command.
func ParseRecoveryCommand(step *operations.OperationStep) (string, *k8s.HARecoveryPlan, error) {
	if step.Executor != agent.CommandStepExecutorName {
		return "", nil, nil
	}
	var payload agent.CommandStepPayload
	if err := json.Unmarshal(step.Payload.Raw, &payload); err != nil {
		return "", nil, err
	}
	for _, command := range payload.Step.Commands {
		if !k8s.IsHARecoveryIdentity(command.Identity) {
			continue
		}
		if payload.DryRun || step.ErrIgnore || step.RetryLimit != 0 || payload.Step.Action != core.ActionInstall ||
			command.Type != core.CommandCustom || len(payload.Step.Commands) != 1 ||
			len(payload.Step.BeforeRunCommands)+len(payload.Step.AfterRunCommands) != 0 {
			return "", nil, fmt.Errorf("invalid standalone recovery stage")
		}
		plan := &k8s.HARecoveryPlan{}
		if err := json.Unmarshal(command.CustomCommand, plan); err != nil {
			return "", nil, fmt.Errorf("invalid HA recovery descriptor")
		}
		if err := plan.Validate(); err != nil {
			return "", nil, err
		}
		return command.Identity, plan, nil
	}
	return "", nil, nil
}

func RecoveryPlan(op *operations.Operation) (*k8s.HARecoveryPlan, error) {
	if op.Spec.Action != core.OperationRecoverCluster || len(op.Spec.Steps) == 0 {
		return nil, nil
	}
	first := &op.Spec.Steps[0]
	identity, plan, err := ParseRecoveryCommand(first)
	if err != nil || plan == nil {
		return nil, err
	}
	if identity != k8s.RecoveryDigestIdentity || op.Labels[common.LabelRecoveryName] != plan.ID ||
		string(op.Spec.TargetRef.UID) != plan.ClusterUID || len(op.Spec.Steps) < 4 {
		return nil, fmt.Errorf("invalid HA recovery operation")
	}
	if err := validateRecoverySequence(op, plan); err != nil {
		return nil, err
	}
	return plan, nil
}

func validateRecoverySequence(op *operations.Operation, plan *k8s.HARecoveryPlan) error {
	expected, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	identities := []string{
		k8s.RecoveryDigestIdentity, k8s.RecoveryPrepareIdentity, k8s.RecoverySwitchIdentity, k8s.RecoveryVerifyIdentity,
	}
	for i, wanted := range identities {
		step := &op.Spec.Steps[i]
		identity, current, err := ParseRecoveryCommand(step)
		if err != nil || identity != wanted {
			return fmt.Errorf("invalid HA recovery stage sequence")
		}
		data, err := json.Marshal(current)
		if err != nil || !bytes.Equal(expected, data) {
			return fmt.Errorf("HA recovery descriptor changes between stages")
		}
		members := plan.Masters
		if i == 0 {
			members = members[:1]
		}
		if len(step.Targets) != len(members) {
			return fmt.Errorf("incomplete HA recovery task targets")
		}
		for j, target := range step.Targets {
			if target.Name != members[j].ID || string(target.UID) != members[j].UID || target.IP != members[j].IP {
				return fmt.Errorf("HA recovery task target differs from the admitted member")
			}
		}
	}
	return nil
}

func UnsafeLegacyRecovery(op *operations.Operation) bool {
	return op.Spec.Action == core.OperationRecoverCluster && len(op.Spec.Steps) > 0 &&
		len(op.Spec.Steps[0].Targets) > 1
}

func FreezeRecoveryPlan(c *core.Cluster, op *operations.Operation) error {
	plan, err := RecoveryPlan(op)
	if err != nil {
		return err
	}
	if plan == nil || c.UID != op.Spec.TargetRef.UID || c.Name != op.Spec.TargetRef.Name || RecoveryReserved(c) {
		return fmt.Errorf("cluster cannot reserve this HA recovery")
	}
	if errs := validation.ValidateOperation(op); len(errs) > 0 {
		return errs.ToAggregate()
	}
	data, err := json.Marshal(op)
	if err != nil {
		return err
	}
	const maxRecoveryPlanBytes = 128 * 1024
	if len(data) > maxRecoveryPlanBytes {
		return fmt.Errorf("HA recovery plan exceeds 128 KiB")
	}
	if c.Annotations == nil {
		c.Annotations = make(map[string]string)
	}
	c.Annotations[RecoveryPlanAnnotation] = string(data)
	c.Status.Phase = core.ClusterRestoring
	return nil
}

func FrozenRecovery(c *core.Cluster) (*operations.Operation, *k8s.HARecoveryPlan, error) {
	raw := c.Annotations[RecoveryPlanAnnotation]
	if raw == "" {
		return nil, nil, nil
	}
	op := &operations.Operation{}
	if err := json.Unmarshal([]byte(raw), op); err != nil || op.Spec.TargetRef.UID != c.UID || op.Spec.TargetRef.Name != c.Name {
		return nil, nil, fmt.Errorf("invalid frozen HA recovery plan")
	}
	plan, err := RecoveryPlan(op)
	if err != nil || plan == nil {
		return nil, nil, fmt.Errorf("invalid HA recovery reservation")
	}
	return op, plan, nil
}

func ValidateRecoveryTopology(ctx context.Context, c *core.Cluster, plan *k8s.HARecoveryPlan, nodes NodeReader) error {
	if c == nil || string(c.UID) != plan.ClusterUID || len(c.Masters) != len(plan.Masters) ||
		!c.DeletionTimestamp.IsZero() || c.Status.Upgrade != nil || len(c.PendingOperations) != 0 ||
		c.Status.Phase != core.ClusterRestoring {
		return fmt.Errorf("HA recovery topology or cluster state changed")
	}
	for i, master := range c.Masters {
		member := &plan.Masters[i]
		if master.ID != member.ID || master.Labels[common.LabelTopologyRegion] != member.Region {
			return fmt.Errorf("HA recovery master assignment changed")
		}
		node, err := nodes.GetNodeEx(ctx, master.ID, "")
		if err != nil {
			return err
		}
		if !matchesRecoveryNode(node, c.Name, member) {
			return fmt.Errorf("HA recovery Node identity changed")
		}
	}
	return nil
}

func matchesRecoveryNode(node *core.Node, cluster string, member *k8s.RecoveryMaster) bool {
	return node != nil && node.DeletionTimestamp.IsZero() && string(node.UID) == member.UID &&
		node.Labels[common.LabelClusterName] == cluster && node.Labels[common.LabelNodeRole] == k8s.NodeRoleMaster &&
		node.Labels[common.LabelTopologyRegion] == member.Region && node.Status.NodeInfo.Hostname == member.Hostname &&
		node.Status.Ipv4DefaultIP == member.IP
}

func MatchesFrozenRecovery(frozen, live *operations.Operation) bool {
	if frozen == nil || live == nil || live.UID == "" || live.Name != frozen.Name || live.Spec.RetryGeneration != 0 {
		return false
	}
	expected := frozen.Spec
	expected.DesiredState = live.Spec.DesiredState
	return reflect.DeepEqual(expected, live.Spec) &&
		frozen.Labels[common.LabelRecoveryName] == live.Labels[common.LabelRecoveryName]
}
