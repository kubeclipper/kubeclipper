package deploy

import (
	"fmt"
	"strings"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/membership"
)

// ConfirmSize is advisory. Actual membership operations must independently
// prove both quorums with the live etcd member list, including on --yes.
func ConfirmSize(io options.IOStreams, before, after int, yes, removing bool) error {
	if after < 1 {
		return fmt.Errorf("cannot remove the last server; use clean --all to retire the platform")
	}
	advice := membership.Advice(after)
	if !removing && advice == "" {
		return nil
	}
	if io.ErrOut != nil {
		if before > 0 {
			fmt.Fprintf(
				io.ErrOut,
				"Servers %d -> %d, quorum %d -> %d, tolerated failures %d -> %d. ",
				before,
				after,
				membership.Quorum(before),
				membership.Quorum(after),
				before-membership.Quorum(before),
				after-membership.Quorum(after),
			)
		}
		fmt.Fprintln(io.ErrOut, advice)
	}
	if yes {
		return nil
	}
	if io.ErrOut != nil {
		fmt.Fprint(io.ErrOut, "Continue? [y/N] ")
	}
	var a string
	if io.In != nil {
		if _, err := fmt.Fscanln(io.In, &a); err != nil {
			return fmt.Errorf("confirmation canceled: %w", err)
		}
	}
	if !strings.EqualFold(a, "y") && !strings.EqualFold(a, "yes") {
		return fmt.Errorf("server change canceled; use --yes to confirm non-interactively")
	}
	return nil
}
