package bootstrap

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	agentconfig "github.com/kubeclipper/kubeclipper/pkg/agent/config"
	"github.com/kubeclipper/kubeclipper/pkg/cli/logger"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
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

func ReserveAgent(ssh *sshutils.SSH, host string) (func(), error) {
	return ReserveHost(ssh, host, "/run/kcctl-join-agent.lock")
}

// ReserveHost serializes SSH operations on one host across management machines.
func ReserveHost(ssh *sshutils.SSH, host, lock string) (func(), error) {
	lock = sshutils.ShellArg(lock)
	// Use shell noclobber for exclusive creation. Some mkdir implementations
	// report success when a concurrent caller creates the directory first.
	if err := sshutils.DefaultWalk(sshutils.SSHCmdWithSudo(ssh, host, "umask 077 && set -C && : > "+lock)); err != nil {
		return nil, fmt.Errorf("cannot reserve %s; check for a running operation or stale %s: %w", host, lock, err)
	}
	return func() {
		if err := sshutils.DefaultWalk(sshutils.SSHCmdWithSudo(ssh, host, "rm -- "+lock)); err != nil {
			logger.Warnf("Failed to release reservation on %s: %v", host, err)
		}
	}, nil
}

// InstalledAgent distinguishes an absent configuration from a failed SSH probe.
func InstalledAgent(ssh *sshutils.SSH, host, caPath string) (options.Metadata, error) {
	var empty options.Metadata
	const inspect = "if test -e " + AgentFile + "; then cat " + AgentFile +
		"; elif test ! -e /usr/lib/systemd/system/kc-agent.service && test ! -e /etc/kubeclipper-agent/pki/agent/agent.crt; " +
		"then echo absent; else exit 1; fi"
	result, err := sshutils.SSHCmdWithSudo(ssh, host, inspect)
	if err != nil || result.ExitCode != 0 {
		return empty, fmt.Errorf("cannot inspect agent on %s", host)
	}
	if result.StdoutToString("") == "absent" {
		return empty, nil
	}
	meta, err := agentMetadata([]byte(result.Stdout))
	if err != nil {
		return empty, fmt.Errorf("invalid agent configuration on %s: %w", host, err)
	}
	if certErr := verifyAgentCertificate(ssh, host, meta.AgentID, caPath); certErr != nil {
		return empty, certErr
	}
	return meta, nil
}

func agentMetadata(data []byte) (options.Metadata, error) {
	var empty options.Metadata
	cfg, err := agentconfig.LoadFromBytes(data)
	if err != nil || cfg.AgentID == "" || cfg.APIServer == nil {
		return empty, fmt.Errorf("missing agent identity or API settings")
	}
	_, raw, err := net.SplitHostPort(cfg.APIServer.LogAddress)
	port, e := strconv.ParseUint(raw, 10, 16)
	if err != nil || e != nil || port == 0 {
		return empty, fmt.Errorf("invalid installed agent log address")
	}
	cfg.Metadata.AgentID = cfg.AgentID
	cfg.Metadata.AgentLogPort = int(port)
	return cfg.Metadata, nil
}
func verifyAgentCertificate(ssh *sshutils.SSH, host, id, caPath string) error {
	ca, err := os.ReadFile(filepath.Join(caPath, "ca.crt"))
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	cert, e := sshutils.SSHCmdWithSudo(ssh, host, "cat /etc/kubeclipper-agent/pki/agent/agent.crt")
	b, _ := pem.Decode([]byte(cert.Stdout))
	if e != nil || cert.ExitCode != 0 || b == nil || !roots.AppendCertsFromPEM(ca) {
		return fmt.Errorf("missing trusted agent certificate on %s", host)
	}
	leaf, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return err
	}
	if _, err = leaf.Verify(
		x509.VerifyOptions{Roots: roots, DNSName: host, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}},
	); err != nil ||
		leaf.Subject.CommonName != "system:kc-agent:"+id {
		return fmt.Errorf("agent certificate mismatch on %s", host)
	}
	return nil
}

type NodeRemover interface {
	DeleteNodeBound(context.Context, string, string) error
}

func RemoveAgent(ssh *sshutils.SSH, host, logDir string) error {
	// 1. remove agent
	cmdList := []string{
		"sh -c " + sshutils.ShellArg(utils.StopAndDisableUnit) + " sh kc-agent.service /usr/lib/systemd/system/kc-agent.service",
		"rm -rf /usr/local/bin/kubeclipper-agent /etc/kubeclipper-agent /usr/lib/systemd/system/kc-agent.service " + logDir,
		"systemctl daemon-reload",
	}

	for _, command := range cmdList {
		if err := sshutils.DefaultWalk(sshutils.SSHCmdWithSudo(ssh, host, command)); err != nil {
			return fmt.Errorf("remove agent on %s: %w", host, err)
		}
	}
	return nil
}

const marker = "/var/lib/kcctl/agent-drain"

func AgentRemoved(ssh *sshutils.SSH, host, id, uid string) bool {
	receipt := id + " " + uid
	probe := "test ! -e " + AgentFile + " && test ! -e /usr/local/bin/kubeclipper-agent && " +
		"test ! -e /usr/lib/systemd/system/kc-agent.service && test \"$(cat " + marker + ")\" = " + sshutils.ShellArg(
		receipt,
	)
	return sshutils.DefaultWalk(sshutils.SSHCmdWithSudo(ssh, host, probe)) == nil
}
func DrainAgent(ssh *sshutils.SSH, host, id, uid string, writer NodeRemover, verify, remove func() error) error {
	if id == "" || uid == "" || net.ParseIP(host) == nil {
		return fmt.Errorf("missing agent identity or management address")
	}
	release, err := ReserveAgent(ssh, host)
	if err != nil {
		return err
	}
	defer release()
	// Preserve proof of the checked installation until the UID-conditional
	// API deletion commits. A retry after uninstall must not run rm again.

	receipt := id + " " + uid
	if err = verify(); err != nil {
		if !AgentRemoved(ssh, host, id, uid) {
			return err
		}
		remove = nil
	} else if saveErr := sshutils.InstallConfig(ssh, host, marker, receipt); saveErr != nil {
		return fmt.Errorf("remove agent on %s failed to save node identity: %w", host, saveErr)
	}
	if remove != nil {
		if stepErr := remove(); stepErr != nil {
			return stepErr
		}
	}
	err = writer.DeleteNodeBound(context.TODO(), id, uid)
	if err != nil {
		return fmt.Errorf("delete node %s failed: %w", id, err)
	}
	if cleanupErr := sshutils.DefaultWalk(
		sshutils.SSHCmdWithSudo(ssh, host, "test \"$(cat "+marker+")\" = "+sshutils.ShellArg(receipt)+" && rm -f "+marker),
	); cleanupErr != nil {
		logger.Warnf("Failed to clear drain receipt on %s: %v", host, cleanupErr)
	}
	return nil
}
