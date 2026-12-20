package v1

import (
	"errors"
	"testing"

	delivery "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

func TestCompleteClusterComponentVersions(t *testing.T) {
	plan := &delivery.ResolvedArtifactPlan{Components: []delivery.ResolvedComponent{
		{Slot: "cri", Name: "containerd", Version: "2.1.0"},
		{Slot: "cni", Name: "calico", Version: "v3.31.5"},
	}}
	t.Run("use the selected versions for explicitly named components", func(t *testing.T) {
		cluster := &corev1.Cluster{
			ContainerRuntime: corev1.ContainerRuntime{Type: "containerd"},
			CNI:              corev1.CNI{Type: "calico"},
		}
		if err := completeClusterComponentVersions(cluster, plan); err != nil {
			t.Fatal(err)
		}
		if cluster.ContainerRuntime.Version != "2.1.0" || cluster.CNI.Version != "v3.31.5" {
			t.Fatalf("containerd=%q Calico=%q", cluster.ContainerRuntime.Version, cluster.CNI.Version)
		}
	})
	t.Run("do not substitute another component for a requested name", func(t *testing.T) {
		cluster := &corev1.Cluster{
			ContainerRuntime: corev1.ContainerRuntime{Type: "containerd", Version: "2.1.0"},
			CNI:              corev1.CNI{Type: "another-cni"},
		}
		var resolverErr *delivery.ResolverError
		if err := completeClusterComponentVersions(cluster, plan); !errors.As(err, &resolverErr) ||
			resolverErr.Code != delivery.ErrUnsupportedComponentChoice {
			t.Fatalf("expected an unsupported component choice, got %v", err)
		}
		if cluster.CNI.Version != "" {
			t.Fatalf("unexpected version %q for a different CNI", cluster.CNI.Version)
		}
	})
}
