/*
 *
 *  * Copyright 2021 KubeClipper Authors.
 *  *
 *  * Licensed under the Apache License, Version 2.0 (the "License");
 *  * you may not use this file except in compliance with the License.
 *  * You may obtain a copy of the License at
 *  *
 *  *     http://www.apache.org/licenses/LICENSE-2.0
 *  *
 *  * Unless required by applicable law or agreed to in writing, software
 *  * distributed under the License is distributed on an "AS IS" BASIS,
 *  * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *  * See the License for the specific language governing permissions and
 *  * limitations under the License.
 *
 */

package drain

import (
	"context"
	"fmt"
	"strings"

	"github.com/pkg/errors"
	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/deploy"
	"github.com/kubeclipper/kubeclipper/pkg/cli/logger"
	"github.com/kubeclipper/kubeclipper/pkg/cli/sudo"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	"github.com/kubeclipper/kubeclipper/pkg/membership"
	"github.com/kubeclipper/kubeclipper/pkg/query"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

const (
	longDescription = `Remove an agent by node ID or IP, or retire a server by server ID.
Removing one role preserves the other role on the same machine.`
	drainExample = `  # Find a node ID, then preview agent removal
  kcctl get nodes -c id,ip
  kcctl drain --agent NODE_ID --dry-run

  # Find a server ID, then check the effect on etcd quorum
  kcctl get servers
  kcctl drain --server SERVER_ID --dry-run`
)

type DrainOptions struct {
	options.IOStreams
	client     *kc.Client
	cliOpts    *options.CliOptions
	deployment *options.Deployment

	sshFlags options.SSHFlags
	agents   []string
	force    bool
}

func NewDrainOptions(streams options.IOStreams) *DrainOptions {
	return &DrainOptions{
		IOStreams:  streams,
		deployment: options.NewDeployOptions(),
		cliOpts:    options.NewCliOptions(),
	}
}

func NewCmdDrain(streams options.IOStreams) *cobra.Command {
	o := NewDrainOptions(streams)
	var change deploy.ServerChange
	cmd := &cobra.Command{
		Args:                  cobra.NoArgs,
		Use:                   "drain (--agent NODE[,NODE...] | --server ID[,ID...]) [flags]",
		DisableFlagsInUseLine: true,
		Short:                 "Remove agents or servers from the platform",
		Long:                  longDescription,
		Example:               drainExample,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("server") {
				if cmd.Flags().Changed("agent") || cmd.Flags().Changed("force") {
					return fmt.Errorf("server and agent flags cannot be combined")
				}
				return change.Run(cmd.Context(), o.cliOpts, o.sshFlags, streams)
			}
			if len(o.agents) == 0 {
				return fmt.Errorf("specify --agent NODE_ID or --server SERVER_ID")
			}
			if err := o.connect(); err != nil {
				return err
			}
			targets, err := o.selectAgents(cmd.Context())
			if err != nil {
				return err
			}
			if change.DryRun {
				for _, node := range targets {
					fmt.Fprintf(cmd.OutOrStdout(), "Would remove agent %s on %s (platform inventory only, no SSH checks)\n",
						node.Name, node.Annotations[membership.Management])
				}
				return nil
			}
			if o.force && !options.AssumeYes {
				fmt.Fprint(cmd.ErrOrStderr(), "Removing an assigned agent may disrupt its cluster. Continue? [y/N] ")
				var answer string
				if _, err := fmt.Fscanln(
					cmd.InOrStdin(),
					&answer,
				); err != nil ||
					(!strings.EqualFold(answer, "y") && !strings.EqualFold(answer, "yes")) {
					return fmt.Errorf("drain canceled")
				}
			}
			return o.runDrainAgentNode(cmd.Context(), targets)
		},
	}

	o.cliOpts.AddFlags(cmd.Flags())
	o.sshFlags.AddFlags(cmd.Flags())
	cmd.Flags().StringSliceVar(&o.agents, "agent", o.agents, "Comma-separated agent IDs or IP addresses")
	cmd.Flags().BoolVarP(&o.force, "force", "F", o.force, "Remove an agent even when assigned to a cluster")

	utils.CheckErr(cmd.RegisterFlagCompletionFunc("agent", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return o.listNode(toComplete), cobra.ShellCompDirectiveNoSpace | cobra.ShellCompDirectiveNoFileComp
	}))

	change.Flags(cmd, true, nil)
	return cmd
}

