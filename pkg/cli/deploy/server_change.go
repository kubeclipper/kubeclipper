package deploy

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/pkg/cli/config"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/sudo"
	registry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/membership"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

const (
	serverChangeTimeout = 30 * time.Minute
	memberListTimeout   = 10 * time.Second
)

type ServerChange struct {
	hosts  []string
	remove bool
	DryRun bool

	files *registry.FileOptions
}

func (o *ServerChange) Flags(cmd *cobra.Command, remove bool, files *registry.FileOptions) {
	o.remove, o.files = remove, files
	help := "New server IP addresses, comma-separated"
	if remove {
		help = "Server IDs to retire (preserves co-located agents)"
	}
	cmd.Flags().StringSliceVar(&o.hosts, "server", nil, help)
	cmd.Flags().
		BoolVar(&o.DryRun, "dry-run", false, "Preview agent targets without SSH, or run server preflight without changing membership")
}

type topology struct {
	*DeployOptions
	api                        *kc.Client
	db                         *clientv3.Client
	current                    map[string]membership.Server
	source, version, clusterID string
	add, remove                []string
	switchAPI                  bool
}

func (t *topology) selectHosts(items []membership.Server, endpoint string, o *ServerChange) error {
	t.current = make(map[string]membership.Server, len(items))
	for i := range items {
		s := items[i]
		if !s.Ready || s.Phase != membership.Active {
			return fmt.Errorf("server %s is not ready and active", s.ID)
		}
		t.current[s.Address] = s
		t.clusterID = s.ClusterID
		t.servers[s.Address] = s.Hostname
		if o.remove && slices.Contains(o.hosts, s.ID) {
			t.remove = append(t.remove, s.Address)
			if strings.TrimRight(endpoint, "/") == s.Endpoint {
				t.switchAPI = true
			}
		} else {
			t.source = s.Address
		}
	}
	if t.source == "" {
		return fmt.Errorf("cannot remove the last server")
	}
	if o.remove {
		if len(t.remove) != len(o.hosts) {
			return fmt.Errorf("unknown or repeated server ID, check kcctl get servers")
		}
		return nil
	}
	for _, h := range o.hosts {
		if !validServerIP(h) || net.ParseIP(h).IsLoopback() || t.deployment.ServerIDs[h] != "" {
			return fmt.Errorf("invalid or duplicate server address %q", h)
		}
		t.deployment.ServerIDs[h] = uuid.New().String()
	}
	t.add = o.hosts
	return nil
}

func (o *ServerChange) Run(parent context.Context, cli *options.CliOptions, flags options.SSHFlags, streams options.IOStreams) error {
	if len(o.hosts) == 0 {
		return fmt.Errorf("specify --server for a server operation")
	}
	ctx, cancel := context.WithTimeout(parent, serverChangeTimeout)
	defer cancel()
	if err := cli.Complete(); err != nil {
		return err
	}
	raw := cli.ToRawConfig()
	api, err := kc.FromConfig(raw)
	if err != nil {
		return err
	}
	conn := raw.Servers[raw.Contexts[raw.CurrentContext].Server]
	if conn.InsecureSkipTLSVerify || !strings.HasPrefix(conn.Server, "https://") {
		return fmt.Errorf("verified HTTPS is required for server changes")
	}
	d, items, err := loadServers(ctx, api)
	if err != nil {
		return err
	}
	t := &topology{DeployOptions: NewDeployOptions(streams), api: api}
	t.deployment = d
	if selectErr := t.selectHosts(items, conn.Server, o); selectErr != nil {
		return selectErr
	}
	return t.runChange(ctx, cli, flags, o)
}

