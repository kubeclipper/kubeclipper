package join

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/google/uuid"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/deploy"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/bootstrap"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

func (c *JoinOptions) installed(host string) (options.Metadata, error) {
	m, err := bootstrap.InstalledAgent(c.sshConfig, host, filepath.Join(options.HomeDIR, options.DefaultPath, options.DefaultCaPath))
	if known := c.deployment.Agents[host].AgentID; err == nil && known != "" && known != m.AgentID {
		return m, fmt.Errorf("agent identity mismatch on %s", host)
	}
	return m, err
}

const registrationTimeout = 90 * time.Second

func (c *JoinOptions) installOrResume(host, version string, meta options.Metadata) error {
	release, err := bootstrap.ReserveAgent(c.sshConfig, host)
	if err != nil {
		return err
	}
	defer release()
	installed, err := c.installed(host)
	if err != nil {
		return err
	}
	if installed.AgentID != "" {
		if c.deployment.Agents[host].AgentID == installed.AgentID {
			started := time.Now()
			if err := sshutils.DefaultWalk(sshutils.SSHCmdWithSudo(c.sshConfig, host, "systemctl is-active --quiet kc-agent.service")); err != nil {
				return fmt.Errorf("registered agent on %s is not running: %w", host, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), registrationTimeout)
			defer cancel()
			return deploy.WaitRegistered(ctx, c.client, host, installed, started)
		}
		return c.enableAgent(host, installed)
	}
	meta.AgentID = uuid.New().String()
	if err := c.agentNodeFiles(host, meta, version); err != nil {
		return err
	}
	return c.enableAgent(host, meta)
}