func (c *DrainOptions) listNode(toComplete string) []string {
	if err := c.connect(); err != nil {
		return nil
	}

	q := query.New()
	if !c.force {
		q.LabelSelector = fmt.Sprintf("!%s", common.LabelClusterName)
	}
	nodes, err := c.client.ListNodes(context.TODO(), kc.Queries(*q))
	if err != nil {
		return nil
	}
	set := sets.NewString()
	for i := range nodes.Items {
		name := nodes.Items[i].Name
		if strings.HasPrefix(name, toComplete) {
			set.Insert(name)
		}
	}

	return set.List()
}

func (c *DrainOptions) connect() error {
	if err := c.cliOpts.Complete(); err != nil {
		return err
	}
	var err error
	c.client, err = kc.FromConfig(c.cliOpts.ToRawConfig())
	return err
}

func (c *DrainOptions) selectAgents(ctx context.Context) ([]*v1.Node, error) {
	d, nodes, err := deploy.LoadInventoryWithNodes(ctx, c.client)
	if err != nil {
		return nil, err
	}
	c.deployment = d
	seen := sets.NewString()
	var selected []*v1.Node
	for _, arg := range c.agents {
		node, resolveErr := resolveAgent(nodes, arg)
		if resolveErr != nil {
			return nil, resolveErr
		}
		if checkErr := c.checkAssignment(node); checkErr != nil {
			return nil, checkErr
		}
		if !seen.Has(node.Name) {
			selected = append(selected, node)
			seen.Insert(node.Name)
		}
	}
	return selected, nil
}

func resolveAgent(nodes []v1.Node, arg string) (*v1.Node, error) {
	if arg == "" {
		return nil, fmt.Errorf("empty --agent value")
	}
	var match *v1.Node
	for i := range nodes {
		n := &nodes[i]
		if n.Name == arg {
			return n, nil
		}
		if !matchesIP(n, arg) {
			continue
		}
		if match != nil {
			return nil, fmt.Errorf("IP %s matches multiple nodes, use a node ID", arg)
		}
		match = n
	}
	if match == nil {
		return nil, fmt.Errorf("agent %q not found, check kcctl get nodes", arg)
	}
	return match, nil
}

func matchesIP(n *v1.Node, ip string) bool {
	if n.Annotations[membership.Management] == ip || n.Status.Ipv4DefaultIP == ip || n.Status.NodeIpv4DefaultIP == ip {
		return true
	}
	for _, a := range n.Status.Addresses {
		if a.Address == ip {
			return true
		}
	}
	return false
}

func (c *DrainOptions) checkAssignment(n *v1.Node) error {
	if cluster, ok := n.Labels[common.LabelClusterName]; ok && !c.force {
		return fmt.Errorf("agent %s is used by cluster %s", n.Name, cluster)
	}
	return nil
}

