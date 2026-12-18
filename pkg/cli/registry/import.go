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
	"io"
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

const syncLongDescription = `
 Copy release artifacts between registries. Skip matching tags and update
 changed tags, verifying each write. Use one writer per destination.
 The default source is the embedded release inventory. Use --manifest to
 select another online release.

 This is the supported way to mirror official KubeClipper releases into an
 internal registry for use with 'kcctl deploy --package-registry'.`

const syncExample = `
  # Mirror a release into a private registry
  kcctl registry sync --manifest release-manifest.yaml --release-lock release-lock.yaml --target harbor.internal/kubeclipper

  # Mirror with credentials on both sides and a single architecture
  kcctl registry sync --target harbor.internal/kubeclipper \
    --target-username robot --target-password-file /tmp/harbor.pw \
    --source-username user --source-password token --arch amd64

  # Show what would be copied without touching any registry
  kcctl registry sync --release-lock release-lock.yaml --target harbor.internal/kubeclipper --dry-run`

type ImportOptions struct {
	lockPath string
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
	cmd.Use = "import --bundle <release.tar.gz> --target <registry> [flags]"
	cmd.Short = "import an offline release bundle into a registry, updating changed tags; use registry sync for online sources"
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return fmt.Errorf("%w; use kcctl registry sync for online sources", err)
	})
	cmd.Example = "  kcctl registry import --bundle ./offline/kubeclipper-offline-vX.Y.Z.tar.gz --release-lock release-lock.yaml --target registry.internal/kubeclipper"
	cmd.Flags().StringVar(&opts.BundlePath, "bundle", "", "offline release bundle created by kcctl registry export")
	return cmd
}

func NewCmdRegistrySync(o *RegistryOptions) *cobra.Command {
	cmd, opts := newTransferCommand(o, "sync")
	cmd.Use = "sync [--manifest <release-manifest.yaml>] --target <registry> [flags]"
	cmd.Short = "synchronize a release between registries"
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
	cmd.Flags().IntVar(&opts.Jobs, "jobs", 1, "maximum concurrent copy targets (not HTTP requests)")
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "print the copy plan without contacting registries")
	return cmd, opts
}

func (opts *ImportOptions) addSourceFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&opts.ManifestPath, "manifest", "", "local release manifest file")
	cmd.Flags().StringVar(&opts.PackageRegistry, "package-registry", "", "source registry prefix overriding KCZONE and manifest locations")
	cmd.Flags().StringVar(&opts.ImageRegistry, "image-registry", "", "separate source prefix for runtime images")
	cmd.Flags().StringVar(&opts.SourceUser, "source-username", "", "source registry username (default: anonymous)")
	cmd.Flags().StringVar(&opts.SourcePassword, "source-password", "", "source registry password or token")
	cmd.Flags().StringVar(&opts.SourceFiles.Scheme, "source-scheme", "", "source registry scheme: https or http")
	cmd.Flags().StringVar(&opts.SourceFiles.CAFile, "source-ca-file", "", "PEM CA file for the source registry")
}

func (opts *ImportOptions) addMirrorFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&opts.lockPath, "release-lock", "", "Trusted local release-lock.yaml (required for locked offline releases)")
	cmd.Flags().StringVar(&opts.Target, "target", "", "target registry prefix, e.g. harbor.internal/kubeclipper. Required.")
	cmd.Flags().StringVar(&opts.ImageTarget, "image-target", "", "separate registry prefix for runtime images only")
	cmd.Flags().StringVar(&opts.Arch, "arch", "all", "architecture: amd64, arm64 or all")
	addTargetFlags(cmd, "target", "https", &opts.TargetFiles)
	addTargetFlags(cmd, "image-target", "", &opts.ImageFiles)
	utils.CheckErr(cmd.MarkFlagRequired("target"))
}

