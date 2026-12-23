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
	"github.com/spf13/cobra"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

const (
	clusterExample = `  # Upgrade Kubernetes in an existing cluster
  kcctl cluster upgrade --cluster demo --version v1.38.0`
)

type BaseOptions struct {
	CliOpts *options.CliOptions
	options.IOStreams
	Client *kc.Client
}

func (o *BaseOptions) Complete() error {
	if err := o.CliOpts.Complete(); err != nil {
		return err
	}
	client, err := kc.FromConfig(o.CliOpts.ToRawConfig())
	if err != nil {
		return err
	}
	o.Client = client
	return nil
}

func NewCmdCluster(streams options.IOStreams) *cobra.Command {
	cmd := &cobra.Command{
		Use:                   "cluster",
		DisableFlagsInUseLine: true,
		Short:                 "Upgrade Kubernetes, reinstall extensions or change node roles",
		Example:               clusterExample,
		Args:                  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(NewCmdClusterUpgrade(streams))
	cmd.AddCommand(NewCmdClusterExtension(streams))
	cmd.AddCommand(NewCmdClusterConvert(streams))
	return cmd
}

func addClusterFlag(cmd *cobra.Command, name *string) {
	options.FlagAliases(cmd.Flags(), map[string]string{"cluster-name": "cluster"})
	cmd.Flags().StringVarP(name, "cluster", "c", *name, "Name of the cluster")
	utils.CheckErr(cmd.MarkFlagRequired("cluster"))
}
