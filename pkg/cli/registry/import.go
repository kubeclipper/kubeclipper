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

package registry

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/spf13/cobra"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	deliveryregistry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
)

const syncLongDescription = `Copy a release to a registry and verify each write. Matching tags are skipped.
Use --manifest to select a different release. Run only one writer per destination.`

const syncExample = `  # Preview the copy plan
  kcctl registry sync --target registry.example.com/kubeclipper --dry-run

  # Copy the release with a registry account
  kcctl registry sync --target registry.example.com/kubeclipper --target-username robot --target-password-file ./token`

type ImportOptions struct {
	options.IOStreams

	BundlePath      string
	ManifestPath    string
	PackageRegistry string
	ImageRegistry   string
	Target          string
	ImageTarget     string
	ImageFiles      deliveryregistry.FileOptions
	Arch            string
	Jobs            int
	DryRun          bool
	TargetFiles     deliveryregistry.FileOptions
	SourceUser      string
	SourcePassword  string
	SourceFiles     deliveryregistry.FileOptions
}

func NewCmdRegistryImport(o *RegistryOptions) *cobra.Command {
	cmd, opts := newTransferCommand(o, "import")
	cmd.Use = "import --bundle FILE --target REGISTRY [flags]"
	cmd.Short = "Import an offline release bundle into a registry"
	cmd.Long = "Import a bundle from kcctl registry export. Use kcctl registry sync for an online source."
	cmd.Example = "  kcctl registry import --bundle release.tar.gz --target registry.example.com/kubeclipper"
	cmd.Flags().StringVar(&opts.BundlePath, "bundle", "", "Path to the release archive from kcctl registry export")
	return cmd
}

func NewCmdRegistrySync(o *RegistryOptions) *cobra.Command {
	cmd, opts := newTransferCommand(o, "sync")
	cmd.Use = "sync --target REGISTRY [flags]"
	cmd.Short = "Copy a release between registries"
	cmd.Long, cmd.Example = syncLongDescription, syncExample
	opts.addSourceFlags(cmd)
	return cmd
}

func newTransferCommand(o *RegistryOptions, operation string) (*cobra.Command, *ImportOptions) {
	opts := &ImportOptions{IOStreams: o.IOStreams}
	cmd := &cobra.Command{
		Use:  operation,
		Args: cobra.NoArgs,
		PreRunE: func(cmd *cobra.Command, args []string) error {
			if opts.Jobs < 1 {
				return fmt.Errorf("--jobs must be positive")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if operation == "import" && opts.BundlePath == "" {
				return fmt.Errorf("import requires --bundle; use kcctl registry sync for online sources")
			}
			if err := opts.ValidateArgs(); err != nil {
				return err
			}
			return opts.Run(cmd)
		},
	}

	opts.addMirrorFlags(cmd)
	cmd.Flags().Lookup("arch").Usage += ". A single-architecture update replaces a nonmatching tag with one image"
	cmd.Flags().IntVar(&opts.Jobs, "jobs", 1, "Maximum number of copy targets processed in parallel")
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "Preview the copy plan without contacting registries")
	return cmd, opts
}

func (opts *ImportOptions) addSourceFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&opts.ManifestPath, "manifest", "", "Path to a local release manifest")
	cmd.Flags().StringVar(&opts.PackageRegistry, "package-registry", "", "Source registry prefix overriding KCZONE and the manifest")
	cmd.Flags().StringVar(&opts.ImageRegistry, "image-registry", "", "Source registry prefix for runtime images")
	cmd.Flags().StringVar(&opts.SourceUser, "source-username", "", "Source registry username (omit for anonymous access)")
	cmd.Flags().StringVar(&opts.SourcePassword, "source-password", "", "Source registry password or token")
	cmd.Flags().StringVar(&opts.SourceFiles.Scheme, "source-scheme", "", "Source registry protocol (https or http)")
	cmd.Flags().StringVar(&opts.SourceFiles.CAFile, "source-ca-file", "", "PEM CA file for the source registry")
}

func (opts *ImportOptions) addMirrorFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&opts.Target, "target", "", "Destination registry prefix, e.g. harbor.internal/kubeclipper")
	cmd.Flags().StringVar(&opts.ImageTarget, "image-target", "", "Destination registry prefix for runtime images")
	cmd.Flags().StringVar(&opts.Arch, "arch", "all", "Architecture (amd64, arm64 or all)")
	addTargetFlags(cmd, "target", "https", &opts.TargetFiles)
	addTargetFlags(cmd, "image-target", "", &opts.ImageFiles)
	utils.CheckErr(cmd.MarkFlagRequired("target"))
}

func addTargetFlags(cmd *cobra.Command, prefix, scheme string, files *deliveryregistry.FileOptions) {
	cmd.Flags().StringVar(&files.Scheme, prefix+"-scheme", scheme, "Registry protocol (https or http)")
	cmd.Flags().StringVar(&files.Username, prefix+"-username", "", "Registry username or robot account")
	cmd.Flags().StringVar(&files.PasswordFile, prefix+"-password-file", "", "File containing the registry password or token")
	cmd.Flags().StringVar(&files.CAFile, prefix+"-ca-file", "", "PEM CA file used to verify the registry")
	cmd.Flags().BoolVar(&files.SkipTLSVerify, prefix+"-skip-tls-verify", false, "Skip registry certificate verification (insecure)")
}