func addTargetFlags(cmd *cobra.Command, prefix, scheme string, files *deliveryregistry.FileOptions) {
	cmd.Flags().StringVar(&files.Scheme, prefix+"-scheme", scheme, "registry transport scheme: https or http")
	cmd.Flags().StringVar(&files.Username, prefix+"-username", "", "registry username or robot account")
	cmd.Flags().StringVar(&files.PasswordFile, prefix+"-password-file", "", "file containing the registry password or token")
	cmd.Flags().StringVar(&files.CAFile, prefix+"-ca-file", "", "PEM CA file used to verify the registry")
	cmd.Flags().BoolVar(&files.SkipTLSVerify, prefix+"-skip-tls-verify", false, "skip TLS verification (not recommended)")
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
		bundle, err = releasemanifest.OpenBundleWithLock(ctx, o.BundlePath, o.lockPath)
		if err != nil {
			return err
		}
		defer bundle.Close()
		manifest = bundle.Manifest
		if manifest == nil {
			return fmt.Errorf("a release bundle is required for import; the Registry bootstrap bundle is only for registry deploy")
		}
	} else {
		manifest, err = o.loadSource(ctx)
		if err != nil {
			return err
		}
	}
	if o.DryRun {
		if err = manifest.ValidateDestinations(o.Target, o.ImageTarget); err != nil {
			return err
		}
		printImportPlan(o.Out, manifest, o.Target, o.ImageTarget, o.Arch)
		return nil
	}

	targetConfig, imageConfig, err := o.resolveTargets()
	if err != nil {
		return err
	}
	sourceOptions, err := o.sourceCraneOptions(ctx, manifest)
	if err != nil {
		return err
	}

	result, err := releasemanifest.Sync(ctx, manifest, &releasemanifest.SyncOptions{
		Registry:      o.Target,
		Jobs:          o.Jobs,
		Arch:          o.Arch,
		Config:        targetConfig,
		ImageConfig:   imageConfig,
		Out:           o.Out,
		SourceOptions: sourceOptions,
		Bundle:        bundle,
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

func (o *ImportOptions) loadSource(ctx context.Context) (*releasemanifest.Manifest, error) {
	manifest, err := releasemanifest.Load(o.ManifestPath)
	if err != nil {
		return nil, err
	}
	manifest, err = manifest.WithRegistries(o.PackageRegistry, o.ImageRegistry)
	if err != nil {
		return nil, err
	}
	if err = manifest.LoadLock(ctx, o.lockPath, releasemanifest.Downloader{}, !o.DryRun && o.PackageRegistry == "" && o.ImageRegistry == "" && o.ManifestPath == ""); err != nil {
		return nil, err
	}
	return manifest, nil
}

func (o *ImportOptions) sourceCraneOptions(ctx context.Context, m *releasemanifest.Manifest) ([]crane.Option, error) {
	if o.SourceUser != "" || o.SourcePassword != "" {
		packageHost, _ := deliveryregistry.SplitPrefix(m.Registries.Package)
		imageHost, _ := deliveryregistry.SplitPrefix(m.Registries.Image)
		if packageHost != imageHost {
			return nil, fmt.Errorf("source credentials require a shared package and runtime registry host")
		}
	}
	if !o.SourceFiles.Specified() {
		return sourceRegistryOptions(ctx, o.SourceUser, o.SourcePassword)
	}
	cfg, err := o.SourceFiles.Resolve(m.Registries.Package)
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

func printImportPlan(out io.Writer, manifest *releasemanifest.Manifest, target, images, arch string) {
	for _, artifact := range manifest.Artifacts {
		if arch != "all" && !artifactSupportsArch(artifact, arch) {
			continue
		}
		fmt.Fprintf(out, "would copy %s -> %s\n", artifact.Source, artifact.Destination(target, images))
	}
}

func artifactSupportsArch(artifact releasemanifest.Artifact, arch string) bool {
	if len(artifact.Platforms) == 0 {
		return true
	}
	for _, platform := range artifact.Platforms {
		if platform == "linux/"+arch {
			return true
		}
	}
	return false
}
