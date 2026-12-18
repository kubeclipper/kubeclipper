package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	containerv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	componentcommon "github.com/kubeclipper/kubeclipper/pkg/component/common"
	delivery "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/k8s"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/pkg/simple/downloader"
)

func checkOCIPackageCache(ctx context.Context, client *kc.Client, kube *kubernetes.Clientset, config *rest.Config,
	target *corev1.Cluster, nodes map[string]corev1.Node, probe ociWorkload, _ func(func())) {
	host := os.Getenv("KC_E2E_DELETE_SYNC_MASTER_SSH")
	agent := nodes[target.Masters[0].ID]
	Expect(runOCIHostCommand(ctx, host, "hostname")).To(Equal(agent.Status.NodeInfo.Hostname))
	plan, err := delivery.DecodeResolvedArtifactPlan(target.Status.PackagePlan)
	Expect(err).NotTo(HaveOccurred())
	Expect(plan).NotTo(BeNil())
	pinned, err := componentcommon.RequireResolvedComponent(plan, "k8s-extension", "k8s-extension", "v2")
	Expect(err).NotTo(HaveOccurred())
	Expect(pinned.Transport.Type).To(Equal(delivery.TransportOCI))
	Expect(pinned.Transport.Digest).To(MatchRegexp(`^sha256:[a-f0-9]{64}$`))
	registry, _, _ := strings.Cut(pinned.Transport.Ref, "/")
	ip, port, err := net.SplitHostPort(registry)
	Expect(err).NotTo(HaveOccurred(), "use a test package Registry with an explicit IPv4 address and port")
	Expect(net.ParseIP(ip).To4()).NotTo(BeNil())
	portNumber, err := strconv.Atoi(port)
	Expect(err).NotTo(HaveOccurred())
	Expect(portNumber).To(BeNumerically(">", 0))
	Expect(portNumber).To(BeNumerically("<=", 65535))

	const helm = "/usr/local/bin/helm"
	helmCheck := "sha256sum " + helm + " && " + helm + " version --short"
	expectedHelm := runOCIHostCommand(ctx, host, helmCheck)
	Expect(target.Name).To(MatchRegexp(`^[a-z0-9-]+$`))
	backup := helm + "." + target.Name + ".bak"
	runOCIHostCommand(ctx, host, "sudo -n test ! -e "+backup+" && sudo -n cp -p "+helm+" "+backup)
	defer runOCIHostCommand(context.Background(), host, "sudo -n mv "+backup+" "+helm)

	cache := runOCIHostCommand(ctx, host, "sudo -n mktemp -d /var/tmp/kc-oci-cache.XXXXXXXX")
	Expect(cache).To(MatchRegexp(`^/var/tmp/kc-oci-cache\.[a-zA-Z0-9]+$`))
	defer runOCIHostCommand(context.Background(), host, "sudo -n rm -rf -- "+cache)
	const unit = "kubeclipper-agent"
	const dropins = "/run/systemd/system/" + unit + ".service.d"
	dropin := dropins + "/99-" + target.Name + "-cache.conf"
	runOCIHostCommand(ctx, host, "sudo -n mkdir -p "+dropins+" && sudo -n test ! -e "+dropin)
	defer runOCIHostCommand(context.Background(), host, "sudo -n rm -f "+dropin+" && sudo -n systemctl daemon-reload && sudo -n systemctl restart "+unit)
	runOCIHostCommand(ctx, host, fmt.Sprintf("printf '%%s\\n' '[Service]' 'Environment=%s=%s' | sudo -n tee %s >/dev/null && sudo -n systemctl daemon-reload && sudo -n systemctl restart %s", downloader.CacheDirEnv, cache, dropin, unit))
	runOCIHostCommand(ctx, host, "sudo -n cat /proc/$(systemctl show -p MainPID --value "+unit+")/environ | tr '\\000' '\\n' | grep -Fx '"+downloader.CacheDirEnv+"="+cache+"'")

	manifestPath := cache + "/content/blobs/sha256/" + strings.TrimPrefix(pinned.Transport.Digest, "sha256:")
	removeHelm := func() { runOCIHostCommand(ctx, host, "sudo -n rm -f "+helm+" && test ! -e "+helm) }
	checkHelm := func() { Expect(runOCIHostCommand(ctx, host, helmCheck)).To(Equal(expectedHelm)) }

	ginkgo.By("[2.6-03] Running the candidate extension install with no local OCI bytes and verifying the stored digest and executable")
	runOCIHostCommand(ctx, host, "sudo -n test ! -e "+manifestPath)
	removeHelm()
	cold := runOCICacheExtension(ctx, client, target, agent, pinned, operations.OperationSucceeded)
	checkHelm()
	hash := func(path string) string {
		value := strings.Fields(runOCIHostCommand(ctx, host, "sudo -n sha256sum "+path))
		Expect(value).To(HaveLen(2))
		return "sha256:" + value[0]
	}
	Expect(hash(manifestPath)).To(Equal(pinned.Transport.Digest))
	var manifest containerv1.Manifest
	Expect(json.Unmarshal([]byte(runOCIHostCommand(ctx, host, "sudo -n cat "+manifestPath)), &manifest)).To(Succeed())
	Expect(manifest.Layers).NotTo(BeEmpty())
	for _, layer := range manifest.Layers {
		Expect(layer.Digest.String()).To(MatchRegexp(`^sha256:[a-f0-9]{64}$`))
		Expect(hash(filepath.Join(filepath.Dir(manifestPath), layer.Digest.Hex))).To(Equal(layer.Digest.String()))
	}
	receipt := runOCIHostCommand(ctx, host, "sudo -n find "+cache+"/packages -name receipt.json -type f")
	Expect(receipt).To(HavePrefix(cache + "/packages/"))
	Expect(receipt).To(MatchRegexp(`^(/[a-zA-Z0-9_.-]+)+/receipt\.json$`))
	snapshot := filepath.Dir(receipt)

	cgroup := strings.TrimPrefix(runOCIHostCommand(ctx, host, "systemctl show -p ControlGroup --value "+unit), "/")
	Expect(cgroup).To(MatchRegexp(`^([a-zA-Z0-9_.-]+/)+[a-zA-Z0-9_.-]+$`))
	rule := fmt.Sprintf("-p tcp -d %s --dport %d -m cgroup --path %s -m comment --comment %s -j REJECT", ip, portNumber, cgroup, target.Name)
	unblock := "if sudo -n iptables -w -C OUTPUT " + rule + "; then sudo -n iptables -w -D OUTPUT " + rule + "; fi"
	defer runOCIHostCommand(context.Background(), host, unblock)
	runOCIHostCommand(ctx, host, "sudo -n systemd-run --quiet --on-active=5m /usr/sbin/iptables -w -D OUTPUT "+rule)
	runOCIHostCommand(ctx, host, "sudo -n iptables -w -I OUTPUT 1 "+rule)
	packets := func() int {
		raw := runOCIHostCommand(ctx, host, "sudo -n iptables -w -L OUTPUT -nxv | awk '/[/][*] "+target.Name+" [*][/]/ {print $1}'")
		count, err := strconv.Atoi(raw)
		Expect(err).NotTo(HaveOccurred(), "the dedicated Registry reject rule should still be present")
		return count
	}

	ginkgo.By("[2.6-04] Reinstalling from the warm snapshot while all Agent Registry traffic is rejected")
	removeHelm()
	warm := runOCICacheExtension(ctx, client, target, agent, pinned, operations.OperationSucceeded)
	checkHelm()
	// A rejected connection is not a download. The completed install and
	// intact cache prove no Registry response was required for this digest.
	runOCIHostCommand(ctx, host, "sudo -n iptables -w -C OUTPUT "+rule)
	Expect(hash(manifestPath)).To(Equal(pinned.Transport.Digest))

	ginkgo.By("[2.6-06] Removing the extracted snapshot and rebuilding it offline from verified raw layers")
	runOCIHostCommand(ctx, host, "sudo -n rm -rf -- "+snapshot+" && sudo -n test ! -e "+receipt)
	removeHelm()
	runOCICacheExtension(ctx, client, target, agent, pinned, operations.OperationSucceeded)
	checkHelm()
	runOCIHostCommand(ctx, host, "sudo -n test -f "+receipt+" && sudo -n iptables -w -C OUTPUT "+rule)

	ginkgo.By("[2.6-05, 2.6-06] Corrupting a raw layer with the Registry unreachable and rejecting installation")
	layer := manifest.Layers[0].Digest
	blob := filepath.Join(filepath.Dir(manifestPath), layer.Hex)
	runOCIHostCommand(ctx, host, "sudo -n rm -rf -- "+snapshot+" && printf 'invalid OCI layer' | sudo -n tee "+blob+" >/dev/null")
	Expect(hash(blob)).NotTo(Equal(layer.String()))
	removeHelm()
	priorRejects := packets()
	failed := runOCICacheExtension(ctx, client, target, agent, pinned, operations.OperationFailed)
	Expect(failed.Status.Reason).To(Equal(operations.OperationReasonStepFailed))
	runOCIHostCommand(ctx, host, "test ! -e "+helm+" && sudo -n test ! -e "+receipt)
	Expect(packets()).To(BeNumerically(">", priorRejects), "the failed task must attempt to fetch verified bytes from the blocked Registry")

	ginkgo.By("[2.6-05] Restoring Registry access and retrying exactly the failed Operation and digest")
	runOCIHostCommand(ctx, host, unblock)
	retried, err := client.RetryOperation(ctx, failed)
	Expect(err).NotTo(HaveOccurred())
	Expect(retried.UID).To(Equal(failed.UID))
	expectSameOCIOperationPlan(retried, failed)
	Eventually(func() bool {
		current, err := client.DescribeOperation(ctx, failed.Name)
		return err == nil && current.Status.ObservedRetryGeneration == retried.Spec.RetryGeneration
	}, 90*time.Second, time.Second).Should(BeTrue())
	waitForOCIOperation(ctx, client, target.UID, corev1.OperationUpgradeExtension, failed.Name, 90*time.Second)
	Expect(hash(blob)).To(Equal(layer.String()))
	checkHelm()
	waitForOCIClusterRunning(ctx, client, target.Name, target.KubernetesVersion, time.Minute)
	probe.check(ctx, kube, config, "before")
	fmt.Fprintf(ginkgo.GinkgoWriter, "verified coldOperationUID=%s warmOperationUID=%s repairedOperationUID=%s digest=%s\n", cold.UID, warm.UID, failed.UID, pinned.Transport.Digest)
}

