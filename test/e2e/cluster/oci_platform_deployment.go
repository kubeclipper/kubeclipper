package cluster

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"

	fixtureyaml "gopkg.in/yaml.v2"
	kubev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	cliconfig "github.com/kubeclipper/kubeclipper/pkg/cli/config"
	"github.com/kubeclipper/kubeclipper/pkg/cli/deploy"
	deliveryregistry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	apierror "github.com/kubeclipper/kubeclipper/pkg/errors"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	kubeadm "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/k8s"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/test/framework"
)

const ociCleanPlatform = `for u in kc-agent kc-server kc-etcd kc-console; do test "$(systemctl show -p LoadState --value "$u")" = not-found || exit 1; done; ! systemctl is-active --quiet kubelet`

const (
	platformYes     = "-y"
	deployBudget    = 15 * time.Minute
	joinBudget      = 7 * time.Minute
	haDeployBudget  = 25 * time.Minute
	sshDeployBudget = 16 * time.Minute
	privateDirMode  = 0700
	privateFileMode = 0600
)

var _ = ginkgo.Describe("[Serial] OCI platform deployment", func() {
	ginkgo.It("[OCI-PlatformDeployAIO] [1.2-02, 1.2-05, 1.3-01, 1.3-04, 1.3-05] checks deploy preflight, co-locates a Server and Agent, rejects redeployment, and joins an independent Worker", func() {
		checkOCIPlatformDeployment("KC_E2E_PLATFORM_AIO_CONFIG", os.Getenv("KC_E2E_PLATFORM_JOIN_IP"), true, "", nil, nil)
	})
	ginkgo.It("[OCI-PlatformDeploySplit] [1.2-05] deploys a standalone Server and two independent Agents", func() {
		checkOCIPlatformDeployment("KC_E2E_PLATFORM_SPLIT_CONFIG", "", false, "", nil, nil)
	})
	ginkgo.It("[OCI-ReleaseLifecycle] [6-09] deploys release artifacts, upgrades Kubernetes, and cleans the native OS fixture", func() {
		release := loadOCIReleaseLifecycle()
		checkOCIPlatformDeployment("KC_E2E_PLATFORM_RELEASE_CONFIG", os.Getenv("KC_E2E_PLATFORM_RELEASE_JOIN_IP"), true, "normal", nil, release)
	})
})

type ociPlatformCLI func(time.Duration, []string, ...string) (string, error)

type ociPreviousPlatform struct {
	marker   string
	agentIDs []string
}

