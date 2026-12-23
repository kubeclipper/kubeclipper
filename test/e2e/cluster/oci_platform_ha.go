package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v2"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	deployconfig "github.com/kubeclipper/kubeclipper/pkg/cli/config"
	apierrors "github.com/kubeclipper/kubeclipper/pkg/errors"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

var _ = ginkgo.Describe("[OCI-PlatformHA] [Serial]", func() {
	ginkgo.It("[1.2-03] keeps a writable platform quorum while stopping and restoring each Server and etcd member", checkOCIPlatformHA)
})

type ociEtcdEndpoint struct {
	Status struct {
		Header struct {
			ClusterID uint64 `json:"cluster_id"`
			MemberID  uint64 `json:"member_id"`
		} `json:"header"`
		Leader uint64 `json:"leader"`
	} `json:"Status"`
}

func checkOCIPlatformHA() {
	Expect(os.Getenv("KC_E2E_DISPOSABLE_PLATFORM")).To(Equal("1"), "allocate three dedicated clean Server hosts")
	configPath := os.Getenv("KC_E2E_PLATFORM_HA_CONFIG")
	input := options.NewDeployOptions()
	Expect(configPath).To(BeAnExistingFile())
	data, err := os.ReadFile(configPath) //nolint:gosec // The runner supplies the local fixture path.
	Expect(err).NotTo(HaveOccurred())
	Expect(yaml.Unmarshal(data, input)).To(Succeed()) //nolint:gosec // Trusted deployment fixture selected by the test runner.
	Expect(input.TLS).To(BeTrue())
	hosts := input.ServerIPs
	Expect(hosts).To(HaveLen(3))
	Expect(input.EtcdConfig).NotTo(BeNil())
	Expect(input.EtcdConfig.DataDir).To(MatchRegexp(`^/(var/lib|run)/[a-zA-Z0-9_.-]+$`))
	for _, port := range []int{input.ServerPort, input.EtcdConfig.ClientPort} {
		Expect(port).To(BeNumerically(">", 0))
		Expect(port).To(BeNumerically("<=", 65535))
	}
	revision := os.Getenv("KC_E2E_BACKEND_REVISION")
	Expect(revision).To(MatchRegexp("^[0-9a-f]{40}$"))
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()
	names := make(map[string]bool, len(hosts))
	for _, host := range hosts {
		Expect(net.ParseIP(host).To4()).NotTo(BeNil())
		name := runOCIHostCommand(ctx, host, "hostname && "+ociCleanPlatform)
		Expect(names).NotTo(HaveKey(name))
		names[name] = true
		runOCIHostCommand(ctx, host, fmt.Sprintf("sudo -n test ! -e %q", input.EtcdConfig.DataDir))
	}
	home, err := os.MkdirTemp("", "kc-e2e-platform-ha-")
	Expect(err).NotTo(HaveOccurred())
	defer os.RemoveAll(home)
	cli := func(budget time.Duration, args ...string) (string, error) {
		call, done := context.WithTimeout(ctx, budget)
		defer done()
		cmd := exec.CommandContext(call, "kcctl", args...)
		cmd.Env = append(os.Environ(), "HOME="+home)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	ginkgo.By("Cold-deploying the actual candidate on three Server hosts")
	_, err = cli(haDeployBudget, platformDeployArgs(input, home)...)
	Expect(err).NotTo(HaveOccurred(), "the three-node candidate deployment must complete")
	cfg, err := deployconfig.TryLoadFromFile(filepath.Join(home, options.DefaultPath, options.DefaultConfig))
	Expect(err).NotTo(HaveOccurred())
	admin, err := kc.FromConfig(*cfg)
	Expect(err).NotTo(HaveOccurred())
	clients := make([]*kc.Client, len(hosts))
	for i, host := range hosts {
		endpoint := "https://" + net.JoinHostPort(host, strconv.Itoa(input.ServerPort))
		clients[i], err = kc.NewClientWithOpts(kc.WithEndpoint(endpoint), kc.WithHTTPClient(admin.HTTPClient()), kc.WithBearerAuth(admin.Token()))
		Expect(err).NotTo(HaveOccurred())
		version, err := clients[i].Version(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(version.GitCommit).To(Equal(revision))
	}
	etcd := func(i int, command string) ([]byte, error) {
		base := options.DefaultKcServerConfigPath
		pki := filepath.Join(base, options.DefaultEtcdPKIPath, options.EtcdHealthCheck)
		endpoint := "https://" + net.JoinHostPort(hosts[i], strconv.Itoa(input.EtcdConfig.ClientPort))
		args := fmt.Sprintf("sudo -n /usr/local/bin/etcdctl --endpoints=%s --cacert=%s --cert=%s.crt --key=%s.key --dial-timeout=2s --command-timeout=6s -w json %s",
			endpoint, filepath.Join(base, options.DefaultCaPath, options.Ca+".crt"), pki, pki, command)
		call, done := context.WithTimeout(ctx, 12*time.Second)
		defer done()
		return exec.CommandContext(call, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=6", "--", hosts[i], args).CombinedOutput()
	}
	waitQuorum := func(indices []int, want []uint64, cluster uint64) (leader uint64, ids []uint64, clusterID uint64) {
		Eventually(func() error {
			leader, clusterID = 0, cluster
			ids = nil
			for _, i := range indices {
				health, err := etcd(i, "endpoint health")
				if err != nil {
					return fmt.Errorf("%s etcd health: %w: %s", hosts[i], err, health)
				}
				status, err := etcd(i, "endpoint status")
				if err != nil {
					return fmt.Errorf("%s etcd status: %w: %s", hosts[i], err, status)
				}
				var result []ociEtcdEndpoint
				if err := json.Unmarshal(status, &result); err != nil {
					return fmt.Errorf("decode %s etcd status: %w", hosts[i], err)
				}
				if len(result) != 1 || result[0].Status.Leader == 0 || result[0].Status.Header.MemberID == 0 || result[0].Status.Header.ClusterID == 0 {
					return fmt.Errorf("%s has no elected leader or persisted member identity", hosts[i])
				}
				entry := result[0].Status
				if (leader != 0 && leader != entry.Leader) || (clusterID != 0 && clusterID != entry.Header.ClusterID) {
					return fmt.Errorf("%s disagrees on the etcd leader or cluster", hosts[i])
				}
				if slices.Contains(ids, entry.Header.MemberID) || (want != nil && want[i] != entry.Header.MemberID) {
					return fmt.Errorf("%s etcd member identity changed or was repeated", hosts[i])
				}
				leader, clusterID = entry.Leader, entry.Header.ClusterID
				ids = append(ids, entry.Header.MemberID)
				fmt.Fprintf(ginkgo.GinkgoWriter, "etcd %s health=%s status=%s\n", hosts[i], strings.TrimSpace(string(health)), strings.TrimSpace(string(status)))
			}
			if !slices.Contains(ids, leader) {
				return fmt.Errorf("leader %d is not among the healthy endpoints", leader)
			}
			return nil
		}, 2*time.Minute, 2*time.Second).Should(Succeed())
		return
	}
	all := []int{0, 1, 2}
	leader, ids, etcdCluster := waitQuorum(all, nil, 0)
	rawMembers, err := etcd(0, "member list")
	Expect(err).NotTo(HaveOccurred())
	var members struct {
		Members []struct {
			ID uint64 `json:"ID"`
		} `json:"members"`
	}
	Expect(json.Unmarshal(rawMembers, &members)).To(Succeed())
	var memberIDs []uint64
	for _, member := range members.Members {
		memberIDs = append(memberIDs, member.ID)
	}
	Expect(memberIDs).To(ConsistOf(ids))

	markers := make(map[string]string)
	write := func(index int, value string) {
		name := "oci-ha-" + string(uuid.NewUUID())[:12]
		start := time.Now()
		Eventually(func() error {
			call, done := context.WithTimeout(ctx, 8*time.Second)
			defer done()
			current, err := clients[index].DescribeConfigMap(call, name)
			if apierrors.IsNotFound(err) {
				current, err = clients[index].CreateConfigMap(call, &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: name},
					Data:       map[string]string{"value": value},
				})
			}
			if err != nil {
				return err
			}
			if len(current.Items) != 1 || current.Items[0].UID == "" || current.Items[0].Data["value"] != value {
				return fmt.Errorf("%s did not persist the unique marker through %s", name, hosts[index])
			}
			return nil
		}, 90*time.Second, time.Second).Should(Succeed())
		markers[name] = value
		fmt.Fprintf(ginkgo.GinkgoWriter, "write endpoint=%s marker=%s took=%s\n", hosts[index], name, time.Since(start))
	}
	read := func(indices []int) {
		for _, i := range indices {
			for name, value := range markers {
				call, done := context.WithTimeout(ctx, 8*time.Second)
				data, err := clients[i].DescribeConfigMap(call, name)
				done()
				Expect(err).NotTo(HaveOccurred(), "%s failed to read %s", hosts[i], name)
				Expect(data.Items).To(HaveLen(1))
				Expect(data.Items[0].Data["value"]).To(Equal(value))
			}
		}
	}
	for _, i := range all {
		write(i, "cold")
	}
	read(all)

	first := slices.Index(ids, leader)
	Expect(first).To(BeNumerically(">=", 0))
	order := []int{first, (first + 1) % 3, (first + 2) % 3}
	stoppedLeader := false
	for _, down := range order {
		func() {
			leader, _, _ := waitQuorum(all, ids, etcdCluster)
			stoppedLeader = stoppedLeader || leader == ids[down]
			ginkgo.By(fmt.Sprintf("Stopping kc-server and kc-etcd on %s (leader=%t)", hosts[down], leader == ids[down]))
			rollback := "kc-ha-recover-" + string(uuid.NewUUID())[:12]
			runOCIHostCommand(ctx, hosts[down], "sudo -n systemd-run --quiet --unit="+rollback+" --on-active=6m /usr/bin/systemctl start kc-etcd kc-server")
			defer runOCIHostCommand(context.Background(), hosts[down], "sudo -n systemctl start --no-block kc-etcd kc-server && sudo -n systemctl stop "+rollback+".timer")
			const servicesDown = "! systemctl is-active --quiet kc-server && ! systemctl is-active --quiet kc-etcd"
			outage := time.Now()
			runOCIHostCommand(ctx, hosts[down], "sudo -n systemctl stop kc-server kc-etcd && "+servicesDown)
			survivors := []int{(down + 1) % 3, (down + 2) % 3}
			waitQuorum(survivors, ids, etcdCluster)
			for _, i := range survivors {
				write(i, "while-"+hosts[down]+"-was-down")
			}
			Expect(time.Since(outage)).To(BeNumerically("<=", 2*time.Minute), "writes through the surviving endpoints must complete within two minutes of the outage")
			read(survivors)
			runOCIHostCommand(ctx, hosts[down], servicesDown)
		}()
		waitQuorum(all, ids, etcdCluster)
		Eventually(func() error {
			call, done := context.WithTimeout(ctx, 6*time.Second)
			defer done()
			return clients[down].Healthz(call)
		}, time.Minute, time.Second).Should(Succeed())
		read(all)
	}
	Expect(stoppedLeader).To(BeTrue(), "one round must stop the active leader")

	ginkgo.By("Removing the disposable platform and confirming all three hosts are clean")
	output, err := cli(6*time.Minute, "clean", "--all")
	Expect(err).NotTo(HaveOccurred())
	Expect(strings.Contains(output, "clean successful")).To(BeTrue())
	for _, host := range hosts {
		runOCIHostCommand(ctx, host, ociCleanPlatform)
		runOCIHostCommand(ctx, host, fmt.Sprintf("sudo -n test ! -e %q", input.EtcdConfig.DataDir))
	}
}
