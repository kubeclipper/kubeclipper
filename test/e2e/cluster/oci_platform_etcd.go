package cluster

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"gopkg.in/yaml.v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	cliconfig "github.com/kubeclipper/kubeclipper/pkg/cli/config"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

var _ = ginkgo.Describe("[OCI-PlatformEtcdColdStart] [Serial]", func() {
	ginkgo.It("[1.3-02] observes a failed etcd write probe and completes the same cold deployment after restoring connectivity", checkOCIPlatformEtcdColdStart)
})

func checkOCIPlatformEtcdColdStart() {
	Expect(os.Getenv("KC_E2E_DISPOSABLE_PLATFORM")).To(Equal("1"), "use a clean dedicated VM")
	spec := os.Getenv("KC_E2E_PLATFORM_ETCD_CONFIG")
	Expect(spec).To(BeAnExistingFile())
	input := options.NewDeployOptions()
	data, readErr := os.ReadFile(spec) //nolint:gosec // The runner supplies the local fixture path.
	Expect(readErr).NotTo(HaveOccurred())
	Expect(yaml.Unmarshal(data, input)).To(Succeed()) //nolint:gosec // Trusted deployment fixture selected by the test runner.
	Expect(input.ServerIPs).To(HaveLen(1))
	server := input.ServerIPs[0]
	Expect(net.ParseIP(server).To4()).NotTo(BeNil())
	Expect(input.Agents.ListIP()).To(Equal([]string{server}))
	Expect(input.EtcdConfig).NotTo(BeNil())
	Expect(input.EtcdConfig.ClientPort).To(BeNumerically(">", 0))
	Expect(input.EtcdConfig.ClientPort).To(BeNumerically("<=", 65535))
	Expect(input.EtcdConfig.DataDir).To(MatchRegexp(`^/var/lib/[a-zA-Z0-9_.-]+$`))
	revision := os.Getenv("KC_E2E_BACKEND_REVISION")
	Expect(revision).To(MatchRegexp("^[0-9a-f]{40}$"))

	ctx, cancel := context.WithTimeout(context.Background(), 18*time.Minute)
	defer cancel()
	runOCIHostCommand(ctx, server, "sudo -n test ! -e "+input.EtcdConfig.DataDir)
	runOCIHostCommand(ctx, server, ociCleanPlatform)
	port := strconv.Itoa(input.EtcdConfig.ClientPort)
	listeners := "sudo -n ss -Hlt '( sport = :" + port + " )'"
	Expect(runOCIHostCommand(ctx, server, listeners)).To(BeEmpty())

	home, err := os.MkdirTemp("", "kc-e2e-etcd-cold-")
	Expect(err).NotTo(HaveOccurred())
	defer os.RemoveAll(home)
	input.KCServerHealthCheckTimeout = 2 * time.Minute
	diagnostics, err := os.OpenFile(filepath.Join(home, "deploy.log"), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	Expect(err).NotTo(HaveOccurred())
	defer diagnostics.Close()

	// Withhold the real client endpoint before startup so the first deploy
	// probe cannot succeed while the daemon is starting. Leave SSH and peer
	// traffic alone and schedule rollback on the same dedicated host.
	id := "kc-etcd-cold-" + string(uuid.NewUUID())[:12]
	rule := " INPUT -p tcp --dport " + port + " -m comment --comment " + id + " -j REJECT --reject-with tcp-reset"
	const firewall = "/usr/sbin/iptables -w 5 "
	runOCIHostCommand(ctx, server, "sudo -n test -x /usr/sbin/iptables")
	runOCIHostCommand(ctx, server, "sudo -n systemd-run --quiet --unit="+id+" --on-active=18m "+firewall+"-D"+rule)
	release := func() {
		runOCIHostCommand(context.Background(), server, "sudo -n "+firewall+"-D"+rule+" && sudo -n systemctl stop "+id+".timer")
	}
	runOCIHostCommand(ctx, server, "sudo -n "+firewall+"-I"+rule)
	blocked := true
	defer func() {
		if blocked {
			release()
		}
	}()

	ginkgo.By("Starting the real deployment with the fresh etcd client port temporarily blocked")
	install := exec.CommandContext(ctx, "kcctl", platformDeployArgs(input, home)...) //nolint:gosec // Fixed executable, trusted test inputs.
	install.Env = append(os.Environ(), "HOME="+home)
	install.Stdout, install.Stderr = diagnostics, diagnostics
	Expect(install.Start()).To(Succeed())
	done := make(chan struct{})
	var deployErr error
	go func() {
		deployErr = install.Wait()
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()
	endpoint := net.JoinHostPort(server, port)
	Eventually(func() bool {
		select {
		case <-done:
			ginkgo.Fail(fmt.Sprintf("deploy exited before reporting an etcd write retry: %v", deployErr))
		default:
		}
		log, err := os.ReadFile(diagnostics.Name())
		Expect(err).NotTo(HaveOccurred())
		for _, line := range strings.Split(string(log), "\n") {
			if strings.Contains(line, "waitEtcdReady") &&
				strings.Contains(line, "endpoint "+endpoint+" is unhealthy (write probe)") &&
				strings.Contains(line, "about to enter retry") {
				return true
			}
		}
		return false
	}, 12*time.Minute, 2*time.Second).Should(BeTrue(), "deploy must report the failed write probe and retry on this endpoint")

	ginkgo.By("Confirming the real etcd daemon is listening while etcdctl writes fail and the Server has not started")
	Expect(runOCIHostCommand(ctx, server, listeners)).NotTo(BeEmpty())
	runOCIHostCommand(ctx, server, `test "$(systemctl show -p LoadState --value kc-server)" = not-found`)
	base := options.DefaultKcServerConfigPath
	pki := filepath.Join(base, options.DefaultEtcdPKIPath, options.EtcdHealthCheck)
	etcd := "sudo -n /usr/local/bin/etcdctl --endpoints=https://" + endpoint +
		" --cacert=" + filepath.Join(base, options.DefaultCaPath, options.Ca+".crt") +
		" --cert=" + pki + ".crt --key=" + pki + ".key --dial-timeout=2s"
	key := "/" + id
	failed := runOCIHostCommand(ctx, server, etcd+" --command-timeout=3s put "+key+" blocked 2>&1; test $? -ne 0")
	Expect(failed).To(MatchRegexp(`(?i)(connection refused|deadline exceeded|unavailable)`))

	ginkgo.By("Restoring connectivity and waiting for the same deploy process to complete")
	release()
	blocked = false
	select {
	case <-done:
		Expect(deployErr).NotTo(HaveOccurred(), "deploy must recover without a second invocation")
	case <-ctx.Done():
		ginkgo.Fail("deployment failed to converge after releasing the etcd port")
	}
	etcd += " --command-timeout=12s"
	Expect(runOCIHostCommand(ctx, server, etcd+" get "+key+" --print-value-only")).To(BeEmpty())
	Expect(runOCIHostCommand(ctx, server, etcd+" put "+key+" committed")).To(Equal("OK"))
	Expect(runOCIHostCommand(ctx, server, etcd+" get "+key+" --print-value-only")).To(Equal("committed"))
	Expect(runOCIHostCommand(ctx, server, etcd+" del "+key)).To(Equal("1"))

	cfg, err := cliconfig.TryLoadFromFile(filepath.Join(home, options.DefaultPath, options.DefaultConfig))
	Expect(err).NotTo(HaveOccurred())
	client, err := kc.FromConfig(*cfg)
	Expect(err).NotTo(HaveOccurred())
	info, err := client.Version(ctx)
	Expect(err).NotTo(HaveOccurred())
	Expect(info.GitCommit).To(Equal(revision))
	_, err = client.CreateConfigMap(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: id},
		Data:       map[string]string{"value": "after-retry"},
	})
	Expect(err).NotTo(HaveOccurred())
	result, err := client.DescribeConfigMap(ctx, id)
	Expect(err).NotTo(HaveOccurred())
	Expect(result.Items).To(HaveLen(1))
	Expect(result.Items[0].Data["value"]).To(Equal("after-retry"))
	Expect(client.DeleteConfigMap(ctx, id)).To(Succeed())
	fmt.Fprintf(ginkgo.GinkgoWriter, "verified the write retry and committed data through etcd and the platform on %s\n", endpoint)

	ginkgo.By("Cleaning the disposable platform for a future cold start")
	cleanup := exec.CommandContext(ctx, "kcctl", "clean", "--all")
	cleanup.Env = install.Env
	output, err := cleanup.CombinedOutput()
	Expect(err).NotTo(HaveOccurred())
	Expect(strings.Contains(string(output), "clean successful")).To(BeTrue(), "kcctl clean must finish")
	runOCIHostCommand(ctx, server, "sudo -n test ! -e "+input.EtcdConfig.DataDir)
	runOCIHostCommand(ctx, server, ociCleanPlatform)
}
