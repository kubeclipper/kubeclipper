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
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/kubeclipper/kubeclipper/pkg/cli/deploy"

	"github.com/kubeclipper/kubeclipper/pkg/cli/sudo"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"

	"github.com/kubeclipper/kubeclipper/pkg/query"

	"github.com/kubeclipper/kubeclipper/pkg/cli/logger"

	"github.com/spf13/cobra"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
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
			if change.Requested() || cmd.Flags().Changed("server") {
				if cmd.Flags().Changed("agent") || cmd.Flags().Changed("force") {
					return fmt.Errorf("server and agent flags cannot be combined")
				}
				return change.Run(cmd.Context(), o.cliOpts, o.sshFlags, streams)
			}
			if len(o.agents) == 0 {
				return fmt.Errorf("specify --agent NODE_ID or --server SERVER_ID")
			}
			if err := o.Complete(); err != nil {
				return err
			}
			if err := o.ValidateArgs(cmd); err != nil {
				return err
			}
			o.agents = sets.NewString(o.agents...).List()
			if change.DryRun {
				for _, id := range o.agents {
					node, err := o.checkAgentNode(id)
					if err != nil {
						return err
					}
					fmt.Fprintf(cmd.OutOrStdout(), "Would remove agent %s on %s (platform inventory only, no SSH checks)\n", id, o.agentHost(node))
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
			return o.runDrainAgentNode()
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
	if err := c.Complete(); err != nil {
		return nil
	}

	q := query.New()
	if !c.force { // without force flag only can delete node which is not in used
		q.LabelSelector = fmt.Sprintf("!%s", common.LabelNodeRole)
	}
	nodes, err := c.client.ListNodes(context.TODO(), kc.Queries(*q))
	if err != nil {
		return nil
	}
	set := sets.NewString()
	for _, node := range nodes.Items {
		if strings.HasPrefix(node.Name, toComplete) {
			set.Insert(node.Name)
		}
	}

	return set.List()
}

func (c *DrainOptions) Complete() error {
	var err error

	// config Complete
	if err = c.cliOpts.Complete(); err != nil {
		return err
	}
	c.client, err = kc.FromConfig(c.cliOpts.ToRawConfig())
	if err != nil {
		return err
	}

	c.deployment, err = deploy.LoadInventory(context.Background(), c.client)
	if err != nil {
		return errors.WithMessage(err, "read platform inventory")
	}
	return nil
}

func (c *DrainOptions) ValidateArgs(cmd *cobra.Command) error {
	if c.cliOpts.Config == "" {
		return utils.UsageErrorf(cmd, "config path cannot be empty")
	}

	if len(c.agents) == 0 {
		return utils.UsageErrorf(cmd, "--agent is required")
	}

	for i, agent := range c.agents {
		if isAgentID(agent) {
			continue
		}
		id, err := c.resolveNodeID(agent)
		if err != nil {
			return err
		}
		c.agents[i] = id
	}
	for _, id := range c.agents {
		if !c.deployment.Agents.ExistsByID(id) {
			return fmt.Errorf("agent %s not found in current platform inventory", id)
		}
	}
	return nil
}

func (c *DrainOptions) resolveNodeID(ip string) (string, error) {
	q := query.New()
	nodes, err := c.client.ListNodes(context.TODO(), kc.Queries(*q))
	if err != nil {
		return "", fmt.Errorf("failed to list nodes: %w", err)
	}
	var matched []string
	for i := range nodes.Items {
		switch {
		case nodes.Items[i].Status.Ipv4DefaultIP == ip:
			matched = append(matched, nodes.Items[i].Name)
		case nodes.Items[i].Status.NodeIpv4DefaultIP == ip:
			matched = append(matched, nodes.Items[i].Name)
		default:
			for _, addr := range nodes.Items[i].Status.Addresses {
				if addr.Address == ip {
					matched = append(matched, nodes.Items[i].Name)
					break
				}
			}
		}
	}
	if len(matched) == 0 {
		return "", fmt.Errorf("node with ip %s not found, please use node id instead", ip)
	}
	if len(matched) > 1 {
		return "", fmt.Errorf("ip %s matches multiple nodes, please use node id instead", ip)
	}
	return matched[0], nil
}

func isAgentID(id string) bool {
	return len(id) == 36
}

func (c *DrainOptions) runDrainAgentNode() error {
	targets := make([]*v1.Node, 0, len(c.agents))
	hosts := make([]string, 0, len(c.agents))
	seen := sets.NewString()

	for _, node := range c.agents {
		nodeInfo, err := c.checkAgentNode(node)
		if err != nil {
			return err
		}
		host := c.agentHost(nodeInfo)
		if host == "" {
			return fmt.Errorf("agent %s has no management address", node)
		}
		if seen.Has(host) {
			return fmt.Errorf("multiple agents use management address %s", host)
		}
		seen.Insert(host)
		hosts = append(hosts, host)

		targets = append(targets, nodeInfo)
	}
	access, err := c.sshFlags.Targets(hosts, nil, false)
	if err != nil {
		return err
	}
	if err := sudo.CheckHosts(hosts, access, c.IOStreams, sshutils.SSHCmdWithSudo); err != nil {
		return err
	}
	for i, nodeInfo := range targets {
		if err := c.removeAgentData(nodeInfo, access[hosts[i]]); err != nil {
			return err
		}
	}
	logger.Info("agent node drain completed. Check remaining agents with kcctl get nodes")
	return nil
}

func (c *DrainOptions) checkAgentNode(id string) (*v1.Node, error) {
	nodeList, err := c.client.DescribeNode(context.TODO(), id)
	if err != nil {
		return nil, err
	}
	if len(nodeList.Items) == 0 {
		return nil, fmt.Errorf("the node could not be drained. reason: %s does not exist", id)
	}
	node := nodeList.Items[0]
	clusterName, ok := node.Labels[common.LabelClusterName]
	if !ok || c.force {
		return &node, nil
	}
	return nil, fmt.Errorf("the node could not be drained. reason: %s is used by the cluster %s", id, clusterName)
}

func (c *DrainOptions) agentHost(node *v1.Node) string {
	if host := c.deployment.Agents.IPForID(node.Name); host != "" {
		return host
	}
	return ""
}

func (c *DrainOptions) removeAgentData(node *v1.Node, ssh *sshutils.SSH) error {
	// 1. remove agent
	cmdList := []string{
		"sh -c " + sshutils.ShellArg(utils.StopAndDisableUnit) + " sh kc-agent.service /usr/lib/systemd/system/kc-agent.service",
		"rm -rf /usr/local/bin/kubeclipper-agent /etc/kubeclipper-agent /usr/lib/systemd/system/kc-agent.service " + c.checkOplogDir(),
		"systemctl daemon-reload",
	}

	host := c.agentHost(node)
	if host == "" {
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