func (c *DrainOptions) runDrainAgentNode(ctx context.Context, targets []*v1.Node) error {
	hosts := make([]string, len(targets))
	for i, n := range targets {
		hosts[i] = n.Annotations[membership.Management]
	}
	access, err := c.sshFlags.ValidatedTargets(hosts, nil, false)
	if err != nil {
		return err
	}
	if err := sudo.CheckHosts(hosts, access, c.IOStreams, sshutils.SSHCmdWithSudo); err != nil {
		return err
	}
	for i, n := range targets {
		// Approval or SSH prompts can take time. Stop if the selected installation changed.
		current, e := c.client.DescribeNode(ctx, n.Name)
		if e != nil {
			return e
		}
		if len(current.Items) != 1 || current.Items[0].Name != n.Name || current.Items[0].UID != n.UID ||
			current.Items[0].Annotations[membership.Management] != hosts[i] {
			return fmt.Errorf("agent %s changed, verify the target before draining", n.Name)
		}
		if checkErr := c.checkAssignment(&current.Items[0]); checkErr != nil {
			return checkErr
		}
		if removeErr := c.removeAgentData(n, access[hosts[i]]); removeErr != nil {
			return removeErr
		}
	}
	logger.Info("agent node drain completed. Check remaining agents with kcctl get nodes")
	return nil
}

func (c *DrainOptions) removeAgentData(node *v1.Node, ssh *sshutils.SSH) error {
	// 1. remove agent
	cmdList := []string{
		"sh -c " + sshutils.ShellArg(utils.StopAndDisableUnit) + " sh kc-agent.service /usr/lib/systemd/system/kc-agent.service",
		"rm -rf /usr/local/bin/kubeclipper-agent /etc/kubeclipper-agent /usr/lib/systemd/system/kc-agent.service " + c.checkOplogDir(),
		"systemctl daemon-reload",
	}

	host := node.Annotations[membership.Management]
	if host == "" || c.deployment.Agents[host].AgentID != node.Name {
		return fmt.Errorf("missing verified management address for %s", node.Name)
	}
	if node.UID == "" {
		return fmt.Errorf("missing UID on node %s", node.Name)
	}
	// Preserve proof of the checked installation until the UID-conditional
	// API deletion commits. A retry after uninstall must not run rm again.
	const marker = "/var/lib/kcctl/agent-drain"
	receipt := node.Name + " " + string(node.UID)
	if err := deploy.VerifyHost(c.deployment, host, ssh, sshutils.SSHCmdWithSudo); err != nil {
		probe := "test ! -e " + deploy.AgentFile + " && test ! -e /usr/local/bin/kubeclipper-agent && " +
			"test ! -e /usr/lib/systemd/system/kc-agent.service && test \"$(cat " + marker + ")\" = " + sshutils.ShellArg(
			receipt,
		)
		if e := sshutils.DefaultWalk(sshutils.SSHCmdWithSudo(ssh, host, probe)); e != nil {
			return err
		}
		cmdList = nil
	} else if err := sshutils.InstallConfig(ssh, host, marker, receipt); err != nil {
		return fmt.Errorf("remove agent on %s failed to save node identity: %w", host, err)
	}
	for _, v := range cmdList {
		err := sshutils.DefaultWalk(sshutils.SSHCmdWithSudo(ssh, host, v))
		if err != nil {
			return errors.WithMessagef(err, "remove agent on %s failed", host)
		}
	}

	// 2. delete from etcd
	err := c.client.DeleteNodeBound(context.TODO(), node.Name, string(node.UID))
	if err != nil {
		return errors.WithMessagef(err, "delete node %s failed", node.Name)
	}

	if cleanupErr := sshutils.DefaultWalk(
		sshutils.SSHCmdWithSudo(ssh, host, "test \"$(cat "+marker+")\" = "+sshutils.ShellArg(receipt)+" && rm -f "+marker),
	); cleanupErr != nil {
		logger.Warnf("Failed to clear drain receipt on %s: %v", host, cleanupErr)
	}
	return nil
}

// checkOplogDir return oplog dir, avoid removing illegal folders
func (c *DrainOptions) checkOplogDir() string {
	if c.deployment.OpLog == nil || utils.ValidateRemoveDir("opLog.dir", c.deployment.OpLog.Dir) != nil {
		return ""
	}
	return sshutils.ShellArg(c.deployment.OpLog.Dir)
}
