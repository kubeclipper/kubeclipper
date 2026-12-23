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
	longDescription = `
  Drain the Kubeclipper server or agent node from the cluster.
 
  Now only support drain kc-agent node, so the --agent parameter must be valid.`
	drainExample = `
  # Drain kc-agent from kubeclipper cluster use default config(~/.kc/config).
  kcctl drain --agent d55e10ec-4e7e-4ce9-9ce7-eb491ddc7bfa

  # Drain kc-agent from kubeclipper cluster specify config.
  kcctl drain --agent d55e10ec-4e7e-4ce9-9ce7-eb491ddc7bfa --config /root/.kc/config

  # Force drain kc-agent which is in used from kubeclipper cluster
  kcctl drain  --force --agent=d55e10ec-4e7e-4ce9-9ce7-eb491ddc7bfa

  Please read 'kcctl drain -h' get more drain flags.`
)

type DrainOptions struct {
	options.IOStreams
	client       *kc.Client
	cliOpts      *options.CliOptions
	deployConfig *options.DeployConfig

	sshFlags options.SSHFlags
	agents   []string
	force    bool
}

func NewDrainOptions(streams options.IOStreams) *DrainOptions {
	return &DrainOptions{
		IOStreams:    streams,
		deployConfig: options.NewDeployOptions(),
		cliOpts:      options.NewCliOptions(),
	}
}

func NewCmdDrain(streams options.IOStreams) *cobra.Command {
	o := NewDrainOptions(streams)
	cmd := &cobra.Command{
		Args:                  cobra.NoArgs,
		Use:                   "drain (--agent <agentIDs>) [flags]",
		DisableFlagsInUseLine: true,
		Short:                 "Drain kubeclipper agent node",
		Long:                  longDescription,
		Example:               drainExample,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := o.Complete(); err != nil {
				return err
			}
			if err := o.ValidateArgs(cmd); err != nil {
				return err
			}
			if !o.preCheck() {
				return fmt.Errorf("drain canceled")
			}
			return o.RunDrainFunc()
		},
	}

	o.cliOpts.AddFlags(cmd.Flags())
	o.sshFlags.AddFlags(cmd.Flags())
	cmd.Flags().StringSliceVar(&o.agents, "agent", o.agents, "drain agent node ID.")
	cmd.Flags().BoolVarP(&o.force, "force", "F", o.force, "force delete in used node.")

	utils.CheckErr(cmd.RegisterFlagCompletionFunc("agent", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return o.listNode(toComplete), cobra.ShellCompDirectiveNoSpace | cobra.ShellCompDirectiveNoFileComp
	}))

	utils.CheckErr(cmd.MarkFlagRequired("agent"))
	return cmd
}

func (c *DrainOptions) listNode(toComplete string) []string {
	utils.CheckErr(c.Complete())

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

	// deploy config Complete
	c.deployConfig, err = deploy.GetDeployConfig(context.Background(), c.client, false)
	if err != nil {
		return errors.WithMessage(err, "get online deploy-config failed")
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

func (c *DrainOptions) preCheck() bool {
	c.agents = sets.NewString(c.agents...).List()

	for _, agent := range c.agents {
		if !c.deployConfig.Agents.ExistsByID(agent) {
			_, _ = c.IOStreams.Out.Write([]byte(fmt.Sprintf("agent %s not in deploy config agent list, maybe input a wrong agent id or deploy config is not synced，still drain?  Please input (yes/no)", agent)))
			if !options.AssumeYes && !utils.AskForConfirmation() {
				return false
			}
		}
	}

	if c.force {
		_, _ = c.IOStreams.Out.Write([]byte("force delete node which is in used maybe cause data inconsistency." +
			"are you sure this node are not in used or your really want to force delete used node?  Please input (yes/no)"))
		return options.AssumeYes || utils.AskForConfirmation()
	}

	return true
}

func (c *DrainOptions) RunDrainFunc() error {
	return c.RunDrainNode()
}

func (c *DrainOptions) RunDrainNode() error {
	if err := c.runDrainServerNode(); err != nil {
		return fmt.Errorf("drain server node failed: %s", err.Error())
	}
	if err := c.runDrainAgentNode(); err != nil {
		return fmt.Errorf("drain agent node failed: %s", err.Error())
	}

	return nil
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
		if err := deploy.UpdateDeployConfig(context.Background(), c.client, c.deployConfig, true); err != nil {
			return fmt.Errorf("agent %s removed, but updating deploy-config failed: %w", hosts[i], err)
		}
	}
	logger.Info("agent node drain completed. show command: 'kcctl get node'")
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
	if host := c.deployConfig.Agents.IPForID(node.Name); host != "" {
		return host
	}
	return node.Status.Ipv4DefaultIP
}

func (c *DrainOptions) removeAgentData(node *v1.Node, ssh *sshutils.SSH) error {
	// 1. remove agent
	cmdList := []string{
		"sh -c " + sshutils.ShellArg(utils.StopAndDisableUnit) + " sh kc-agent.service /usr/lib/systemd/system/kc-agent.service",
		"rm -rf /usr/local/bin/kubeclipper-agent /etc/kubeclipper-agent /usr/lib/systemd/system/kc-agent.service " + c.checkOplogDir(),
		"systemctl daemon-reload",
	}

	host := c.agentHost(node)

	for _, v := range cmdList {
		_, err := sshutils.SSHCmdWithSudo(ssh, host, v)
		if err != nil {
			return errors.WithMessagef(err, "remove agent on %s failed", host)
		}
	}

	// 2. delete from etcd
	err := c.client.DeleteNode(context.TODO(), node.Name)
	if err != nil {
		return errors.WithMessagef(err, "delete node %s failed", node.Name)
	}

	// 	3.rewrite deploy config
	c.deployConfig.Agents.Delete(node.Name)
	return nil
}

func (c *DrainOptions) runDrainServerNode() error {
	// TODO: implement server node drain logic
	return nil
}

// checkOplogDir return oplog dir, avoid removing illegal folders
func (c *DrainOptions) checkOplogDir() string {
	if c.deployConfig.OpLog == nil || utils.ValidateRemoveDir("opLog.dir", c.deployConfig.OpLog.Dir) != nil {
		return ""
	}
	return sshutils.ShellArg(c.deployConfig.OpLog.Dir)
}
