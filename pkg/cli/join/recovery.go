package join

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"

	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/deploy"
	"github.com/kubeclipper/kubeclipper/pkg/cli/logger"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/bootstrap"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

func (c *JoinOptions) installed(host string) (string, error) {
	result, err := sshutils.SSHCmdWithSudo(
		c.sshConfig,
		host,
		"if test -e "+bootstrap.AgentFile+"; then cat "+bootstrap.AgentFile+"; else echo absent; fi",
	)
	if err != nil || result.ExitCode != 0 {
		return "", fmt.Errorf("cannot inspect agent on %s", host)
	}
	known := c.deployment.Agents[host].AgentID
	if result.StdoutToString("") == "absent" {
		if known != "" {
			return "", fmt.Errorf("node %s exists but its installation is absent on %s", known, host)
		}
		return "", nil
	}
	var file struct {
		ID string `json:"agentID"`
	}
	if yaml.Unmarshal([]byte(result.Stdout), &file) != nil || file.ID == "" || known != "" && known != file.ID {
		return "", fmt.Errorf("agent identity mismatch on %s", host)
	}
	return c.verifyAgentCertificate(host, file.ID)
}
func (c *JoinOptions) verifyAgentCertificate(host, id string) (string, error) {
	ca, err := os.ReadFile(filepath.Join(options.HomeDIR, options.DefaultPath, options.DefaultCaPath, "ca.crt"))
	if err != nil {
		return "", err
	}
	roots := x509.NewCertPool()
	cert, e := sshutils.SSHCmdWithSudo(c.sshConfig, host, "cat /etc/kubeclipper-agent/pki/agent/agent.crt")
	b, _ := pem.Decode([]byte(cert.Stdout))
	if e != nil || cert.ExitCode != 0 || b == nil || !roots.AppendCertsFromPEM(ca) {
		return "", fmt.Errorf("missing trusted agent certificate on %s", host)
	}
	leaf, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return "", err
	}
	if _, err = leaf.Verify(
		x509.VerifyOptions{Roots: roots, DNSName: host, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}},
	); err != nil ||
		leaf.Subject.CommonName != "system:kc-agent:"+id {
		return "", fmt.Errorf("agent certificate mismatch on %s", host)
	}
	return id, nil
}

const registrationTimeout = 90 * time.Second

func (c *JoinOptions) installOrResume(host, version string, meta options.Metadata) error {
	// Serialize SSH installers on the host, even across management machines.
	const lock = "/run/kcctl-join-agent.lock"
	if err := sshutils.DefaultWalk(sshutils.SSHCmdWithSudo(c.sshConfig, host, "mkdir -m 700 "+lock)); err != nil {
		return fmt.Errorf("cannot reserve %s; check for a running join or stale %s: %w", host, lock, err)
	}
	defer func() {
		if err := sshutils.DefaultWalk(sshutils.SSHCmdWithSudo(c.sshConfig, host, "rmdir "+lock)); err != nil {
			logger.Warnf("Failed to release join lock on %s: %v", host, err)
		}
	}()
	id, err := c.installed(host)
	if err != nil {
		return err
	}
	if id != "" {
		meta.AgentID = id
		if c.deployment.Agents[host].AgentID == id {
			ctx, cancel := context.WithTimeout(context.Background(), registrationTimeout)
			defer cancel()
			return deploy.WaitRegistered(ctx, c.client, host, meta, time.Now().Add(-time.Minute))
		}
		// A signed install exists but registration did not finish. Reuse its
		// identity and settings; do not reissue keys or rewrite its network.
		return c.enableAgent(host, meta)
	}
	meta.AgentID = uuid.New().String()
	if err := c.agentNodeFiles(host, meta, version); err != nil {
		return err
	}
	return c.enableAgent(host, meta)
}
