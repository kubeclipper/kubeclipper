package releasemanifest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"

	registryconfig "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
)

type VerifyOptions struct {
	Config, ImageConfig *registryconfig.Config
	Bundle              *Bundle
	Arch                string
	Deep                bool
}

type VerifyReport struct {
	SchemaVersion string         `json:"schemaVersion"`
	CheckedAt     time.Time      `json:"checkedAt"`
	Mode          string         `json:"mode"`
	Arch          string         `json:"arch"`
	Release       string         `json:"release"`
	Items         []VerifyItem   `json:"items"`
	Counts        map[string]int `json:"counts"`
}

type VerifyItem struct {
	Target         string        `json:"target"`
	Repository     string        `json:"repository"`
	Kind           string        `json:"kind"`
	Platform       string        `json:"platform"`
	ExpectedDigest string        `json:"expectedDigest"`
	ActualDigest   string        `json:"actualDigest"`
	Status         string        `json:"status"`
	Issues         []VerifyIssue `json:"issues"`
}

type VerifyIssue struct {
	Platform   string `json:"platform"`
	ObjectType string `json:"objectType"`
	Digest     string `json:"digest"`
	Status     string `json:"status"`
	Detail     string `json:"detail"`
}

func (r VerifyReport) OK() bool {
	return len(r.Items) > 0 && r.Counts["matched"] == len(r.Items)
}

var severity = map[string]int{"matched": 0, "unresolved": 1, "missing": 2, "conflict": 3, "error": 4}

func (item *VerifyItem) issue(kind, digest, status, detail string) {
	item.Issues = append(item.Issues, VerifyIssue{item.Platform, kind, digest, status, detail})
	if severity[status] > severity[item.Status] {
		item.Status = status
	}
}

func (item *VerifyItem) readError(kind, digest string, err error) {
	status := "error"
	var te *transport.Error
	if errors.As(err, &te) && te.StatusCode == http.StatusNotFound {
		status = "missing"
	}
	item.issue(kind, digest, status, err.Error())
}

// Verify only consults local release evidence and the selected destinations.
// Content problems are returned in the report, not as incomplete command output.
func Verify(ctx context.Context, manifest *Manifest, opts VerifyOptions) (VerifyReport, error) {
	var report VerifyReport
	if manifest == nil {
		return report, fmt.Errorf("release manifest is required")
	}
	if err := manifest.Validate(); err != nil {
		return report, err
	}
	if err := manifest.checkLock(); err != nil {
		return report, err
	}
	if opts.Arch != ArchAll && opts.Arch != ArchAMD64 && opts.Arch != ArchARM64 {
		return report, fmt.Errorf("architecture must be amd64, arm64, or all")
	}
	targets, err := manifest.mirrorTargets(ctx, opts.Config, opts.ImageConfig)
	if err != nil {
		return report, err
	}
	report = VerifyReport{SchemaVersion: "v1", CheckedAt: time.Now().UTC(), Mode: "presence",
		Arch: opts.Arch, Release: manifest.Metadata.Version, Counts: make(map[string]int)}
	if opts.Deep {
		report.Mode = "deep"
	}
	plan, err := manifest.verifyPlan(targets, opts)
	if err != nil {
		return report, err
	}
	cache := make(map[name.Digest]blobCheck)
	for _, target := range plan {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		for _, item := range target.check(ctx, opts, cache) {
			report.Items = append(report.Items, item)
			report.Counts[item.Status]++
		}
	}
	return report, ctx.Err()
}

type verifyTarget struct {
	ref          name.Reference
	target, kind string
	platforms    []string
	puller       *remote.Puller
	evidence     expectedContent
}