func (t *topology) runChange(ctx context.Context, cli *options.CliOptions, flags options.SSHFlags, o *ServerChange) error {
	streams := t.IOStreams
	tlsConfig, err := t.etcdHealthTLSConfig()
	if err != nil {
		return err
	}
	cfg := clientv3.Config{
		Endpoints:   t.etcdEndpoints(),
		TLS:         tlsConfig,
		DialTimeout: 5 * time.Second,
		DialOptions: []grpc.DialOption{grpc.WithContextDialer(dialDirect)},
	}
	db, err := clientv3.New(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	t.db = db
	if prepErr := t.prepare(ctx, o, streams, flags); prepErr != nil {
		return prepErr
	}
	before := len(t.current)
	after := before + len(t.add) - len(t.remove)
	fmt.Fprintf(streams.Out, "Servers %d -> %d, add %v, retire %v\n", before, after, t.add, t.remove)
	if err = ConfirmSize(streams, before, after, options.AssumeYes || o.DryRun, o.remove); err != nil || o.DryRun {
		return err
	}
	if err = t.apply(ctx, cli); err != nil {
		return fmt.Errorf("server change stopped, inspect kcctl get servers and etcd membership before retrying: %w", err)
	}
	return nil
}

func (t *topology) prepare(ctx context.Context, o *ServerChange, streams options.IOStreams, flags options.SSHFlags) error {
	hosts := slices.Concat(t.deployment.ServerIPs, t.add)
	targets, err := flags.Targets(hosts, nil, false)
	if err != nil {
		return err
	}
	t.targets = targets
	t.sshConfig = sshutils.ForHosts(targets)
	for _, host := range hosts {
		if validateErr := targets[host].ValidateTarget(host); validateErr != nil {
			return validateErr
		}
	}
	if o.DryRun {
		// Read-only preflight must not persist credentials or prompt for replacements.
		streams.In = nil
		for _, access := range t.targets {
			access.RememberCredentials = false
		}
	}
	if stepErr := sudo.PreCheckError("sudo", t.sshConfig, streams, hosts); stepErr != nil {
		return stepErr
	}
	if len(t.add) > 0 {
		v, e := t.api.Version(ctx)
		if e != nil {
			return e
		}
		t.version = v.GitVersion
		t.packageRegistryConfig, err = options.ResolvePackageRegistry(t.deployment.PackageRegistry, o.files)
		if err != nil {
			return err
		}
	}
	return t.preflight(ctx)
}

func (t *topology) switchClient(ctx context.Context, cli *options.CliOptions) error {
	raw := cli.ToRawConfig()
	conn := raw.Servers[raw.Contexts[raw.CurrentContext].Server]
	// Switch only a literal retiring URL. Leave VIPs, proxies and tunnels intact.
	replacement := t.current[t.source]
	conn.Server = replacement.Endpoint
	next, e := kc.FromConfig(raw)
	if e != nil {
		return e
	}
	probe, e := next.Servers(ctx)
	if e != nil {
		return e
	}
	if !slices.ContainsFunc(probe.Items, func(item membership.Server) bool {
		return item.UID == replacement.UID && item.ClusterID == replacement.ClusterID && item.Ready
	}) {
		return fmt.Errorf("cannot verify surviving API")
	}
	data, e := yaml.Marshal(raw)
	if e != nil {
		return e
	}
	if e := config.WritePrivateFile(cli.Config, data); e != nil {
		return e
	}
	t.api = next

	return nil
}

func (t *topology) apply(ctx context.Context, cli *options.CliOptions) error {
	if err := t.check(ctx, "", ""); err != nil {
		return err
	}
	if t.switchAPI {
		if err := t.switchClient(ctx, cli); err != nil {
			return err
		}
	}
	t.db.SetEndpoints(t.addresses(t.source)...)
	for _, host := range t.add {
		if err := t.addServer(ctx, host); err != nil {
			return fmt.Errorf("add %s: %w", host, err)
		}
		fmt.Fprintf(t.Out, "Added server %s\n", host)
		if err := options.SaveSSH([]string{host}, t.targets); err != nil {
			return fmt.Errorf("server added, saving SSH failed: %w", err)
		}
	}
	for _, host := range t.remove {
		if err := t.retireHost(ctx, host); err != nil {
			return fmt.Errorf("remove %s: %w", host, err)
		}
	}
	return t.reconcile(ctx)
}
