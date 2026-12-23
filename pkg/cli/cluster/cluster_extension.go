/*
 *
 * Copyright 2026 KubeClipper Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 */

package cluster

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
)

var (
	extensionLongDescription = `Re-install the k8s-extension package on a running cluster. The operation is
built from the cluster's own packagePlan snapshot, so it cannot drift to a
different artifact, and other clusters' package plans are untouched.`

	extensionExample = `  # re-install the k8s-extension package on a running cluster
  kcctl cluster extension --cluster demo`
)

type ClusterExtensionOpts struct {
	BaseOptions
	ClusterName string
}

func NewClusterExtensionOpts(streams options.IOStreams) *ClusterExtensionOpts {
	return &ClusterExtensionOpts{
		BaseOptions: BaseOptions{
			CliOpts:   options.NewCliOptions(),
			IOStreams: streams,
		},
	}
}

func NewCmdClusterExtension(streams options.IOStreams) *cobra.Command {
	o := NewClusterExtensionOpts(streams)
	cmd := &cobra.Command{
		Use:     "extension --cluster NAME [flags]",
		Short:   "Reinstall the Kubernetes extension package",
		Long:    extensionLongDescription,
		Example: extensionExample,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := o.Complete(); err != nil {
				return err
			}
			if err := o.Validates(cmd); err != nil {
				return err
			}
			return o.Run()
		},
	}
	o.CliOpts.AddFlags(cmd.Flags())
	addClusterFlag(cmd, &o.ClusterName)
	return cmd
}

func (o *ClusterExtensionOpts) Validates(cmd *cobra.Command) error {
	if o.ClusterName == "" {
		return utils.UsageErrorf(cmd, "cluster name must be specified")
	}
	return nil
}

func (o *ClusterExtensionOpts) Run() error {
	if err := o.Client.UpgradeClusterExtension(context.TODO(), o.ClusterName); err != nil {
		return err
	}
	_, err := fmt.Fprintf(o.IOStreams.Out, "cluster %s extension upgrade submitted\n", o.ClusterName)
	return err
}
