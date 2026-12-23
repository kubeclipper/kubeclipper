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

package registry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"text/template"
	"time"

	containerv1 "github.com/google/go-containerregistry/pkg/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/pkg/cli/registry/client"

	pkgerr "github.com/pkg/errors"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/kubeclipper/kubeclipper/pkg/cli/printer"

	"github.com/spf13/cobra"

	"github.com/kubeclipper/kubeclipper/pkg/cli/sudo"
	"github.com/kubeclipper/kubeclipper/pkg/utils/httputil"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/config"
	"github.com/kubeclipper/kubeclipper/pkg/cli/logger"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	deliverybootstrap "github.com/kubeclipper/kubeclipper/pkg/delivery/bootstrap"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/packageimage"
	deliveryregistry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/source"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

const (
	longDescription = `Manage a registry service and its images, or transfer KubeClipper releases.
Use kcctl create registry to register an existing image registry with the platform.`
	registryExample = `  # Deploy a registry on a remote host
  kcctl registry deploy --node 192.168.10.10 --ssh-key-file ~/.ssh/id_ed25519

  # Preview a release sync
  kcctl registry sync --target registry.example.com/kubeclipper --dry-run`
	deployLongDescription = `Deploy the registry service over SSH from an online package or an offline bootstrap archive.`
	deployExample         = `  kcctl registry deploy --node 192.168.10.10 --ssh-key-file ~/.ssh/id_ed25519
  kcctl registry deploy --node 192.168.10.10 --bundle ./offline/registry-3.1.1.tar.gz`
	cleanLongDescription = `Remove the registry service and its data from the selected host.`
	cleanExample         = `  # Remove the current registry using saved SSH settings
  kcctl registry clean

  # Select a registry host explicitly
  kcctl registry clean --node 192.168.10.10`
	listLongDescription = `List repositories in the selected registry or list the tags for one image.`
	listExample         = `  # List repositories in the current registry
  kcctl registry list

  # List the first ten tags of an image
  kcctl registry list --type image --name etcd --number 10`
	deleteLongDescription = `Delete an image from the selected registry by repository name and tag.`
	deleteExample         = `  kcctl registry delete --name etcd --tag 3.5.1-0`
)

type RegistryOptions struct {
	options.IOStreams
	PrintFlags *printer.PrintFlags
	SSHConfig  *sshutils.SSH

	Node string

	PackageRegistry      string
	PackageRegistryFiles deliveryregistry.FileOptions
	BundlePath           string
	Arch                 string

	DataRoot     string
	RegistryPort int

	Type   string
	Name   string
	Tag    string
	Number int

	// tracks which flags were explicitly set by the user
	nodeChanged bool
	portChanged bool
}

var (
	allowType = sets.NewString("image", "repository")
)

func NewRegistryOptions(streams options.IOStreams) *RegistryOptions {
	return &RegistryOptions{
		IOStreams:    streams,
		PrintFlags:   printer.NewPrintFlags(),
		SSHConfig:    sshutils.NewSSH(),
		DataRoot:     "/var/lib/registry",
		RegistryPort: 5000,
		Type:         "repository",
	}
}

func NewCmdRegistry(streams options.IOStreams) *cobra.Command {
	o := NewRegistryOptions(streams)
	cmd := &cobra.Command{
		Use:                   "registry",
		DisableFlagsInUseLine: true,
		Short:                 "Manage registries, images and offline bundles",
		Long:                  longDescription,
		Example:               registryExample,
		Args:                  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}

	cmd.AddCommand(NewCmdRegistryDeploy(o))
	cmd.AddCommand(NewCmdRegistryClean(o))
	cmd.AddCommand(NewCmdRegistryExport(o))
	cmd.AddCommand(NewCmdRegistryList(o))
	cmd.AddCommand(NewCmdRegistryDelete(o))
	cmd.AddCommand(NewCmdRegistryImport(o))
	cmd.AddCommand(NewCmdRegistrySync(o))
	cmd.AddCommand(NewCmdRegistryVerify(o))

	return cmd
}

