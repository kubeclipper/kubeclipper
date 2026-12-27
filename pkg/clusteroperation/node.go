/*
 *
 *  * Copyright 2024 KubeClipper Authors.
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

package clusteroperation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/kubeclipper/kubeclipper/pkg/clustermanage/kubeadm"
	"github.com/kubeclipper/kubeclipper/pkg/component"
	componentcommon "github.com/kubeclipper/kubeclipper/pkg/component/common"
	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/models/cluster"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/k8s"
)

const (
	NodesOperationAdd    = "add"
	NodesOperationRemove = "remove"
)

var (
	ErrInvalidNodesOperation = errors.New("invalid nodes patch operation")
	ErrInvalidNodesRole      = errors.New("invalid node role")
	ErrInvalidNodesTopology  = errors.New("invalid nodes topology")
	ErrZeroNode              = errors.New("zero node")
)

type NodesPatchOperation string

type PatchNodes struct {
	Operation            NodesPatchOperation                `json:"operation"`
	Nodes                corev1.WorkerNodeList              `json:"nodes"`
	ConvertNodes         []component.Node                   `json:"convertNodes"`
	Role                 common.NodeRole                    `json:"role"`
	ResolvedArtifactPlan *deliveryapis.ResolvedArtifactPlan `json:"resolvedArtifactPlan,omitempty"`
}

// ValidateNodeIDs rejects malformed IDs before membership filtering can hide them.
// Callers retain their own handling for requests with no nodes.
func ValidateNodeIDs(nodes corev1.WorkerNodeList) error {
	seen := make(map[string]struct{}, len(nodes))
	for i, node := range nodes {
		if node.ID == "" {
			return fmt.Errorf("empty node ID at nodes[%d]", i)
		}
		if _, exists := seen[node.ID]; exists {
			return fmt.Errorf("duplicate node ID %q", node.ID)
		}
		seen[node.ID] = struct{}{}
	}
	return nil
}

var _ Interface = (*NodeOperation)(nil)

type NodeOperation struct {
	Options
}

func NewNodeOperation(options Options) *NodeOperation {
	return &NodeOperation{options}
}

func (n *NodeOperation) Builder() (*corev1.Operation, error) {
	var pn PatchNodes
	if err := json.Unmarshal(n.pendingOperation.ExtraData, &pn); err != nil {
		return nil, err
	}
	// add the node to extra so the agent-side step targets can resolve its IP
	// after the cluster object was already updated by MakeCompare
	switch pn.Role {
	case common.NodeRoleWorker:
		n.extra.Workers = append(n.extra.Workers, pn.ConvertNodes...)
	case common.NodeRoleMaster:
		n.extra.Masters = append(n.extra.Masters, pn.ConvertNodes...)
	}
	op, err := pn.MakeOperation(*n.extra, n.cluster, n.operator)
	if err != nil {
		return nil, err
	}

	op.Labels[common.LabelTimeoutSeconds] = n.pendingOperation.Timeout
	op.Labels[common.LabelOperationSponsor] = n.pendingOperation.OperationSponsor

	return op, nil
}

// MakeCompare compares and filters node to be operated with master/worker nodes in cluster already,
// it also modifies master/worker nodes in cluster object.
func (p *PatchNodes) MakeCompare(cluster *corev1.Cluster) error {
	switch p.Role {
	case common.NodeRoleMaster:
		return p.makeMasterCompare(cluster)
	case common.NodeRoleWorker:
		return p.makeWorkerCompare(cluster)
	default:
		return ErrInvalidNodesRole
	}
}

func (p *PatchNodes) makeMasterCompare(cluster *corev1.Cluster) error {
	// Compare between nodes unfiltered and existed master nodes in cluster.
	switch p.Operation {
	case NodesOperationAdd:
		// Filter out nodes already in the cluster; the handler rejects the
		// request when nothing remains.
		p.Nodes = p.Nodes.Complement(cluster.Masters...)
		cluster.Masters = append(cluster.Masters, p.Nodes...)
	case NodesOperationRemove:
		p.Nodes = cluster.Masters.Intersect(p.Nodes...)
		// Keep at least two masters: shrinking a two-member etcd cluster
		// transiently requires both members to keep quorum during the
		// membership change, so removal from <3 masters is refused.
		if len(cluster.Masters)-len(p.Nodes) < 2 {
			return fmt.Errorf("%w: removing %d of %d master nodes would break etcd quorum, at least 2 masters must remain",
				ErrInvalidNodesTopology, len(p.Nodes), len(cluster.Masters))
		}
		cluster.Masters = cluster.Masters.Complement(p.Nodes...)
	default:
		return ErrInvalidNodesOperation
	}
	return nil
}

func (p *PatchNodes) makeWorkerCompare(cluster *corev1.Cluster) error {
	// Compare between nodes unfiltered and existed worker nodes in cluster.
	switch p.Operation {
	case NodesOperationAdd:
		// Add nodes to cluster.
		// Check nodes in cluster already.
		// Filter out nodes to be added.
		p.Nodes = p.Nodes.Complement(cluster.Workers...)
		cluster.Workers = append(cluster.Workers, p.Nodes...)
	case NodesOperationRemove:
		// Remove nodes from cluster.
		// Filter out nodes in cluster already.
		// Filter out nodes to be removed.
		p.Nodes = cluster.Workers.Intersect(p.Nodes...)
		cluster.Workers = cluster.Workers.Complement(p.Nodes...)
	default:
		return ErrInvalidNodesOperation
	}
	return nil
}

// MakeOperation Must be called after MakeCompare.
func (p *PatchNodes) MakeOperation(extra component.ExtraMetadata, cluster *corev1.Cluster, operator cluster.Operator) (*corev1.Operation, error) {
	pType, ok := cluster.Labels[common.LabelClusterProviderType]
	if ok {
		switch pType {
		case kubeadm.ProviderKubeadm:
			return p.doMakeOperation(extra, cluster, operator)
		default:
			return nil, errors.New("invalid provider type")
		}
	}
	return p.doMakeOperation(extra, cluster, operator)
}

func (p *PatchNodes) doMakeOperation(extra component.ExtraMetadata, cluster *corev1.Cluster, operator cluster.Operator) (*corev1.Operation, error) {
	switch p.Role {
	case common.NodeRoleMaster:
		return p.makeMasterOperation(extra, cluster, operator)
	case common.NodeRoleWorker:
		return p.makeWorkerOperation(extra, cluster, operator)
	default:
		return nil, ErrInvalidNodesRole
	}
}

func (p *PatchNodes) makeWorkerOperation(extra component.ExtraMetadata, cluster *corev1.Cluster, operator cluster.Operator) (*corev1.Operation, error) {
	// no node need to be operated
	if len(p.Nodes) == 0 {
		return nil, ErrZeroNode
	}

	// make operation for adding worker nodes to cluster
	op := &corev1.Operation{}
	// use pass-through operationID
	op.Name = extra.OperationID
	op.Labels = map[string]string{
		common.LabelClusterName: cluster.Name,
	}
	// pass extra metadata in context
	ctx := component.WithExtraMetadata(context.TODO(), extra)
	if p.Operation == NodesOperationAdd && p.ResolvedArtifactPlan == nil {
		return nil, fmt.Errorf("add node operation requires the cluster package plan")
	}
	if p.ResolvedArtifactPlan != nil {
		ctx = component.WithResolvedArtifactPlan(ctx, p.ResolvedArtifactPlan)
	}
	// nodes to be added or removed
	var stepNodes []corev1.StepNode
	workerIPs := extra.GetWorkerNodeIP()
	workerClusterIPs := extra.GetWorkerNodeClusterIP()
	for _, nodeID := range p.Nodes.GetNodeIDs() {
		stepNode := corev1.StepNode{
			ID:       nodeID,
			IPv4:     workerIPs[nodeID],
			NodeIPv4: workerClusterIPs[nodeID],
			Hostname: extra.GetWorkerHostname(nodeID),
		}
		stepNodes = append(stepNodes, stepNode)
	}

	var action corev1.StepAction
	switch p.Operation {
	case NodesOperationAdd:
		action = corev1.ActionInstall
		op.Labels[common.LabelOperationAction] = corev1.OperationAddNodes

		// container runtime
		steps, err := GetCriStep(ctx, cluster, operator, action, stepNodes)
		if err != nil {
			return nil, err
		}
		op.Steps = append(op.Steps, steps...)

		// k8s-extension
		ext := k8s.Extension{}
		steps, err = ext.InitStepper(cluster).InstallStepsWithContext(ctx, stepNodes)
		if err != nil {
			return nil, err
		}
		op.Steps = append(op.Steps, steps...)

		// kubernetes
		steps, err = getPackageSteps(ctx, cluster, action, stepNodes)
		if err != nil {
			return nil, err
		}
		op.Steps = append(op.Steps, steps...)

		// join node
		gen := k8s.GenNode{}
		err = gen.InitStepper(&extra, cluster, p.Role.String()).MakeInstallSteps(&extra, stepNodes, p.Role.String())
		if err != nil {
			return nil, err
		}
		op.Steps = append(op.Steps, gen.GetSteps(action)...)
	case NodesOperationRemove:
		action = corev1.ActionUninstall
		op.Labels[common.LabelOperationAction] = corev1.OperationRemoveNodes

		// drain node
		gen := k8s.GenNode{}
		err := gen.InitStepper(&extra, cluster, p.Role.String()).MakeUninstallSteps(&extra, stepNodes)
		if err != nil {
			return nil, err
		}
		op.Steps = append(op.Steps, gen.GetSteps(action)...)

		// kubernetes
		steps, err := getPackageSteps(ctx, cluster, action, stepNodes)
		if err != nil {
			return nil, err
		}
		op.Steps = append(op.Steps, steps...)

		// k8s-extension
		ext := k8s.Extension{}
		steps, err = ext.InitStepper(cluster).UninstallSteps(stepNodes)
		if err != nil {
			return nil, err
		}
		op.Steps = append(op.Steps, steps...)

		// container runtime
		steps, err = GetCriStep(ctx, cluster, operator, action, stepNodes)
		if err != nil {
			return nil, err
		}
		op.Steps = append(op.Steps, steps...)
	default:
		return nil, ErrInvalidNodesOperation
	}

	return op, nil
}

func (p *PatchNodes) makeMasterOperation(extra component.ExtraMetadata, cluster *corev1.Cluster, operator cluster.Operator) (*corev1.Operation, error) {
	// no node need to be operated
	if len(p.Nodes) == 0 {
		return nil, ErrZeroNode
	}

	op := &corev1.Operation{}
	// use pass-through operationID
	op.Name = extra.OperationID
	op.Labels = map[string]string{
		common.LabelClusterName: cluster.Name,
	}
	// pass extra metadata in context
	ctx := component.WithExtraMetadata(context.TODO(), extra)
	if p.Operation == NodesOperationAdd && p.ResolvedArtifactPlan == nil {
		return nil, fmt.Errorf("add node operation requires the cluster package plan")
	}
	if p.ResolvedArtifactPlan != nil {
		ctx = component.WithResolvedArtifactPlan(ctx, p.ResolvedArtifactPlan)
	}
	// nodes to be added or removed
	var stepNodes []corev1.StepNode
	masterIPs := extra.GetMasterNodeIP()
	masterClusterIPs := extra.GetMasterNodeClusterIP()
	for _, nodeID := range p.Nodes.GetNodeIDs() {
		stepNode := corev1.StepNode{
			ID:       nodeID,
			IPv4:     masterIPs[nodeID],
			NodeIPv4: masterClusterIPs[nodeID],
			Hostname: extra.GetMasterHostname(nodeID),
		}
		stepNodes = append(stepNodes, stepNode)
	}

	var action corev1.StepAction
	switch p.Operation {
	case NodesOperationAdd:
		action = corev1.ActionInstall
		op.Labels[common.LabelOperationAction] = corev1.OperationAddNodes

		// container runtime
		steps, err := GetCriStep(ctx, cluster, operator, action, stepNodes)
		if err != nil {
			return nil, err
		}
		op.Steps = append(op.Steps, steps...)

		// k8s-extension
		ext := k8s.Extension{}
		steps, err = ext.InitStepper(cluster).InstallStepsWithContext(ctx, stepNodes)
		if err != nil {
			return nil, err
		}
		op.Steps = append(op.Steps, steps...)

		// kubernetes
		steps, err = getPackageSteps(ctx, cluster, action, stepNodes)
		if err != nil {
			return nil, err
		}
		op.Steps = append(op.Steps, steps...)

		// join control-plane node (kubeadm issues the etcd member add itself)
		gen := k8s.GenNode{}
		err = gen.InitStepper(&extra, cluster, p.Role.String()).MakeInstallSteps(&extra, stepNodes, p.Role.String())
		if err != nil {
			return nil, err
		}
		op.Steps = append(op.Steps, gen.GetSteps(action)...)
	case NodesOperationRemove:
		action = corev1.ActionUninstall
		op.Labels[common.LabelOperationAction] = corev1.OperationRemoveNodes

		// etcd member remove, drain, kubeadm reset and local cleanup
		gen := k8s.GenNode{}
		err := gen.InitStepper(&extra, cluster, p.Role.String()).MakeUninstallSteps(&extra, stepNodes)
		if err != nil {
			return nil, err
		}
		op.Steps = append(op.Steps, gen.GetSteps(action)...)

		// kubernetes
		steps, err := getPackageSteps(ctx, cluster, action, stepNodes)
		if err != nil {
			return nil, err
		}
		op.Steps = append(op.Steps, steps...)

		// k8s-extension
		ext := k8s.Extension{}
		steps, err = ext.InitStepper(cluster).UninstallSteps(stepNodes)
		if err != nil {
			return nil, err
		}
		op.Steps = append(op.Steps, steps...)

		// container runtime
		steps, err = GetCriStep(ctx, cluster, operator, action, stepNodes)
		if err != nil {
			return nil, err
		}
		op.Steps = append(op.Steps, steps...)
	default:
		return nil, ErrInvalidNodesOperation
	}

	return op, nil
}

func getPackageSteps(
	ctx context.Context,
	clu *corev1.Cluster,
	action corev1.StepAction,
	pNodes []corev1.StepNode,
) ([]corev1.Step, error) {
	pack := &k8s.Package{}
	pack = pack.InitStepper(clu)
	if action == corev1.ActionInstall {
		resolved, err := componentcommon.RequireResolvedComponent(component.GetResolvedArtifactPlan(ctx), "k8s", "k8s", pack.Version)
		if err != nil {
			return nil, err
		}
		pack.Arch = resolved.Arch
		pack.Transport = resolved.Transport
		pack.Contents = resolved.Contents
	} else if resolved, ok := componentcommon.FindResolvedComponent(component.GetResolvedArtifactPlan(ctx), "k8s", "k8s", pack.Version); ok {
		pack.Arch = resolved.Arch
		pack.Transport = resolved.Transport
		pack.Contents = resolved.Contents
	}

	switch action {
	case corev1.ActionInstall:
		return pack.InstallSteps(pNodes)
	case corev1.ActionUninstall:
		return pack.UninstallSteps(pNodes)
	}

	return nil, fmt.Errorf("packageSteps does not support action: %s", action)
}
