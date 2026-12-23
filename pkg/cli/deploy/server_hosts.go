package deploy

import (
	"context"
	"crypto/x509"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/config"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/bootstrap"
	registry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/membership"
	certutils "github.com/kubeclipper/kubeclipper/pkg/utils/certs"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

const serverFilePath = "/etc/kubeclipper-server/kubeclipper-server.yaml"
const ownerPath = "/etc/kubeclipper-server/.kc-server-operation"

var safeDir = regexp.MustCompile(`^/[a-zA-Z0-9_./-]+$`)

func (t *topology) preflight(ctx context.Context) error {
	d := t.deployment
	for _, dir := range []string{d.TempDir, d.EtcdConfig.DataDir} {
		if !safeDir.MatchString(dir) || filepath.Clean(dir) != dir {
			return fmt.Errorf("unsafe server directory")
		}
	}
	names := map[string]bool{}
	for host := range t.current {
		s := t.current[host]
		t.servers[host] = s.Hostname
		names[s.Hostname] = true
		if s.Phase == membership.Pending || s.ID == t.plan.Isolated {
			continue
		}
		if _, err := t.serverFile(host); err != nil {
			return err
		}
	}
	if len(t.plan.Add) > 0 {
		if _, _, err := certutils.LoadCaCertAndKeyFromDisk(caList()[0]); err != nil {
			return err
		}
		if t.version == "" || d.PackageRegistry == "" {
			return fmt.Errorf("missing version or server package registry")
		}
	}
	if err := t.checkNewServers(names); err != nil {
		return err
	}
	return t.checkOwnership(ctx)
}
func (t *topology) cleanTarget(h string) error {
	if err := t.run(
		h,
		"test ! -e /etc/kubeclipper-server && test ! -e "+t.deployment.EtcdConfig.DataDir+"/member && "+
			"test ! -e /etc/kc-console && "+
			"test ! -e /usr/lib/systemd/system/kc-server.service && "+
			"test ! -e /usr/lib/systemd/system/kc-etcd.service && "+
			"test ! -e /etc/systemd/system/kc-etcd.service && "+
			"test ! -e /etc/systemd/system/kc-server.service",
	); err != nil {
		return fmt.Errorf("cannot verify a clean server target on %s", h)
	}
	return nil
}

func (t *topology) serverFile(h string) (map[string]any, error) {
	result, err := sshutils.SSHCmdWithSudo(t.sshConfig, h, "cat "+serverFilePath)
	var file map[string]any
	if err != nil || result.ExitCode != 0 || yaml.Unmarshal([]byte(result.Stdout), &file) != nil || file["serverID"] != t.current[h].ID {
		return nil, fmt.Errorf("cannot verify server ID on %s", h)
	}
	generic, ok := file["generic"].(map[string]any)
	if !ok || generic["bindAddress"] != h {
		return nil, fmt.Errorf("server address changed on %s", h)
	}
	if _, ok = file["etcd"].(map[string]any); !ok {
		return nil, fmt.Errorf("missing etcd config on %s", h)
	}
	return file, nil
}
func (t *topology) addresses(first string) []string {
	out := []string{t.clientAddress(first)}
	for h := range t.current {
		s := t.current[h]
		if h != first && s.Phase == membership.Active {
			out = append(out, t.clientAddress(h))
		}
	}
	slices.Sort(out[1:])
	return out
}
func (t *topology) writeServer(h, source string) error {
	f, err := t.serverFile(source)
	if err != nil {
		return err
	}
	f["serverID"] = t.current[h].ID
	generic, ok := f["generic"].(map[string]any)
	if !ok {
		return fmt.Errorf("missing generic settings")
	}
	generic["bindAddress"] = h
	etcd, ok := f["etcd"].(map[string]any)
	if !ok {
		return fmt.Errorf("missing etcd settings")
	}
	etcd["serverList"] = t.addresses(h)
	if h != source {
		if auth, ok := f["authentication"].(map[string]any); ok {
			delete(auth, "initialPassword")
		}
	}
	b, err := yaml.Marshal(f)
	if err != nil {
		return err
	}
	return sshutils.InstallConfig(t.sshConfig, h, serverFilePath, string(b))
}

func (t *topology) single(h string) *DeployOptions {
	d := *t.DeployOptions
	c := *d.deployment
	c.ServerIPs = []string{h}
	d.deployment = &c
	d.workDir = filepath.Join(c.TempDir, "kc-join-"+t.plan.ID)
	d.allNodes = []string{h}
	return &d
}

func (t *topology) stage(ctx context.Context, h string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d := t.single(h)
	if err := t.run(h, "test \"$(cat "+ownerPath+" 2>/dev/null)\" = "+t.plan.ID); err != nil {
		if err := t.cleanTarget(h); err != nil {
			return err
		}
		if err := sshutils.InstallConfig(t.sshConfig, h, ownerPath, t.plan.ID); err != nil {
			return err
		}
	}
	if err := bootstrap.InstallBootstrapAssetsFromRegistry(ctx, bootstrap.BootstrapInstallOptions{
		Registry:       d.deployment.PackageRegistry,
		RegistryConfig: d.packageRegistryConfig,
		ServerOnly:     true,
		ServerVersion:  t.version,
		Arch:           bootstrap.RuntimeArch(),
		SSH:            d.sshConfig,
		Hosts:          d.allNodes,
		RemoteTempDir:  d.workDir,
	}); err != nil {
		return err
	}
	if err := InstallPackageRegistryConfig(
		d.sshConfig,
		d.allNodes,
		d.packageRegistryConfig,
		registry.ServerConfigPath,
		d.deployment.TempDir,
	); err != nil {
		return err
	}
	ca, key, err := certutils.LoadCaCertAndKeyFromDisk(caList()[0])
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "kc-join-pki-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	both := []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}
	names := []string{h, t.servers[h]}
	groups := map[string][]certutils.Config{
		options.DefaultEtcdPKIPath: certList(options.DefaultEtcdPKIPath, options.Ca, names, map[string][]x509.ExtKeyUsage{
			options.EtcdServer:      both,
			options.EtcdPeer:        both,
			options.EtcdKcClient:    {x509.ExtKeyUsageClientAuth},
			options.EtcdHealthCheck: {x509.ExtKeyUsageClientAuth},
		}),
		options.DefaultKCPKIPath: kcServerCertList(
			append(names, options.KCServerAltName),
			map[string][]x509.ExtKeyUsage{options.KCServer: both},
		),
	}
	for path, group := range groups {
		for i := range group {
			group[i].Path = dir
			leaf, private, e := certutils.NewCaCertAndKeyFromRoot(group[i], ca, key)
			if e != nil {
				return e
			}
			if e := certutils.WriteCertAndKey(dir, group[i].BaseName, leaf, private); e != nil {
				return e
			}
		}
		if err := d.sendCertAndKey(group, path); err != nil {
			return err
		}
	}
	if err := d.sendCertAndKey(caList(), options.DefaultCaPath); err != nil {
		return err
	}
	return d.sendConsoleCert(caList(), options.DefaultCaPath)
}
func (t *topology) startEtcd(h string, members map[string]*clientv3.Member) error {
	d := t.single(h)
	d.servers = map[string]string{h: t.servers[h]}
	for host := range members {
		d.servers[host] = t.servers[host]
	}
	data, err := d.renderEtcdConfig(h, false, "existing")
	if err != nil {
		return err
	}
	if err := sshutils.InstallConfig(t.sshConfig, h, "/etc/kubeclipper-server/etcd.yaml", data); err != nil {
		return err
	}
	return utils.PrepareService(t.sshConfig, h, etcdUnitName, config.EtcdServiceTmpl, true)
}
func (t *topology) startServer(ctx context.Context, h string) error {
	if err := t.writeServer(h, t.source); err != nil {
		return err
	}
	if err := utils.PrepareService(t.sshConfig, h, serverUnitName, config.KcServerService, true); err != nil {
		return err
	}
	c, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := retryFunc(c, time.Second, "server health", h, t.waitServerRunning); err != nil {
		return err
	}
	d := t.single(h)
	d.servers = map[string]string{h: t.servers[h]}
	for host := range t.current {
		s := t.current[host]
		if s.Phase == membership.Active {
			d.servers[host] = s.Hostname
		}
	}
	if err := d.deployKcConsole(); err != nil {
		return err
	}
	return nil
}
func (t *topology) reconcile(ctx context.Context) error {
	data, err := t.getKcConsoleTemplateContent()
	if err != nil {
		return err
	}
	for h := range t.current {
		if stepErr := t.check(ctx, "", ""); stepErr != nil {
			return stepErr
		}
		if stepErr := t.writeServer(h, h); stepErr != nil {
			return stepErr
		}
		if stepErr := sshutils.InstallConfig(t.sshConfig, h, "/etc/kc-console/Caddyfile", data+"\n"); stepErr != nil {
			return stepErr
		}
		if stepErr := t.run(h, "systemctl restart kc-server", "systemctl restart kc-console"); stepErr != nil {
			return stepErr
		}
		c, cancel := context.WithTimeout(ctx, time.Minute)
		err = retryFunc(c, time.Second, "server health", h, t.waitServerRunning)
		cancel()
		if err != nil {
			return err
		}
	}
	return nil
}

func (t *topology) checkNewServers(names map[string]bool) error {
	for _, h := range t.plan.Add {
		t.deployment.ServerIDs[h] = t.plan.IDs[h]
		if s, ok := t.current[h]; ok && s.Phase == membership.Active {
			continue
		}
		name, err := sshutils.GetRemoteHostName(t.sshConfig, h)
		if err != nil {
			return err
		}
		name = strings.TrimSpace(name)
		if name == "" || strings.ContainsAny(name, ",= \r\n") || names[name] && t.servers[h] != name {
			return fmt.Errorf("invalid or duplicate hostname on %s", h)
		}
		names[name] = true
		t.servers[h] = name
		if t.run(h, "test \"$(cat "+ownerPath+" 2>/dev/null)\" = "+t.plan.ID) == nil {
			continue
		}
		if stepErr := t.cleanTarget(h); stepErr != nil {
			return stepErr
		}
		candidate := *t.DeployOptions
		c := *t.deployment
		candidate.deployment = &c
		c.ServerIPs = []string{h}
		ports, err := candidate.requiredPorts(h)
		if err != nil {
			return err
		}
		if err := checkPorts(t.sshConfig, h, ports); err != nil {
			return err
		}
	}

	return nil
}

func (t *topology) checkOwnership(ctx context.Context) error {
	members, err := t.members(ctx)
	if err != nil {
		return err
	}
	for h := range members {
		if _, known := t.current[h]; !known {
			if t.run(h, "test \"$(cat "+ownerPath+" 2>/dev/null)\" = "+t.plan.ID) != nil {
				return fmt.Errorf("unowned etcd peer at %s", h)
			}
		}
	}
	for h := range t.current {
		s := t.current[h]
		if s.ID == t.plan.Isolated && members[h] != nil {
			return t.check(ctx, h, "")
		}
	}

	return t.check(ctx, "", "")
}
