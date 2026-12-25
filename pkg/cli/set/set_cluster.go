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

package set

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/internal/resources"
	"github.com/kubeclipper/kubeclipper/pkg/cli/printer"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	apierrors "github.com/kubeclipper/kubeclipper/pkg/errors"
	"github.com/kubeclipper/kubeclipper/pkg/query"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/pkg/utils/netutil"
)

const (
	setClusterLongDesc = `Set cluster external access configuration.

You can update or clear the external IP, domain, and port used to access the Kubernetes API server.
Pass an empty string to clear a value, e.g. --external-ip="".`
	setClusterExample = `  # Set external IP for cluster
  kcctl set cluster my-cluster --external-ip=1.2.3.4

  # Set external domain and port
  kcctl set cluster my-cluster --external-domain=api.example.com --external-domain-port=8443

  # Clear external IP
  kcctl set cluster my-cluster --external-ip=""`
)

type SetClusterOptions struct {
	PrintFlags *printer.PrintFlags
	CliOpts    *options.CliOptions
	options.IOStreams
	Client *kc.Client

	ClusterName        string
	ExternalIP         string
	ExternalDomain     string
	ExternalPort       string
	ExternalDomainPort string

	changedExternalIP         bool
	changedExternalDomain     bool
	changedExternalPort       bool
	changedExternalDomainPort bool
}

func NewSetClusterOptions(streams options.IOStreams) *SetClusterOptions {
	return &SetClusterOptions{
		PrintFlags: printer.NewPrintFlags(),
		CliOpts:    options.NewCliOptions(),
		IOStreams:  streams,
	}
}

func NewCmdSetCluster(streams options.IOStreams) *cobra.Command {
	o := NewSetClusterOptions(streams)
	cmd := &cobra.Command{
		Use:                   "cluster NAME [flags]",
		DisableFlagsInUseLine: true,
		Short:                 "Set cluster external access configuration",
		Long:                  setClusterLongDesc,
		Example:               setClusterExample,
		Args:                  cobra.ExactArgs(1),
		ValidArgsFunction:     o.completeClusterNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := o.PrintFlags.Validate(); err != nil {
				return err
			}
			if err := o.Complete(cmd, args); err != nil {
				return err
			}
			if err := o.Validate(cmd); err != nil {
				return err
			}
			return o.Run()
		},
	}

	cmd.Flags().StringVar(&o.ExternalIP, "external-ip", o.ExternalIP, "External API server IP address")
	cmd.Flags().StringVar(&o.ExternalDomain, "external-domain", o.ExternalDomain, "External API server DNS name")
	cmd.Flags().StringVar(&o.ExternalPort, "external-port", o.ExternalPort,
		"API server port for the external IP (1-65535)")
	cmd.Flags().StringVar(&o.ExternalDomainPort, "external-domain-port", o.ExternalDomainPort,
		"API server port for the external domain (1-65535)")
	o.CliOpts.AddFlags(cmd.Flags())
	o.PrintFlags.AddFlags(cmd)

	return cmd
}

func (o *SetClusterOptions) Complete(cmd *cobra.Command, args []string) error {
	if err := o.CliOpts.Complete(); err != nil {
		return err
	}
	client, err := kc.FromConfig(o.CliOpts.ToRawConfig())
	if err != nil {
		return err
	}
	o.Client = client
	o.ClusterName = args[0]

	o.changedExternalIP = cmd.Flags().Changed("external-ip")
	o.changedExternalDomain = cmd.Flags().Changed("external-domain")
	o.changedExternalPort = cmd.Flags().Changed("external-port")
	o.changedExternalDomainPort = cmd.Flags().Changed("external-domain-port")

	return nil
}

