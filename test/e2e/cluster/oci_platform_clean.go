package cluster

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	authoptions "github.com/kubeclipper/kubeclipper/pkg/authentication/options"
	cliconfig "github.com/kubeclipper/kubeclipper/pkg/cli/config"
	"github.com/kubeclipper/kubeclipper/pkg/constatns"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

var _ = ginkgo.Describe("[Serial] OCI platform cleanup and redeployment", func() {
	ginkgo.It("[OCI-PlatformClean] [1.3-03] cleans via the live platform and rebuilds a working cluster on the same hosts", func() {
		checkOCIPlatformRedeploy("online")
	})
	ginkgo.It("[OCI-PlatformForceClean] [1.3-06] cleans via the saved deployment manifest with the API stopped and redeploys", func() {
		checkOCIPlatformRedeploy("force")
	})
})

func checkOCIPlatformRedeploy(mode string) {
	const configuration = "KC_E2E_PLATFORM_CLEAN_CONFIG"
	join := os.Getenv("KC_E2E_PLATFORM_CLEAN_JOIN_IP")
	first := checkOCIPlatformDeployment(configuration, join, true, mode, nil, nil)
	ginkgo.By("Redeploying on the same hosts and checking for a fresh platform, login, join and workload")
	checkOCIPlatformDeployment(configuration, join, true, mode, first, nil)
}

func checkOCIPlatformLogin(ctx context.Context, cfg cliconfig.Config, authentication *authoptions.AuthenticationOptions) {
	ginkgo.By("Logging in with the provisioned password and reading the administrator through bearer authentication")
	password := constatns.DefaultAdminUserPass
	if authentication != nil {
		password = authentication.InitialPassword
	}
	authName := cfg.Contexts[cfg.CurrentContext].AuthInfo
	cfg.AuthInfos = map[string]*cliconfig.AuthInfo{authName: {}}
	anonymous, err := kc.FromConfig(cfg)
	Expect(err).NotTo(HaveOccurred())
	token, err := anonymous.Login(ctx, kc.LoginRequest{Username: constatns.DefaultAdminUser, Password: password})
	Expect(err).NotTo(HaveOccurred())
	Expect(token.AccessToken != "").To(BeTrue())
	cfg.AuthInfos[authName].Token = token.AccessToken
	authenticated, err := kc.FromConfig(cfg)
	Expect(err).NotTo(HaveOccurred())
	users, err := authenticated.DescribeUser(ctx, constatns.DefaultAdminUser)
	Expect(err).NotTo(HaveOccurred())
	Expect(users.Items).To(HaveLen(1))
	Expect(users.Items[0].Name).To(Equal(constatns.DefaultAdminUser))
}

func snapshotOCIPlatformSSH(ctx context.Context, hosts []string) map[string]string {
	pids := make(map[string]string, len(hosts))
	for _, host := range hosts {
		const sshPID = `for u in ssh.service sshd.service; do if systemctl is-active --quiet "$u"; then systemctl show -p MainPID --value "$u"; break; fi; done`
		pid := runOCIHostCommand(ctx, host, sshPID)
		Expect(pid).To(MatchRegexp(`^[1-9][0-9]*$`), "the independent SSH service on %s must be running", host)
		pids[host] = pid
	}
	return pids
}

