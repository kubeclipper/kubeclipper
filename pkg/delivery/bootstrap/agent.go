package bootstrap

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	deliveryregistry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	certutils "github.com/kubeclipper/kubeclipper/pkg/utils/certs"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

const AgentFile = "/etc/kubeclipper-agent/kubeclipper-agent.yaml"

// StageAgent installs a new agent. The caller supplies its own CA and controls service startup.
func StageAgent(ctx context.Context, ssh *sshutils.SSH, host, version, caPath string,
	d *options.Deployment, meta options.Metadata, registry *deliveryregistry.Config) error {
	hosts := []string{host}
	if err := InstallBootstrapAssetsFromRegistry(ctx, BootstrapInstallOptions{
		Registry: d.PackageRegistry, ServerVersion: version, SSH: ssh, Hosts: hosts, RegistryConfig: registry, RemoteTempDir: d.TempDir,
	}); err != nil {
		return fmt.Errorf("install bootstrap agent from registry: %w", err)
	}
	if err := InstallRegistryConfig(ssh, hosts, registry, deliveryregistry.AgentConfigPath); err != nil {
		return err
	}
	sources, err := signAgentCerts(caPath, host, meta.AgentID)
	if err != nil {
		return err
	}
	if err := InstallAgentFiles(ssh, host, sources); err != nil {
		return err
	}
	return InstallAgentConfig(ssh, host, d, meta)
}

func InstallRegistryConfig(ssh *sshutils.SSH, hosts []string, cfg *deliveryregistry.Config, dest string) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(cfg) //nolint:gosec // Delivered on stdin to a private file over authenticated SSH.
	if err != nil {
		return err
	}
	return sshutils.RunOnHosts("install package registry config", hosts, func(host string) error {
		return sshutils.InstallConfig(ssh, host, dest, string(data))
	})
}

func InstallAgentConfig(ssh *sshutils.SSH, host string, d *options.Deployment, meta options.Metadata) error {
	data, err := d.GetKcAgentConfigTemplateContent(meta)
	if err != nil {
		return err
	}
	return sshutils.InstallConfig(ssh, host, AgentFile, data)
}

func InstallAgentFiles(ssh *sshutils.SSH, host string, sources []string) error {
	dest := filepath.Join(options.DefaultKcAgentConfigPath, options.DefaultAgentPKIPath)
	for _, src := range sources {
		if err := ssh.CopySudo(host, src, filepath.Join(dest, filepath.Base(src))); err != nil {
			return err
		}
	}
	return nil
}

func signAgentCerts(caPath, ip, agentID string) ([]string, error) {
	caConfig := certutils.Config{Path: caPath, BaseName: options.Ca, CommonName: options.Ca}
	caCert, caKey, err := certutils.LoadCaCertAndKeyFromDisk(caConfig)
	if err != nil {
		return nil, fmt.Errorf("load KubeClipper CA: %w", err)
	}
	certConfig := AgentCertificate(caPath, ip, agentID)
	if err := certutils.SignCertificates([]certutils.Config{certConfig}, caCert, caKey); err != nil {
		return nil, err
	}
	return AgentFiles(caPath, agentID), nil
}

func AgentCertificate(caPath, ip, agentID string) certutils.Config {
	altNames := certutils.AltNames{DNSNames: map[string]string{agentID: agentID}, IPs: map[string]net.IP{}}
	if parsed := net.ParseIP(ip); parsed != nil {
		altNames.IPs[parsed.String()] = parsed
	}
	return certutils.Config{
		Path: agentPKI(caPath, agentID), BaseName: "agent",
		CAName: options.Ca, CommonName: "system:kc-agent:" + agentID, Organization: []string{"system:kc-agents"},
		Year: 100, AltNames: altNames, Usages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
	}
}

func AgentFiles(caPath, agentID string) []string {
	dir := agentPKI(caPath, agentID)
	return []string{
		filepath.Join(caPath, options.Ca+".crt"),
		filepath.Join(dir, "agent.crt"),
		filepath.Join(dir, "agent.key"),
	}
}

func agentPKI(caPath, agentID string) string { return filepath.Join(caPath, "agents", agentID) }
