/*
 * Copyright 2026 KubeClipper Authors.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *     http://www.apache.org/licenses/LICENSE-2.0
 */

package registry

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
)

func NewCmdRegistryExport(o *RegistryOptions) *cobra.Command {
	var output string
	opts := &ImportOptions{}
	cmd := &cobra.Command{
		Use:   "export [flags]",
		Short: "Export a release and its registry bootstrap bundle",
		Long: `Export the release and the registry installer as separate offline archives.
Use --manifest to select a release instead of the one bundled with kcctl.`,
		Example: "  kcctl registry export --output-dir ./offline",
		Args:    cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer cancel()
			manifest, err := opts.loadSource()
			if err != nil {
				return err
			}
			source, err := opts.sourceCraneOptions(ctx, manifest)
			if err != nil {
				return err
			}
			result, err := releasemanifest.Export(ctx, manifest, releasemanifest.ExportOptions{
				Output: output, ImageRegistry: opts.ImageRegistry, SourceOptions: source, Out: o.Out,
			})
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(o.Out, "release bundle: %s\nRegistry bootstrap bundle: %s\n", result.Bundle, result.RegistryBundle)
			return err
		},
	}
	opts.addSourceFlags(cmd)
	options.FlagAliases(cmd.Flags(), map[string]string{"output": "output-dir"})
	cmd.Flags().StringVar(&output, "output-dir", "./offline", "Directory for both offline archives")
	return cmd
}
