package operation

import (
	"github.com/spf13/cobra"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/printer"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

// BaseOptions contains common options shared by all operation subcommands.
type BaseOptions struct {
	PrintFlags *printer.PrintFlags
	CliOpts    *options.CliOptions
	options.IOStreams
	Client *kc.Client
}

const (
	example = `  # Find an operation, then inspect it by ID
  kcctl operation list --cluster demo
  kcctl operation describe "$OPERATION_ID"
  kcctl operation logs "$OPERATION_ID" --follow`
)

// NewCmdOperation creates the operation command with all subcommands.
func NewCmdOperation(streams options.IOStreams) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "operation",
		Short:   "Manage platform operations",
		Example: example,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}

	cmd.AddCommand(NewCmdList(streams))
	cmd.AddCommand(NewCmdDescribe(streams))
	cmd.AddCommand(NewCmdLogs(streams))
	cmd.AddCommand(NewCmdRetry(streams))
	cmd.AddCommand(NewCmdTerminate(streams))

	return cmd
}
