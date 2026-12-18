/*
 * Copyright 2026 KubeClipper Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 */

package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"

	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
)

const officialRegistryPrefix = "ghcr.io/kubeclipper/kubeclipper"

type buildManifest struct {
	Release       string   `json:"release"`
	Architectures []string `json:"architectures"`
	Registries    struct {
		Package string `json:"package"`
		Image   string `json:"image"`
	} `json:"registries"`
	Bootstrap struct {
		KubeClipperVersion string `json:"kubeclipperVersion"`
		EtcdVersion        string `json:"etcdVersion"`
		ConsoleVersion     string `json:"consoleVersion"`
		RegistryVersion    string `json:"registryVersion"`
	} `json:"bootstrap"`
	Resources struct {
		K8s struct {
			Versions []string `json:"versions"`
		} `json:"k8s"`
		K8sExtension struct {
			EtcdVersion string   `json:"etcdVersion"`
			Versions    []string `json:"versions"`
		} `json:"k8sExtension"`
		KCRuntime struct {
			Versions []string `json:"versions"`
		} `json:"kcRuntime"`
		RuntimeImageSets map[string]struct {
			Versions []string `json:"versions"`
		} `json:"runtimeImageSets"`
		CRI struct {
			Containerd struct {
				Versions []string `json:"versions"`
			} `json:"containerd"`
		} `json:"cri"`
		CNI struct {
			Calico struct {
				Versions []string `json:"versions"`
			} `json:"calico"`
		} `json:"cni"`
	} `json:"resources"`
}

func main() {
	manifestPath := flag.String("manifest", "packaging/resources.yaml", "offline resource build manifest")
	publishMatrix := flag.Bool("publish-matrix", false, "print the GitHub Actions OCI publish matrix as JSON")
	releaseManifest := flag.String("release-manifest", "", "compare an assembled release with the embedded tag inventory")
	flag.Parse()
	data, err := os.ReadFile(*manifestPath)
	if err != nil {
		fatal(err)
	}
	var manifest buildManifest
	if err := yaml.Unmarshal(data, &manifest); err != nil {
		fatal(fmt.Errorf("decode %s: %w", *manifestPath, err))
	}
	if err := verifyPolicyCoverage(&manifest, deliveryapis.DefaultSupportPolicy()); err != nil {
		fatal(err)
	}
	if err := verifyEmbeddedInventory(&manifest, *releaseManifest); err != nil {
		fatal(err)
	}
	if *publishMatrix {
		data, err := json.Marshal(buildPublishMatrix(&manifest))
		if err != nil {
			fatal(err)
		}
		fmt.Println(string(data))
		return
	}
	fmt.Printf("release artifact/support policy consistency verified: %s\n", *manifestPath)
}

func verifyEmbeddedInventory(build *buildManifest, assembledPath string) error {
	inventory, err := releasemanifest.Load("")
	if err != nil {
		return err
	}
	if inventory.Metadata.Version != build.Release {
		return fmt.Errorf("embedded inventory version %s does not match release %s", inventory.Metadata.Version, build.Release)
	}
	expected := make(map[string]bool)
	for _, entry := range buildPublishMatrix(build) {
		expected[entry.Component+":"+entry.Version] = false
	}
	for i := range inventory.Artifacts {
		artifact := &inventory.Artifacts[i]
		prefix := "resource-"
		if artifact.Component.Kind == "bootstrap" {
			prefix = "bootstrap-"
		}
		key := prefix + artifact.Component.Name + ":" + artifact.Component.Version
		if _, ok := expected[key]; !ok {
			return fmt.Errorf("embedded inventory contains an undeclared component %s", key)
		}
		expected[key] = true
	}
	for key, present := range expected {
		if !present {
			return fmt.Errorf("embedded inventory is missing component %s", key)
		}
	}
	if assembledPath == "" {
		return nil
	}
	assembled, err := releasemanifest.Load(assembledPath)
	if err != nil {
		return err
	}
	if assembled.Metadata.Version != inventory.Metadata.Version ||
		!reflect.DeepEqual(inventoryEntries(inventory), inventoryEntries(assembled)) {
		return fmt.Errorf("assembled release differs from the embedded tag inventory; regenerate embedded/release-manifest.yaml")
	}
	return nil
}

func inventoryEntries(manifest *releasemanifest.Manifest) []releasemanifest.Artifact {
	entries := append([]releasemanifest.Artifact(nil), manifest.Artifacts...)
	for i := range entries {
		entries[i].Source = entries[i].Target
		entries[i].Digest = ""
		entries[i].SourceRevision = ""
	}
	sort.Slice(entries, func(i, j int) bool {
		left := entries[i].Target + strings.Join(entries[i].Platforms, ",")
		right := entries[j].Target + strings.Join(entries[j].Platforms, ",")
		return left < right
	})
	return entries
}

