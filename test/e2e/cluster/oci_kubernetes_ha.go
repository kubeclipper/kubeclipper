package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	kubev1 "k8s.io/api/core/v1"
	errors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	agentoperation "github.com/kubeclipper/kubeclipper/pkg/agent/operationv2"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

const ociKubernetesEtcdctl = `id=$(sudo -n crictl ps -q --name '^etcd$') && test -n "$id" && sudo -n crictl exec "$id" etcdctl --endpoints=https://127.0.0.1:2379 --cacert=/etc/kubernetes/pki/etcd/ca.crt --cert=/etc/kubernetes/pki/etcd/healthcheck-client.crt --key=/etc/kubernetes/pki/etcd/healthcheck-client.key --command-timeout=8s -w json `

func checkOCIControlPlaneInstall(ctx context.Context, client *kc.Client, install *operations.Operation,
	masters []string, nodes map[string]corev1.Node) {
	ginkgo.By("Checking the first control-plane init and both subsequent control-plane joins in the real Tasks")
	expected := map[string][]types.UID{
		"initControlPlane":       {nodes[masters[0]].UID},
		"renderMasterJoinConfig": {nodes[masters[1]].UID, nodes[masters[2]].UID},
		"joinNode":               {nodes[masters[1]].UID, nodes[masters[2]].UID},
	}
	tasks, err := client.ListOperationTasks(ctx, string(install.UID))
	Expect(err).NotTo(HaveOccurred())
	var order []string
	for _, step := range install.Spec.Steps {
		if step.Executor != agentoperation.CommandStepExecutorName {
			continue
		}
		var command agentoperation.CommandStepPayload
		Expect(json.Unmarshal(step.Payload.Raw, &command)).To(Succeed())
		name := command.Step.Name
		Expect(name).NotTo(Equal("renderWorkerJoinConfig"))
		ids, wanted := expected[name]
		if !wanted {
			continue
		}
		order = append(order, name)
		var actual []types.UID
		for _, task := range tasks.Items {
			if task.Spec.StepID == step.ID && task.Status.Phase == operations.TaskSucceeded {
				actual = append(actual, task.Spec.NodeRef.UID)
			}
		}
		Expect(actual).To(ConsistOf(ids), "successful Tasks for %s", name)
	}
	Expect(order).To(Equal([]string{"initControlPlane", "renderMasterJoinConfig", "joinNode"}))
}

