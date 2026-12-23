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

package resource

import (
	"context"
	"fmt"
	"strings"

	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	deliveryindexer "github.com/kubeclipper/kubeclipper/pkg/delivery/indexer"

	"github.com/kubeclipper/kubeclipper/pkg/scheme"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/printer"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

const (
	longDescription = `Discover installation packages from package-* repositories in an OCI registry.`
	resourceExample = `  # List installation resource packages
  kcctl resource list --registry registry.local:5000

  # Inspect a specific installation resource package
  kcctl resource inspect --name containerd --version 2.1.0 --registry registry.local:5000

  # Force refresh registry-derived inventory
  kcctl resource refresh --registry registry.local:5000`
	listLongDescription = `List available installation packages. Combine filters to narrow the results.`
	resourceListExample = `  kcctl resource list --registry registry.example.com/kubeclipper
  kcctl resource list --registry registry.example.com/kubeclipper --arch amd64 -o yaml`
	inspectLongDescription = `Show the registry location, digest and platform for a package version.`
	resourceInspectExample = `  kcctl resource inspect --registry registry.example.com/kubeclipper --name containerd --version 2.1.0`
	refreshLongDescription = `Rescan the registry and report the number of installation packages found.`
	resourceRefreshExample = `  kcctl resource refresh --registry registry.example.com/kubeclipper`
)

type ResourceOptions struct {
	options.IOStreams
	PrintFlags   *printer.PrintFlags
	deployConfig *options.DeployConfig
	indexer      RegistryPackageInventoryIndexer

	List    string
	Inspect string

	Type    string
	Name    string
	Version string
	Arch    string

	Registry string

	Refresh bool
}

type RegistryPackageInventoryIndexer interface {
	Index(ctx context.Context, registry string) (*deliveryapis.PackageInventory, error)
}

type RefreshingRegistryPackageInventoryIndexer interface {
	RegistryPackageInventoryIndexer
	Refresh(ctx context.Context, registry string) (*deliveryapis.PackageInventory, error)
}

func NewResourceOptions(streams options.IOStreams) *ResourceOptions {
	return &ResourceOptions{
		IOStreams:    streams,
		PrintFlags:   printer.NewPrintFlags(),
		deployConfig: options.NewDeployOptions(),
		Arch:         "",
		indexer:      deliveryindexer.NewRegistryPackageInventoryIndexer(nil),
	}
}

func NewCmdResource(streams options.IOStreams) *cobra.Command {
	o := NewResourceOptions(streams)
	cmd := &cobra.Command{
		Use:                   "resource",
		DisableFlagsInUseLine: true,
		Short:                 "List, inspect or refresh OCI installation packages",
		Long:                  longDescription,
		Example:               resourceExample,
		Args:                  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}

	cmd.AddCommand(NewCmdResourceList(o))
	cmd.AddCommand(NewCmdResourceInspect(o))
	cmd.AddCommand(NewCmdResourceRefresh(o))

	return cmd
}

func NewCmdResourceList(o *ResourceOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:                   "list --registry REGISTRY [flags]",
		DisableFlagsInUseLine: true,
		Short:                 "List installation packages",
		Long:                  listLongDescription,
		Example:               resourceListExample,
		Args:                  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := o.PrintFlags.Validate(); err != nil {
				return err
			}
			if err := o.ValidateArgsList(cmd); err != nil {
				return err
			}
			return o.ResourceList()
		},
	}

	o.PrintFlags.AddFlags(cmd)
	cmd.Flags().StringVar(&o.Type, "type", o.Type, "Package type")
	cmd.Flags().StringVar(&o.Name, "name", o.Name, "Package name, e.g. containerd")
	cmd.Flags().StringVar(&o.Version, "version", o.Version, "Package version")
	cmd.Flags().StringVar(&o.Arch, "arch", o.Arch, "Package architecture, e.g. amd64 or arm64")
	cmd.Flags().StringVar(&o.Registry, "registry", o.Registry, "OCI registry hosting the packages, e.g. registry.example.com/kubeclipper")
	cmd.Flags().BoolVar(&o.Refresh, "refresh", o.Refresh, "Rescan the registry before querying packages")

	utils.CheckErr(cmd.RegisterFlagCompletionFunc("type", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return o.listType(toComplete), cobra.ShellCompDirectiveNoFileComp
	}))
	utils.CheckErr(cmd.RegisterFlagCompletionFunc("name", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return o.listName(toComplete), cobra.ShellCompDirectiveNoFileComp
	}))
	utils.CheckErr(cmd.RegisterFlagCompletionFunc("version", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return o.listVersion(toComplete), cobra.ShellCompDirectiveNoFileComp
	}))
	utils.CheckErr(cmd.RegisterFlagCompletionFunc("arch", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return o.listArch(toComplete), cobra.ShellCompDirectiveNoFileComp
	}))

	return cmd
}