func (manifest *Manifest) verifyPlan(targets mirrorTargets, opts VerifyOptions) ([]verifyTarget, error) {
	var plan []verifyTarget
	for _, group := range groupArtifacts(manifest.Artifacts) {
		selected := selectedArtifacts(group.Artifacts, opts.Arch)
		if len(selected) == 0 {
			if manifest.Locked() {
				return nil, fmt.Errorf("%s missing requested platform linux/%s", group.Target, opts.Arch)
			}
			continue
		}
		target, options := targets.destination(selected[0])
		parsed := crane.GetOptions(options...)
		ref, err := name.ParseReference(target, parsed.Name...)
		if err != nil {
			return nil, err
		}
		evidence, err := manifest.localEvidence(group, opts.Bundle)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", target, err)
		}
		puller, err := remote.NewPuller(parsed.Remote...)
		if err != nil {
			return nil, err
		}
		entry := verifyTarget{ref: ref, target: target, kind: selected[0].Type, puller: puller, evidence: evidence}
		switch {
		case len(selected[0].Platforms) == 0:
			entry.platforms = []string{""}
		case opts.Arch != ArchAll:
			entry.platforms = []string{"linux/" + opts.Arch}
		default:
			for _, a := range selected {
				entry.platforms = append(entry.platforms, a.Platforms...)
			}
		}
		plan = append(plan, entry)
	}
	if len(plan) == 0 {
		return nil, fmt.Errorf("no release artifacts selected for %s", opts.Arch)
	}
	return plan, nil
}

func (t verifyTarget) check(ctx context.Context, opts VerifyOptions, cache map[name.Digest]blobCheck) []VerifyItem {
	var root *remote.Descriptor
	var readErr error
	var items []VerifyItem
	for _, platform := range t.platforms {
		item := VerifyItem{Target: t.target, Repository: t.ref.Context().Name(), Kind: t.kind,
			Platform: platform, Status: "matched", Issues: []VerifyIssue{}}
		item.ExpectedDigest = t.evidence.children[platform]
		if item.ExpectedDigest == "" {
			item.ExpectedDigest = t.evidence.root
		}
		if item.ExpectedDigest == "" {
			item.issue("manifest", "", "unresolved", "no local digest; provide a release bundle or lock")
		} else {
			if root == nil && readErr == nil {
				root, readErr = t.puller.Get(ctx, t.ref)
			}
			if readErr != nil {
				item.readError("manifest", item.ExpectedDigest, readErr)
			} else if desc := t.selectManifest(ctx, root, opts.Arch, &item); desc != nil {
				item.checkBlobs(ctx, t.ref.Context(), desc, opts.Deep, t.puller, cache)
			}
		}
		items = append(items, item)
	}
	return items
}

type expectedContent struct {
	root          string
	children      map[string]string
	multiPlatform bool
}

func (m *Manifest) localEvidence(g artifactGroup, bundle *Bundle) (expectedContent, error) {
	e := expectedContent{children: map[string]string{}, multiPlatform: len(g.Artifacts) > 1 || len(g.Artifacts[0].Platforms) > 1}
	if bundle != nil {
		local, err := m.readSource(g, ArchAll, nil, bundle)
		if err != nil {
			return e, err
		}
		if _, _, err = validateSource(local, g.Artifacts, ArchAll); err != nil {
			return e, err
		}
		e.root = local.Digest.String()
		for _, a := range g.Artifacts {
			for _, platform := range a.Platforms {
				digest, _, err := local.platformImage(platform)
				if err != nil {
					return e, err
				}
				e.children[platform] = digest
			}
		}
	} else if lock := m.locked(g.Target); lock != nil {
		e.root = lock.RootDigest
		for _, p := range lock.Platforms {
			e.children[p.Platform] = p.Digest
		}
	} else {
		for _, a := range g.Artifacts {
			if a.Type == ArtifactTypeRuntime {
				e.children[a.Platforms[0]] = a.Digest
			} else {
				e.root = a.Digest
			}
		}
	}
	return e, nil
}

