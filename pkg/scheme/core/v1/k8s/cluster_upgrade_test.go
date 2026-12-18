package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/kubeclipper/kubeclipper/pkg/component"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

func TestKubeadmUpgradeConfigurationRenderedWhenRequested(t *testing.T) {
	config := &KubeadmConfig{ClusterConfigAPIVersion: "v1beta4"}
	output := &bytes.Buffer{}
	if err := config.renderTo(output); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "kind: UpgradeConfiguration") {
		t.Fatal("non-upgrade kubeadm config unexpectedly includes UpgradeConfiguration")
	}

	config.IncludeUpgradeConfiguration = true
	output.Reset()
	if err := config.renderTo(output); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "apiVersion: kubeadm.k8s.io/v1beta4\nkind: UpgradeConfiguration\napply: {}") {
		t.Fatalf("upgrade config lacks a valid UpgradeConfiguration document:\n%s", output.String())
	}
}

func TestUpgradeStepsPropagateCommandFailures(t *testing.T) {
	metadata := component.ExtraMetadata{
		Masters:       component.NodeList{{ID: "master-id", Hostname: "master"}},
		Workers:       component.NodeList{{ID: "worker-id", Hostname: "worker"}},
		ImageRegistry: "registry.example:5000",
		ClusterName:   "test-cluster",
		KubeVersion:   "v1.37.0",
	}
	cluster := &v1.Cluster{}
	cluster.ContainerRuntime.Type = "containerd"
	stepper := &Upgrade{Version: "v1.37.0"}
	stepper.InitStepper(&metadata, cluster)
	if err := stepper.InitSteps(component.WithExtraMetadata(context.Background(), metadata)); err != nil {
		t.Fatal(err)
	}
	if !stepper.Kubeadm.IncludeUpgradeConfiguration {
		t.Fatal("upgrade plan does not request the kubeadm UpgradeConfiguration document")
	}
	kubeadmSteps, err := stepper.Kubeadm.InstallSteps([]v1.StepNode{{ID: "master-id"}})
	if err != nil {
		t.Fatal(err)
	}
	var agentConfig KubeadmConfig
	if err := json.Unmarshal(kubeadmSteps[0].Commands[0].Template.Data, &agentConfig); err != nil {
		t.Fatal(err)
	}
	if !agentConfig.IncludeUpgradeConfiguration {
		t.Fatal("serialized Agent template command lost the UpgradeConfiguration flag")
	}

	var controlVerify, controlPlane, drain, workerUpgrade, verify *v1.Step
	steps := stepper.GetInstallSteps()
	for index := range steps {
		step := &steps[index]
		switch step.Name {
		case "VerifyUpgrade-master":
			controlVerify = step
		case "UpgradeControlPlane-master":
			controlPlane = step
		case "DrainNode-worker":
			drain = step
		case "UpgradeWorker-worker":
			workerUpgrade = step
		case "VerifyUpgrade-worker":
			verify = step
		}
	}
	if controlVerify == nil || controlPlane == nil || drain == nil || workerUpgrade == nil || verify == nil {
		t.Fatalf("upgrade plan is missing an expected step: %#v", steps)
	}

	// The API can reach the target before kubeadm replaces the other static Pods.
	for _, stale := range []string{"kube-scheduler", "kube-controller-manager", "none"} {
		fixture := `kubectl() {
  case "$*" in
    *--raw=/version*) echo '{"gitVersion":"v1.37.0"}' ;;
    *status.nodeInfo.kubeletVersion*) echo v1.37.0 ;;
    *containerStatuses*)
      if [[ "$*" == *"$stale-master"* ]]; then echo registry:5000/image:v1.36.4; else echo registry:5000/image:v1.37.0; fi ;;
  esac
}
sleep() { :; }
kubeadm() { echo applied; }
stale=` + stale + "\n"
		run := func(step *v1.Step) ([]byte, error) {
			return exec.Command("/bin/bash", "-euo", "pipefail", "-c", fixture+step.Commands[0].ShellCommand[4]).CombinedOutput()
		}
		out, err := run(controlPlane)
		if err != nil || bytes.Contains(out, []byte("applied")) != (stale != "none") {
			t.Errorf("retry with stale %s: %s %v", stale, out, err)
		}
		if out, err := run(controlVerify); (err == nil) != (stale == "none") {
			t.Errorf("verification with stale %s: %s %v", stale, out, err)
		}
	}

	controlCommand := strings.Join(controlPlane.Commands[0].ShellCommand, " ") + strings.Join(controlVerify.Commands[0].ShellCommand, " ")
	for _, expected := range []string{
		"set -euo pipefail",
		"kubeadm upgrade apply v1.37.0 -y --ignore-preflight-errors all --config /tmp/.k8s/kubeadm.yaml",
		"https://$local_ip:6443",
		"get --raw=/readyz --request-timeout=3s",
		"kubectl wait --for=condition=Ready \"node/$node\" --timeout=3s",
		"kubectl wait --for=condition=Ready \"pod/kube-apiserver-$node\" -n kube-system --timeout=3s",
		"ready_deadline=$((SECONDS + 240))",
		"ready_samples < 7",
		"ready_samples=0",
		"control plane API did not remain ready for 30 seconds",
	} {
		if !strings.Contains(controlCommand, expected) {
			t.Errorf("control-plane command %q does not contain %q", controlCommand, expected)
		}
	}
	if strings.Contains(controlCommand, "upgrade apply v1.37.0 -f") {
		t.Errorf("control-plane command still combines --force with --config: %q", controlCommand)
	}
	if controlPlane.Timeout.Duration < 15*time.Minute {
		t.Errorf("control-plane step timeout = %s, want at least 15m for the stable readiness gate", controlPlane.Timeout.Duration)
	}
	if drain.ErrIgnore {
		t.Error("worker drain failure must fail the upgrade operation")
	}
	if drain.Timeout.Duration < 5*time.Minute {
		t.Errorf("worker drain timeout = %s, want at least 5m to honor pod disruption budgets", drain.Timeout.Duration)
	}
	if !strings.Contains(strings.Join(drain.Commands[0].ShellCommand, " "), "--timeout=5m") {
		t.Error("worker drain command lacks an explicit PDB wait timeout")
	}
	if verify.ErrIgnore {
		t.Error("worker verify failure must fail the upgrade operation")
	}
	if verify.Timeout.Duration < 5*time.Minute {
		t.Errorf("worker readiness timeout = %s, want at least 5m", verify.Timeout.Duration)
	}
	verifyCommand := strings.Join(verify.Commands[0].ShellCommand, " ")
	if !strings.Contains(verifyCommand, "kubectl wait --for=condition=Ready") || !strings.Contains(verifyCommand, "status.nodeInfo.kubeletVersion") {
		t.Errorf("worker verify step must wait for the node to become Ready: %q", verifyCommand)
	}
	workerCommand := strings.Join(workerUpgrade.Commands[0].ShellCommand, " ")
	if !strings.Contains(workerCommand, "-euo pipefail") {
		t.Errorf("worker upgrade command does not fail fast: %q", workerCommand)
	}
}