type publishMatrixEntry struct {
	Component    string `json:"component"`
	Version      string `json:"version"`
	Architecture string `json:"architecture"`
}

func buildPublishMatrix(manifest *buildManifest) []publishMatrixEntry {
	architecture := releaseArchitecture(manifest.Architectures)
	entries := []publishMatrixEntry{
		{Component: "bootstrap-kubeclipper", Version: manifest.Bootstrap.KubeClipperVersion, Architecture: architecture},
		{Component: "bootstrap-etcd", Version: manifest.Bootstrap.EtcdVersion, Architecture: architecture},
		{Component: "bootstrap-console", Version: manifest.Bootstrap.ConsoleVersion, Architecture: architecture},
		{Component: "bootstrap-registry", Version: manifest.Bootstrap.RegistryVersion, Architecture: architecture},
	}
	appendVersions := func(component string, versions []string) {
		for _, version := range versions {
			entries = append(entries, publishMatrixEntry{Component: component, Version: version, Architecture: architecture})
		}
	}
	appendVersions("resource-k8s", manifest.Resources.K8s.Versions)
	appendVersions("resource-containerd", manifest.Resources.CRI.Containerd.Versions)
	appendVersions("resource-k8s-extension", manifest.Resources.K8sExtension.Versions)
	appendVersions("resource-calico", manifest.Resources.CNI.Calico.Versions)
	appendVersions("resource-kc-runtime", manifest.Resources.KCRuntime.Versions)
	appendVersions("resource-nfs", manifest.Resources.RuntimeImageSets["nfs"].Versions)
	return entries
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}

func verifyPolicyCoverage(manifest *buildManifest, policy *deliveryapis.SupportPolicy) error {
	if err := verifyReleaseFoundation(manifest, policy); err != nil {
		return err
	}
	advertised := advertisedVersions(manifest)
	referenced, err := collectPolicyReferences(policy, advertised)
	if err != nil {
		return err
	}
	if err := verifyAdvertisedPolicyReferences(advertised, referenced); err != nil {
		return err
	}
	return verifyKubernetesPolicyReferences(manifest.Resources.K8s.Versions, policy)
}

func verifyReleaseFoundation(manifest *buildManifest, policy *deliveryapis.SupportPolicy) error {
	if err := verifyReleaseArchitectures(manifest.Architectures); err != nil {
		return err
	}
	if err := verifyReleaseRegistries(manifest); err != nil {
		return err
	}
	if err := verifyReleaseVersions(manifest); err != nil {
		return err
	}
	if err := policy.Validate(); err != nil {
		return err
	}
	return nil
}

func advertisedVersions(manifest *buildManifest) map[string][]string {
	return map[string][]string{
		"cri/containerd":              manifest.Resources.CRI.Containerd.Versions,
		"cni/calico":                  manifest.Resources.CNI.Calico.Versions,
		"k8s-extension/k8s-extension": manifest.Resources.K8sExtension.Versions,
		"bootstrap/kubeclipper":       {manifest.Bootstrap.KubeClipperVersion},
		"bootstrap/etcd":              {manifest.Bootstrap.EtcdVersion},
	}
}

func collectPolicyReferences(policy *deliveryapis.SupportPolicy, advertised map[string][]string) (map[string]map[string]struct{}, error) {
	referenced := make(map[string]map[string]struct{})
	for _, support := range policy.Spec.Policies {
		for _, slot := range support.ComponentSlots {
			for _, option := range slot.Options {
				key := option.Kind + "/" + option.Name
				if referenced[key] == nil {
					referenced[key] = make(map[string]struct{})
				}
				for _, version := range option.AllowedVersions {
					referenced[key][version] = struct{}{}
				}
			}
			key := slotKey(&slot)
			if !contains(advertised[key], slot.Default.Version) {
				return nil, fmt.Errorf("policy %s default %s:%s is not advertised by the release manifest", support.Name, key, slot.Default.Version)
			}
		}
	}
	return referenced, nil
}

func verifyAdvertisedPolicyReferences(advertised map[string][]string, referenced map[string]map[string]struct{}) error {
	for key, versions := range advertised {
		for _, version := range versions {
			if _, ok := referenced[key][version]; !ok {
				return fmt.Errorf("release artifact %s:%s is not referenced by the default support policy", key, version)
			}
		}
	}
	return nil
}