func NewCmdResourceInspect(o *ResourceOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:                   "inspect --registry REGISTRY --name NAME --version VERSION [flags]",
		DisableFlagsInUseLine: true,
		Short:                 "Show package details",
		Long:                  inspectLongDescription,
		Example:               resourceInspectExample,
		Args:                  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := o.PrintFlags.Validate(); err != nil {
				return err
			}
			if err := o.ValidateArgsInspect(cmd); err != nil {
				return err
			}
			return o.ResourceInspect()
		},
	}

	o.PrintFlags.AddFlags(cmd)
	cmd.Flags().StringVar(&o.Type, "type", o.Type, "Package type")
	cmd.Flags().StringVar(&o.Name, "name", o.Name, "Package name, e.g. containerd")
	cmd.Flags().StringVar(&o.Version, "version", o.Version, "Package version")
	cmd.Flags().StringVar(&o.Arch, "arch", o.Arch, "Package architecture, e.g. amd64 or arm64")
	cmd.Flags().StringVar(&o.Registry, "registry", o.Registry, "OCI registry hosting the packages, e.g. registry.example.com/kubeclipper")
	cmd.Flags().BoolVar(&o.Refresh, "refresh", o.Refresh, "Rescan the registry before querying packages")

	utils.CheckErr(cmd.MarkFlagRequired("name"))
	utils.CheckErr(cmd.MarkFlagRequired("version"))
	return cmd
}

func NewCmdResourceRefresh(o *ResourceOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:                   "refresh --registry REGISTRY [flags]",
		DisableFlagsInUseLine: true,
		Short:                 "Refresh the package inventory",
		Long:                  refreshLongDescription,
		Example:               resourceRefreshExample,
		Args:                  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := o.ValidateArgsRefresh(cmd); err != nil {
				return err
			}
			return o.ResourceRefresh()
		},
	}

	cmd.Flags().StringVar(&o.Registry, "registry", o.Registry, "OCI registry hosting the packages, e.g. registry.example.com/kubeclipper")
	return cmd
}

func (o *ResourceOptions) ValidateArgs(cmd *cobra.Command) error {
	if o.Registry == "" {
		return utils.UsageErrorf(cmd, "--registry must be specified")
	}
	return nil
}

func (o *ResourceOptions) ValidateArgsList(cmd *cobra.Command) error {
	return o.ValidateArgs(cmd)
}

func (o *ResourceOptions) ValidateArgsInspect(cmd *cobra.Command) error {
	if o.Name == "" {
		return utils.UsageErrorf(cmd, "the name of resource must be specified")
	}
	if o.Version == "" {
		return utils.UsageErrorf(cmd, "the version of resource must be specified")
	}
	return o.ValidateArgs(cmd)
}

func (o *ResourceOptions) ValidateArgsRefresh(cmd *cobra.Command) error {
	return o.ValidateArgs(cmd)
}

func (o *ResourceOptions) ResourceList() error {
	return o.ResourceListFromRegistry()
}

func (o *ResourceOptions) ResourceListFromRegistry() error {
	inventory, err := o.loadRegistryInventory(context.Background())
	if err != nil {
		return err
	}
	metas := o.ComponentMetasFromInventory(o.Registry, inventory)
	metas.Addons = o.filterMetaResources(metas.Addons)
	metas.TotalCount = len(metas.Addons)
	return o.PrintFlags.Print(metas, o.Out)
}

func (o *ResourceOptions) ComponentMetasFromInventory(node string, inventory *deliveryapis.PackageInventory) *kc.ComponentMetas {
	metas := &kc.ComponentMetas{Node: node}
	for _, pkg := range inventory.Spec.Packages {
		if pkg.Transport.Type != deliveryapis.TransportOCI {
			continue
		}
		if pkg.Kind == "" || pkg.Name == "" || pkg.Version == "" || pkg.Arch == "" {
			continue
		}
		metas.PackageMetadata.Addons = append(metas.PackageMetadata.Addons, scheme.MetaResource{
			Type:    pkg.Kind,
			Name:    pkg.Name,
			Version: pkg.Version,
			Arch:    pkg.Arch,
		})
	}
	return metas
}

func (o *ResourceOptions) ResourceInspect() error {
	inventory, err := o.loadRegistryInventory(context.Background())
	if err != nil {
		return err
	}
	entries := o.matchInventoryPackages(inventory)
	if len(entries) == 0 {
		return fmt.Errorf("resource %s-%s not found in registry inventory", o.Name, o.Version)
	}
	return o.PrintFlags.Print(resourceInspectPrinter{entries: entries}, o.Out)
}

func (o *ResourceOptions) ResourceRefresh() error {
	inventory, err := o.refreshRegistryInventory(context.Background())
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(o.Out, "refreshed %d OCI packages from %s\n", len(inventory.Spec.Packages), o.Registry)
	return err
}

func (o *ResourceOptions) listType(toComplete string) []string {
	set := sets.NewString()
	resources, err := o.resourceList()
	if err != nil {
		return set.List()
	}
	for _, v := range resources {
		if strings.HasPrefix(v.Type, toComplete) {
			set.Insert(v.Type)
		}
	}
	return set.List()
}

