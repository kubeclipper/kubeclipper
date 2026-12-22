/*
 * Copyright 2026 KubeClipper Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 */

package releasemanifest

import (
	"strings"
	"testing"
)

func validManifestYAML() string {
	return `apiVersion: delivery.kubeclipper.io/v1alpha1
kind: ReleaseManifest
metadata:
  name: kubeclipper-resources
  version: v2.0.0
  sourceRevision: abc123
registry: ghcr.io/kubeclipper
artifacts:
- type: package-image
  component: {kind: bootstrap, name: kubeclipper, version: v2.0.0}
  target: package-kubeclipper:v2.0.0
  platforms: [linux/amd64, linux/arm64]
  sourceRevision: abc123
`
}

func TestParseStrictManifest(t *testing.T) {
	manifest, err := Parse([]byte(validManifestYAML()))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if manifest.Metadata.Version != "v2.0.0" || len(manifest.Artifacts) != 1 {
		t.Fatalf("Parse() = %+v", manifest)
	}
}

func TestParseRejectsUnsafeAndUnknownValues(t *testing.T) {
	tests := map[string]struct {
		old  string
		new  string
		want string
	}{
		"unknown field":        {"  sourceRevision: abc123\n", "  sourceRevision: abc123\n  unexpected: true\n", "field unexpected not found"},
		"development version":  {"  version: v2.0.0", "  version: v2.0.0-dirty", "stable"},
		"legacy source":        {"  target:", "  source: ghcr.io/kubeclipper/old:v1\n  target:", "field source not found"},
		"legacy upstream":      {"  target:", "  upstream: docker.io/old:v1\n  target:", "field upstream not found"},
		"duplicate registry":   {"registry: ghcr.io/kubeclipper", "registry: ghcr.io/kubeclipper\nregistry: other.example/kc", "field registry already set"},
		"duplicate target key": {"  target:", "  target: package-kubeclipper:v9.0.0\n  target:", "field target already set"},
		"missing registry":     {"registry: ghcr.io/kubeclipper", "registry: ''", "registry"},
		"scheme":               {"registry: ghcr.io/kubeclipper", "registry: https://ghcr.io/kubeclipper", "registry"},
		"old target":           {"target: package-kubeclipper", "target: package-bootstrap-kubeclipper", "legacy package repository"},
		"parent target":        {"  target: package-kubeclipper:v2.0.0", "  target: ../kubeclipper:v2.0.0", "clean relative"},
		"digest reference":     {"target: package-kubeclipper:v2.0.0", "target: package-kubeclipper@sha256:abcd", "must include a tag"},
		"wrong repository":     {"target: package-kubeclipper:v2.0.0", "target: package-other:v2.0.0", "target repository"},
		"nested repository":    {"target: package-kubeclipper:v2.0.0", "target: sub/package-kubeclipper:v2.0.0", "target repository"},
		"wrong package tag":    {"target: package-kubeclipper:v2.0.0", "target: package-kubeclipper:v9.9.9", "does not match component version"},
		"missing tag":          {"target: package-kubeclipper:v2.0.0", "target: package-kubeclipper", "must include a tag"},
		"revision mismatch":    {"  sourceRevision: abc123\nregistry:", "  sourceRevision: other\nregistry:", "does not match"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(strings.Replace(validManifestYAML(), test.old, test.new, 1)))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Parse() error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestParseRejectsOversizedManifest(t *testing.T) {
	data := make([]byte, maxManifestBytes+1)
	copy(data, validManifestYAML())
	if _, err := Parse(data); err == nil || !strings.Contains(err.Error(), "exceeds 16 MiB") {
		t.Fatalf("Parse() error = %v", err)
	}
}

func TestParseRejectsMultipleDocuments(t *testing.T) {
	_, err := Parse([]byte(validManifestYAML() + "---\n" + validManifestYAML()))
	if err == nil || !strings.Contains(err.Error(), "multiple documents") {
		t.Fatalf("Parse() error = %v", err)
	}
}

func TestParseRejectsDuplicateArtifact(t *testing.T) {
	document := validManifestYAML()
	artifactStart := strings.Index(document, "- type: package-image")
	if artifactStart < 0 {
		t.Fatal("test manifest is missing package artifact")
	}
	artifact := document[artifactStart:]
	_, err := Parse([]byte(document + artifact))
	if err == nil || !strings.Contains(err.Error(), "duplicates target") {
		t.Fatalf("Parse() error = %v", err)
	}
}

func TestValidateIsChannelSelfConsistent(t *testing.T) {
	official := validManifestYAML()

	qualified := strings.ReplaceAll(official, "ghcr.io/kubeclipper", "ghcr.io/lixd/qualification-abc1234")
	if _, err := Parse([]byte(qualified)); err != nil {
		t.Fatalf("qualification-channel manifest rejected: %v", err)
	}
}

func TestRejectDuplicateBootstrapNames(t *testing.T) {
	for _, name := range []string{"console", "etcd", "registry", "kubeclipper"} {
		t.Run(name, func(t *testing.T) {
			m, err := Parse([]byte(validManifestYAML()))
			if err != nil {
				t.Fatal(err)
			}
			for _, version := range []string{"v1.0.0", "v9.9.9"} {
				target := "package-" + name + ":" + version
				m.Artifacts = append(m.Artifacts, Artifact{Type: ArtifactTypePackage, Component: Component{Kind: "bootstrap", Name: name, Version: version}, Target: target, Platforms: []string{PlatformAMD64}})
			}
			if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "multiple bootstrap/"+name) {
				t.Fatalf("duplicate %s: %v", name, err)
			}
		})
	}
}
