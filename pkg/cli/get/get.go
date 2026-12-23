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

package get

import (
	"context"
	"fmt"
	"strings"

	"github.com/kubeclipper/kubeclipper/pkg/membership"

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/spf13/cobra"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/internal/resources"
	"github.com/kubeclipper/kubeclipper/pkg/cli/printer"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	"github.com/kubeclipper/kubeclipper/pkg/query"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

const (
	tableFormat     = "table"
	longDescription = `List resources or show one by name. Use the node ID to select a single node.
Supported types are server, node, cluster, user, role, configmap and registry.
Node columns are ID, HOSTNAME, REGION, IP, OS/ARCH, CPU and MEM.`
	getExample = `  # List servers, including hosts without an agent
  kcctl get servers

  # List node IDs and IP addresses
  kcctl get nodes -c id,ip

  # Print one IP per line
  kcctl get nodes -c ip --no-headers

  # Watch cluster status changes
  kcctl get cluster demo -w -c name,status

  # Filter by label and print the full objects
  kcctl get nodes -l pool=worker -o yaml`
)

type GetOptions struct {
	PrintFlags *printer.PrintFlags
	cliOpts    *options.CliOptions
	options.IOStreams
	LabelSelector string
	FieldSelector string
	Watch         bool
	columns       []int
	versions      map[string]objectVersion
	revision      string
	noHeaders     bool
	client        *kc.Client
	resource      string
	name          string
}

var allowedResource = sets.StringKeySet(resources.Types)

func NewGetOptions(streams options.IOStreams) *GetOptions {
	return &GetOptions{
		PrintFlags: printer.NewPrintFlags(),
		IOStreams:  streams,
		cliOpts:    options.NewCliOptions(),
	}
}

func NewCmdGet(streams options.IOStreams) *cobra.Command {
	o := NewGetOptions(streams)
	var columns string
	cmd := &cobra.Command{
		Use:                   "get TYPE [NAME] [flags]",
		DisableFlagsInUseLine: true,
		Short:                 "Display one or more resources",
		Long:                  longDescription,
		Example:               getExample,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := o.ValidateArgs(cmd, args); err != nil {
				return err
			}
			if err := o.PrintFlags.Validate(); err != nil {
				return err
			}
			if err := o.selectColumns(columns, cmd.Flags().Changed("columns")); err != nil {
				return err
			}
			if err := o.Complete(o.cliOpts); err != nil {
				return err
			}
			return o.runGet(cmd.Context())
		},
		ValidArgsFunction: ValidArgsFunction(o),
	}
	o.cliOpts.AddFlags(cmd.Flags())
	cmd.Flags().BoolVarP(&o.Watch, "watch", "w", o.Watch, "Watch changes after listing. Table rows start with the event type.")
	cmd.Flags().StringVarP(&o.LabelSelector, "selector", "l", "", "Filter by label, e.g. pool=worker")
	cmd.Flags().StringVar(&o.FieldSelector, "field-selector", "", "Filter by a supported field, e.g. metadata.name=demo")
	cmd.Flags().StringVarP(&columns, "columns", "c", "", "Table columns in display order, e.g. id,ip")
	cmd.Flags().BoolVar(&o.noHeaders, "no-headers", false, "Print tab-separated values without column headers")
	utils.CheckErr(cmd.RegisterFlagCompletionFunc("columns", completeColumns))
	o.PrintFlags.AddFlags(cmd)
	return cmd
}

func (l *GetOptions) ValidateArgs(cmd *cobra.Command, args []string) error {
	if len(args) < 1 {
		return utils.UsageErrorf(cmd, "specify a resource type from %v", allowedResource.List())
	}
	if len(args) > 2 {
		return utils.UsageErrorf(cmd, "expected TYPE and at most one NAME")
	}
	l.resource = resources.Singular(args[0])
	if l.resource == "server" && (l.Watch || l.LabelSelector != "" || l.FieldSelector != "") {
		return fmt.Errorf("server discovery does not support watch or selectors")
	}
	if len(args) == 2 {
		if strings.TrimSpace(args[1]) == "" {
			return utils.UsageErrorf(cmd, "resource name cannot be empty")
		}
		if l.LabelSelector != "" || l.FieldSelector != "" {
			return utils.UsageErrorf(cmd, "cannot combine NAME with --selector or --field-selector")
		}
		l.name = args[1]
	}
	if l.resource == options.ResourceOperation {
		return fmt.Errorf("use 'kcctl operation' command instead to manage operations, see 'kcctl operation -h' for details")
	}
	if !allowedResource.Has(l.resource) {
		return utils.UsageErrorf(cmd, "unsupported resource type, choose from %v", allowedResource.List())
	}
	return nil
}

func (l *GetOptions) Complete(opts *options.CliOptions) error {
	if err := opts.Complete(); err != nil {
		return err
	}
	c, err := kc.FromConfig(opts.ToRawConfig())
	if err != nil {
		return err
	}
	l.client = c
	return nil
}

func (l *GetOptions) RunGet() error {
	if err := l.selectColumns("", false); err != nil {
		return err
	}
	return l.runGet(context.Background())
}

func (l *GetOptions) runGet(ctx context.Context) error {
	r, ok := resources.Types[l.resource]
	if !ok {
		return fmt.Errorf("unsupported resource %q", l.resource)
	}
	q := query.New()
	q.LabelSelector = l.LabelSelector
	q.FieldSelector = l.FieldSelector
	var result printer.ResourcePrinter
	var err error
	if l.name != "" {
		result, err = r.Describe(l.client, ctx, l.name)
	} else {
		result, err = r.List(l.client, ctx, kc.Queries(*q))
	}
	if err != nil {
		return err
	}
	if list, ok := result.(*kc.Servers); ok && l.name == "" && l.ErrOut != nil && l.PrintFlags.Format() == tableFormat && !l.noHeaders {
		steady := true
		for idx := range list.Items {
			s := list.Items[idx]
			if s.Phase != membership.Active {
				steady = false
			}
		}
		if advice := membership.Advice(len(list.Items)); steady && advice != "" {
			fmt.Fprintln(l.ErrOut, "Topology advice:", advice)
		}
	}
	if l.Watch {
		l.trackSnapshot(r, result)
	}
	switch {
	case len(l.columns) > 0:
		err = l.printRows(result, "")
	case l.name != "":
		err = l.PrintFlags.Print(result, l.Out)
	default:
		err = l.PrintFlags.PrintList(result, l.Out)
	}
	if err != nil || !l.Watch {
		return err
	}
	return l.watch(ctx, r.Path, q)
}

func ValidArgsFunction(o *GetOptions) func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		if len(args) == 0 {
			return allowedResource.List(), cobra.ShellCompDirectiveNoFileComp
		}
		kind := resources.Singular(args[0])
		if len(args) != 1 || !allowedResource.Has(kind) {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		if err := o.Complete(o.cliOpts); err != nil {
			return nil, cobra.ShellCompDirectiveError
		}
		q := query.New()
		q.LabelSelector = o.LabelSelector
		q.FieldSelector = o.FieldSelector
		return resources.CompleteNames(cmd.Context(), o.client, kind, toComplete, q)
	}
}
