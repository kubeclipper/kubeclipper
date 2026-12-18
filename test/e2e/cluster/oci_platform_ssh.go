package cluster

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	cliconfig "github.com/kubeclipper/kubeclipper/pkg/cli/config"
	"github.com/kubeclipper/kubeclipper/pkg/cli/deploy"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

var _ = ginkgo.Describe("[OCI-PlatformSSH] [Serial]", func() {
	ginkgo.It("[1.3-11] deploys with a key and with password-based non-root sudo on a custom SSH port", func() {
		Expect(os.Getenv("KC_E2E_DISPOSABLE_PLATFORM")).To(Equal("1"), "SSH deployment requires a dedicated clean VM")
		revision := os.Getenv("KC_E2E_BACKEND_REVISION")
		Expect(revision).To(MatchRegexp("^[0-9a-f]{40}$"))

		var key, password options.DeployConfig
		read := func(variable string, config *options.DeployConfig) []byte {
			data, err := os.ReadFile(os.Getenv(variable))
			Expect(err == nil).To(BeTrue(), "provide the dedicated fixture file in %s", variable)
			Expect(yaml.Unmarshal(data, config) == nil).To(BeTrue(), "%s must be valid deploy YAML", variable)
			Expect(config.ServerIPs).To(HaveLen(1))
			Expect(net.ParseIP(config.ServerIPs[0]).To4()).NotTo(BeNil())
			Expect(config.Agents.ListIP()).To(Equal(config.ServerIPs))
			Expect(config.SSHConfig).NotTo(BeNil())
			Expect(config.PackageRegistry).NotTo(BeEmpty())
			return data
		}
		keyData := read("KC_E2E_PLATFORM_SSH_KEY_CONFIG", &key)
		passwordData := read("KC_E2E_PLATFORM_SSH_PASSWORD_CONFIG", &password)
		Expect(key.SSHConfig.PkFile).To(BeAnExistingFile())
		Expect(key.SSHConfig.Password == "").To(BeTrue(), "the key variant must authenticate with its key")
		Expect(password.SSHConfig.User).NotTo(BeEmpty())
		Expect(password.SSHConfig.User).NotTo(Equal("root"))
		Expect(password.SSHConfig.Password != "" && password.SSHConfig.PkFile == "" && password.SSHConfig.PrivateKey == "").To(BeTrue(), "the password variant must authenticate exclusively with its password")
		Expect(password.SSHConfig.Port).To(BeNumerically(">", 0))
		Expect(password.SSHConfig.Port).To(BeNumerically("<=", 65535))
		Expect(password.SSHConfig.Port).NotTo(Equal(22))

		ginkgo.By("Deploying and cleaning the isolated platform using an SSH key")
		checkOCIPlatformSSH(key, keyData, revision)
		ginkgo.By("Deploying and cleaning with a non-root account, password sudo, and a custom SSH port")
		checkOCIPlatformSSH(password, passwordData, revision)
	})
})

func checkOCIPlatformSSH(input options.DeployConfig, data []byte, revision string) {
	ctx, cancel := context.WithTimeout(context.Background(), 23*time.Minute)
	defer cancel()
	server := input.ServerIPs[0]
	hostname := runOCIHostCommand(ctx, server, "hostname && "+ociCleanPlatform)
	Expect(hostname).NotTo(BeEmpty())
	home, err := os.MkdirTemp("", "kc-e2e-platform-ssh-")
	Expect(err).NotTo(HaveOccurred())
	defer os.RemoveAll(home)
	configPath := filepath.Join(home, "deploy.yaml")
	Expect(os.WriteFile(configPath, data, 0600)).To(Succeed())
	run := func(timeout time.Duration, args ...string) (string, error) {
		call, done := context.WithTimeout(ctx, timeout)
		defer done()
		command := exec.CommandContext(call, "kcctl", args...)
		command.Env = append(os.Environ(), "HOME="+home)
		output, err := command.CombinedOutput()
		return string(output), err
	}
	_, err = run(16*time.Minute, "deploy", "--deploy-config", configPath, "-y")
	Expect(err).NotTo(HaveOccurred(), "kcctl deploy failed for SSH user %s on port %d", input.SSHConfig.User, input.SSHConfig.Port)
	cfg, err := cliconfig.TryLoadFromFile(filepath.Join(home, options.DefaultPath, options.DefaultConfig))
	Expect(err).NotTo(HaveOccurred())
	client, err := kc.FromConfig(*cfg)
	Expect(err).NotTo(HaveOccurred())
	info, err := client.Version(ctx)
	Expect(err).NotTo(HaveOccurred())
	Expect(info.GitCommit).To(Equal(revision))
	Expect(client.Healthz(ctx)).To(Succeed())
	baseline, err := deploy.GetDeployConfig(ctx, client, false)
	Expect(err).NotTo(HaveOccurred())
	Expect(baseline.ServerIPs).To(Equal(input.ServerIPs))
	agent := waitForOCIDrainAgent(ctx, client, baseline.Agents[server].AgentID)
	Expect(agent.Status.NodeInfo.Hostname).To(Equal(hostname))
	runOCIHostCommand(ctx, server, "for unit in kc-server kc-etcd kc-agent kc-console; do systemctl is-active --quiet \"$unit\" || exit 1; done")

	output, err := run(5*time.Minute, "clean", "--all")
	Expect(err).NotTo(HaveOccurred(), "kcctl clean failed for SSH user %s on port %d", input.SSHConfig.User, input.SSHConfig.Port)
	Expect(strings.Contains(output, "clean successful")).To(BeTrue(), "kcctl clean must finish")
	runOCIHostCommand(ctx, server, ociCleanPlatform)
}