func verifyKubernetesPolicyReferences(versions []string, policy *deliveryapis.SupportPolicy) error {
	for _, version := range versions {
		if !kubernetesVersionReferenced(version, policy) {
			return fmt.Errorf("release artifact k8s/k8s:%s is not referenced by the default support policy", version)
		}
	}
	return nil
}

func verifyReleaseVersions(manifest *buildManifest) error {
	if manifest.Release != manifest.Bootstrap.KubeClipperVersion {
		return fmt.Errorf("release version %s does not match bootstrap/kubeclipper version %s", manifest.Release, manifest.Bootstrap.KubeClipperVersion)
	}

	// An AIO node installs both packages into /usr/local/bin.
	if manifest.Resources.K8sExtension.EtcdVersion != manifest.Bootstrap.EtcdVersion {
		return fmt.Errorf("k8sExtension.etcdVersion %q must match bootstrap.etcdVersion %q on shared nodes", manifest.Resources.K8sExtension.EtcdVersion, manifest.Bootstrap.EtcdVersion)
	}
	versionSets := map[string][]string{
		"bootstrap/kubeclipper":       {manifest.Bootstrap.KubeClipperVersion},
		"bootstrap/etcd":              {manifest.Bootstrap.EtcdVersion},
		"bootstrap/console":           {manifest.Bootstrap.ConsoleVersion},
		"bootstrap/registry":          {manifest.Bootstrap.RegistryVersion},
		"k8s/k8s":                     manifest.Resources.K8s.Versions,
		"cri/containerd":              manifest.Resources.CRI.Containerd.Versions,
		"k8s-extension/k8s-extension": manifest.Resources.K8sExtension.Versions,
		"cni/calico":                  manifest.Resources.CNI.Calico.Versions,
		"kc-runtime/kc-runtime":       manifest.Resources.KCRuntime.Versions,
		"addon/nfs":                   manifest.Resources.RuntimeImageSets["nfs"].Versions,
	}
	for component, versions := range versionSets {
		if len(versions) == 0 {
			return fmt.Errorf("release component %s must advertise at least one version", component)
		}
		seen := make(map[string]struct{}, len(versions))
		for _, version := range versions {
			version = strings.TrimSpace(version)
			if version == "" {
				return fmt.Errorf("release component %s contains an empty version", component)
			}
			if _, exists := seen[version]; exists {
				return fmt.Errorf("release component %s contains duplicate version %s", component, version)
			}
			seen[version] = struct{}{}
		}
	}
	return nil
}

func verifyReleaseRegistries(manifest *buildManifest) error {
	if manifest.Registries.Package != officialRegistryPrefix {
		return fmt.Errorf("release package Registry must be %s", officialRegistryPrefix)
	}
	if manifest.Registries.Image != officialRegistryPrefix {
		return fmt.Errorf("release image Registry must be %s", officialRegistryPrefix)
	}
	return nil
}

func verifyReleaseArchitectures(architectures []string) error {
	seen := make(map[string]struct{}, len(architectures))
	for _, architecture := range architectures {
		if architecture != "amd64" && architecture != "arm64" {
			return fmt.Errorf("release architecture %q is unsupported", architecture)
		}
		if _, exists := seen[architecture]; exists {
			return fmt.Errorf("release architecture %q is duplicated", architecture)
		}
		seen[architecture] = struct{}{}
	}
	if len(seen) != 2 {
		return fmt.Errorf("release architectures must include amd64 and arm64")
	}
	return nil
}

func releaseArchitecture(architectures []string) string {
	if contains(architectures, "amd64") && contains(architectures, "arm64") {
		return "all"
	}
	if len(architectures) == 1 {
		return architectures[0]
	}
	return ""
}

func slotKey(slot *deliveryapis.ComponentSlotRule) string {
	for _, option := range slot.Options {
		if option.Name == slot.Default.Name {
			return option.Kind + "/" + option.Name
		}
	}
	return "unknown/" + slot.Default.Name
}

func kubernetesVersionReferenced(version string, policy *deliveryapis.SupportPolicy) bool {
	for _, support := range policy.Spec.Policies {
		pattern := support.Match.KubernetesVersion
		if strings.HasSuffix(pattern, "*") && strings.HasPrefix(version, strings.TrimSuffix(pattern, "*")) || version == pattern {
			return true
		}
	}
	return false
}

func contains(values []string, wanted string) bool {
	sorted := sortedCopy(values)
	i := sort.SearchStrings(sorted, wanted)
	return i < len(sorted) && sorted[i] == wanted
}

func sortedCopy(values []string) []string {
	result := append([]string(nil), values...)
	sort.Strings(result)
	return result
}