func checkOCIKubernetesHA(ctx context.Context, _ *kc.Client, kube *kubernetes.Clientset, config *rest.Config,
	target *corev1.Cluster, agents map[string]corev1.Node, probe ociWorkload, _ func(func())) {
	hosts := strings.Fields(os.Getenv("KC_E2E_KUBERNETES_HA_SSH"))
	masters := target.Masters.GetNodeIDs()
	clients := make([]*kubernetes.Clientset, len(masters))
	for i, id := range masters {
		agent := agents[id]
		Expect(runOCIHostCommand(ctx, hosts[i], "hostname")).To(Equal(agent.Status.NodeInfo.Hostname))
		ip := agent.Status.NodeIpv4DefaultIP
		Expect(net.ParseIP(ip).To4()).NotTo(BeNil())
		direct := rest.CopyConfig(config)
		direct.Host = "https://" + net.JoinHostPort(ip, "6443")
		direct.ServerName = ""
		direct.Timeout = 8 * time.Second
		client, err := kubernetes.NewForConfig(direct)
		Expect(err).NotTo(HaveOccurred())
		clients[i] = client
		body, err := client.CoreV1().RESTClient().Get().AbsPath("/readyz").DoRaw(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(string(body))).To(Equal("ok"))
	}

	query := func(index int, command string) ([]byte, error) {
		call, done := context.WithTimeout(ctx, 15*time.Second)
		defer done()
		return exec.CommandContext(call, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=7", "--", hosts[index], command).CombinedOutput()
	}
	const containers = "sudo -n crictl ps -q --name '^(etcd|kube-apiserver)$'"
	readQuorum := func(indices []int) ([]uint64, uint64, error) {
		ids := make([]uint64, len(masters))
		var leader, cluster uint64
		for _, i := range indices {
			health, err := query(i, ociKubernetesEtcdctl+"endpoint health")
			if err != nil {
				return nil, 0, fmt.Errorf("Kubernetes etcd health on %s: %w: %s", hosts[i], err, health)
			}
			wire, err := query(i, ociKubernetesEtcdctl+"endpoint status")
			if err != nil {
				return nil, 0, fmt.Errorf("Kubernetes etcd status on %s: %w: %s", hosts[i], err, wire)
			}
			var response []ociEtcdEndpoint
			if err := json.Unmarshal(wire, &response); err != nil {
				return nil, 0, err
			}
			if len(response) != 1 {
				return nil, 0, fmt.Errorf("expected one local etcd status on %s", hosts[i])
			}
			status := response[0].Status
			if status.Leader == 0 || status.Header.ClusterID == 0 || status.Header.MemberID == 0 ||
				(leader != 0 && leader != status.Leader) || (cluster != 0 && cluster != status.Header.ClusterID) ||
				slices.Contains(ids, status.Header.MemberID) {
				return nil, 0, fmt.Errorf("etcd leader or member identity is inconsistent on %s", hosts[i])
			}
			leader, cluster, ids[i] = status.Leader, status.Header.ClusterID, status.Header.MemberID
			fmt.Fprintf(ginkgo.GinkgoWriter, "kubernetesEtcd=%s health=%s status=%s\n", hosts[i], strings.TrimSpace(string(health)), strings.TrimSpace(string(wire)))
		}
		if !slices.Contains(ids, leader) {
			return nil, 0, fmt.Errorf("healthy member set does not contain leader %d", leader)
		}
		return ids, leader, nil
	}
	all := []int{0, 1, 2}
	var original []uint64
	var leader uint64
	Eventually(func() error {
		var err error
		original, leader, err = readQuorum(all)
		return err
	}, 2*time.Minute, 2*time.Second).Should(Succeed())
	memberList, err := query(0, ociKubernetesEtcdctl+"member list")
	Expect(err).NotTo(HaveOccurred(), "%s", memberList)
	var roster struct {
		Members []struct {
			ID uint64 `json:"ID"`
		} `json:"members"`
	}
	Expect(json.Unmarshal(memberList, &roster)).To(Succeed())
	var ids []uint64
	for _, member := range roster.Members {
		ids = append(ids, member.ID)
	}
	Expect(ids).To(ConsistOf(original))
	down := slices.Index(original, leader)
	Expect(down).To(BeNumerically(">=", 0))
	survivors := []int{(down + 1) % 3, (down + 2) % 3}
	name := "oci-kube-ha-" + string(uuid.NewUUID())[:12]

	func() {
		ginkgo.By("Pausing the leader's actual static etcd and API server Pods")
		dir := "/run/" + name
		const manifests = "/etc/kubernetes/manifests"
		restore := fmt.Sprintf("if test -d %s; then for name in etcd.yaml kube-apiserver.yaml; do if test -f %s/$name; then mv -- %s/$name %s/$name; fi; done; rmdir %s; fi",
			dir, dir, dir, manifests, dir)
		restore = "'" + restore + "'"
		runOCIHostCommand(ctx, hosts[down], "sudo -n mkdir -m 0700 "+dir)
		runOCIHostCommand(ctx, hosts[down], "sudo -n systemd-run --quiet --unit="+name+" --on-active=6m /bin/sh -ec "+restore)
		defer runOCIHostCommand(context.Background(), hosts[down],
			"sudo -n sh -ec "+restore+" && sudo -n systemctl stop "+name+".timer")
		runOCIHostCommand(ctx, hosts[down], "sudo -n mv -- "+manifests+"/etcd.yaml "+manifests+"/kube-apiserver.yaml "+dir+"/")
		Eventually(func() (string, error) {
			output, err := query(down, containers)
			return strings.TrimSpace(string(output)), err
		}, 90*time.Second, 2*time.Second).Should(BeEmpty())
		Eventually(func() error {
			current, nextLeader, err := readQuorum(survivors)
			if err != nil {
				return err
			}
			if current[survivors[0]] != original[survivors[0]] || current[survivors[1]] != original[survivors[1]] || nextLeader == leader {
				return fmt.Errorf("survivors did not elect a new leader without changing membership")
			}
			return nil
		}, 90*time.Second, time.Second).Should(Succeed())

		ginkgo.By("Committing a new Kubernetes object through one surviving API and reading it through the other")
		writer := clients[survivors[0]].CoreV1().ConfigMaps(probe.namespace)
		Eventually(func() error {
			current, err := writer.Get(ctx, name, metav1.GetOptions{})
			if errors.IsNotFound(err) {
				current, err = writer.Create(ctx, &kubev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: name},
					Data:       map[string]string{"value": "written-during-outage"},
				}, metav1.CreateOptions{})
			}
			if err != nil {
				return err
			}
			if current.UID == "" || current.Data["value"] != "written-during-outage" {
				return fmt.Errorf("the quorum write returned an unexpected object")
			}
			return nil
		}, 90*time.Second, time.Second).Should(Succeed())
		result, err := clients[survivors[1]].CoreV1().ConfigMaps(probe.namespace).Get(ctx, name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Data["value"]).To(Equal("written-during-outage"))
		Expect(runOCIHostCommand(ctx, hosts[down], containers)).To(BeEmpty(), "the original leader must still be stopped")
	}()

	ginkgo.By("Checking restored static Pods, the original three members and the workload")
	Eventually(func() error {
		current, _, err := readQuorum(all)
		if err != nil {
			return err
		}
		if !slices.Equal(current, original) {
			return fmt.Errorf("Kubernetes etcd membership changed")
		}
		_, err = clients[down].CoreV1().RESTClient().Get().AbsPath("/readyz").DoRaw(ctx)
		return err
	}, 3*time.Minute, 2*time.Second).Should(Succeed())
	for _, client := range clients {
		result, err := client.CoreV1().ConfigMaps(probe.namespace).Get(ctx, name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Data["value"]).To(Equal("written-during-outage"))
	}
	checkOCINodes(ctx, kube, agents, masters, target.KubernetesVersion, target.ContainerRuntime.Version, true)
	probe.check(ctx, kube, config, "before")
}
