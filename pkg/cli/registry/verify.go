package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
)

func NewCmdRegistryVerify(o *RegistryOptions) *cobra.Command {
	opts := &ImportOptions{IOStreams: o.IOStreams}
	var deep bool
	var output string
	cmd := &cobra.Command{
		Use:          "verify (--manifest <file> | --bundle <archive>) --target <registry>",
		Short:        "check a release mirror without writing or contacting the source registry",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if opts.ManifestPath == "" && opts.BundlePath == "" {
				return fmt.Errorf("provide --manifest or --bundle")
			}
			if output != "text" && output != "json" {
				return fmt.Errorf("--output must be text or json")
			}
			if err := opts.ValidateArgs(); err != nil {
				return err
			}
			return opts.verify(cmd.Context(), deep, output)
		},
	}
	opts.addMirrorFlags(cmd)
	cmd.Flags().StringVar(&opts.ManifestPath, "manifest", "", "local release manifest file")
	cmd.Flags().StringVar(&opts.BundlePath, "bundle", "", "offline release bundle created by kcctl registry export")
	cmd.Flags().BoolVar(&deep, "deep", false, "stream and verify every selected blob")
	cmd.Flags().StringVarP(&output, "output", "o", "text", "report format: text or json")
	return cmd
}

func (o *ImportOptions) verify(ctx context.Context, deep bool, output string) error {
	config, images, err := o.resolveTargets()
	if err != nil {
		return err
	}
	opts := releasemanifest.VerifyOptions{Config: config, ImageConfig: images, Deep: deep, Arch: o.Arch}
	var manifest *releasemanifest.Manifest
	if o.BundlePath != "" {
		bundle, err := releasemanifest.OpenBundleWithLock(ctx, o.BundlePath, o.lockPath)
		if err != nil {
			return err
		}
		defer bundle.Close()
		if bundle.Manifest == nil {
			return fmt.Errorf("verify requires a complete release bundle, not a Registry bootstrap bundle")
		}
		opts.Bundle, manifest = bundle, bundle.Manifest
	} else {
		manifest, err = releasemanifest.Load(o.ManifestPath)
		if err != nil {
			return err
		}
		if err = manifest.LoadLock(ctx, o.lockPath, releasemanifest.Downloader{}, false); err != nil {
			return err
		}
	}
	report, err := releasemanifest.Verify(ctx, manifest, opts)
	if err != nil {
		return err
	}
	if output == "json" {
		err = json.NewEncoder(o.Out).Encode(report)
	} else {
		err = printVerifyReport(o.Out, report)
	}
	if err != nil {
		return err
	}
	if !report.OK() {
		return fmt.Errorf("registry verification failed: %d of %d matched", report.Counts["matched"], len(report.Items))
	}
	return nil
}

func printVerifyReport(out io.Writer, r releasemanifest.VerifyReport) error {
	missingBlob := false
	for _, item := range r.Items {
		if _, err := fmt.Fprintf(out, "%s %s %s expected=%s actual=%s\n", item.Status, item.Target, item.Platform, item.ExpectedDigest, item.ActualDigest); err != nil {
			return err
		}
		for _, issue := range item.Issues {
			if issue.Status == "missing" && (issue.ObjectType == "layer" || issue.ObjectType == "config") {
				missingBlob = true
			}
			if _, err := fmt.Fprintf(out, "  %s %s %s: %s\n", issue.Status, issue.ObjectType, issue.Digest, issue.Detail); err != nil {
				return err
			}
		}
	}
	if missingBlob {
		if _, err := fmt.Fprintln(out, "Missing blobs: repair the registry or import to an empty prefix."); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(out, "%s %s %s: %d/%d matched\n", r.Release, r.Arch, r.Mode, r.Counts["matched"], len(r.Items))
	return err
}