func cleanOCIPlatform(ctx context.Context, cli ociPlatformCLI, client *kc.Client, config *options.DeployConfig,
	home, mode string, sshServices map[string]string) {
	server := config.ServerIPs[0]
	Expect(config.EtcdConfig).NotTo(BeNil())
	Expect(config.OpLog).NotTo(BeNil())
	for _, folder := range []string{config.EtcdConfig.DataDir, config.OpLog.Dir} {
		Expect(folder).To(MatchRegexp(`^/[a-zA-Z0-9_./-]+$`))
		Expect(filepath.Clean(folder) != "/").To(BeTrue())
	}
	checkPorts := func(host string, ports []int, wantOpen bool) {
		for _, port := range ports {
			Expect(port).To(BeNumerically(">", 0))
			Expect(port).To(BeNumerically("<=", 65535))
			probe := fmt.Sprintf("sudo -n ss -Hlt '( sport = :%d )'", port)
			Expect(runOCIHostCommand(ctx, host, probe) != "").To(Equal(wantOpen), "%s port %d", host, port)
		}
	}
	serverPorts := []int{config.ServerPort, config.ConsolePort, config.EtcdConfig.ClientPort, config.EtcdConfig.PeerPort, config.EtcdConfig.MetricsPort}
	checkPorts(server, serverPorts, true)
	checkAgentPorts := func(open bool) {
		for host, metadata := range config.Agents {
			port, err := metadata.LogPort()
			Expect(err).NotTo(HaveOccurred())
			checkPorts(host, []int{port}, open)
		}
	}
	checkAgentPorts(true)
	runOCIHostCommand(ctx, server, fmt.Sprintf("sudo -n test -f %q", filepath.Join(config.EtcdConfig.DataDir, "member/snap/db")))
	configDir := filepath.Join(home, options.DefaultPath)
	unrelated := filepath.Join(configDir, "unrelated.txt")
	marker := []byte("unrelated local CLI data")
	Expect(os.WriteFile(unrelated, marker, 0600)).To(Succeed())
	preserved := map[string][]byte{unrelated: marker}
	args := []string{"clean", "--all"}
	if mode == "force" {
		ginkgo.By("Saving the current deployment manifest and stopping the real Server before force clean")
		manifest := filepath.Join(home, "saved-deployment.yaml")
		data, err := yaml.Marshal(config)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(manifest, data, 0600)).To(Succeed())
		preserved[manifest] = data
		for _, file := range []string{options.DefaultConfig, options.DefaultDeployConfig, filepath.Join(options.DefaultCaPath, options.Ca+".crt")} {
			path := filepath.Join(configDir, file)
			original, err := os.ReadFile(path)
			Expect(err).NotTo(HaveOccurred())
			preserved[path] = original
		}
		runOCIHostCommand(ctx, server, "sudo -n systemctl stop kc-server")
		checkPorts(server, []int{config.ServerPort}, false)
		probeCtx, done := context.WithTimeout(ctx, 10*time.Second)
		err = client.Healthz(probeCtx)
		done()
		Expect(err).To(HaveOccurred())
		args = append(args, "--force", "--deploy-config", manifest)
	} else {
		Expect(client.Healthz(ctx)).To(Succeed())
	}
	ginkgo.By("Running the candidate clean command and checking the removed files and listeners")
	output, err := cli(5*time.Minute, nil, args...)
	Expect(err).NotTo(HaveOccurred(), "kcctl clean failed")
	Expect(strings.Contains(output, "clean successful")).To(BeTrue(), "kcctl clean must complete the uninstall")
	checkPorts(server, serverPorts, false)
	checkAgentPorts(false)
	const noServerFiles = "sudo -n test ! -e /etc/kubeclipper-server && sudo -n test ! -e /etc/kc-console && sudo -n test ! -e /usr/local/bin/kubeclipper-server"
	runOCIHostCommand(ctx, server, fmt.Sprintf("%s && sudo -n test ! -e %q", noServerFiles, config.EtcdConfig.DataDir))
	for host := range config.Agents {
		const noAgentFiles = "sudo -n test ! -e /etc/kubeclipper-agent && sudo -n test ! -e /usr/local/bin/kubeclipper-agent"
		runOCIHostCommand(ctx, host, fmt.Sprintf("%s && sudo -n test ! -e %q && %s", noAgentFiles, config.OpLog.Dir, ociCleanPlatform))
	}
	Expect(snapshotOCIPlatformSSH(ctx, config.Agents.ListIP())).To(Equal(sshServices))
	if mode == "online" {
		for _, file := range []string{options.DefaultConfig, options.DefaultDeployConfig, options.DefaultCaPath} {
			_, err := os.Stat(filepath.Join(configDir, file))
			Expect(os.IsNotExist(err)).To(BeTrue(), "deployment file %s must be removed", file)
		}
	}
	for path, expected := range preserved {
		actual, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred(), "local file %s must be preserved", path)
		Expect(bytes.Equal(actual, expected)).To(BeTrue(), "local file %s must remain unchanged", path)
	}
}
