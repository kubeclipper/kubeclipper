/*
 *
 *  * Copyright 2024 KubeClipper Authors.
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

package cluster

import (
	"context"
	"fmt"
	"regexp"

	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	v1 "github.com/kubeclipper/kubeclipper/pkg/apis/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	corevalidation "github.com/kubeclipper/kubeclipper/pkg/scheme/core/validation"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

const (
	upgradeLongDescription = `Upgrade Kubernetes on an existing cluster. Use kcctl upgrade for the KubeClipper platform.`
	clusterUpgradeExample  = `  # Upgrade cluster using its saved image registry
  kcctl cluster upgrade --cluster clu-1 --version v1.38.0

  # Single-node upgrade with explicit downtime and PDB bypass
  kcctl cluster upgrade --cluster clu-1 --version v1.38.0 --single-node-maintenance`
)

var versionRule = regexp.MustCompile(`^v[1-9]\d*(\.(0|[1-9]\d*)){2}$`)

type ClusterUpgradeOpts struct {
	BaseOptions
	ClusterName           string
	Version               string
	SingleNodeMaintenance bool
}

func NewClusterUpgradeOpts(streams options.IOStreams) *ClusterUpgradeOpts {
	return &ClusterUpgradeOpts{
		BaseOptions: BaseOptions{
			CliOpts:   options.NewCliOptions(),
			IOStreams: streams,
		},
	}
}

func NewCmdClusterUpgrade(streams options.IOStreams) *cobra.Command {
	c := NewClusterUpgradeOpts(streams)
	cmd := &cobra.Command{
		Use:     "upgrade --cluster NAME --version VERSION [flags]",
		Short:   "Upgrade Kubernetes in a cluster",
		Long:    upgradeLongDescription,
		Example: clusterUpgradeExample,
		Args:    cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if err := c.Complete(); err != nil {
				return err
			}
			if err := c.Validates(); err != nil {
				return err
			}
			return c.Run()
		},
	}

	c.CliOpts.AddFlags(cmd.Flags())
	addClusterFlag(cmd, &c.ClusterName)
	cmd.Flags().StringVarP(&c.Version, "version", "v", c.Version, "Target Kubernetes version, e.g. v1.38.0")

	cmd.Flags().BoolVar(&c.SingleNodeMaintenance, "single-node-maintenance", false,
		"Allow downtime and bypass PodDisruptionBudgets for all workloads during single-node maintenance")

	utils.CheckErr(cmd.MarkFlagRequired("version"))

	return cmd
}

func (c *ClusterUpgradeOpts) Validates() error {
	if err := c.checkVersionFormat(); err != nil {
		return err
	}

	if err := c.checkVersionExist(); err != nil {
		return err
	}

	clu, err := c.checkClusterExist()
	if err != nil {
		return err
	}
	return corevalidation.ValidateKubernetesUpgradeVersion(clu.Name, clu.KubernetesVersion, c.Version)
}

func (c *ClusterUpgradeOpts) Run() error {
	if c.SingleNodeMaintenance {
		fmt.Fprintln(c.Out, "Single-node maintenance allows downtime and deletes Pods bypassing all affected PDBs, including application workloads.")
	}
	clusterUpgrade := &v1.ClusterUpgrade{
		Version:               c.Version,
		SingleNodeMaintenance: c.SingleNodeMaintenance,
	}

	name, err := c.Client.SubmitClusterUpgrade(context.TODO(), c.ClusterName, clusterUpgrade)
	if name != "" {
		fmt.Fprintln(c.Out, name)
	}
	return err
}

func (c *ClusterUpgradeOpts) checkClusterExist() (corev1.Cluster, error) {
	var err error
	var clusterList *kc.ClustersList
	clusterList, err = c.Client.DescribeCluster(context.TODO(), c.ClusterName)
	if err != nil {
		return corev1.Cluster{}, err
	}
	return clusterList.Items[0], nil
}

func (c *ClusterUpgradeOpts) checkVersionFormat() error {
	if !versionRule.MatchString(c.Version) {
		return fmt.Errorf("invalid Kubernetes version %q, expected vX.Y.Z", c.Version)
	}
	return nil
}

func (c *ClusterUpgradeOpts) checkVersionExist() error {
	componentMeta, err := c.Client.GetComponentMeta(context.TODO(), nil)
	if err != nil {
		return err
	}
	versions := sets.NewString()
	for _, rule := range componentMeta.Rules {
		if version, ok := rule["version"].(string); ok {
			versions.Insert(version)
		}
	}
	if !versions.Has(c.Version) {
		return fmt.Errorf("version [%s] you specify is not available", c.Version)
	}
	return nil
}
