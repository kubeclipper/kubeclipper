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

package delete

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/kubeclipper/kubeclipper/pkg/cli/internal/resources"
	"github.com/kubeclipper/kubeclipper/pkg/query"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/printer"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

const (
	longDescription = `Delete a cluster, user, role or registry by name.
Cluster deletion starts an asynchronous Kubernetes uninstall. With --force,
only the platform record is removed and you must clean up the hosts manually.`
	deleteExample = `  kcctl delete cluster demo
  kcctl delete user demo-user`
)

type BaseOptions struct {
	PrintFlags *printer.PrintFlags
	CliOpts    *options.CliOptions
	options.IOStreams
	Client *kc.Client
}

type DeleteOptions struct {
	BaseOptions
	resource string
	name     string
	force    bool
}

var (
	allowedResource = sets.NewString(options.ResourceUser, options.ResourceRole, options.ResourceCluster, options.ResourceRegistry)
)

func NewCmdDelete(streams options.IOStreams) *cobra.Command {
	o := NewDeleteOptions(streams)
	cmd := &cobra.Command{
		Use:                   "delete TYPE NAME [flags]",
		DisableFlagsInUseLine: true,
		Short:                 "Delete a cluster, user, role or registry",
		Long:                  longDescription,
		Example:               deleteExample,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := o.ValidateArgs(cmd, args); err != nil {
				return err
			}
			if err := o.Complete(o.CliOpts); err != nil {
				return err
			}
			if !o.precheck() {
				return fmt.Errorf("deletion not confirmed")
			}
			return o.RunDelete()
		},
		ValidArgsFunction: ValidArgsFunction(o),
	}
	o.CliOpts.AddFlags(cmd.Flags())
	cmd.Flags().BoolVarP(&o.force, "force", "F", o.force, "Remove only the cluster record and leave Kubernetes on the hosts")
	return cmd
}

func NewDeleteOptions(streams options.IOStreams) *DeleteOptions {
	return &DeleteOptions{
		BaseOptions: BaseOptions{
			PrintFlags: printer.NewPrintFlags(),
			CliOpts:    options.NewCliOptions(),
			IOStreams:  streams,
		},
	}
}

func (l *DeleteOptions) Complete(opts *options.CliOptions) error {
	if err := opts.Complete(); err != nil {
		return err
	}
	c, err := kc.FromConfig(opts.ToRawConfig())
	if err != nil {
		return err
	}
	l.Client = c
	return nil
}

func (l *DeleteOptions) ValidateArgs(cmd *cobra.Command, args []string) error {
	if len(args) < 1 {
		return utils.UsageErrorf(cmd, "specify a resource type from %v", allowedResource.List())
	}
	if len(args) > 2 {
		return utils.UsageErrorf(cmd, "expected exactly TYPE NAME; multiple names are not supported")
	}
	l.resource = resources.Singular(args[0])
	if !allowedResource.Has(l.resource) {
		return utils.UsageErrorf(cmd, "unsupported resource type, choose from %v", allowedResource.List())
	}
	if len(args) < 2 || strings.TrimSpace(args[1]) == "" {
		return utils.UsageErrorf(cmd, "specify the name of the %s to delete", l.resource)
	}
	l.name = args[1]
	if l.force && l.resource != options.ResourceCluster {
		return utils.UsageErrorf(cmd, "--force is only supported for cluster")
	}
	return nil
}

func (l *DeleteOptions) RunDelete() error {
	var err error
	switch l.resource {
	case options.ResourceUser:
		err = l.Client.DeleteUser(context.TODO(), l.name)
		if err != nil {
			return err
		}
	case options.ResourceRole:
		err = l.Client.DeleteRole(context.TODO(), l.name)
		if err != nil {
			return err
		}
	case options.ResourceCluster:
		queryString := url.Values{}
		if l.force {
			queryString.Set(query.ParameterForce, "true")
		}
		err = l.Client.DeleteClusterWithQuery(context.TODO(), l.name, queryString)
		if err != nil {
			return err
		}
	case options.ResourceRegistry:
		err = l.Client.DeleteRegistry(context.TODO(), l.name)
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("unsupported resource")
	}

	if l.resource == options.ResourceCluster {
		if l.force {
			_, err = fmt.Fprintf(l.Out, "cluster %s removal requested (uninstall skipped); clean up Kubernetes processes and data on the hosts manually\n", l.name)
		} else {
			_, err = fmt.Fprintf(l.Out, "cluster %s deletion requested; view progress with: kcctl operation list --cluster %s\n", l.name, l.name)
		}
		return err
	}
	_, err = fmt.Fprintf(l.Out, "%s %s deleted\n", l.resource, l.name)
	return err
}

func (l *DeleteOptions) precheck() bool {
	if l.force {
		if options.AssumeYes {
			return true
		}
		_, _ = l.IOStreams.Out.Write([]byte("Remove the cluster record WITHOUT uninstalling Kubernetes? Host processes and data will remain and require manual cleanup. Input (yes/no): "))
		return utils.AskForConfirmation()
	}
	return true
}

func ValidArgsFunction(o *DeleteOptions) func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		if len(args) == 0 {
			return allowedResource.List(), cobra.ShellCompDirectiveNoFileComp
		}

		kind := resources.Singular(args[0])
		if len(args) != 1 || !allowedResource.Has(kind) {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		if err := o.Complete(o.CliOpts); err != nil {
			return nil, cobra.ShellCompDirectiveError
		}
		q := query.New()
		if kind == options.ResourceRole {
			q.LabelSelector = "!" + common.LabelRoleTemplate + ",!" + common.LabelHidden
		}

		return resources.CompleteNames(cmd.Context(), o.Client, kind, toComplete, q)
	}
}
