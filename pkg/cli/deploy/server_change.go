package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/pkg/cli/config"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.etcd.io/etcd/client/v3/concurrency"
	"go.etcd.io/etcd/client/v3/snapshot"
	"go.uber.org/zap"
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
	lockTTLSeconds      = 30
)
const backupDirMode = 0700
const planKey = "/kc-ops/server-change"

type ServerChange struct {
	hosts                     []string
	remove                    bool
	DryRun                    bool
	replace, resume, isolated string
	files                     *registry.FileOptions
}

func (o *ServerChange) Flags(cmd *cobra.Command, remove bool, files *registry.FileOptions) {
	o.remove, o.files = remove, files
	help := "New server IP addresses, comma-separated"
	if remove {
		help = "Server IDs to retire (preserves co-located agents)"
	} else {
		cmd.Flags().StringVar(&o.replace, "replace", "", "Replace this server ID after the new server is ready")
	}
	cmd.Flags().StringSliceVar(&o.hosts, "server", nil, help)
	cmd.Flags().
		BoolVar(&o.DryRun, "dry-run", false, "Preview agent targets without SSH, or run server preflight without changing membership")
	cmd.Flags().
		StringVar(&o.isolated, "isolated-server", "", "Confirm this offline server ID was independently fenced; retire it before replacement")
	cmd.Flags().StringVar(&o.resume, "resume", "", "Resume the same server change by operation ID")
}
func (o *ServerChange) Requested() bool {
	return len(o.hosts) > 0 || o.replace != "" || o.resume != "" || o.isolated != ""
}

// Persist only the input and identities of the in-flight operation. A lost
// RPC response is resolved against MemberList and the lease, never by replay.
type serverPlan struct {
	ID       string
	Isolated string
	Original []membership.Server
	Add      []string
	IDs      map[string]string
	Remove   []string
}

func (o *ServerChange) plan(items []membership.Server) (serverPlan, error) {
	p := serverPlan{ID: uuid.New().String(), Original: items, IDs: map[string]string{}}
	if len(o.hosts) == 0 || len(items) == 0 {
		return p, fmt.Errorf("--server and existing server registrations are required")
	}
	if o.remove {
		p.Remove = o.hosts
	} else {
		p.Add = o.hosts
		if o.replace != "" {
			if len(p.Add) != 1 {
				return p, fmt.Errorf("--replace requires one new server")
			}
			p.Remove = []string{o.replace}
		}
	}
	if o.isolated != "" {
		if len(p.Remove) != 1 || p.Remove[0] != o.isolated {
			return p, fmt.Errorf("--isolated-server must match the single retirement target")
		}
		p.Isolated = o.isolated
	}
	err := p.validateTargets()
	return p, err
}

type topology struct {
	*DeployOptions
	api       *kc.Client
	db        *clientv3.Client
	plan      serverPlan
	current   map[string]membership.Server
	source    string
	version   string
	revision  int64
	switchAPI bool
	hosts     []string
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
	list, err := api.Servers(ctx)
	if err != nil {
		return err
	}
	cm, err := api.DescribeConfigMap(ctx, membership.DefaultsName)
	if err != nil {
		return err
	}
	if len(cm.Items) != 1 {
		return fmt.Errorf("missing platform defaults")
	}
	t := &topology{DeployOptions: NewDeployOptions(streams), api: api, current: map[string]membership.Server{}}
	d, err := options.RuntimePlan(cm.Items[0].Data[membership.DefaultsKey], list.Items, list.PackageRegistry)
	if err != nil {
		return err
	}
	t.deployment = d
	return t.runChange(ctx, cli, flags, streams, list, conn.Server, o)
}
func (t *topology) runChange(ctx context.Context, cli *options.CliOptions, flags options.SSHFlags,
	streams options.IOStreams, list *kc.Servers, endpoint string, o *ServerChange,
) error {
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
	if stepErr := t.loadPlan(ctx, o, list); stepErr != nil {
		return stepErr
	}
	p := t.plan
	if stepErr := t.resolveTargets(list, endpoint, flags); stepErr != nil {
		return stepErr
	}
	if stepErr := t.prepare(ctx, o, streams); stepErr != nil {
		return stepErr
	}
	before := len(p.Original)
	after := before + len(p.Add) - len(p.Remove)
	fmt.Fprintf(streams.Out, "Servers %d -> %d, add %v, retire %v\n", before, after, p.Add, p.Remove)
	if err = ConfirmSize(streams, before, after, options.AssumeYes || o.DryRun, len(p.Remove) > 0); err != nil || o.DryRun {
		return err
	}
	return t.execute(ctx, cli, &cfg, streams)
}

