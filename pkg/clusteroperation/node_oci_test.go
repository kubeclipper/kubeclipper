package clusteroperation

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/golang/mock/gomock"

	mock "github.com/kubeclipper/kubeclipper/pkg/models/cluster/mock"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/k8s"

	"github.com/kubeclipper/kubeclipper/pkg/component"
	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

func TestGetPackageStepsUsesResolvedArtifact(t *testing.T) {
	plan := &deliveryapis.ResolvedArtifactPlan{Components: []deliveryapis.ResolvedComponent{{
		Kind: "k8s", Name: "k8s", Version: "v1.36.1",
		Transport: deliveryapis.TransportRef{Type: "oci", Ref: "registry/pkg", Digest: "sha256:test"},
	}}}
	cluster := &corev1.Cluster{KubernetesVersion: "v1.36.1"}
	ctx := component.WithResolvedArtifactPlan(context.Background(), plan)
	steps, err := getPackageSteps(ctx, cluster, corev1.ActionInstall, []corev1.StepNode{{ID: "node"}})
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(steps[0].Commands[0].CustomCommand, &decoded); err != nil {
		t.Fatal(err)
	}
	transport, ok := decoded["transport"].(map[string]any)
	if !ok {
		t.Fatalf("runtime payload has no transport: %#v", decoded)
	}
	if transport["type"] != "oci" {
		t.Fatalf("resolved transport type = %v, want oci", transport["type"])
	}
}

func TestPatchNodesPreservesResolvedArtifactPlan(t *testing.T) {
	plan := &deliveryapis.ResolvedArtifactPlan{
		KubernetesVersion: "v1.36.1",
		Arch:              "amd64",
		Components: []deliveryapis.ResolvedComponent{{
			Kind: "k8s", Name: "k8s", Version: "v1.36.1",
			Transport: deliveryapis.TransportRef{Type: deliveryapis.TransportOCI, Ref: "registry/pkg", Digest: "sha256:test"},
		}},
	}
	payload, err := json.Marshal(&PatchNodes{Operation: NodesOperationAdd, ResolvedArtifactPlan: plan})
	if err != nil {
		t.Fatal(err)
	}
	var decoded PatchNodes
	if err = json.Unmarshal(payload, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.ResolvedArtifactPlan == nil || decoded.ResolvedArtifactPlan.Components[0].Transport.Digest != "sha256:test" {
		t.Fatalf("decoded package plan = %#v", decoded.ResolvedArtifactPlan)
	}
}

func TestAddNodeUsesCommittedUpgradeDigests(t *testing.T) {
	c := &corev1.Cluster{KubernetesVersion: "v1.37.0", ImageRegistry: "images"}
	c.ContainerRuntime.Type = corev1.CRIContainerd
	c.ContainerRuntime.Version = "2.1.0"
	plan := &deliveryapis.ResolvedArtifactPlan{KubernetesVersion: c.KubernetesVersion, Arch: "amd64"}
	for _, item := range []struct{ kind, name, version, digest string }{
		{"cri", "containerd", "2.1.0", "sha256:original-runtime"},
		{"k8s-extension", "k8s-extension", "v1", "sha256:original-extension"},
		{"k8s", "k8s", "v1.37.0", "sha256:target-kubernetes"},
	} {
		plan.Components = append(plan.Components, deliveryapis.ResolvedComponent{Slot: item.kind, Kind: item.kind, Name: item.name, Version: item.version, Arch: "amd64", Transport: deliveryapis.TransportRef{Type: "oci", Ref: "registry/" + item.name, Digest: item.digest}})
	}
	var err error
	c.Status.PackagePlan, err = deliveryapis.EncodeResolvedArtifactPlan(plan)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := deliveryapis.DecodeResolvedArtifactPlan(c.Status.PackagePlan)
	if err != nil {
		t.Fatal(err)
	}
	ctx := component.WithResolvedArtifactPlan(component.WithExtraMetadata(context.Background(), component.ExtraMetadata{KubeVersion: c.KubernetesVersion, ImageRegistry: "private.example"}), decoded)
	nodes := []corev1.StepNode{{ID: "new-worker"}}
	store := mock.NewMockOperator(gomock.NewController(t))
	store.EXPECT().GetRegistry(gomock.Any(), "images").Return(&corev1.Registry{RegistrySpec: corev1.RegistrySpec{Host: "private.example", Scheme: "https"}}, nil)
	runtimeSteps, err := GetCriStep(ctx, c, store, corev1.ActionInstall, nodes)
	if err != nil {
		t.Fatal(err)
	}
	ext := &k8s.Extension{}
	extSteps, err := ext.InitStepper(c).InstallStepsWithContext(ctx, nodes)
	if err != nil {
		t.Fatal(err)
	}
	packageSteps, err := getPackageSteps(ctx, c, corev1.ActionInstall, nodes)
	if err != nil {
		t.Fatal(err)
	}
	for i, steps := range [][]corev1.Step{runtimeSteps, extSteps, packageSteps} {
		if !bytes.Contains(steps[0].Commands[0].CustomCommand, []byte(plan.Components[i].Transport.Digest)) {
			t.Fatalf("wrong digest for %s", steps[0].Name)
		}
	}
}