func NewCmdRegistryDeploy(o *RegistryOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:                   "deploy --node HOST [flags]",
		DisableFlagsInUseLine: true,
		Short:                 "Deploy a registry",
		Long:                  deployLongDescription,
		Example:               deployExample,
		Args:                  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o.trackChangedFlags(cmd)
			if err := o.Complete(cmd); err != nil {
				return err
			}
			if err := o.ValidateArgsDeploy(); err != nil {
				return err
			}
			if err := sudo.PreCheckError("sudo", o.SSHConfig, o.IOStreams, []string{o.Node}); err != nil {
				return err
			}
			return o.Install()
		},
	}

	options.AddFlagsToSSH(o.SSHConfig, cmd.Flags())
	cmd.Flags().StringVar(&o.Node, "node", o.Node, "Host on which to install the registry")
	cmd.Flags().StringVar(&o.PackageRegistry, "package-registry", "", "Package registry prefix overriding KCZONE")
	cmd.Flags().StringVar(&o.BundlePath, "bundle", "", "Path to the registry bootstrap archive from kcctl registry export")
	cmd.Flags().StringVar(&o.Arch, "arch", "", "Host architecture (amd64 or arm64), detected over SSH if omitted")
	cmd.Flags().StringVar(&o.PackageRegistryFiles.Scheme, "package-registry-scheme", "", "Package registry protocol (https or http)")
	cmd.Flags().StringVar(&o.PackageRegistryFiles.Username, "package-registry-username", "", "Package registry username")
	cmd.Flags().StringVar(&o.PackageRegistryFiles.PasswordFile, "package-registry-password-file", "",
		"File containing the package registry password or token")
	cmd.Flags().StringVar(&o.PackageRegistryFiles.CAFile, "package-registry-ca-file", "", "PEM CA file for the package registry")
	cmd.Flags().StringVar(&o.DataRoot, "data-root", o.DataRoot, "Absolute path for registry data")
	cmd.Flags().IntVar(&o.RegistryPort, "registry-port", o.RegistryPort, "Registry port")

	utils.CheckErr(cmd.MarkFlagRequired("node"))
	return cmd
}

func NewCmdRegistryClean(o *RegistryOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:                   "clean [flags]",
		DisableFlagsInUseLine: true,
		Short:                 "Uninstall a registry",
		Long:                  cleanLongDescription,
		Example:               cleanExample,
		Args:                  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o.trackChangedFlags(cmd)
			if err := o.Complete(cmd); err != nil {
				return err
			}
			if err := o.ValidateArgs(); err != nil {
				return err
			}
			if err := sudo.PreCheckError("sudo", o.SSHConfig, o.IOStreams, []string{o.Node}); err != nil {
				return err
			}
			return o.Uninstall()
		},
	}

	options.AddFlagsToSSH(o.SSHConfig, cmd.Flags())
	cmd.Flags().StringVar(&o.Node, "node", o.Node, "Registry host (defaults to the saved registry)")
	return cmd
}

func NewCmdRegistryList(o *RegistryOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:                   "list [flags]",
		DisableFlagsInUseLine: true,
		Short:                 "List repositories or image tags",
		Long:                  listLongDescription,
		Example:               listExample,
		Args:                  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := o.PrintFlags.Validate(); err != nil {
				return err
			}
			o.trackChangedFlags(cmd)
			if err := o.Complete(cmd); err != nil {
				return err
			}
			if err := o.ValidateArgsList(); err != nil {
				return err
			}
			if err := o.healthz(); err != nil {
				return err
			}
			return o.List()
		},
	}
	o.PrintFlags.AddFlags(cmd)

	cmd.Flags().StringVar(&o.Node, "node", o.Node, "Registry host (defaults to the saved registry)")
	cmd.Flags().IntVar(&o.RegistryPort, "registry-port", o.RegistryPort, "Registry port")

	cmd.Flags().StringVar(&o.Type, "type", o.Type, "List repositories (repository) or tags for --name (image)")
	cmd.Flags().StringVar(&o.Name, "name", o.Name, "Repository name, e.g. library/nginx")
	cmd.Flags().IntVar(&o.Number, "number", o.Number, "Maximum entries to print (0 for all)")

	utils.CheckErr(cmd.RegisterFlagCompletionFunc("type", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return allowType.List(), cobra.ShellCompDirectiveNoFileComp
	}))
	utils.CheckErr(cmd.RegisterFlagCompletionFunc("name", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return o.listRepos(toComplete), cobra.ShellCompDirectiveNoFileComp
	}))

	return cmd
}