//nolint:gocyclo,funlen // Keep the ordered scenario and its assertions together.
func checkOCIPlatformDeployment(
	configVar, joinIP string,
	aio bool,
	cleanMode string,
	previous *ociPreviousPlatform,
	release *ociReleaseLifecycle,
) *ociPreviousPlatform {
	Expect(os.Getenv("KC_E2E_DISPOSABLE_PLATFORM")).To(Equal("1"), "this spec provisions dedicated clean hosts")
	configPath := os.Getenv(configVar)
	Expect(configPath).To(BeAnExistingFile(), "assign a disposable fixture via %s", configVar)
	configPath, err := filepath.Abs(configPath)
	Expect(err).NotTo(HaveOccurred())
	data, err := os.ReadFile(configPath)
	Expect(err).NotTo(HaveOccurred())
	input := options.NewDeployOptions()
	Expect(fixtureyaml.Unmarshal(data, input)).To(Succeed()) //nolint:gosec // Trusted deployment fixture selected by the test runner.
	Expect(input.ServerIPs).To(HaveLen(1))
	Expect(input.PackageRegistry).NotTo(BeEmpty())
	Expect(input.SSHConfig).NotTo(BeNil())
	server := input.ServerIPs[0]
	addresses := input.Agents.ListIP()
	slices.Sort(addresses)
	if aio {
		Expect(addresses).To(Equal([]string{server}))
		Expect(joinIP).NotTo(Equal(server))
		addresses = append(addresses, joinIP)
	} else {
		Expect(addresses).To(HaveLen(2))
		Expect(addresses).NotTo(ContainElement(server))
	}
	for _, ip := range append(slices.Clone(addresses), server) {
		Expect(net.ParseIP(ip).To4()).NotTo(BeNil(), "use dedicated IPv4 fixture addresses")
	}
	revision := os.Getenv("KC_E2E_BACKEND_REVISION")
	version := os.Getenv("KC_E2E_KUBERNETES_VERSION")
	image := os.Getenv("KC_E2E_PROBE_IMAGE")
	Expect(revision).To(MatchRegexp("^[0-9a-f]{40}$"))
	Expect(version).NotTo(BeEmpty())
	Expect(image).NotTo(BeEmpty())

	timeout := framework.NewTimeoutContextWithDefaults()
	budget := timeout.ClusterInstall + 25*time.Minute
	if release != nil {
		budget += timeout.ClusterInstall
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	home, err := os.MkdirTemp("", "kc-e2e-platform-")
	Expect(err).NotTo(HaveOccurred())
	defer os.RemoveAll(home)
	runCLI := func(budget time.Duration, extraEnv []string, args ...string) (string, error) {
		call, done := context.WithTimeout(ctx, budget)
		defer done()
		command := exec.CommandContext(call, "kcctl", args...)
		command.Env = append(append(os.Environ(), "HOME="+home), extraEnv...)
		output, err := command.CombinedOutput()
		return string(output), err
	}
	hostnames := map[string]string{}
	for _, ip := range append(slices.Clone(addresses), server) {
		if _, seen := hostnames[ip]; seen {
			continue
		}
		hostnames[ip] = runOCIHostCommand(ctx, ip, "hostname && "+ociCleanPlatform)
		if release != nil {
			release.checkHost(ctx, ip)
		}
	}
	if release != nil {
		release.checkPackageSource(input.PackageRegistry)
	}
	var sshServices map[string]string
	if cleanMode != "" {
		sshServices = snapshotOCIPlatformSSH(ctx, addresses)
	}

	if aio && cleanMode == "" {
		checkOCIPlatformPreflight(ctx, runCLI, input, home)
	}
	ginkgo.By("Deploying the candidate on clean hosts and comparing the platform API and host service layout")
	_, err = runCLI(deployBudget, nil, platformDeployArgs(input, home)...)
	Expect(err).NotTo(HaveOccurred(), "kcctl deploy failed")
	cfg, err := cliconfig.TryLoadFromFile(filepath.Join(home, ".kc", "config"))
	Expect(err).NotTo(HaveOccurred())
	client, err := kc.FromConfig(*cfg)
	Expect(err).NotTo(HaveOccurred())
	candidate, err := client.Version(ctx)
	Expect(err).NotTo(HaveOccurred())
	Expect(candidate.GitCommit).To(Equal(revision))
	if release != nil {
		Expect(candidate.GitVersion).To(Equal(release.manifest.BootstrapArtifact("kubeclipper").Component.Version))
	}
	Expect(client.Healthz(ctx)).To(Succeed())
	baseline, err := deploy.LoadInventory(ctx, client)
	Expect(err).NotTo(HaveOccurred())
	Expect(baseline.ServerIPs).To(Equal(input.ServerIPs))
	Expect(baseline.Agents.ListIP()).To(ConsistOf(input.Agents.ListIP()))
	Expect(baseline.PackageRegistry).To(Equal(input.PackageRegistry))
	Expect(baseline.EtcdConfig).NotTo(BeNil())
	if cleanMode != "" {
		checkOCIPlatformLogin(ctx, *cfg, input.AuthenticationOpts)
	}
	if previous != nil {
		_, err = client.DescribeConfigMap(ctx, previous.marker)
		Expect(apierror.IsNotFound(err)).To(BeTrue(), "the previous platform ConfigMap must be gone")
		_, err = client.DescribeCluster(ctx, previous.marker)
		Expect(apierror.IsNotFound(err)).To(BeTrue(), "the previous managed cluster must be gone")
		for _, id := range previous.agentIDs {
			_, err = client.DescribeNode(ctx, id)
			Expect(apierror.IsNotFound(err)).To(BeTrue(), "the previous Agent %s must be gone", id)
		}
	}
	runOCIHostCommand(ctx, server, "systemctl is-active --quiet kc-server && systemctl is-active --quiet kc-etcd")
	if !aio {
		runOCIHostCommand(ctx, server, "test \"$(systemctl show -p LoadState --value kc-agent)\" = not-found")
	}
	marker := "oci-platform-" + string(uuid.NewUUID())[:12]
	_, err = client.DescribeConfigMap(ctx, marker)
	Expect(apierror.IsNotFound(err)).To(BeTrue())
	created, err := client.CreateConfigMap(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: marker},
		Data:       map[string]string{"value": "platform"},
	})
	Expect(err).NotTo(HaveOccurred())
	Expect(created.Items).To(HaveLen(1))
	Expect(created.Items[0].UID).NotTo(BeEmpty())
	cleanStarted := false
	defer func() {
		if cleanStarted {
			return
		}
		call, done := context.WithTimeout(context.Background(), 15*time.Second)
		defer done()
		Expect(client.DeleteConfigMap(call, marker)).To(Succeed())
	}()

	if aio {
		if cleanMode == "" {
			ginkgo.By("Rejecting a second deployment without replacing healthy services or data")
			const mainPIDs = "systemctl show --property=MainPID --value kc-server kc-etcd kc-agent"
			before := runOCIHostCommand(ctx, server, mainPIDs)
			Expect(before).To(MatchRegexp(`^[1-9][0-9]*\n+[1-9][0-9]*\n+[1-9][0-9]*$`))
			output, stepErr := runCLI(3*time.Minute, nil, platformDeployArgs(input, home)...)
			Expect(stepErr).To(BeAssignableToTypeOf(&exec.ExitError{}))
			Expect(
				strings.Contains(output, "clean old environment before deploying"),
			).To(BeTrue(), "precheck must report the already deployed platform")
			Expect(runOCIHostCommand(ctx, server, mainPIDs)).To(Equal(before))
			Expect(client.Healthz(ctx)).To(Succeed())
			unchanged, err := client.DescribeConfigMap(ctx, marker)
			Expect(err).NotTo(HaveOccurred())
			Expect(unchanged.Items).To(HaveLen(1))
			Expect(unchanged.Items[0].UID).To(Equal(created.Items[0].UID))
			Expect(unchanged.Items[0].Data["value"]).To(Equal("platform"))
		}

		ginkgo.By("Joining a new independent Agent through the deployed Server")
		initialAgent := waitForOCIDrainAgent(ctx, client, baseline.Agents[server].AgentID)
		registered, err := client.ListNodes(ctx, kc.Queries{})
		Expect(err).NotTo(HaveOccurred())
		Expect(registered.Items).To(HaveLen(1))
		args := append([]string{"join", "-y"}, platformAgentArgs(joinIP, options.Metadata{})...)
		args = append(args, platformSSHArgs(input, home)...)
		output, err := runCLI(joinBudget, nil, args...)
		Expect(err).NotTo(HaveOccurred(), "kcctl join failed")
		Expect(strings.Contains(output, "agent node join completed")).To(BeTrue())
		after, err := deploy.LoadInventory(ctx, client)
		Expect(err).NotTo(HaveOccurred())
		Expect(after.Agents[server]).To(Equal(baseline.Agents[server]))
		Expect(after.ServerIPs).To(Equal(baseline.ServerIPs))
		Expect(waitForOCIDrainAgent(ctx, client, baseline.Agents[server].AgentID).UID).To(Equal(initialAgent.UID))
		baseline = after
	}
	Expect(baseline.Agents.ListIP()).To(ConsistOf(addresses))
	registered, err := client.ListNodes(ctx, kc.Queries{})
	Expect(err).NotTo(HaveOccurred())
	Expect(registered.Items).To(HaveLen(len(addresses)))

	nodes := make(map[string]corev1.Node, len(addresses))
	ids := make([]string, 0, len(addresses))
	for _, ip := range addresses {
		id := baseline.Agents[ip].AgentID
		Expect(id).To(MatchRegexp(`^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`))
		Expect(nodes).NotTo(HaveKey(id))
		agent := waitForOCIDrainAgent(ctx, client, id)
		Expect(agent.Status.Ipv4DefaultIP).To(Equal(ip))
		Expect(agent.Status.NodeInfo.Hostname).To(Equal(hostnames[ip]))
		Expect(agent.Labels[common.LabelClusterName]).To(BeEmpty())
		runOCIHostCommand(ctx, ip, "systemctl is-active --quiet kc-agent")
		identity := newOCIAgentIdentity(client, ip)
		command := fmt.Sprintf("sudo -n openssl x509 -in %s/agent.crt -noout -subject -nameopt RFC2253", identity.pki)
		Expect(runOCIHostCommand(ctx, ip, command)).To(ContainSubstring("CN=system:kc-agent:" + id))
		nodes[id] = agent
		ids = append(ids, id)
	}
	if release != nil {
		release.checkRunningPlatform(ctx, server, addresses)
	}

	ginkgo.By("Installing Kubernetes and verifying successful Tasks for both deployed Agent identities")
	request := initCluster()
	request.Name = marker
	request.KubernetesVersion = version
	request.Etcd.DataDir = kubeadm.EtcdDefaultDataDir
	request.ImageRegistry = "" // Resolve the platform Registry at admission.
	if detection := os.Getenv("KC_E2E_CALICO_IPV4_DETECTION"); detection != "" {
		request.CNI.Calico.IPv4AutoDetection = detection
	}
	SetClusterNodes(ids[:1], ids[1:])(request)
	cleanupCluster := func() {
		budget := timeout.ClusterInstall + timeout.ClusterDelete
		call, done := context.WithTimeout(context.Background(), budget)
		defer done()
		Expect(cleanupOCICluster(call, client, marker, budget)).To(Succeed())
	}
	defer func() {
		if !cleanStarted {
			cleanupCluster()
		}
	}()
	_, err = client.CreateCluster(ctx, request)
	Expect(err).NotTo(HaveOccurred())
	clusters, err := client.DescribeCluster(ctx, marker)
	Expect(err).NotTo(HaveOccurred())
	Expect(clusters.Items).To(HaveLen(1))
	target := &clusters.Items[0]
	checkOCIPlan(target, nodes, version)
	if release != nil {
		release.checkClusterPlan(ctx, target)
	}
	operation := waitForOCIOperation(ctx, client, target.UID, corev1.OperationCreateCluster, "", timeout.ClusterInstall)
	tasks, err := client.ListOperationTasks(ctx, string(operation.UID))
	Expect(err).NotTo(HaveOccurred())
	for _, agent := range nodes {
		Expect(slices.ContainsFunc(tasks.Items, func(task operations.OperationTask) bool {
			return task.Spec.NodeRef.UID == agent.UID && task.Status.Phase == operations.TaskSucceeded
		})).To(BeTrue(), "no successful install Task for Agent UID %s in Operation %s", agent.UID, operation.UID)
	}
	waitForOCIClusterRunning(ctx, client, marker, version, timeout.CommonTimeout)
	kube, rest := ociKubernetesClient(ctx, client, marker, timeout.CommonTimeout)
	checkOCINodes(ctx, kube, nodes, ids[:1], version, target.ContainerRuntime.Version, false)
	probe := startOCIWorkload(ctx, kube, marker, image, target.Networking.DNSDomain, nodes, ids[0], ids[1:], true)
	probe.check(ctx, kube, rest, "before")

	ginkgo.By("Writing and reading the same object name through the independent platform and Kubernetes stores")
	_, err = kube.CoreV1().ConfigMaps(marker).Create(ctx, &kubev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: marker},
		Data:       map[string]string{"value": "kubernetes"},
	}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
	kubeMarker, err := kube.CoreV1().ConfigMaps(marker).Get(ctx, marker, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	Expect(kubeMarker.Data["value"]).To(Equal("kubernetes"))
	platformMarker, err := client.DescribeConfigMap(ctx, marker)
	Expect(err).NotTo(HaveOccurred())
	Expect(platformMarker.Items).To(HaveLen(1))
	Expect(platformMarker.Items[0].Data["value"]).To(Equal("platform"))
	if aio {
		ginkgo.By("Checking both etcd listeners and distinct on-disk data on the co-located master")
		etcdPort := strconv.Itoa(baseline.EtcdConfig.ClientPort)
		Expect(etcdPort).NotTo(Equal("2379"))
		Expect(baseline.EtcdConfig.DataDir).To(MatchRegexp(`^/[a-zA-Z0-9_./-]+$`))
		Expect(target.Etcd.DataDir).To(Equal(request.Etcd.DataDir))
		hostPaths := fmt.Sprintf("sudo -n readlink -e -- %q %q", baseline.EtcdConfig.DataDir+"/member/snap/db", target.Etcd.DataDir+"/member/snap/db")
		dataFiles := strings.Split(runOCIHostCommand(ctx, server, hostPaths), "\n")
		Expect(dataFiles).To(HaveLen(2))
		Expect(dataFiles[0]).NotTo(Equal(dataFiles[1]))
		for _, port := range []string{etcdPort, "2379"} {
			Expect(runOCIHostCommand(ctx, server, "ss -Hlt '( sport = :"+port+" )'")).NotTo(BeEmpty())
		}
		runOCIHostCommand(ctx, server, "systemctl is-active --quiet kc-server && systemctl is-active --quiet kc-etcd && systemctl is-active --quiet kc-agent && systemctl is-active --quiet kubelet")
	}
	if release != nil {
		ginkgo.By("Upgrading to a second released Kubernetes version and checking the same workload")
		_, err = runCLI(time.Minute, nil, "cluster", "upgrade", "--cluster-name", target.Name, "--version", release.upgrade)
		Expect(err).NotTo(HaveOccurred(), "kcctl cluster upgrade")
		upgrade := waitForOCIOperation(ctx, client, target.UID, corev1.OperationUpgradeCluster, "", timeout.ClusterInstall)
		release.checkUpgradePackage(ctx, upgrade)
		waitForOCIClusterRunning(ctx, client, marker, release.upgrade, timeout.CommonTimeout)
		checkOCINodes(ctx, kube, nodes, ids[:1], release.upgrade, target.ContainerRuntime.Version, false)
		probe.check(ctx, kube, rest, "before")
	}
	if cleanMode != "" {
		ginkgo.By("Normally deleting the managed Kubernetes cluster before removing the platform")
		cleanupCluster()
		cleanStarted = true
		cleanOCIPlatform(ctx, runCLI, client, baseline, home, cleanMode, sshServices)
	}
	return &ociPreviousPlatform{marker: marker, agentIDs: ids}
}

