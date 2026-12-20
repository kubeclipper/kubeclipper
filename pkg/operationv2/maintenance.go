package operationv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	typed "k8s.io/client-go/kubernetes/typed/core/v1"

	"github.com/kubeclipper/kubeclipper/pkg/controller-runtime/client"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
)

const MaintenanceAnnotation = "kubeclipper.io/upgrade-owner"

func observe(ctx context.Context, k typed.CoreV1Interface, u *v1.UpgradeStatus, n *v1.UpgradeNodeStatus) (*core.Node, error) {
	n.Ready = false
	n.KubeletVersion, n.APIVersion = "", ""
	node, err := k.Nodes().Get(ctx, n.Hostname, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if node.UID == "" || !node.DeletionTimestamp.IsZero() || n.KubernetesUID != "" && n.KubernetesUID != string(node.UID) {
		return nil, fmt.Errorf("node %s replaced or deleting; inspect manually", n.Hostname)
	}
	if n.KubernetesUID == "" {
		n.KubernetesUID = string(node.UID)
		n.OriginallyUnschedulable = node.Spec.Unschedulable
	}
	n.KubeletVersion = node.Status.NodeInfo.KubeletVersion
	for _, condition := range node.Status.Conditions {
		if condition.Type == core.NodeReady {
			n.Ready = condition.Status == core.ConditionTrue
		}
	}
	if n.KubeletVersion != u.SourceVersion && n.KubeletVersion != u.TargetVersion {
		return nil, fmt.Errorf("unexpected kubelet version %q on %s", n.KubeletVersion, n.Hostname)
	}
	if n.Master {
		pod, err := k.Pods("kube-system").Get(ctx, "kube-apiserver-"+n.Hostname, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		for _, container := range pod.Status.ContainerStatuses {
			if container.Name == "kube-apiserver" && container.Ready && pod.Spec.NodeName == n.Hostname && pod.DeletionTimestamp.IsZero() {
				image, _, _ := strings.Cut(container.Image, "@")
				n.APIVersion = image[strings.LastIndex(image, ":")+1:]
			}
		}
		if n.APIVersion != u.SourceVersion && n.APIVersion != u.TargetVersion {
			return nil, fmt.Errorf("verify local kube-apiserver on %s before retry", n.Hostname)
		}
	}
	return node, nil
}

func recoverNode(ctx context.Context, k typed.CoreV1Interface, u *v1.UpgradeStatus, n *v1.UpgradeNodeStatus, success, uncertain bool) error {
	node, err := observe(ctx, k, u, n)
	if err != nil {
		return err
	}
	if uncertain && n.MaintenanceOwner != "" && node.Annotations[MaintenanceAnnotation] == u.OperationName {
		return fmt.Errorf("agent termination unknown on %s; verify process exit and remove %s manually", n.Hostname, MaintenanceAnnotation)
	}
	if !n.Ready {
		return fmt.Errorf("%s not Ready; restore node health before retry", n.Hostname)
	}
	if success && (n.KubeletVersion != u.TargetVersion || n.Master && n.APIVersion != u.TargetVersion) {
		return fmt.Errorf("verify target version on %s before retry", n.Hostname)
	}
	// A Ready kubelet at the target version does not prove the upgrade passed verification.
	if !success && n.Step != "" && n.Step != "DrainNode" && n.MaintenanceOwner == u.OperationName && node.Annotations[MaintenanceAnnotation] == u.OperationName {
		n.Recovery = "KeptCordoned"
		n.LastError = "retry original operation to finish node upgrade"
		return nil
	}
	switch {
	case n.OriginallyUnschedulable:
		n.Recovery = "OriginallyCordoned"
	case node.Annotations[MaintenanceAnnotation] == u.OperationName && n.MaintenanceOwner == u.OperationName:
		node.Spec.Unschedulable = false
		delete(node.Annotations, MaintenanceAnnotation)
		if _, err = k.Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
			return err
		}
		n.Recovery = "Restored"
	case node.Spec.Unschedulable:
		n.Recovery = "OperatorControlled"
	default:
		n.Recovery = "Schedulable"
	}
	n.MaintenanceOwner = ""
	return nil
}

// RecoverUpgrade is also run on terminal replays. A lost Node update response
// is resolved by reading back the node UID and marker on the next pass.
func RecoverUpgrade(ctx context.Context, c *v1.Cluster, success, uncertain bool) error {
	u := c.Status.Upgrade
	if len(u.Nodes) == 0 {
		return fmt.Errorf("missing upgrade nodes")
	}
	_, k, err := client.FromKubeConfig(c.KubeConfig)
	if err != nil {
		return fmt.Errorf("restore cluster API access for upgrade verification: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var problems []error
	for i := range u.Nodes {
		n := &u.Nodes[i]
		n.LastError = ""
		if err = recoverNode(ctx, k.CoreV1(), u, n, success, uncertain); err != nil {
			n.LastError = err.Error()
			n.Recovery = "CheckPending"
			problems = append(problems, err)
		}
	}
	return errors.Join(problems...)
}

// PrepareUpgradeStep persists the original state before claiming scheduling.
// The caller commits changed facts and requeues before creating the Task.
func PrepareUpgradeStep(ctx context.Context, c *v1.Cluster, step *operations.OperationStep) error {
	var payload struct {
		Step v1.Step `json:"step"`
	}
	if err := json.Unmarshal(step.Payload.Raw, &payload); err != nil {
		return err
	}
	action, host, perNode := strings.Cut(payload.Step.Name, "-")
	if !perNode && action != "UpgradePreflight" {
		return nil
	}
	u := c.Status.Upgrade
	_, k, err := client.FromKubeConfig(c.KubeConfig)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for i := range u.Nodes {
		n := &u.Nodes[i]
		if action == "UpgradePreflight" {
			if _, err = observe(ctx, k.CoreV1(), u, n); err != nil {
				return err
			}
			if !n.Ready || n.KubeletVersion != u.SourceVersion || n.Master && n.APIVersion != u.SourceVersion {
				return fmt.Errorf("inspect initial versions and readiness of %s", n.Hostname)
			}
			continue
		}
		if n.Hostname != host {
			continue
		}
		if i > 0 && action == "DrainNode" {
			prev := &u.Nodes[i-1]
			if prev.Recovery == "" || prev.MaintenanceOwner != "" {
				if err = recoverNode(ctx, k.CoreV1(), u, prev, true, false); err != nil {
					return err
				}
			}
		}
		initial := n.KubernetesUID == ""
		node, err := observe(ctx, k.CoreV1(), u, n)
		if err != nil {
			return err
		}
		if initial {
			return nil
		}
		if action == "DrainNode" && !n.Ready {
			return fmt.Errorf("node %s is not Ready", host)
		}
		if !n.OriginallyUnschedulable {
			owner := node.Annotations[MaintenanceAnnotation]
			if owner != "" && owner != u.OperationName {
				return fmt.Errorf("node %s is under other maintenance", host)
			}
			if n.MaintenanceOwner == "" && !node.Spec.Unschedulable {
				n.MaintenanceOwner = u.OperationName
				n.Recovery = ""
				n.Step = action
				return nil
			}
			if owner == u.OperationName && !node.Spec.Unschedulable {
				return fmt.Errorf("cordon removed on %s; inspect before retry", host)
			}
			if n.MaintenanceOwner == u.OperationName && owner == "" && !node.Spec.Unschedulable {
				if n.Recovery == "Claimed" {
					return fmt.Errorf("maintenance ownership changed on %s", host)
				}
				if node.Annotations == nil {
					node.Annotations = map[string]string{}
				}
				node.Annotations[MaintenanceAnnotation] = u.OperationName
				node.Spec.Unschedulable = true
				if _, err = k.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
					return err
				}
				n.Recovery = "Claimed"
			} else if n.MaintenanceOwner != "" && owner != u.OperationName {
				return fmt.Errorf("maintenance marker removed from %s", host)
			}
		} else if !node.Spec.Unschedulable {
			return fmt.Errorf("original cordon changed on %s", host)
		}
		n.Step = action
		n.LastError = ""
		return nil
	}
	if !perNode {
		return nil
	}
	return fmt.Errorf("unknown upgrade host %s", host)
}

// UpgradeUnchanged only releases an observed, recovered pre-install failure.
func UpgradeUnchanged(u *v1.UpgradeStatus) bool {
	if u == nil || u.Stage != "Failed" || len(u.Nodes) == 0 {
		return false
	}
	for _, n := range u.Nodes {
		if n.KubernetesUID == "" || !n.Ready || n.MaintenanceOwner != "" || n.LastError != "" || n.KubeletVersion != u.SourceVersion || n.Master && n.APIVersion != u.SourceVersion ||
			(n.Step != "" && n.Step != "DrainNode") || n.Recovery == "" || n.Recovery == "CheckPending" {
			return false
		}
	}
	return true
}