func (o *ResourceOptions) listName(toComplete string) []string {
	set := sets.NewString()
	resources, err := o.resourceList()
	if err != nil {
		return set.List()
	}
	for _, v := range resources {
		if strings.HasPrefix(v.Name, toComplete) {
			set.Insert(v.Name)
		}
	}
	return set.List()
}

func (o *ResourceOptions) listVersion(toComplete string) []string {
	set := sets.NewString()
	resources, err := o.resourceList()
	if err != nil {
		return set.List()
	}
	for _, v := range resources {
		if strings.HasPrefix(v.Version, toComplete) {
			set.Insert(v.Version)
		}
	}
	return set.List()
}

func (o *ResourceOptions) listArch(toComplete string) []string {
	set := sets.NewString()
	resources, err := o.resourceList()
	if err != nil {
		return set.List()
	}
	for _, v := range resources {
		if strings.HasPrefix(v.Arch, toComplete) {
			set.Insert(v.Arch)
		}
	}
	return set.List()
}

func (o *ResourceOptions) resourceList() ([]scheme.MetaResource, error) {
	resources, err := o.registryResourceList()
	if err != nil {
		return nil, err
	}
	return o.filterMetaResources(resources), nil
}

func (o *ResourceOptions) registryResourceList() ([]scheme.MetaResource, error) {
	if o.Registry == "" {
		return nil, nil
	}
	inventory, err := o.loadRegistryInventory(context.Background())
	if err != nil {
		return nil, err
	}
	metas := o.ComponentMetasFromInventory(o.Registry, inventory)
	return metas.PackageMetadata.Addons, nil
}

func (o *ResourceOptions) filterMetaResources(resources []scheme.MetaResource) []scheme.MetaResource {
	list := make([]scheme.MetaResource, 0, len(resources))
	for _, v := range resources {
		if o.Type != "" && v.Type != o.Type {
			continue
		}
		if o.Name != "" && v.Name != o.Name {
			continue
		}
		if o.Version != "" && v.Version != o.Version {
			continue
		}
		if o.Arch != "" && v.Arch != o.Arch {
			continue
		}
		list = append(list, v)
	}
	return list
}

func (o *ResourceOptions) matchInventoryPackages(inventory *deliveryapis.PackageInventory) []deliveryapis.PackageEntry {
	if inventory == nil {
		return nil
	}
	entries := make([]deliveryapis.PackageEntry, 0, len(inventory.Spec.Packages))
	for _, pkg := range inventory.Spec.Packages {
		if pkg.Transport.Type != deliveryapis.TransportOCI {
			continue
		}
		if o.Type != "" && pkg.Kind != o.Type {
			continue
		}
		if o.Name != "" && pkg.Name != o.Name {
			continue
		}
		if o.Version != "" && pkg.Version != o.Version {
			continue
		}
		if o.Arch != "" && pkg.Arch != o.Arch {
			continue
		}
		entries = append(entries, pkg)
	}
	return entries
}

func (o *ResourceOptions) loadRegistryInventory(ctx context.Context) (*deliveryapis.PackageInventory, error) {
	indexer := o.indexer
	if indexer == nil {
		indexer = deliveryindexer.NewRegistryPackageInventoryIndexer(nil)
	}
	if o.Refresh {
		return o.refreshRegistryInventory(ctx)
	}
	return indexer.Index(ctx, o.Registry)
}

func (o *ResourceOptions) refreshRegistryInventory(ctx context.Context) (*deliveryapis.PackageInventory, error) {
	indexer := o.indexer
	if indexer == nil {
		indexer = deliveryindexer.NewRegistryPackageInventoryIndexer(nil)
	}
	refresher, ok := indexer.(RefreshingRegistryPackageInventoryIndexer)
	if !ok {
		return nil, fmt.Errorf("registry package inventory indexer does not support refresh")
	}
	return refresher.Refresh(ctx, o.Registry)
}

type resourceInspectPrinter struct {
	entries []deliveryapis.PackageEntry
}

func (p resourceInspectPrinter) JSONPrint() ([]byte, error) {
	return printer.JSONPrinter(p.entries)
}

func (p resourceInspectPrinter) YAMLPrint() ([]byte, error) {
	return printer.YAMLPrinter(p.entries)
}

func (p resourceInspectPrinter) TablePrint() ([]string, [][]string) {
	rows := make([][]string, 0, len(p.entries))
	for _, entry := range p.entries {
		rows = append(rows, []string{
			entry.Kind,
			entry.Name,
			entry.Version,
			entryOS(entry),
			entry.Arch,
			entry.Transport.Ref,
			entry.Transport.Digest,
			joinContentNames(entry.Contents),
		})
	}
	return []string{"TYPE", "NAME", "VERSION", "OS", "ARCH", "REF", "DIGEST", "CONTENTS"}, rows
}

func entryOS(entry deliveryapis.PackageEntry) string {
	if entry.OS == "" {
		return deliveryapis.DefaultPackageOS
	}
	return entry.OS
}

func joinContentNames(contents []deliveryapis.ArtifactContent) string {
	names := make([]string, 0, len(contents))
	for _, content := range contents {
		if content.Name == "" {
			continue
		}
		names = append(names, content.Name)
	}
	return strings.Join(names, ",")
}