func checkOCIPlatformPreflight(ctx context.Context, runCLI ociPlatformCLI,
	input *options.Deployment, home string) {
	server := input.ServerIPs[0]
	reject := func(env []string, args []string, diagnostics ...string) {
		output, err := runCLI(time.Minute, env, args...)
		var failure *exec.ExitError
		Expect(err).To(BeAssignableToTypeOf(failure))
		for _, diagnostic := range diagnostics {
			Expect(strings.Contains(output, diagnostic)).To(BeTrue(), "deploy diagnostics must identify %q", diagnostic)
		}
		runOCIHostCommand(ctx, server, ociCleanPlatform)
	}

	ginkgo.By("Rejecting a reachable OCI registry with no bootstrap package")
	registry, err := deliveryregistry.Resolve(input.PackageRegistry)
	Expect(err).NotTo(HaveOccurred())
	registry.Registry += "/precheck-" + string(uuid.NewUUID())[:12]
	registryPath := filepath.Join(home, "missing-bootstrap.json")
	Expect(deliveryregistry.Write(registryPath, registry)).To(Succeed())
	reject([]string{deliveryregistry.ConfigPathEnv + "=" + registryPath},
		append(platformDeployArgs(input, home), "--package-registry", registry.Registry),
		"PACKAGE-REGISTRY PRECHECK FAILED", registry.Registry+"/package-kubeclipper:", "404")

	ginkgo.By("Identifying the unreachable SSH endpoint on the same Server")
	freePort := runOCIHostCommand(ctx, server, `python3 -c 'import socket; s=socket.socket(); s.bind(("",0)); print(s.getsockname()[1])'`)
	port, err := strconv.Atoi(freePort)
	Expect(err).NotTo(HaveOccurred())
	Expect(port).NotTo(Equal(input.SSHConfig.Port))
	reject(nil, append(platformDeployArgs(input, home), "--ssh-port", freePort),
		"check sudo", net.JoinHostPort(server, freePort))

	ginkgo.By("Reporting a busy platform port and releasing it before deployment")
	serverPort := input.ServerPort
	if serverPort == 0 {
		serverPort = options.NewDeployOptions().ServerPort
	}
	Expect(serverPort).To(BeNumerically(">", 0))
	Expect(serverPort).To(BeNumerically("<=", 65535))
	probe := fmt.Sprintf("sudo -n ss -Hltpn 'sport = :%d'", serverPort)
	Expect(runOCIHostCommand(ctx, server, probe)).To(BeEmpty())
	unit := "kc-e2e-deploy-port-" + string(uuid.NewUUID())[:12]
	func() {
		bind := fmt.Sprintf("import socket,time; s=socket.socket(); s.bind(('',%d)); s.listen(); time.sleep(120)", serverPort)
		runOCIHostCommand(ctx, server, fmt.Sprintf("sudo -n systemd-run --quiet --unit=%s --property=RuntimeMaxSec=2m /usr/bin/python3 -c %q", unit, bind))
		defer runOCIHostCommand(context.Background(), server, "sudo -n systemctl stop "+unit)
		Eventually(func() string {
			return runOCIHostCommand(ctx, server, probe)
		}, 15*time.Second, time.Second).Should(ContainSubstring("python3"))
		reject(nil, platformDeployArgs(input, home),
			fmt.Sprintf("port %d is already in use, required by kc-server", serverPort), server)
	}()
	Expect(runOCIHostCommand(ctx, server, probe)).To(BeEmpty())
}