func NewCmdRegistryDelete(o *RegistryOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:                   "delete --name NAME --tag TAG [flags]",
		DisableFlagsInUseLine: true,
		Short:                 "Delete an image tag",
		Long:                  deleteLongDescription,
		Example:               deleteExample,
		Args:                  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o.trackChangedFlags(cmd)
			if err := o.Complete(cmd); err != nil {
				return err
			}
			if err := o.ValidateArgsDelete(cmd); err != nil {
				return err
			}
			if err := o.healthz(); err != nil {
				return err
			}
			return o.Delete()
		},
	}

	cmd.Flags().IntVar(&o.RegistryPort, "registry-port", o.RegistryPort, "Registry port")
	cmd.Flags().StringVar(&o.Node, "node", o.Node, "Registry host (defaults to the saved registry)")
	cmd.Flags().StringVar(&o.Name, "name", o.Name, "Repository name, e.g. library/nginx")
	cmd.Flags().StringVar(&o.Tag, "tag", o.Tag, "Tag of the image to delete")

	utils.CheckErr(cmd.RegisterFlagCompletionFunc("name", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return o.listRepos(toComplete), cobra.ShellCompDirectiveNoFileComp
	}))
	utils.CheckErr(cmd.RegisterFlagCompletionFunc("tag", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return o.listTags(toComplete), cobra.ShellCompDirectiveNoFileComp
	}))

	utils.CheckErr(cmd.MarkFlagRequired("name"))
	utils.CheckErr(cmd.MarkFlagRequired("tag"))
	return cmd
}

// trackChangedFlags records which flags were explicitly set by the user.
func (o *RegistryOptions) trackChangedFlags(cmd *cobra.Command) {
	o.nodeChanged = cmd.Flags().Changed("node")
	o.portChanged = cmd.Flags().Changed("registry-port")
}

// Complete loads registry config and fills in unset options from the matching registry entry.
// When --node is specified, it looks up that node's entry; otherwise uses the current entry.
func (o *RegistryOptions) Complete(cmd *cobra.Command) error {
	cfg, err := LoadRegistryConfig()
	if err != nil {
		return fmt.Errorf("load registry config: %w", err)
	}
	var entry *RegistryEntry
	if o.nodeChanged && o.Node != "" {
		entry = findRegistry(cfg, o.Node)
	} else {
		entry = GetCurrentRegistry(cfg)
	}
	if entry != nil {
		if !o.nodeChanged {
			o.Node = entry.Node
		}
		if !o.portChanged && entry.Port != 0 {
			o.RegistryPort = entry.Port
		}
	}
	if cmd != nil && o.Node != "" && (cmd.Name() == "deploy" || cmd.Name() == "clean") {
		flags := options.SSHFlagsFrom(o.SSHConfig, cmd.Flags())
		targets, err := flags.Targets([]string{o.Node}, nil, false)
		if err != nil {
			return err
		}
		o.SSHConfig = targets[o.Node]
	}
	return nil
}

func (o *RegistryOptions) ValidateArgs() error {
	if o.Node == "" {
		return fmt.Errorf("--node must be specified, or run 'kcctl registry deploy' first to save registry config")
	}
	return o.SSHConfig.ValidateTarget(o.Node)
}

func (o *RegistryOptions) ValidateArgsDeploy() error {
	if o.Node == "" {
		return fmt.Errorf("--node must be specified")
	}
	if err := o.SSHConfig.ValidateTarget(o.Node); err != nil {
		return err
	}
	if utils.ValidateRemoveDir("registry data", o.DataRoot) != nil || !utils.SafePackagePath(o.DataRoot) {
		return fmt.Errorf("invalid registry data directory %q", o.DataRoot)
	}
	if o.Arch != "" && o.Arch != releasemanifest.ArchAMD64 && o.Arch != releasemanifest.ArchARM64 {
		return fmt.Errorf("--arch must be amd64 or arm64")
	}
	if o.BundlePath != "" && (o.PackageRegistry != "" || o.PackageRegistryFiles.Specified()) {
		return fmt.Errorf("--bundle and package registry options are mutually exclusive")
	}
	return nil
}

func (o *RegistryOptions) ValidateArgsList() error {
	if o.Node == "" {
		return fmt.Errorf("--node must be specified, or run 'kcctl registry deploy' first to save registry config")
	}
	if o.Number < 0 {
		return fmt.Errorf("--number must be non-negative")
	}
	if o.Type != "image" && o.Type != "repository" {
		return fmt.Errorf("--type must be one of image,repository")
	}
	if o.Type == "image" && o.Name == "" {
		return fmt.Errorf("when type=image,--name is required")
	}
	return nil
}