func (t verifyTarget) selectManifest(ctx context.Context, root *remote.Descriptor, arch string, item *VerifyItem) *remote.Descriptor {
	e := t.evidence
	child := e.children[item.Platform]
	actual := root.Digest.String()
	item.ActualDigest = actual
	desc := root
	if e.root != "" && actual != e.root && (arch == ArchAll || item.Platform == "" || root.MediaType.IsIndex()) {
		item.issue("root", e.root, "conflict", "unexpected root digest "+actual)
	}
	if root.MediaType.IsIndex() {
		if item.Platform == "" {
			item.issue("index", actual, "unresolved", "expected a platform-independent manifest")
			return nil
		}
		index, err := root.ImageIndex()
		if err != nil {
			item.readError("index", actual, err)
			return nil
		}
		d, err := platformDescriptor(index, item.Platform)
		if err != nil {
			switch {
			case errors.Is(err, errDuplicatePlatform):
				item.issue("index", actual, "unresolved", err.Error())
			case errors.Is(err, errMissingPlatform):
				item.issue("index", actual, "missing", err.Error())
			default:
				item.readError("index", actual, err)
			}
			return nil
		}
		item.ActualDigest = d.Digest.String()
		if child == "" && actual == e.root {
			item.ExpectedDigest = item.ActualDigest
		}
		desc, err = t.puller.Get(ctx, t.ref.Context().Digest(item.ActualDigest))
		if err != nil {
			item.readError("manifest", item.ActualDigest, err)
			return nil
		}
		if desc.Size != d.Size {
			item.issue("manifest", item.ActualDigest, "conflict", "manifest size mismatch")
		}
	} else if child == "" && actual != e.root && arch != ArchAll && item.Platform != "" {
		item.issue("manifest", actual, "unresolved", "cannot prove platform membership without the expected index or locked child")
	} else if e.multiPlatform && (arch == ArchAll || actual == e.root) {
		item.issue("index", actual, "missing", "multi-platform index required")
	}
	if child != "" && child != item.ActualDigest {
		item.issue("manifest", child, "conflict", "unexpected platform digest "+item.ActualDigest)
	}
	if !desc.MediaType.IsImage() {
		item.issue("manifest", item.ActualDigest, "unresolved", "unsupported manifest type "+string(desc.MediaType))
		return nil
	}
	return desc
}

func (item *VerifyItem) checkBlobs(ctx context.Context, repo name.Repository, desc *remote.Descriptor, deep bool, puller *remote.Puller, cache map[name.Digest]blobCheck) {
	m, err := v1.ParseManifest(bytes.NewReader(desc.Manifest))
	if err != nil {
		item.readError("manifest", item.ActualDigest, err)
		return
	}
	for i, d := range append([]v1.Descriptor{m.Config}, m.Layers...) {
		kind := "layer"
		if i == 0 {
			kind = "config"
		}
		digest := d.Digest.String()
		if !validHash(digest) || d.Size < 0 {
			item.issue(kind, digest, "conflict", "invalid blob descriptor")
			continue
		}
		key := repo.Digest(digest)
		check, ok := cache[key]
		if !ok {
			check = checkBlob(ctx, key, deep, puller)
			cache[key] = check
		}
		if check.digest != "" && check.size == d.Size && check.digest != digest {
			item.issue(kind, digest, "conflict", "unexpected content digest "+check.digest)
		} else if check.err != nil {
			item.readError(kind, digest, check.err)
		} else if check.size >= 0 && check.size != d.Size {
			item.issue(kind, digest, "conflict", fmt.Sprintf("size: expected %d, got %d", d.Size, check.size))
		}
	}
}

type blobCheck struct {
	size   int64
	err    error
	digest string
}

func checkBlob(ctx context.Context, ref name.Digest, deep bool, puller *remote.Puller) blobCheck {
	layer, err := puller.Layer(ctx, ref)
	if err != nil {
		return blobCheck{err: err}
	}
	if !deep {
		size, err := layer.Size()
		return blobCheck{size: size, err: err}
	}
	// Record the actual digest to distinguish corrupt bytes from a transport error.
	body, err := layer.Compressed()
	if err != nil {
		return blobCheck{err: err}
	}
	h := sha256.New()
	n, err := io.Copy(h, body)
	closeErr := body.Close()
	return blobCheck{size: n, err: errors.Join(err, closeErr), digest: fmt.Sprintf("sha256:%x", h.Sum(nil))}
}
