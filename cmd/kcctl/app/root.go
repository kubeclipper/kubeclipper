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

package app

import (
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/clean"
	"github.com/kubeclipper/kubeclipper/pkg/cli/cluster"
	"github.com/kubeclipper/kubeclipper/pkg/cli/completion"
	"github.com/kubeclipper/kubeclipper/pkg/cli/create"
	"github.com/kubeclipper/kubeclipper/pkg/cli/delete"
	"github.com/kubeclipper/kubeclipper/pkg/cli/deliverypolicy"
	"github.com/kubeclipper/kubeclipper/pkg/cli/deploy"
	doctorcmd "github.com/kubeclipper/kubeclipper/pkg/cli/doctor"
	"github.com/kubeclipper/kubeclipper/pkg/cli/drain"
	"github.com/kubeclipper/kubeclipper/pkg/cli/get"
	"github.com/kubeclipper/kubeclipper/pkg/cli/join"
	"github.com/kubeclipper/kubeclipper/pkg/cli/logger"
	"github.com/kubeclipper/kubeclipper/pkg/cli/login"
	"github.com/kubeclipper/kubeclipper/pkg/cli/operation"
	"github.com/kubeclipper/kubeclipper/pkg/cli/registry"
	"github.com/kubeclipper/kubeclipper/pkg/cli/resource"
	"github.com/kubeclipper/kubeclipper/pkg/cli/set"
	statuscmd "github.com/kubeclipper/kubeclipper/pkg/cli/status"
	"github.com/kubeclipper/kubeclipper/pkg/cli/upgrade"
	"github.com/kubeclipper/kubeclipper/pkg/cli/version"
)

func NewKubeClipperCommand(in io.Reader, out, err io.Writer) *cobra.Command {
	registerHelp()
	cmds := &cobra.Command{
		Use:           "kcctl",
		Short:         "Manage KubeClipper platforms and Kubernetes clusters",
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}

	cmds.SetIn(in)
	cmds.SetOut(out)
	cmds.SetErr(err)
	cmds.CompletionOptions.DisableDefaultCmd = true
	logger.AddFlags(cmds.PersistentFlags())
	cmds.PersistentFlags().BoolVarP(&options.AssumeYes, "yes", "y", false, "Answer yes to confirmation prompts")
	cmds.PersistentFlags().BoolVar(&options.AssumeYes, "assumeyes", false, "Alias for --yes")
	utils.CheckErr(cmds.PersistentFlags().MarkHidden("assumeyes"))

	ioStreams := options.IOStreams{
		In:     in,
		Out:    out,
		ErrOut: err,
	}
	addCommands(cmds, ioStreams)
	return cmds
}

// Register each command once and use its own short description in the group listing.
func addCommands(root *cobra.Command, streams options.IOStreams) {
	var usage strings.Builder
	usage.WriteString("Usage:\n  kcctl COMMAND [flags]\n")
	group := func(title string, commands ...*cobra.Command) {
		fmt.Fprintf(&usage, "\n%s:\n", title)
		for _, cmd := range commands {
			cmd.SetUsageTemplate(commandUsage)
			fmt.Fprintf(&usage, "  %-16s%s\n", cmd.Name(), cmd.Short)
			root.AddCommand(cmd)
		}
	}
	group("Platform", deploy.NewCmdDeploy(streams), join.NewCmdJoin(streams), drain.NewCmdDrain(streams),
		upgrade.NewCmdUpgrade(streams), clean.NewCmdClean(streams))
	group("Resources and clusters", get.NewCmdGet(streams), create.NewCmdCreate(streams), set.NewCmdSet(streams),
		delete.NewCmdDelete(streams), cluster.NewCmdCluster(streams))
	group("Operations and diagnostics", statuscmd.NewCmdStatus(streams), doctorcmd.NewCmdDoctor(streams), operation.NewCmdOperation(streams))
	group("Packages and registries", resource.NewCmdResource(streams), registry.NewCmdRegistry(streams),
		deliverypolicy.NewCmdDeliveryPolicy(streams))
	group("Client", login.NewCmdLogin(streams), version.NewCmdVersion(streams), completion.NewCmdCompletion(streams.Out))
	root.SetUsageTemplate(usage.String() + `
Flags:
{{.LocalFlags.FlagUsagesWrapped 110 | trimTrailingWhitespaces}}

Use "kcctl COMMAND --help" for examples and options.
`)
}

const commandUsage = `Usage:{{if or (not .HasAvailableSubCommands) (ne .Use .Name)}}
  {{.UseLine}}{{end}}{{if .HasAvailableSubCommands}}
  {{.CommandPath}} COMMAND [flags]

Available Commands:{{range .Commands}}{{if .IsAvailableCommand}}
  {{rpad .Name .NamePadding}} {{.Short}}{{end}}{{end}}{{end}}{{if .HasExample}}

Examples:
{{.Example | trimTrailingWhitespaces}}{{end}}{{if .HasAvailableLocalFlags}}

{{kcctlFlags . | trimTrailingWhitespaces}}{{end}}{{if .HasAvailableInheritedFlags}}

Global Flags:
{{.InheritedFlags.FlagUsagesWrapped 110 | trimTrailingWhitespaces}}{{end}}
`

var registerHelp = sync.OnceFunc(func() { cobra.AddTemplateFunc("kcctlFlags", commandFlags) })

const helpWidth = 110

// Group the longer installation help without maintaining a second flag list.
func commandFlags(cmd *cobra.Command) string {
	flags := cmd.LocalFlags()
	switch cmd.Name() {
	case "deploy", "join", "drain", "upgrade", "clean":
	default:
		return "Flags:\n" + flags.FlagUsagesWrapped(helpWidth)
	}
	titles := []string{"Targets and options", "SSH access", "Networking", "Package registry", "Ports and paths", "Login and auditing"}
	groups := make([]pflag.FlagSet, len(titles))
	flags.VisitAll(func(f *pflag.Flag) {
		if f.Hidden {
			return
		}
		n := f.Name
		group := flagGroup(n)
		groups[group].AddFlag(f)
	})
	var out strings.Builder
	for i := range groups {
		if !groups[i].HasAvailableFlags() {
			continue
		}
		if out.Len() > 0 {
			out.WriteByte('\n')
		}
		fmt.Fprintf(&out, "%s:\n%s", titles[i], groups[i].FlagUsagesWrapped(helpWidth))
	}
	return out.String()
}

func flagGroup(n string) int {
	group := 0
	switch {
	case strings.HasPrefix(n, "ssh-") || n == "sudo-password-file":
		group = 1
	case strings.HasSuffix(n, "ip-detect") || n == "float-ip":
		group = 2
	case strings.HasPrefix(n, "package-registry"):
		group = 3
	case strings.HasSuffix(n, "-port") || strings.HasSuffix(n, "-dir") || n == "oplog-threshold":
		group = 4
	case strings.HasPrefix(n, "initial-password") || strings.HasPrefix(n, "audit-") || strings.HasPrefix(n, "login-"):
		group = 5
	}
	return group
}