func (o *RegistryOptions) ValidateArgsDelete(cmd *cobra.Command) error {
	if o.Node == "" {
		return fmt.Errorf("--node must be specified, or run 'kcctl registry deploy' first to save registry config")
	}
	if o.Name == "" {
		return utils.UsageErrorf(cmd, "image name must be specified")
	}
	if o.Tag == "" {
		return utils.UsageErrorf(cmd, "image tag must be specified")
	}
	return nil
}

func (o *RegistryOptions) deployRegistry() error {
	data, err := o.GetKcRegistryConfigTemplateContent()
	if err != nil {
		return pkgerr.WithMessage(err, "render kc registry config failed")
	}
	if installErr := sshutils.InstallConfig(o.SSHConfig, o.Node,
		"/etc/kubeclipper-registry/kubeclipper-registry.yaml", data); installErr != nil {
		return installErr
	}
	if serviceErr := utils.PrepareService(o.SSHConfig, o.Node, "kc-registry", config.KcRegistryService, true); serviceErr != nil {
		return serviceErr
	}

	// check registry health
	err = wait.PollImmediate(time.Second, time.Second*15, func() (done bool, err error) {
		ok := o.healthz() == nil
		if ok {
			logger.Info("registry is health.")
		} else {
			logger.V(2).Info("waiting for registry health.")
		}
		return ok, nil
	})
	if err != nil {
		return fmt.Errorf("registry %s is not ready: %w", o.registry(), err)
	}
	return nil
}

func (o *RegistryOptions) GetKcRegistryConfigTemplateContent() (string, error) {
	tmpl, err := template.New("text").Parse(config.KcRegistryConfigTmpl)
	if err != nil {
		return "", fmt.Errorf("template parse failed: %s", err.Error())
	}

	var data = make(map[string]any)
	data["RegistryPort"] = o.RegistryPort
	data["DataRoot"] = o.DataRoot
	var buffer bytes.Buffer
	if err = tmpl.Execute(&buffer, data); err != nil {
		return "", fmt.Errorf("template execute failed: %s", err.Error())
	}
	return buffer.String(), nil
}

func (o *RegistryOptions) Install() error {
	start := time.Now()
	defer func() { logger.Infof("Registry deployment took %s", time.Since(start).Round(time.Millisecond)) }()
	listeners, err := utils.Listeners(context.Background(), o.SSHConfig, o.Node)
	if err != nil {
		return err
	}
	if utils.ParseListeners(listeners)[o.RegistryPort] {
		return fmt.Errorf("registry port %d on %s is in use", o.RegistryPort, o.Node)
	}

	for _, existing := range []string{"/etc/kubeclipper-registry/kubeclipper-registry.yaml", "/usr/lib/systemd/system/kc-registry.service",
		filepath.Join(o.DataRoot, "docker", "registry")} {
		if checkErr := sshutils.DefaultWalk(sshutils.SSHCmdWithSudo(o.SSHConfig, o.Node, "test ! -e "+existing)); checkErr != nil {
			return fmt.Errorf("cannot confirm that %s is absent on %s, refusing to install registry: %w", existing, o.Node, checkErr)
		}
	}
	if err := o.installRegistryBinary(); err != nil {
		return fmt.Errorf("install registry binary error: %s", err.Error())
	}

	if err := o.deployRegistry(); err != nil {
		return fmt.Errorf("deploy registry error: %s", err.Error())
	}

	// save registry config
	if err := o.saveRegistryConfigAfterDeploy(); err != nil {
		return fmt.Errorf("registry installed but saving local settings failed: %w", err)
	}

	_, err = fmt.Fprintf(o.Out, "Registry deployed at %s\nList repositories with kcctl registry list\n", o.registry())
	return err
}

func (o *RegistryOptions) saveRegistryConfigAfterDeploy() error {
	cfg, err := LoadRegistryConfig()
	if err != nil {
		return err
	}
	if err := options.SaveSSH([]string{o.Node}, map[string]*sshutils.SSH{o.Node: o.SSHConfig}); err != nil {
		return err
	}
	AddOrUpdateRegistry(cfg, RegistryEntry{Node: o.Node, Port: o.RegistryPort})
	return SaveRegistryConfig(cfg)
}

func (o *RegistryOptions) Uninstall() error {
	if err := o.cleanRegistry(sshutils.SSHCmdWithSudo); err != nil {
		return err
	}
	if err := o.removeRegistryConfigAfterClean(); err != nil {
		return fmt.Errorf("registry removed, but updating local registry config failed: %w", err)
	}
	logger.Info("registry uninstall successfully")
	return nil
}