func (o *ImportOptions) ValidateArgs() error {
	if o.ManifestPath != "" && o.BundlePath != "" {
		return fmt.Errorf("--manifest and --bundle are mutually exclusive")
	}
	if o.BundlePath != "" && (o.SourceUser != "" || o.SourcePassword != "" || o.PackageRegistry != "" || o.ImageRegistry != "" || o.SourceFiles.Specified()) {
		return fmt.Errorf("source registry options cannot be used with --bundle")
	}
	if o.Target == "" {
		return fmt.Errorf("--target is required")
	}
	if o.ImageTarget == "" && o.ImageFiles.Specified() {
		return fmt.Errorf("--image-target is required with image target options")
	}
	switch o.Arch {
	case "amd64", "arm64", "all":
	default:
		return fmt.Errorf("--arch must be amd64, arm64 or all")
	}
	source := o.ManifestPath
	if o.BundlePath != "" {
		source = o.BundlePath
	}
	if source == "" {
		return nil
	}
	if _, err := os.Stat(source); err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}
	return nil
}

func (o *ImportOptions) Run(_ *cobra.Command) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var manifest *releasemanifest.Manifest
	var bundle *releasemanifest.Bundle
	var err error
	if o.BundlePath != "" {
		bundle, err = releasemanifest.OpenBundle(ctx, o.BundlePath)
		if err != nil {
			return err
		}
		defer bundle.Close()
		manifest = bundle.Manifest
		if manifest == nil {
			return fmt.Errorf("a release bundle is required for import; the Registry bootstrap bundle is only for registry deploy")
		}
	} else {
		manifest, err = o.loadSource()
		if err != nil {
			return err
		}
	}
	targetConfig, imageConfig, err := o.resolveTargets()
	if err != nil {
		return err
	}
	sourceOptions, err := o.sourceCraneOptions(ctx, manifest)
	if err != nil {
		return err
	}

	if o.DryRun {
		return o.preview(manifest, bundle)
	}

	result, err := releasemanifest.Sync(ctx, manifest, &releasemanifest.SyncOptions{
		Registry:      o.Target,
		Jobs:          o.Jobs,
		Arch:          o.Arch,
		Config:        targetConfig,
		ImageConfig:   imageConfig,
		Out:           o.Out,
		SourceOptions: sourceOptions, ImageRegistry: o.ImageRegistry,
		Bundle: bundle,
	})
	if err != nil {
		return err
	}

	operation := "sync"
	if bundle != nil {
		operation = "import"
	}
	fmt.Fprintf(o.Out, "%s complete: %d copied, %d skipped (already present with matching digest)\n", operation,
		result.Copied, result.Skipped)
	return nil
}

func (o *ImportOptions) preview(manifest *releasemanifest.Manifest, bundle *releasemanifest.Bundle) error {
	if err := manifest.ValidateSources(o.ImageRegistry); err != nil {
		return err
	}
	if err := manifest.ValidateDestinations(o.Target, o.ImageTarget); err != nil {
		return err
	}
	selected, err := manifest.SelectedArtifacts(o.Arch)
	if err != nil {
		return err
	}
	for _, artifact := range selected {
		fmt.Fprintf(o.Out, "would copy %s -> %s\n", artifact.SourceRef(manifest.Registry, o.ImageRegistry, bundle),
			artifact.Destination(o.Target, o.ImageTarget))
	}
	return nil
}

func (o *ImportOptions) resolveTargets() (*deliveryregistry.Config, *deliveryregistry.Config, error) {
	config, err := o.resolveTargetConfig()
	if err != nil || o.ImageTarget == "" {
		return config, nil, err
	}
	images, err := o.ImageFiles.Resolve(o.ImageTarget)
	return config, images, err
}

func (o *ImportOptions) resolveTargetConfig() (*deliveryregistry.Config, error) {
	if o.TargetFiles.Specified() {
		return o.TargetFiles.Resolve(o.Target)
	}
	return deliveryregistry.Resolve(o.Target)
}

func (o *ImportOptions) loadSource() (*releasemanifest.Manifest, error) {
	manifest, err := releasemanifest.Load(o.ManifestPath)
	if err != nil {
		return nil, err
	}
	if o.ImageRegistry != "" {
		cfg := deliveryregistry.Config{Registry: o.ImageRegistry}
		if err := cfg.Validate(); err != nil {
			return nil, fmt.Errorf("invalid --image-registry: %w", err)
		}
		o.ImageRegistry = cfg.Registry
	}
	return manifest.WithRegistry(o.PackageRegistry)
}

func (o *ImportOptions) sourceCraneOptions(ctx context.Context, m *releasemanifest.Manifest) ([]crane.Option, error) {
	if o.SourceUser != "" || o.SourcePassword != "" {
		packageHost, _ := deliveryregistry.SplitPrefix(m.Registry)
		imageHost, _ := deliveryregistry.SplitPrefix(o.ImageRegistry)
		if o.ImageRegistry != "" && packageHost != imageHost {
			return nil, fmt.Errorf("source credentials require a shared package and runtime registry host")
		}
	}
	if !o.SourceFiles.Specified() {
		return sourceRegistryOptions(ctx, o.SourceUser, o.SourcePassword)
	}
	cfg, err := o.SourceFiles.Resolve(m.Registry)
	if err != nil {
		return nil, err
	}
	cfg.Username, cfg.Password = o.SourceUser, o.SourcePassword
	return cfg.CraneOptions(ctx)
}

func sourceRegistryOptions(ctx context.Context, username, password string) ([]crane.Option, error) {
	if (username == "") != (password == "") {
		return nil, fmt.Errorf("--source-username and --source-password must be specified together")
	}
	opts := []crane.Option{crane.WithContext(ctx), crane.WithAuth(authn.Anonymous)}
	if username != "" {
		opts = []crane.Option{crane.WithContext(ctx),
			crane.WithAuth(&authn.Basic{Username: username, Password: password})}
	}
	return opts, nil
}