func TestSingleNodeUpgradeMaintenance(t *testing.T) {
	metadata := component.ExtraMetadata{Masters: component.NodeList{{ID: "master-id", Hostname: "master"}}, KubeVersion: "v1.37.0"}
	cluster := &v1.Cluster{}
	cluster.KubernetesVersion = "v1.36.4"
	stepper := &Upgrade{SingleNodeMaintenance: true}
	stepper.InitStepper(&metadata, cluster)
	if err := stepper.InitSteps(component.WithExtraMetadata(context.Background(), metadata)); err != nil {
		t.Fatal(err)
	}
	steps := stepper.GetInstallSteps()
	if steps[0].Name != "UpgradePreflight" {
		t.Fatal("preflight must precede changing binaries")
	}
	found := false
	for _, step := range steps {
		if step.Name != "UpgradeControlPlane-master" {
			continue
		}
		found = true
		data, _ := json.Marshal(steps)
		command := string(data)
		for _, want := range []string{"--disable-eviction", "status.nodeInfo.kubeletVersion", "/version"} {
			if !strings.Contains(command, want) {
				t.Errorf("missing %s", want)
			}
		}
	}
	if !found {
		t.Fatal("control plane step missing")
	}
	metadata.Workers = component.NodeList{{ID: "worker-id"}}
	other := &Upgrade{SingleNodeMaintenance: true}
	other.InitStepper(&metadata, cluster)
	if err := other.InitSteps(component.WithExtraMetadata(context.Background(), metadata)); err == nil {
		t.Fatal("maintenance must reject multiple nodes")
	}
}

func TestUpgradeIsolation(t *testing.T) {
	m := component.ExtraMetadata{Masters: component.NodeList{{ID: "m", Hostname: "master"}}, Workers: component.NodeList{{ID: "w", Hostname: "worker"}}, KubeVersion: "v1.37.0"}
	u := &Upgrade{}
	u.InitStepper(&m, &v1.Cluster{})
	if err := u.InitSteps(component.WithExtraMetadata(context.Background(), m)); err != nil {
		t.Fatal(err)
	}
	installs := 0
	for _, step := range u.GetInstallSteps() {
		b, _ := json.Marshal(step)
		if strings.Contains(string(b), "kubectl uncordon") {
			t.Error("unconditional shell uncordon")
		}
		if step.Name == "DownloadUpgradePackage" && (!bytes.Contains(step.Commands[0].CustomCommand, []byte("prepareOnly")) || len(step.BeforeRunCommands) > 0) {
			t.Error("bulk download changes node files")
		}
		if strings.HasPrefix(step.Name, "InstallUpgradePackage-") {
			installs++
			if len(step.Nodes) != 1 {
				t.Error("parallel installation")
			}
		}
	}
	if installs != 2 {
		t.Fatalf("got %d isolated installs", installs)
	}
}
