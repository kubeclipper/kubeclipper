// Copyright 2026 KubeClipper Authors.
// SPDX-License-Identifier: Apache-2.0

// release-proof is an internal qualification and release workflow tool.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
)

const (
	bootstrapKind  = "bootstrap"
	coreName       = "kubeclipper"
	commandTimeout = 30 * time.Minute
	proofFileMode  = 0600
)

type provenance struct {
	Repository   string `json:"repository"`
	Revision     string `json:"revision"`
	RunID        string `json:"run_id"`
	RunAttempt   string `json:"run_attempt"`
	Version      string `json:"version"`
	Registry     string `json:"registry"`
	SourceURL    string `json:"source_url"`
	GlobalURL    string `json:"global_release_base_url"`
	CNURL        string `json:"cn_release_base_url"`
	ManifestHash string `json:"release_manifest_sha256"`
	CoreTag      string `json:"core_candidate_tag"`
}

type proof struct {
	Schema int `json:"schema_version"`
	provenance
	Artifacts map[string]artifact `json:"artifacts"`
	CLI       map[string]string   `json:"kcctl_sha256"`
}

type artifact struct {
	Root      string              `json:"root"`
	Platforms map[string]platform `json:"platforms"`
}

type platform struct {
	Digest   string `json:"digest"`
	Revision string `json:"revision,omitempty"`
	Source   string `json:"source,omitempty"`
}

var (
	revisionPattern = regexp.MustCompile(`^[a-f0-9]{40}$`)
	numberPattern   = regexp.MustCompile(`^[1-9]\d*$`)
	hashPattern     = regexp.MustCompile(`^[a-f0-9]{64}$`)
	repoPattern     = regexp.MustCompile(`^[a-zA-Z0-9-]+/[a-zA-Z0-9_.-]+$`)
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	manifestPath := flag.String("manifest", "", "approved release manifest")
	proofPath := flag.String("proof", "", "qualification proof")
	out := flag.String("output", "", "new CLI output directory")
	prefix := flag.String("registry", "", "registry prefix for mirror or tag verification")
	digest := flag.String("digest", "", "core index digest from the qualification publisher")
	bundle := flag.String("bundle", "", "roundtrip bundle archive")
	candidate := flag.Bool("candidate", false, "use qualification tag for core")
	anonymous := flag.Bool("anonymous", false, "read without registry credentials")
	flag.Parse()
	if flag.NArg() != 1 {
		return fmt.Errorf("expected record, check, extract, verify-cli, check-bundle, promote, mirror, or preflight-mirror")
	}
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	opts := []remote.Option{remote.WithContext(ctx), remote.WithJobs(2)}
	if *anonymous {
		opts = append(opts, remote.WithAuth(authn.Anonymous))
	} else {
		opts = append(opts, remote.WithAuthFromKeychain(authn.DefaultKeychain))
	}
	m, p, err := loadManifest(*manifestPath)
	if err != nil {
		return err
	}
	action := flag.Arg(0)
	if action == "record" {
		return p.record(m, *proofPath, *digest, opts)
	}
	if err := p.read(*proofPath, m); err != nil {
		return err
	}
	switch action {
	case "check":
		return p.checkTags(m, *prefix, *candidate, opts)
	case "extract":
		return p.extractApprovedCLI(m, *out, opts)
	case "verify-cli":
		return p.verifyFiles(*out)
	case "check-bundle":
		return p.checkBundle(*bundle)
	case "promote":
		if err := p.checkBuildEnvironment(); err != nil {
			return err
		}
		if err := p.verifyFiles(*out); err != nil {
			return err
		}
		return p.promote(m, opts)
	case "mirror", "preflight-mirror":
		return p.mirror(m, *prefix, action == "preflight-mirror", *candidate, opts)
	default:
		return fmt.Errorf("unknown action %q", action)
	}
}

func loadManifest(path string) (*releasemanifest.Manifest, proof, error) {
	var p proof
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, p, err
	}
	m, err := releasemanifest.Parse(raw)
	if err != nil {
		return nil, p, err
	}
	embedded, err := releasemanifest.Load("")
	if err != nil {
		return nil, p, err
	}
	embedded.Registry = m.Registry
	if !reflect.DeepEqual(embedded, m) {
		return nil, p, fmt.Errorf("release manifest differs from embedded inventory")
	}
	p.ManifestHash = fmt.Sprintf("%x", sha256.Sum256(raw))
	p.Version, p.Registry = m.Metadata.Version, m.Registry
	return m, p, nil
}

func cleanBaseURL(raw string) (string, error) {
	value := strings.TrimRight(raw, "/")
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		strings.ContainsAny(value, "?# \t\r\n'\\\"") {
		return "", fmt.Errorf("invalid public HTTPS release base URL")
	}
	return value, nil
}