func runOCICacheExtension(ctx context.Context, client *kc.Client, target *corev1.Cluster, agent corev1.Node,
	pinned delivery.ResolvedComponent, phase operations.OperationPhase) *operations.Operation {
	selector := kc.OperationListOptions{FieldSelector: "spec.targetRef.uid=" + string(target.UID)}
	before, err := client.ListOperations(ctx, selector)
	Expect(err).NotTo(HaveOccurred())
	prior := make(map[string]bool, len(before.Items))
	for _, op := range before.Items {
		prior[op.Name] = true
	}
	Expect(runOCICommand(ctx, "cluster", "extension", "--cluster-name", target.Name)).To(ContainSubstring("extension upgrade submitted"))
	var name string
	Eventually(func() error {
		after, err := client.ListOperations(ctx, selector)
		if err != nil {
			return err
		}
		for _, op := range after.Items {
			if op.Spec.Action == corev1.OperationUpgradeExtension && !prior[op.Name] {
				name = op.Name
				return nil
			}
		}
		return fmt.Errorf("waiting for a new extension Operation")
	}, 20*time.Second, time.Second).Should(Succeed())
	op := waitForOCIOperationTerminal(ctx, client, target.UID, corev1.OperationUpgradeExtension, name, 90*time.Second)
	Expect(op.Status.Phase).To(Equal(phase))
	Expect(op.Spec.Steps).To(HaveLen(1))
	Expect(op.Spec.Steps[0].Targets).To(HaveLen(1))
	Expect(op.Spec.Steps[0].Targets[0].UID).To(Equal(agent.UID))
	var payload struct{ Step corev1.Step }
	Expect(json.Unmarshal(op.Spec.Steps[0].Payload.Raw, &payload)).To(Succeed())
	Expect(payload.Step.Commands).To(HaveLen(1))
	var installer k8s.Extension
	Expect(json.Unmarshal(payload.Step.Commands[0].CustomCommand, &installer)).To(Succeed())
	Expect(installer.Transport).To(Equal(pinned.Transport))
	if phase == operations.OperationSucceeded {
		waitForOCIClusterRunning(ctx, client, target.Name, target.KubernetesVersion, time.Minute)
	}
	return op
}