func (o *RegistryOptions) removeRegistryConfigAfterClean() error {
	cfg, err := LoadRegistryConfig()
	if err != nil {
		return err
	}
	RemoveRegistry(cfg, o.Node)
	return SaveRegistryConfig(cfg)
}

func (o *RegistryOptions) cleanRegistry(run sshutils.SSHRunCmd) error {
	// Resolve the actual data directory before stopping the service or deleting files.
	c, err := o.readConfig(run)
	if err != nil {
		return fmt.Errorf("read registry configuration: %w", err)
	}
	root := c.Storage.Filesystem.Rootdirectory
	if err := utils.ValidateRemoveDir("registry data", root); err != nil {
		return err
	}
	for _, cmd := range []string{
		"sh -c " + sshutils.ShellArg(utils.StopAndDisableUnit) + " sh kc-registry.service /usr/lib/systemd/system/kc-registry.service",
		"rm -rf -- " + sshutils.ShellArg(root),
		"rm -f /usr/lib/systemd/system/kc-registry.service /usr/local/bin/registry",
		"systemctl daemon-reload",
		"rm -rf /etc/kubeclipper-registry",
	} {
		if _, err := run(o.SSHConfig, o.Node, cmd); err != nil {
			return err
		}
	}
	return nil
}

type Configuration struct {
	// Version is the version which defines the format of the rest of the configuration
	Version string `yaml:"version"`

	// Storage is the configuration for the registry's storage driver
	Storage struct {
		Filesystem struct {
			Rootdirectory string `yaml:"rootdirectory"`
		} `yaml:"filesystem"`
	} `yaml:"storage"`
}

func (o *RegistryOptions) readConfig(run sshutils.SSHRunCmd) (Configuration, error) {
	var c Configuration
	ret, err := run(o.SSHConfig, o.Node, "cat /etc/kubeclipper-registry/kubeclipper-registry.yaml")
	if err != nil {
		return c, err
	}
	if err = ret.Error(); err != nil {
		return c, err
	}

	if err = yaml.Unmarshal([]byte(ret.Stdout), &c); err != nil {
		return c, err
	}
	return c, nil
}

func (o *RegistryOptions) List() error {
	var err error
	switch o.Type {
	case "image":
		err = o.listImages()
	case "repository":
		err = o.listRepositories()
	}
	return err
}

func (o *RegistryOptions) Delete() error {
	if o.Tag == "" {
		return errors.New("missing required arguments: 'tag'")
	}
	return client.Delete(o.registry(), o.Name, o.Tag)
}

func (o *RegistryOptions) listRepositories() error {
	catalog, err := client.Catalog(o.registry())
	if err != nil {
		return err
	}
	if o.Number > 0 && o.Number < len(catalog) {
		catalog = catalog[:o.Number]
	}
	repository := &Repositories{
		Repositories: catalog,
	}
	return o.PrintFlags.Print(repository, o.IOStreams.Out)
}

// healthz check is the node or port ok
func (o *RegistryOptions) healthz() error {
	url := fmt.Sprintf("http://%s:%d/v2/", o.Node, o.RegistryPort)
	_, code, err := httputil.CommonRequest(url, http.MethodGet, nil, nil, nil)
	if err != nil {
		return fmt.Errorf("registry health check %s failed (check --registry-port): %w", url, err)
	}
	if code != http.StatusOK {
		return fmt.Errorf("registry health check %s returned HTTP %d", url, code)
	}
	return nil
}

func (o *RegistryOptions) listImages() error {
	tags, err := client.ListTags(o.registry(), o.Name)
	if err != nil {
		return err
	}
	if o.Number > 0 && o.Number < len(tags) {
		tags = tags[:o.Number]
	}
	image := &Image{
		Name: o.Name,
		Tags: tags,
	}
	return o.PrintFlags.Print(image, o.IOStreams.Out)
}

func (o *RegistryOptions) installRegistryBinary() error {
	binaryPath, cleanup, err := o.obtainRegistryBinary()
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil {
		return err
	}

	logger.V(3).Info("send registry binary file")
	chmod := "chmod 0755 /usr/local/bin/registry"
	if err = utils.SendPackage(o.SSHConfig, binaryPath, []string{o.Node}, "/usr/local/bin", nil, &chmod); err != nil {
		return err
	}
	logger.Info("registry binary installed successfully")
	return nil
}