func (p *serverPlan) validateTargets() error {
	seen := map[string]bool{}
	for idx := range p.Original {
		s := p.Original[idx]
		isolated := p.Isolated != "" && p.Isolated == s.ID
		if isolated && s.Ready {
			return fmt.Errorf("server %s is still ready; verify isolation", s.ID)
		}
		if s.Phase != membership.Active || (!isolated && !s.Ready) {
			return fmt.Errorf("server %s is not active and ready; inspect current membership", s.ID)
		}
		seen[s.Address] = true
	}
	return p.validateChanges(seen)
}
func (p *serverPlan) validateChanges(seen map[string]bool) error {
	for _, h := range p.Add {
		if ip := net.ParseIP(h); ip == nil || ip.String() != h || ip.IsLoopback() || ip.IsUnspecified() || seen[h] {
			return fmt.Errorf("invalid or duplicate server address %q", h)
		}
		seen[h] = true
		p.IDs[h] = uuid.New().String()
	}
	for _, id := range p.Remove {
		if seen[id] || !slices.ContainsFunc(p.Original, func(s membership.Server) bool { return s.ID == id }) {
			return fmt.Errorf("unknown or repeated server ID %q", id)
		}
		seen[id] = true
	}
	if len(p.Original)+len(p.Add) <= len(p.Remove) {
		return fmt.Errorf("cannot remove the last server")
	}

	return nil
}

func (t *topology) loadPlan(ctx context.Context, o *ServerChange, list *kc.Servers) error {
	readCtx, stop := context.WithTimeout(ctx, memberListTimeout)
	defer stop()
	r, err := t.db.Get(readCtx, planKey)
	if err != nil {
		return err
	}

	if len(r.Kvs) != 0 {
		kv := r.Kvs[0]
		t.revision = kv.ModRevision
		if stepErr := json.Unmarshal(kv.Value, &t.plan); stepErr != nil {
			return stepErr
		}
		if o.resume != t.plan.ID {
			return fmt.Errorf("unfinished server operation; repeat original arguments with --resume %s", t.plan.ID)
		}
		expected, e := o.plan(t.plan.Original)
		if e != nil || expected.Isolated != t.plan.Isolated || !slices.Equal(expected.Add, t.plan.Add) ||
			!slices.Equal(expected.Remove, t.plan.Remove) {
			return fmt.Errorf("resume arguments differ from saved operation")
		}
	} else {
		if o.resume != "" {
			return fmt.Errorf("no pending server operation")
		}
		t.plan, err = o.plan(list.Items)
		if err != nil {
			return err
		}
	}

	return nil
}

func (t *topology) resolveTargets(list *kc.Servers, endpoint string, flags options.SSHFlags) error {
	if err := t.bindRegistrations(list, endpoint); err != nil {
		return err
	}
	return t.resolveAccess(flags)
}
func (t *topology) bindRegistrations(list *kc.Servers, endpoint string) error {
	p := t.plan
	var hosts []string

	for idx := range list.Items {
		s := list.Items[idx]
		if !slices.ContainsFunc(p.Original, func(orig membership.Server) bool {
			return orig.ID == s.ID && orig.UID == s.UID && orig.MemberID == s.MemberID && orig.Address == s.Address
		}) && p.IDs[s.Address] != s.ID {
			return fmt.Errorf("unexpected registration %s", s.ID)
		}
		t.current[s.Address] = s
	}
	for idx := range p.Original {
		s := p.Original[idx]
		_, found := t.current[s.Address]
		if !found && slices.Contains(p.Remove, s.ID) {
			continue
		}
		if !found {
			return fmt.Errorf("missing server %s", s.ID)
		}
		if s.ID == p.Isolated {
			continue
		}
		hosts = append(hosts, s.Address)
		if !slices.Contains(p.Remove, s.ID) {
			t.source = s.Address
		} else if strings.TrimRight(endpoint, "/") == s.Endpoint {
			t.switchAPI = true
		}
	}
	t.hosts = hosts
	return nil
}
func (t *topology) resolveAccess(flags options.SSHFlags) error {
	p := t.plan
	var err error
	hosts := t.hosts
	if t.source == "" {
		if len(p.Add) != 1 || p.Isolated != "" {
			return fmt.Errorf("missing surviving server")
		}
		t.source = p.Original[0].Address
		if _, ok := t.current[t.source]; !ok {
			t.source = p.Add[0]
		}
	}
	hosts = append(hosts, p.Add...)
	t.hosts = hosts
	t.targets, err = flags.Targets(hosts, nil, false)
	if err != nil {
		return err
	}
	t.sshConfig = sshutils.ForHosts(t.targets)
	for _, host := range hosts {
		if err := t.targets[host].ValidateTarget(host); err != nil {
			return err
		}
	}

	return nil
}