func (p *proof) record(m *releasemanifest.Manifest, path, coreDigest string, opts []remote.Option) error {
	p.Schema = 1
	p.Repository = os.Getenv("GITHUB_REPOSITORY")
	p.Revision = os.Getenv("GITHUB_SHA")
	p.RunID, p.RunAttempt = os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_RUN_ATTEMPT")
	p.SourceURL = "https://github.com/" + p.Repository
	p.GlobalURL = p.SourceURL + "/releases/download"
	var err error
	p.CNURL, err = cleanBaseURL(os.Getenv("OSS_DOWNLOAD_URL"))
	if err != nil {
		return err
	}
	p.CoreTag = p.candidateTag()
	if validateErr := p.validateProvenance(); validateErr != nil {
		return validateErr
	}
	p.Artifacts = make(map[string]artifact, len(m.Artifacts))
	for i := range m.Artifacts {
		a := &m.Artifacts[i]
		ref := p.reference(a, p.Registry, true)
		entry, inspectErr := inspect(ref, a, opts)
		if inspectErr != nil {
			return fmt.Errorf("qualify %s: %w", ref, inspectErr)
		}
		if a.Component.Name == coreName && entry.Root != coreDigest {
			return fmt.Errorf("qualification core root changed after publishing")
		}
		p.Artifacts[a.Target] = entry
	}
	p.CLI, err = p.coreCLI(m, "", opts)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), proofFileMode)
}

func (p *proof) candidateTag() string {
	return "candidate-" + p.Revision + "-" + p.RunID + "-" + p.RunAttempt
}

func (p *proof) validateProvenance() error {
	owner, _, _ := strings.Cut(p.Repository, "/")
	cn, err := cleanBaseURL(p.CNURL)
	if err != nil || cn != p.CNURL || !repoPattern.MatchString(p.Repository) ||
		!revisionPattern.MatchString(p.Revision) || !numberPattern.MatchString(p.RunID) || !numberPattern.MatchString(p.RunAttempt) ||
		p.Registry != "ghcr.io/"+strings.ToLower(owner) || p.CoreTag != p.candidateTag() ||
		p.SourceURL != "https://github.com/"+p.Repository || p.GlobalURL != p.SourceURL+"/releases/download" {
		return fmt.Errorf("invalid qualification provenance")
	}
	return nil
}

func validDigest(digest string) bool {
	return strings.HasPrefix(digest, "sha256:") && hashPattern.MatchString(strings.TrimPrefix(digest, "sha256:"))
}

func (p *proof) read(path string, m *releasemanifest.Manifest) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var result proof
	if err := json.Unmarshal(raw, &result); err != nil {
		return err
	}
	if result.Schema != 1 || result.Registry != p.Registry || result.Version != p.Version ||
		result.ManifestHash != p.ManifestHash || len(result.Artifacts) != len(m.Artifacts) {
		return fmt.Errorf("proof does not describe the approved release inventory")
	}
	if err := result.validateProvenance(); err != nil {
		return err
	}
	if len(result.CLI) != 2 || !hashPattern.MatchString(result.CLI["amd64"]) || !hashPattern.MatchString(result.CLI["arm64"]) {
		return fmt.Errorf("missing qualification CLI digests")
	}
	if err := result.validateInventory(m); err != nil {
		return err
	}
	*p = result
	return nil
}

func (p *proof) validateInventory(m *releasemanifest.Manifest) error {
	for _, a := range m.Artifacts {
		entry := p.Artifacts[a.Target]
		if !validDigest(entry.Root) || len(entry.Platforms) != len(a.Platforms) {
			return fmt.Errorf("missing proof for %s", a.Target)
		}
		for _, arch := range a.Platforms {
			if !validDigest(entry.Platforms[arch].Digest) {
				return fmt.Errorf("missing proof for %s %s", a.Target, arch)
			}
		}
	}
	return nil
}

func (p *proof) checkBuildEnvironment() error {
	cn, err := cleanBaseURL(os.Getenv("OSS_DOWNLOAD_URL"))
	if err != nil || cn != p.CNURL || p.Repository != os.Getenv("GITHUB_REPOSITORY") ||
		p.Revision != os.Getenv("GITHUB_SHA") || p.Version != os.Getenv("GITHUB_REF_NAME") {
		return fmt.Errorf("release build configuration differs from qualification")
	}
	return nil
}

func (p *proof) reference(a *releasemanifest.Artifact, prefix string, candidate bool) string {
	if candidate && a.Component.Kind == bootstrapKind && a.Component.Name == coreName {
		return prefix + "/package-kubeclipper:" + p.CoreTag
	}
	return a.Destination(prefix, "")
}
