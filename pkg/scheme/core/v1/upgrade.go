package v1

import "k8s.io/apimachinery/pkg/runtime"

// UpgradeStatus is the server-owned reservation. PackagePlan remains the last
// fully installed plan until every node has passed final verification.
type UpgradeStatus struct {
	OperationName         string                `json:"operationName"`
	OperationUID          string                `json:"operationUID,omitempty"`
	RetryResourceVersion  string                `json:"retryResourceVersion,omitempty"`
	RetryGeneration       int64                 `json:"retryGeneration"`
	SourceVersion         string                `json:"sourceVersion"`
	TargetVersion         string                `json:"targetVersion"`
	BasePlanDigest        string                `json:"basePlanDigest"`
	TargetPlan            *runtime.RawExtension `json:"targetPlan"`
	InputDigest           string                `json:"inputDigest"`
	StepsDigest           string                `json:"stepsDigest"`
	Format                string                `json:"format"`
	Timeout               string                `json:"timeout"`
	Sponsor               string                `json:"sponsor"`
	SingleNodeMaintenance bool                  `json:"singleNodeMaintenance"`
	Stage                 string                `json:"stage"`
	LastError             string                `json:"lastError,omitempty"`
	Nodes                 []UpgradeNodeStatus   `json:"nodes"`
}

type UpgradeNodeStatus struct {
	UID                     string `json:"uid"`
	Hostname                string `json:"hostname"`
	Master                  bool   `json:"master"`
	KubernetesUID           string `json:"kubernetesUID,omitempty"`
	OriginallyUnschedulable bool   `json:"originallyUnschedulable"`
	MaintenanceOwner        string `json:"maintenanceOwner,omitempty"`
	KubeletVersion          string `json:"kubeletVersion,omitempty"`
	APIVersion              string `json:"apiVersion,omitempty"`
	Ready                   bool   `json:"ready"`
	Step                    string `json:"step,omitempty"`
	Recovery                string `json:"recovery,omitempty"`
	LastError               string `json:"lastError,omitempty"`
}