// The test harness owns the fixture. kcctl receives only command arguments.
// Keep SSH passwords out of argv and command diagnostics.
func platformDeployArgs(d *options.Deployment, home string) []string {
	args := []string{
		"deploy",
		platformYes,
		"--server",
		strings.Join(d.ServerIPs, ","),
		"--package-registry",
		d.PackageRegistry,
		fmt.Sprintf("--tls=%t", d.TLS),
	}
	add := func(key, value string) {
		if value != "" {
			args = append(args, "--"+key, value)
		}
	}
	num := func(key string, n int) {
		if n > 0 {
			add(key, strconv.Itoa(n))
		}
	}
	add("region", d.DefaultRegion)
	add("temp-dir", d.TempDir)
	add("ip-detect", d.IPDetect)
	add("node-ip-detect", d.NodeIPDetect)
	add("calico-ip-detect", d.CalicoIPDetect)
	num("server-port", d.ServerPort)
	num("console-port", d.ConsolePort)
	if e := d.EtcdConfig; e != nil {
		num("etcd-port", e.ClientPort)
		num("etcd-peer-port", e.PeerPort)
		num("etcd-metric-port", e.MetricsPort)
		add("etcd-data-dir", e.DataDir)
	}
	if d.OpLog != nil {
		add("oplog-dir", d.OpLog.Dir)
		num("oplog-threshold", d.OpLog.Threshold)
	}
	if d.KCServerHealthCheckTimeout > 0 {
		add("kc-server-health-check-timeout", d.KCServerHealthCheckTimeout.String())
	}
	if d.EtcdHealthCheckTimeout > 0 {
		add("etcd-health-check-timeout", d.EtcdHealthCheckTimeout.String())
	}
	hosts := d.Agents.ListIP()
	slices.Sort(hosts)
	for _, ip := range hosts {
		args = append(args, platformAgentArgs(ip, d.Agents[ip])...)
	}
	return append(args, platformSSHArgs(d, home)...)
}