func (o *SetClusterOptions) Validate(cmd *cobra.Command) error {
	if !o.changedExternalIP && !o.changedExternalDomain &&
		!o.changedExternalPort && !o.changedExternalDomainPort {
		return utils.UsageErrorf(cmd,
			"at least one flag must be specified, use --external-ip, --external-domain, --external-port, or --external-domain-port")
	}

	if err := o.validateExternalIP(); err != nil {
		return err
	}
	if err := o.validateExternalDomain(); err != nil {
		return err
	}
	if err := o.validateExternalPort(); err != nil {
		return err
	}
	if err := o.validateExternalDomainPort(); err != nil {
		return err
	}

	return nil
}

func (o *SetClusterOptions) validateExternalIP() error {
	if o.changedExternalIP && o.ExternalIP != "" && !netutil.IsValidIP(o.ExternalIP) {
		return fmt.Errorf("invalid external IP: %s", o.ExternalIP)
	}
	return nil
}

func (o *SetClusterOptions) validateExternalDomain() error {
	if o.changedExternalDomain && o.ExternalDomain != "" {
		if err := netutil.IsValidDomain(o.ExternalDomain); err != nil {
			return fmt.Errorf("invalid external domain: %s: %s", o.ExternalDomain, err)
		}
	}
	return nil
}

func (o *SetClusterOptions) validateExternalPort() error {
	if o.changedExternalPort && o.ExternalPort != "" {
		if err := netutil.IsValidPortStr(o.ExternalPort); err != nil {
			return fmt.Errorf("invalid external port: %s", err)
		}
	}
	return nil
}

func (o *SetClusterOptions) validateExternalDomainPort() error {
	if o.changedExternalDomainPort && o.ExternalDomainPort != "" {
		if err := netutil.IsValidPortStr(o.ExternalDomainPort); err != nil {
			return fmt.Errorf("invalid external domain port: %s", err)
		}
	}
	return nil
}

func (o *SetClusterOptions) Run() error {
	ctx := context.TODO()
	var uid types.UID
	if err := retry.OnError(retry.DefaultBackoff, apierrors.IsConflict, func() error {
		clusters, err := o.Client.DescribeCluster(ctx, o.ClusterName)
		if err != nil {
			return err
		}
		if clusters == nil || len(clusters.Items) == 0 {
			return fmt.Errorf("cluster %q not found", o.ClusterName)
		}
		cluster := &clusters.Items[0]
		if uid != "" && cluster.UID != uid {
			return fmt.Errorf("cluster %q was replaced while updating it", o.ClusterName)
		}
		uid = cluster.UID
		if cluster.Labels == nil {
			cluster.Labels = make(map[string]string)
		}
		for _, field := range []struct {
			label   string
			value   string
			changed bool
		}{
			{common.LabelExternalIP, o.ExternalIP, o.changedExternalIP},
			{common.LabelExternalDomain, o.ExternalDomain, o.changedExternalDomain},
			{common.LabelExternalPort, o.ExternalPort, o.changedExternalPort},
			{common.LabelExternalDomainPort, o.ExternalDomainPort, o.changedExternalDomainPort},
		} {
			if !field.changed {
				continue
			}
			if field.value == "" {
				delete(cluster.Labels, field.label)
			} else {
				cluster.Labels[field.label] = field.value
			}
		}
		return o.Client.UpdateCluster(ctx, cluster)
	}); err != nil {
		return err
	}

	if o.PrintFlags.Format() != "table" {
		return o.PrintFlags.PrintData(map[string]string{"name": o.ClusterName, "result": "updated"}, o.Out)
	}
	_, err := fmt.Fprintf(o.Out, "cluster %q updated\n", o.ClusterName)
	return err
}

func (o *SetClusterOptions) completeClusterNames(cmd *cobra.Command, args []string, prefix string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	if err := o.CliOpts.Complete(); err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	client, err := kc.FromConfig(o.CliOpts.ToRawConfig())
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	q := query.New()
	q.Limit = 100
	return resources.CompleteNames(cmd.Context(), client, options.ResourceCluster, prefix, q)
}
