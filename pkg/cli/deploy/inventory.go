package deploy

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/membership"
	"github.com/kubeclipper/kubeclipper/pkg/query"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

func loadServers(ctx context.Context, cli *kc.Client) (*options.Deployment, []membership.Server, error) {
	cm, err := cli.DescribeConfigMap(ctx, membership.DefaultsName)
	if err != nil {
		return nil, nil, err
	}
	if len(cm.Items) != 1 {
		return nil, nil, fmt.Errorf("missing platform defaults")
	}
	servers, err := cli.Servers(ctx)
	if err != nil {
		return nil, nil, err
	}
	d, err := options.RuntimePlan(cm.Items[0].Data[membership.DefaultsKey], servers.Items, servers.PackageRegistry)
	return d, servers.Items, err
}

func LoadInventory(ctx context.Context, cli *kc.Client) (*options.Deployment, error) {
	d, _, err := LoadAllHosts(ctx, cli)
	return d, err
}

// LoadAllHosts fails closed for operations covering every agent.
func LoadAllHosts(ctx context.Context, cli *kc.Client) (*options.Deployment, []v1.Node, error) {
	d, err := LoadStableServers(ctx, cli)
	if err != nil {
		return nil, nil, err
	}
	nodes, err := loadAgents(ctx, cli, d)
	if err != nil {
		return nil, nil, err
	}
	for i := range nodes {
		if err := CheckAgentAddress(d, &nodes[i]); err != nil {
			return nil, nil, err
		}
	}
	return d, nodes, nil
}

func CheckAgentAddress(d *options.Deployment, n *v1.Node) error {
	host := n.Annotations[membership.Management]
	if host == "" || d.Agents[host].AgentID != n.Name {
		return fmt.Errorf("node %s has missing or ambiguous management address %q", n.Name, host)
	}
	return nil
}

func LoadStableServers(ctx context.Context, cli *kc.Client) (*options.Deployment, error) {
	d, servers, err := loadServers(ctx, cli)
	if err != nil {
		return nil, err
	}
	for i := range servers {
		if servers[i].Phase != membership.Active {
			return nil, fmt.Errorf("server %s is %s; finish membership changes before continuing", servers[i].ID, servers[i].Phase)
		}
	}
	return d, nil
}

// LoadInventoryWithNodes retains the same Node list for commands that resolve user-supplied addresses.
func LoadInventoryWithNodes(ctx context.Context, cli *kc.Client) (*options.Deployment, []v1.Node, error) {
	d, _, err := loadServers(ctx, cli)
	if err != nil {
		return nil, nil, err
	}
	nodes, e := loadAgents(ctx, cli, d)
	return d, nodes, e
}

func loadAgents(ctx context.Context, cli *kc.Client, d *options.Deployment) ([]v1.Node, error) {
	nodes, e := cli.ListNodes(ctx, kc.Queries(*query.New()))
	if e != nil {
		return nil, e
	}
	for idx := range nodes.Items {
		n := &nodes.Items[idx]
		host := n.Annotations[membership.Management]
		if net.ParseIP(host) == nil {
			continue
		}
		if d.Agents.Exists(host) {
			d.Agents[host] = options.Metadata{} // Never pick a winner for an ambiguous SSH route.
			continue
		}
		d.Agents[host] = options.Metadata{
			AgentID:      n.Name,
			Region:       n.Labels[common.LabelTopologyRegion],
			FloatIP:      n.Annotations[common.AnnotationMetadataFloatIP],
			AgentLogPort: int(n.Status.AgentLogPort),
		}
	}
	return nodes.Items, nil
}

func (d *DeployOptions) registration(host, member, cluster string) membership.Server {
	c := d.deployment
	return membership.Server{
		ID:        c.ServerIDs[host],
		Hostname:  d.servers[host],
		Address:   host,
		Endpoint:  "https://" + net.JoinHostPort(host, strconv.Itoa(c.ServerPort)),
		MemberID:  member,
		ClusterID: cluster,
		Phase:     membership.Active,
	}
}
func (d *DeployOptions) registerServers(c *kc.Client) error {
	ctx, cancel := context.WithTimeout(context.Background(), d.deployment.KCServerHealthCheckTimeout)
	defer cancel()
	client, err := d.etcdClient(d.etcdEndpoints())
	if err != nil {
		return err
	}
	defer client.Close()
	members, err := client.MemberList(ctx)
	if err != nil {
		return err
	}
	for _, host := range d.deployment.ServerIPs {
		id := ""
		peer := d.peer(host)
		for _, m := range members.Members {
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
	return d.waitServers(ctx, c, len(members.Members))
}
func (d *DeployOptions) waitServers(ctx context.Context, c *kc.Client, count int) error {
	for {
		list, e := c.Servers(ctx)
		if e == nil && len(list.Items) == count {
			ready := true
			for idx := range list.Items {
				item := list.Items[idx]
				if !item.Ready || d.deployment.ServerIDs[item.Address] != item.ID {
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