func (t *topology) prepare(ctx context.Context, o *ServerChange, streams options.IOStreams) error {
	p := t.plan
	var err error
	if o.DryRun {
		// Read-only preflight must not persist credentials or prompt for replacements.
		streams.In = nil
		for _, access := range t.targets {
			access.RememberCredentials = false
		}
	}
	if stepErr := sudo.PreCheckError("sudo", t.sshConfig, streams, t.hosts); stepErr != nil {
		return stepErr
	}
	if len(p.Add) > 0 {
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
	if p.Isolated != "" {
		fmt.Fprintf(
			streams.ErrOut,
			"Offline server %s must already be fenced. Its files and credentials cannot be removed remotely.\n",
			p.Isolated,
		)
	}
	if err := t.preflight(ctx); err != nil {
		return err
	}

	return nil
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

func (t *topology) persist(ctx context.Context, lock *concurrency.Mutex, cfg *clientv3.Config) error {
	p, db, rev := t.plan, t.db, t.revision
	if rev == 0 {
		dir := filepath.Join(options.HomeDIR, options.DefaultPath, "backups")
		if err := os.MkdirAll(dir, backupDirMode); err != nil {
			return err
		}
		cfg.Endpoints = []string{t.clientAddress(t.source)}
		if err := snapshot.Save(ctx, zap.NewNop(), *cfg, filepath.Join(dir, p.ID+".db")); err != nil {
			return err
		}
		body, e := json.Marshal(p)
		if e != nil {
			return e
		}
		tx, e := db.Txn(ctx).
			If(lock.IsOwner(), clientv3.Compare(clientv3.CreateRevision(planKey), "=", 0)).
			Then(clientv3.OpPut(planKey, string(body))).
			Commit()
		if e != nil {
			return e
		}
		if !tx.Succeeded {
			return fmt.Errorf("another plan exists")
		}
		t.revision = tx.Header.Revision
	} else {
		tx, e := db.Txn(ctx).If(lock.IsOwner(), clientv3.Compare(clientv3.ModRevision(planKey), "=", rev)).Then(clientv3.OpGet(planKey)).Commit()
		if e != nil {
			return e
		}
		if !tx.Succeeded {
			return fmt.Errorf("plan changed")
		}
	}

	return nil
}

func (t *topology) apply(ctx context.Context, cli *options.CliOptions) error {
	p := t.plan
	if p.Isolated != "" {
		if err := t.retire(ctx, p.Isolated); err != nil {
			return err
		}
	}
	for _, host := range p.Add {
		if err := t.add(ctx, host); err != nil {
			return err
		}
	}
	if slices.Contains(p.Remove, t.current[t.source].ID) {
		t.source = p.Add[0]
	}
	if t.switchAPI {
		if err := t.switchClient(ctx, cli); err != nil {
			return err
		}
	}
	t.db.SetEndpoints(t.addresses(t.source)...)
	for _, id := range p.Remove {
		if err := t.retire(ctx, id); err != nil {
			return err
		}
	}
	if err := t.check(ctx, "", ""); err != nil {
		return err
	}
	if err := t.reconcile(ctx); err != nil {
		return err
	}

	return nil
}

func (t *topology) execute(ctx context.Context, cli *options.CliOptions, cfg *clientv3.Config, streams options.IOStreams) error {
	p, db := t.plan, t.db
	session, err := concurrency.NewSession(db, concurrency.WithTTL(lockTTLSeconds), concurrency.WithContext(ctx))
	if err != nil {
		return err
	}
	defer session.Close()
	// Session.Close closes Done before revoking the lease. Cancel only the
	// child operation so the session still has a live context for Revoke.
	ctx, stopOperation := context.WithCancel(ctx)
	defer stopOperation()
	lock := concurrency.NewMutex(session, "/kc-ops/topology")
	if err = lock.TryLock(ctx); err != nil {
		return fmt.Errorf("server operation busy: %w", err)
	}
	go func() {
		select {
		case <-session.Done():
			stopOperation()
		case <-ctx.Done():
		}
	}()
	if stepErr := t.check(ctx, "", ""); stepErr != nil {
		return stepErr
	}
	if stepErr := t.persist(ctx, lock, cfg); stepErr != nil {
		return stepErr
	}
	rev := t.revision
	fmt.Fprintf(streams.Out, "Operation %s. On interruption repeat with --resume %s\n", p.ID, p.ID)
	if stepErr := t.apply(ctx, cli); stepErr != nil {
		return stepErr
	}
	tx, err := db.Txn(ctx).
		If(lock.IsOwner(), clientv3.Compare(clientv3.ModRevision(planKey), "=", rev)).
		Then(clientv3.OpDelete(planKey)).
		Commit()
	if err != nil {
		return err
	}
	if !tx.Succeeded {
		return fmt.Errorf("operation ownership changed")
	}
	if err = options.SaveSSH(p.Add, t.targets); err != nil {
		return fmt.Errorf("membership committed, saving SSH failed: %w", err)
	}

	return nil
}
