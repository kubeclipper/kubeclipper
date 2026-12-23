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

package version

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	apimachineryversion "k8s.io/apimachinery/pkg/version"

	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"

	"github.com/spf13/cobra"
	"k8s.io/component-base/version"
	"sigs.k8s.io/yaml"
)

const (
	longDescription = `Show the kcctl version and the server version when connected.`
	versionExample  = `  # Show only the local version
  kcctl version --client -o short

  # Include the server when connected
  kcctl version`
)

type VersionOptions struct {
	options.IOStreams
	cliOpts *options.CliOptions
	client  *kc.Client
	output  string
}

func NewCmdVersion(streams options.IOStreams) *cobra.Command {
	v := &VersionOptions{
		IOStreams: streams,
		client:    nil,
		output:    "",
		cliOpts:   options.NewCliOptions(),
	}
	formats := []string{"short", "json", "yaml"}
	var clientOnly bool
	cmd := &cobra.Command{
		Use:     "version [flags]",
		Short:   "Show client and server versions",
		Long:    longDescription,
		Example: versionExample,
		Args:    cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if v.output != "" && !slices.Contains(formats, v.output) {
				return fmt.Errorf("unsupported output format %q, choose short, json or yaml", v.output)
			}
			if !clientOnly {
				if err := v.Complete(v.cliOpts); err != nil {
					return err
				}
			}
			return v.RunVersion()
		},
	}
	v.cliOpts.AddFlags(cmd.Flags())
	cmd.Flags().BoolVar(&clientOnly, "client", false, "Print only the local kcctl version")
	cmd.Flags().StringVarP(&v.output, "output", "o", "", "Output format (short, json or yaml)")

	_ = cmd.RegisterFlagCompletionFunc("output", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return formats, cobra.ShellCompDirectiveNoFileComp
	})
	return cmd
}

func (v *VersionOptions) Complete(opts *options.CliOptions) error {
	if err := opts.Complete(); err != nil {
		return nil
	}
	c, err := kc.FromConfig(opts.ToRawConfig())
	if err != nil {
		return nil
	}
	v.client = c
	return nil
}

func (v *VersionOptions) RunVersion() error {
	clientVersion := version.Get()
	var (
		serverVersion *apimachineryversion.Info
		err           error
	)
	if v.client != nil {
		serverVersion, err = v.client.Version(context.TODO())
		if err != nil {
			_, _ = fmt.Fprintf(v.ErrOut, "get server version error: %v\n", err)
		}
	}
	switch v.output {
	case "short":
		_, _ = v.Out.Write([]byte("kcctl version:\n"))
		_, _ = fmt.Fprintf(v.Out, "%s\n", clientVersion.GitVersion)
		if serverVersion != nil {
			_, _ = v.Out.Write([]byte("kubeclipper-server version:\n"))
			_, _ = fmt.Fprintf(v.Out, "%s\n", serverVersion.GitVersion)
		}
	case "yaml":
		y, err := yaml.Marshal(clientVersion)
		if err != nil {
			return err
		}
		_, _ = v.Out.Write([]byte("kcctl version:\n"))
		_, _ = fmt.Fprintln(v.Out, string(y))
		if serverVersion != nil {
			s, err := yaml.Marshal(serverVersion)
			if err != nil {
				return err
			}
			_, _ = v.Out.Write([]byte("kubeclipper-server version:\n"))
			_, _ = fmt.Fprintln(v.Out, string(s))
		}
	case "json":
		y, err := json.MarshalIndent(clientVersion, "", "\t")
		if err != nil {
			return err
		}
		_, _ = v.Out.Write([]byte("kcctl version:\n"))
		_, _ = fmt.Fprintln(v.Out, string(y))
		if serverVersion != nil {
			s, err := json.MarshalIndent(serverVersion, "", "\t")
			if err != nil {
				return err
			}
			_, _ = v.Out.Write([]byte("kubeclipper-server version:\n"))
			_, _ = fmt.Fprintln(v.Out, string(s))
		}
	default:
		_, _ = fmt.Fprintf(v.Out, "kcctl version: %#v\n", clientVersion)
		if serverVersion != nil {
			_, _ = fmt.Fprintf(v.Out, "kubeclipper-server version: %#v\n", *serverVersion)
		}
	}
	return nil
}