func platformAgentArgs(ip string, m options.Metadata) []string {
	spec := ip
	if m.Region != "" {
		spec = m.Region + ":" + ip
	}
	args := []string{"--agent", spec}
	if m.FloatIP != "" {
		args = append(args, "--float-ip", ip+":"+m.FloatIP)
	}
	if m.AgentLogPort > 0 {
		args = append(args, "--agent-log-port", net.JoinHostPort(ip, strconv.Itoa(m.AgentLogPort)))
	}
	return args
}

func platformSSHArgs(d *options.Deployment, home string) []string {
	var args []string
	if s := d.SSHConfig; s != nil {
		if s.User != "" {
			args = append(args, "--ssh-user", s.User)
		}
		if s.Port > 0 {
			args = append(args, "--ssh-port", strconv.Itoa(s.Port))
		}
		if s.PkFile != "" {
			args = append(args, "--ssh-key-file", s.PkFile)
		}
		if s.Password != "" {
			dir := filepath.Join(home, ".kc")
			Expect(os.MkdirAll(dir, privateDirMode)).To(Succeed())
			path := filepath.Join(dir, "test-password")
			Expect(os.WriteFile(path, []byte(s.Password), privateFileMode)).To(Succeed())
			data, err := yaml.Marshal(map[string]any{"defaults": map[string]string{"passwordFile": path}})
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(filepath.Join(dir, "ssh.yaml"), data, privateFileMode)).To(Succeed())
		}
	}
	return args
}
