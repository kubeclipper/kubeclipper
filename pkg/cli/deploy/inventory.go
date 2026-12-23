package deploy

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/membership"
	"github.com/kubeclipper/kubeclipper/pkg/query"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

// LoadInventory projects the current membership and platform defaults for the installer.
func LoadInventory(ctx context.Context, cli *kc.Client) (*options.Deployment, error) {
	cm, err := cli.DescribeConfigMap(ctx, membership.DefaultsName)
	if err != nil {
		return nil, err
	}
	if len(cm.Items) != 1 {
		return nil, fmt.Errorf("missing platform defaults")
	}
	servers, e := cli.Servers(ctx)
	if e != nil {
		return nil, e
	}
	d, err := options.RuntimePlan(cm.Items[0].Data[membership.DefaultsKey], servers.Items, servers.PackageRegistry)
	if err != nil {
		return nil, err
	}
	nodes, e := cli.ListNodes(ctx, kc.Queries(*query.New()))
	if e != nil {
		return nil, e
	}
	for idx := range nodes.Items {
		n := nodes.Items[idx]
		host := n.Annotations[membership.Management]
		if net.ParseIP(host) == nil {
			return nil, fmt.Errorf("node %s lacks verified SSH address; reconcile its registration", n.Name)
		}
		if d.Agents.Exists(host) {
			return nil, fmt.Errorf("ambiguous management address %s; distinct SSH routes required", host)
		}
		d.Agents[host] = options.Metadata{
			AgentID:      n.Name,
			Region:       n.Labels[common.LabelTopologyRegion],
			FloatIP:      n.Annotations[common.AnnotationMetadataFloatIP],
			AgentLogPort: int(n.Status.AgentLogPort),
		}
	}
	return d, nil
}

func (d *DeployOptions) registration(host, member, cluster string) membership.Server {
	c := d.deployment
	return membership.Server{
		ID:           c.ServerIDs[host],
		Hostname:     d.servers[host],
		Address:      host,
		Endpoint:     "https://" + net.JoinHostPort(host, strconv.Itoa(c.ServerPort)),
		MemberID:     member,
		ClusterID:    cluster,
		Phase:        membership.Active,
		ConsolePort:  c.ConsolePort,
		ClientPort:   c.EtcdConfig.ClientPort,
		PeerPort:     c.EtcdConfig.PeerPort,
		MetricsPort:  c.EtcdConfig.MetricsPort,
		DataDir:      c.EtcdConfig.DataDir,
		TempDir:      c.TempDir,
		LogDir:       c.OpLog.Dir,
		LogThreshold: c.OpLog.Threshold,
	}
}
func (d *DeployOptions) registerServers(c *kc.Client) error {
	ctx, cancel := context.WithTimeout(context.Background(), d.deployment.KCServerHealthCheckTimeout)
	defer cancel()
	cfg, err := d.etcdHealthTLSConfig()
	if err != nil {
		return err
	}
	clients, err := newEtcdHealthClients(d.etcdEndpoints(), cfg)
	if err != nil {
		return err
	}
	defer closeEtcdHealthClients(clients)
	if len(clients) == 0 {
		return fmt.Errorf("no etcd clients")
	}
	client, ok := clients[0].(*clientv3.Client)
	if !ok {
		return fmt.Errorf("missing etcd membership client")
	}
	members, err := client.MemberList(ctx)
	if err != nil {
		return err
	}
	for _, host := range d.deployment.ServerIPs {
		id := ""
		for _, m := range members.Members {
			peer := "https://" + net.JoinHostPort(host, strconv.Itoa(d.deployment.EtcdConfig.PeerPort))
			if m.Name == d.servers[host] && !m.IsLearner && len(m.PeerURLs) == 1 && m.PeerURLs[0] == peer {
				id = fmt.Sprintf("%x", m.ID)
			}
		}
		if id == "" {
			return fmt.Errorf("missing voting member for %s", host)
		}
		record := d.registration(host, id, fmt.Sprintf("%x", members.Header.ClusterId))
		if _, err = c.ChangeServer(ctx, &record, false); err != nil {
			return fmt.Errorf("register %s: %w", host, err)
		}
	}
	return waitServers(ctx, c, len(members.Members))
}
func waitServers(ctx context.Context, c *kc.Client, count int) error {
	for {
		list, e := c.Servers(ctx)
		if e == nil && len(list.Items) == count {
			ready := true
			for idx := range list.Items {
				item := list.Items[idx]
				if !item.Ready {
					ready = false
				}
			}
			if ready {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for server leases: %w", ctx.Err())
		case <-time.After(time.Second):
		}
	}
}
