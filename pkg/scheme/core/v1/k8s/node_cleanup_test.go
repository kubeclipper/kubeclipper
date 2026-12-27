package k8s

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/utils/cmdutil"
)

func TestNodeRemovalCleansOnlyLeavingNodeCNIState(t *testing.T) {
	listener := availableMasterListener(t)
	defer func() { _ = (*listener).Close() }()
	for _, role := range []string{NodeRoleMaster, NodeRoleWorker} {
		t.Run(role, func(t *testing.T) {
			metadata := masterStepFixtureMetadata()
			cluster := masterStepFixtureCluster()
			leaving := v1.StepNode{ID: "joining", IPv4: "127.0.0.1", NodeIPv4: "127.0.0.1", Hostname: "joining"}
			if role == NodeRoleWorker {
				leaving = v1.StepNode{ID: "worker-1", IPv4: "192.0.2.10", NodeIPv4: "192.0.2.10", Hostname: "worker-1"}
			}
			generator := (&GenNode{}).InitStepper(metadata, cluster, role)
			if err := generator.MakeUninstallSteps(metadata, []v1.StepNode{leaving}); err != nil {
				t.Fatal(err)
			}
			steps := generator.GetSteps(v1.ActionUninstall)
			for name, paths := range map[string][]string{"cleanCNIConfig": {CniDefaultConfigDir}, "removeCNIData": {"/var/lib/cni", "/var/lib/calico"}} {
				step := findStep(t, steps, name)
				if len(step.Nodes) != 1 || step.Nodes[0].ID != leaving.ID {
					t.Fatalf("%s targets surviving nodes: %v", name, step.Nodes)
				}
				if step.ErrIgnore {
					t.Fatalf("%s must expose a cleanup failure before node reuse", name)
				}
				expected := append([]string{"rm", "-rf"}, paths...)
				if len(step.Commands) != 1 || !reflect.DeepEqual(step.Commands[0].ShellCommand, expected) {
					t.Fatalf("%s must remove stale CNI configuration and identity state", name)
				}
			}
		})
	}
}

func TestClusterAndNodeCleanupNeverRecursivelyRemoveMountedCalicoRuntime(t *testing.T) {
	listener := availableMasterListener(t)
	defer func() { _ = (*listener).Close() }()
	metadata := masterStepFixtureMetadata()
	cluster := masterStepFixtureCluster()
	node := (&GenNode{}).InitStepper(metadata, cluster, NodeRoleWorker)
	if err := node.MakeUninstallSteps(metadata, []v1.StepNode{{ID: "worker-1", IPv4: "192.0.2.10", Hostname: "worker-1"}}); err != nil {
		t.Fatal(err)
	}
	full, err := Clear(cluster, metadata)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range append(node.GetSteps(v1.ActionUninstall), full...) {
		for _, cmd := range step.Commands {
			for _, arg := range cmd.ShellCommand {
				if arg == "/var/run/calico" {
					t.Fatalf("%s recursively removes a runtime directory containing host cgroup mounts", step.Name)
				}
			}
		}
	}
}

func TestClusterCleanupReportsDirectoryFailures(t *testing.T) {
	metadata := masterStepFixtureMetadata()
	steps, err := Clear(masterStepFixtureCluster(), metadata)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"clearDatabase", "removeKubeletDataDir", "cleanCNIConfig", "removeCNIData", "removeKubernetesConfig"} {
		step := findStep(t, steps, name)
		if step.ErrIgnore || step.RetryTimes < 1 {
			t.Errorf("%s must report failures and remain retryable", name)
		}
	}
	if !findStep(t, steps, "removeDockershimDataDir").ErrIgnore {
		t.Error("optional dockershim cleanup became mandatory")
	}
	config := findStep(t, steps, "removeKubernetesConfig")
	if len(config.Nodes) != len(metadata.GetAllNodes()) {
		t.Fatalf("Kubernetes config cleanup targets %v, want all cluster nodes", config.Nodes)
	}
	for i, node := range metadata.GetAllNodes() {
		if config.Nodes[i].ID != node.ID {
			t.Errorf("config cleanup target %d is %s, want %s", i, config.Nodes[i].ID, node.ID)
		}
	}
	if !reflect.DeepEqual(config.Commands[0].ShellCommand, []string{"rm", "-rf", K8SDefaultConfigDir}) {
		t.Fatalf("unexpected config cleanup: %v", config.Commands)
	}
}

func TestClusterCleanupRetryRemovesData(t *testing.T) {
	cluster := masterStepFixtureCluster()
	cluster.Etcd.DataDir = filepath.Join(t.TempDir(), "etcd data")
	if err := os.Mkdir(cluster.Etcd.DataDir, 0700); err != nil {
		t.Fatal(err)
	}
	steps, err := Clear(cluster, masterStepFixtureMetadata())
	if err != nil {
		t.Fatal(err)
	}
	step := findStep(t, steps, "clearDatabase")
	if step.ErrIgnore || step.RetryTimes != 1 {
		t.Fatalf("unexpected cleanup policy: ignore=%v, retries=%d", step.ErrIgnore, step.RetryTimes)
	}
	command := step.Commands[0].ShellCommand
	if !reflect.DeepEqual(command, []string{"rm", "-rf", cluster.Etcd.DataDir}) {
		t.Fatalf("unexpected removal command: %q", command)
	}
	bin := t.TempDir()
	realRemove, err := exec.LookPath("rm")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("REAL_RM", realRemove)
	writeRecoveryCommand(t, bin, "rm", "exit 13")
	ctx := context.Background()
	if _, err := cmdutil.RunCmdWithContext(ctx, false, command[0], command[1:]...); err == nil {
		t.Fatal("injected removal failure was lost")
	}
	if _, err := os.Stat(cluster.Etcd.DataDir); err != nil {
		t.Fatalf("directory did not survive injected failure: %v", err)
	}
	writeRecoveryCommand(t, bin, "rm", `exec "$REAL_RM" "$@"`)
	for range 2 {
		if _, err := cmdutil.RunCmdWithContext(ctx, false, command[0], command[1:]...); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(cluster.Etcd.DataDir); !os.IsNotExist(err) {
		t.Fatalf("cleanup did not converge: %v", err)
	}
}
