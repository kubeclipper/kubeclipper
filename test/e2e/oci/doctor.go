package oci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/config"
	"github.com/kubeclipper/kubeclipper/pkg/cli/deploy"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/test/framework"
)

var _ = ginkgo.Describe("[OCI-Doctor] [Serial]", func() {
	f := framework.NewDefaultFramework("oci-doctor")
	ginkgo.It("[1.3-08] reports real service and etcd probe failures under password-login credentials", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		requirePlatformCandidate(ctx, f.Client)
		serverSSH := os.Getenv("KC_E2E_DOCTOR_SERVER_SSH")
		agentSSH := os.Getenv("KC_E2E_DOCTOR_AGENT_SSH")
		agentID := os.Getenv("KC_E2E_DOCTOR_AGENT_ID")
		Expect(serverSSH != "" && agentSSH != "" && agentID != "").To(BeTrue(), "assign the dedicated Server, Agent SSH destinations and Agent ID")

		cfg, err := config.TryLoadFromFile(options.DefaultConfigPath)
		Expect(err).NotTo(HaveOccurred(), "load the candidate password-login context")
		current := cfg.Contexts[cfg.CurrentContext]
		Expect(current).NotTo(BeNil())
		auth := cfg.AuthInfos[current.AuthInfo]
		Expect(auth).NotTo(BeNil())
		hasToken := auth.Token != ""
		hasClientCredentials := auth.ClientCertificate != "" || len(auth.ClientCertificateData) != 0 || auth.ClientKey != "" || len(auth.ClientKeyData) != 0
		Expect(hasToken && !hasClientCredentials).To(BeTrue(), "use a bearer-only context obtained via kcctl login")

		deployed, err := deploy.GetDeployConfig(ctx, f.Client, false)
		Expect(err).NotTo(HaveOccurred(), "read the real deployment configuration")
		Expect(deployed.ServerIPs).To(HaveLen(1))
		Expect(deployed.EtcdConfig).NotTo(BeNil())
		Expect(deployed.Agents).To(HaveLen(1), "run on an isolated one-Server, one-Agent deployment")
		agents, err := f.Client.DescribeNode(ctx, agentID)
		Expect(err).NotTo(HaveOccurred())
		Expect(agents.Items).To(HaveLen(1))
		node := agents.Items[0]
		Expect(doctorHostCommand(ctx, agentSSH, "hostname")).To(Equal(node.Status.NodeInfo.Hostname))
		agentIPs := strings.Fields(doctorHostCommand(ctx, agentSSH, "hostname -I"))
		for ip := range deployed.Agents {
			Expect(agentIPs).To(ContainElement(ip))
		}
		serverIP := deployed.ServerIPs[0]
		Expect(net.ParseIP(serverIP)).NotTo(BeNil())
		Expect(strings.Fields(doctorHostCommand(ctx, serverSSH, "hostname -I"))).To(ContainElement(serverIP))
		etcdEndpoint := "https://" + net.JoinHostPort(serverIP, strconv.Itoa(deployed.EtcdConfig.ClientPort))
		checkEtcd := func(executable string) {
			command := fmt.Sprintf("sudo -n %s --endpoints=%s --cacert=/etc/kubeclipper-server/pki/ca.crt --cert=/etc/kubeclipper-server/pki/etcd/kube-etcd-healthcheck-client.crt --key=/etc/kubeclipper-server/pki/etcd/kube-etcd-healthcheck-client.key --dial-timeout=3s --command-timeout=5s --write-out=json endpoint health", executable, etcdEndpoint)
			var checks []struct {
				Health bool `json:"health"`
			}
			Expect(json.Unmarshal([]byte(doctorHostCommand(ctx, serverSSH, command)), &checks)).To(Succeed())
			Expect(checks).To(HaveLen(1))
			Expect(checks[0].Health).To(BeTrue())
		}

		ginkgo.By("Comparing doctor to direct API liveness, systemd state and TLS etcd health")
		Expect(f.Client.Healthz(ctx)).To(Succeed())
		ready := false
		for _, condition := range node.Status.Conditions {
			ready = ready || condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue
		}
		Expect(ready).To(BeTrue())
		doctorHostCommand(ctx, serverSSH, "systemctl is-active --quiet kc-server && systemctl is-active --quiet kc-etcd")
		doctorHostCommand(ctx, agentSSH, "systemctl is-active --quiet kc-agent")
		checkEtcd("/usr/local/bin/etcdctl")
		checkHealthy := func() {
			checkDoctorOutput(ctx, 0, `(?m)^Overall\s*:\s*Healthy$`, `(?m)^\[OK\]\s+kc-etcd\s+1/1 members healthy$`, `(?m)^\[OK\]\s+kc-agent\s+1/1 agents healthy$`)
		}
		checkHealthy()

		ginkgo.By("Stopping the dedicated Agent and checking the SSH-backed service failure")
		func() {
			doctorHostCommand(ctx, agentSSH, "sudo -n systemd-run --quiet --on-active=2m /bin/systemctl start kc-agent")
			defer doctorHostCommand(context.Background(), agentSSH, "sudo -n systemctl start kc-agent")
			doctorHostCommand(ctx, agentSSH, "sudo -n systemctl stop kc-agent && ! systemctl is-active --quiet kc-agent")
			checkDoctorOutput(ctx, 1, `(?m)^\[FAIL\]\s+kc-agent\s+0/1 agent services running`, `kc-agent on .+ is not running`)
		}()

		ginkgo.By("Keeping etcd running with the remote probe executable temporarily unavailable")
		func() {
			const backup = "/usr/local/bin/etcdctl.oci-doctor"
			const restore = "if test -e " + backup + "; then mv -- " + backup + " /usr/local/bin/etcdctl; fi"
			doctorHostCommand(ctx, serverSSH, "sudo -n test ! -e "+backup)
			doctorHostCommand(ctx, serverSSH, "sudo -n systemd-run --quiet --on-active=2m /bin/sh -c '"+restore+"'")
			defer doctorHostCommand(context.Background(), serverSSH, "sudo -n /bin/sh -c '"+restore+"'")
			doctorHostCommand(ctx, serverSSH, "sudo -n mv -- /usr/local/bin/etcdctl "+backup)
			checkEtcd(backup)
			checkDoctorOutput(ctx, 1, `(?m)^\[UNKNOWN\]\s+kc-etcd\s+1/1 member services running`, `etcdctl or health-check credentials are unavailable on `)
		}()
		checkHealthy()
	})
})

func doctorHostCommand(ctx context.Context, host, command string) string {
	call, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	output, err := exec.CommandContext(call, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8", "--", host, command).Output()
	Expect(err).NotTo(HaveOccurred(), "fixture SSH command failed on %s", host)
	return strings.TrimSpace(string(output))
}

func checkDoctorOutput(ctx context.Context, code int, patterns ...string) {
	call, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	output, err := exec.CommandContext(call, "kcctl", "doctor").Output()
	exitCode := 0
	if err != nil {
		var failure *exec.ExitError
		Expect(errors.As(err, &failure)).To(BeTrue(), "execute the candidate kcctl doctor")
		exitCode = failure.ExitCode()
	}
	Expect(exitCode).To(Equal(code))
	for _, pattern := range patterns {
		match, err := regexp.Match(pattern, output)
		Expect(err).NotTo(HaveOccurred())
		Expect(match).To(BeTrue(), "doctor output did not match %s", pattern)
	}
}