func (o *RegistryOptions) registry() string {
	return fmt.Sprintf("%s:%v", o.Node, o.RegistryPort)
}

func (o *RegistryOptions) obtainRegistryBinary() (string, func(), error) {
	if o.Arch == "" {
		result, err := sshutils.SSHCmd(o.SSHConfig, o.Node, "uname -m")
		if err != nil {
			return "", nil, err
		}
		if err := result.Error(); err != nil {
			return "", nil, err
		}
		switch strings.TrimSpace(result.Stdout) {
		case "x86_64":
			o.Arch = releasemanifest.ArchAMD64
		case "aarch64", "arm64":
			o.Arch = releasemanifest.ArchARM64
		default:
			return "", nil, fmt.Errorf("unsupported Registry target architecture %q", result.Stdout)
		}
	}
	ctx := context.Background()
	if o.BundlePath != "" {
		bundle, err := releasemanifest.OpenBundle(ctx, o.BundlePath)
		if err != nil {
			return "", nil, err
		}
		defer bundle.Close()
		image, err := bundle.RegistryImage(o.Arch)
		if err != nil {
			return "", nil, err
		}
		return extractRegistryPackageBinary(image, o.Arch)
	}
	registry, err := source.Registry(o.PackageRegistry)
	if err != nil {
		return "", nil, err
	}
	var cfg *deliveryregistry.Config
	if o.PackageRegistryFiles.Specified() {
		cfg, err = o.PackageRegistryFiles.Resolve(registry)
	} else {
		cfg, err = deliveryregistry.Resolve(registry)
	}
	if err != nil {
		return "", nil, err
	}
	return deliverybootstrap.FetchRegistryBinary(ctx, registry, o.Arch, cfg)
}

func extractRegistryPackageBinary(image containerv1.Image, arch string) (binary string, cleanup func(), err error) {
	manifest, err := packageimage.Read(image)
	if err != nil {
		return "", nil, err
	}
	if manifest.Kind != "bootstrap" || manifest.Name != "registry" ||
		manifest.Platform.OS != "linux" || manifest.Platform.Arch != arch {
		return "", nil, fmt.Errorf("expected bootstrap/registry package for linux/%s", arch)
	}
	expected := ""
	for _, content := range manifest.Contents {
		if content.Name == "registry" && content.File == "registry" {
			expected = content.Digest
		}
	}
	if expected == "" {
		return "", nil, fmt.Errorf("registry package has no registry binary digest")
	}
	layer, ok := manifest.Layers["registry"]
	if !ok {
		return "", nil, fmt.Errorf("registry binary must be a local package layer")
	}
	payload, err := image.LayerByDigest(layer.Digest)
	if err != nil {
		return "", nil, err
	}
	body, err := payload.Compressed()
	if err != nil {
		return "", nil, err
	}
	defer body.Close()
	dir, err := os.MkdirTemp("", "kc-registry-*")
	if err != nil {
		return "", nil, err
	}
	// SendPackage preserves the basename when copying into /usr/local/bin.
	path := filepath.Join(dir, "registry")
	cleanup = func() { _ = os.RemoveAll(dir) }
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		cleanup()
		return "", nil, err
	}
	hash := sha256.New()
	err = layer.Extract(body, "registry", io.MultiWriter(file, hash), 512<<20)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		cleanup()
		return "", nil, err
	}
	if fmt.Sprintf("sha256:%x", hash.Sum(nil)) != expected {
		cleanup()
		return "", nil, fmt.Errorf("registry binary digest mismatch")
	}
	return path, cleanup, nil
}

func (o *RegistryOptions) listTags(toComplete string) []string {
	if o.Name == "" {
		return nil
	}
	tags, err := client.ListTags(o.registry(), o.Name)
	if err != nil {
		logger.V(2).Warnf("list tags error: %s", err.Error())
	}
	set := sets.NewString()
	for _, v := range tags {
		if strings.HasPrefix(v, toComplete) {
			set.Insert(v)
		}
	}
	return set.List()
}

func (o *RegistryOptions) listRepos(toComplete string) []string {
	repositories, err := client.Catalog(o.registry())
	if err != nil {
		logger.V(2).Warnf("list repositories error: %s", err.Error())
		return nil
	}
	set := sets.NewString()
	for _, value := range repositories {
		if strings.HasPrefix(value, toComplete) {
			set.Insert(value)
		}
	}
	return set.List()
}
