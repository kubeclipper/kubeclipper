package deploy

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/pkg/cli/config"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	"github.com/kubeclipper/kubeclipper/pkg/membership"
	certutils "github.com/kubeclipper/kubeclipper/pkg/utils/certs"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

const serverFilePath = "/etc/kubeclipper-server/kubeclipper-server.yaml"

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
		names[s.Hostname] = true
		if _, err := t.serverFile(host); err != nil {
			return err
		}
	}
	if len(t.add) > 0 {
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
	return t.check(ctx, "", "")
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
	d.servers = map[string]string{h: t.servers[h]}
	for host := range t.current {
		d.servers[host] = t.servers[host]
	}
	d.workDir = filepath.Join(c.TempDir, "kc-join-"+c.ServerIDs[h])
	d.allNodes = []string{h}
	return &d
}

func (t *topology) stage(ctx context.Context, h string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d := t.single(h)
	if err := t.cleanTarget(h); err != nil {
		return err
	}
	if err := d.installPackages(ctx, t.version); err != nil {
		return err
	}
	if err := d.sendPackageRegistryConfig(); err != nil {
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
	return d.sendServerCertificates(ca, key, dir)
}

func (t *topology) startEtcd(h string) error {
	d := t.single(h)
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
	if err := t.startServerService(ctx, h); err != nil {
		return err
	}
	return t.single(h).deployKcConsole()
}
func (t *topology) reconcile(ctx context.Context) error {
	data, err := t.getKcConsoleTemplateContent()
	if err != nil {
		return err
	}
	for h := range t.current {
		// The last addition already started with the complete membership.
		if len(t.add) > 0 && h == t.add[len(t.add)-1] {
			continue
		}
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
	for _, h := range t.add {
		name, err := sshutils.GetRemoteHostName(t.sshConfig, h)
		if err != nil {
			return err
		}
		name = strings.TrimSpace(name)
		if name == "" || strings.ContainsAny(name, ",= \r\n") || names[name] {
			return fmt.Errorf("invalid or duplicate hostname on %s", h)
		}
		names[name] = true
		t.servers[h] = name
		if stepErr := t.cleanTarget(h); stepErr != nil {
			return stepErr
		}
		ports, err := t.single(h).requiredPorts(h)
		if err != nil {
			return err
		}
		if err := checkPorts(t.sshConfig, h, ports); err != nil {
			return err
		}
	}

	return nil
}
