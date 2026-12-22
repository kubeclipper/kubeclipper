package oci

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"
	containerregistry "github.com/google/go-containerregistry/pkg/registry"
	containerv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/publisher"
	release "github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
)

var _ = ginkgo.Describe("[OCI-RegistryImport]", func() {
	ginkgo.It("[1.1-07] syncs a release twice online and imports it twice from a bundle with the source offline", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		startRegistry := func() *httptest.Server {
			return httptest.NewServer(containerregistry.New(containerregistry.Logger(log.New(io.Discard, "", 0))))
		}
		source, online, offline := startRegistry(), startRegistry(), startRegistry()
		defer source.Close()
		defer online.Close()
		defer offline.Close()
		sourceAddress := strings.TrimPrefix(source.URL, "http://")
		dir, err := os.MkdirTemp("", "kc-oci-import-")
		Expect(err).NotTo(HaveOccurred())
		defer os.RemoveAll(dir)
		defer useOCIPublisherLocks(dir)()
		config, hadConfig := os.LookupEnv("KC_PACKAGE_REGISTRY_CONFIG")
		Expect(os.Unsetenv("KC_PACKAGE_REGISTRY_CONFIG")).To(Succeed())
		defer func() {
			if hadConfig {
				Expect(os.Setenv("KC_PACKAGE_REGISTRY_CONFIG", config)).To(Succeed())
			}
		}()

		const version = "v2.0.0"
		const revision = "72589807386d3a8919e26e68782a02d717d17f4c"
		sourceDigests := map[string]string{}
		manifest := release.Manifest{
			APIVersion: release.APIVersion,
			Kind:       release.Kind,
			Metadata:   release.Metadata{Name: "oci-import-fixture", Version: version, SourceRevision: revision},
			Registry:   sourceAddress,
		}
		for _, artifact := range []struct{ name, version string }{{"kubeclipper", version}, {"registry", "3.1.1"}} {
			path := filepath.Join(dir, artifact.name+".tar.gz")
			archive := ociFixtureArchive(artifact.version+"/amd64/"+artifact.name, []byte("import fixture: "+artifact.name))
			Expect(os.WriteFile(path, archive, 0600)).To(Succeed())
			published, err := publisher.NewOCIArtifactPublisher().Publish(publisher.PublishRequest{
				PackagePath: path, Kind: "bootstrap", Name: artifact.name, Version: artifact.version,
				Arch: "amd64", Registry: sourceAddress, SourceRevision: revision,
			})
			Expect(err).NotTo(HaveOccurred())
			indexDigest, err := crane.Digest(published.Transport.Ref, crane.Insecure, crane.WithContext(ctx))
			Expect(err).NotTo(HaveOccurred())
			sourceDigests[published.Transport.Ref] = indexDigest
			manifest.Artifacts = append(manifest.Artifacts, release.Artifact{
				Type:      release.ArtifactTypePackage,
				Component: release.Component{Kind: "bootstrap", Name: artifact.name, Version: artifact.version},

				Target:         strings.TrimPrefix(published.Transport.Ref, sourceAddress+"/"),
				Platforms:      []string{release.PlatformAMD64},
				SourceRevision: revision,
			})
		}

		writeManifest := func(name string, document release.Manifest) string {
			path := filepath.Join(dir, name)
			data, err := json.Marshal(document)
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(path, data, 0600)).To(Succeed())
			return path
		}
		plan := writeManifest("release.json", manifest)
		run := func(args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, "kcctl", append([]string{"registry"}, args...)...).CombinedOutput()
		}
		checkTransfer := func(command, target string, args ...string) {
			args = append([]string{command, "--arch", "all", "--target", target, "--target-scheme", "http"}, args...)
			for _, summary := range []string{"2 copied, 0 skipped", "0 copied, 2 skipped"} {
				output, err := run(args...)
				Expect(err).NotTo(HaveOccurred(), "%s", output)
				Expect(string(output)).To(ContainSubstring(summary))
				for _, artifact := range manifest.Artifacts {
					ref := target + "/" + artifact.Target
					digest, err := crane.Digest(ref, crane.Insecure, crane.WithContext(ctx))
					Expect(err).NotTo(HaveOccurred())
					Expect(digest).To(Equal(sourceDigests[sourceAddress+"/"+artifact.Target]))
					image, err := crane.Pull(ref, crane.Insecure, crane.WithContext(ctx),
						crane.WithPlatform(&containerv1.Platform{OS: "linux", Architecture: "amd64"}))
					Expect(err).NotTo(HaveOccurred())
					layers, err := image.Layers()
					Expect(err).NotTo(HaveOccurred())
					Expect(layers).NotTo(BeEmpty())
					for _, layer := range layers {
						body, err := layer.Compressed()
						Expect(err).NotTo(HaveOccurred())
						actual, size, readErr := containerv1.SHA256(body)
						closeErr := body.Close()
						Expect(readErr).NotTo(HaveOccurred())
						Expect(closeErr).NotTo(HaveOccurred())
						expected, err := layer.Digest()
						Expect(err).NotTo(HaveOccurred())
						Expect(actual).To(Equal(expected))
						Expect(size).To(BeNumerically(">", 0))
					}
				}
			}
		}

		ginkgo.By("Copying actual OCI indexes and blobs to a separate online destination")
		checkTransfer("sync", strings.TrimPrefix(online.URL, "http://"), "--manifest", plan, "--source-scheme", "http")

		ginkgo.By("Checking invalid flags and rejecting a manifest whose component version disagrees with the source")
		broken := manifest
		broken.Artifacts = append([]release.Artifact(nil), manifest.Artifacts...)
		broken.Artifacts[0].Component.Version = "v2.0.1"
		brokenPath := writeManifest("wrong-target-tag.json", broken)
		offlineAddress := strings.TrimPrefix(offline.URL, "http://")
		output, err := run("import", "--target", offlineAddress, "--target-scheme", "http", "--manifest", plan, "--bundle", plan)
		Expect(err).To(BeAssignableToTypeOf(&exec.ExitError{}))
		Expect(string(output)).To(ContainSubstring("use kcctl registry sync for online sources"))
		output, err = run("sync", "--target", offlineAddress, "--target-scheme", "http", "--source-scheme", "http", "--manifest", brokenPath)
		Expect(err).To(BeAssignableToTypeOf(&exec.ExitError{}))
		Expect(string(output)).To(ContainSubstring("does not match component version"))

		ginkgo.By("Rejecting a source package whose version differs from the declared tag")
		broken.Artifacts[0].Target = "package-kubeclipper:" + broken.Artifacts[0].Component.Version
		Expect(crane.Copy(sourceAddress+"/"+manifest.Artifacts[0].Target,
			sourceAddress+"/"+broken.Artifacts[0].Target, crane.Insecure, crane.WithContext(ctx))).To(Succeed())
		brokenPath = writeManifest("wrong-identity.json", broken)
		output, err = run("sync", "--target", offlineAddress, "--target-scheme", "http", "--source-scheme", "http", "--manifest", brokenPath)
		Expect(err).To(BeAssignableToTypeOf(&exec.ExitError{}))
		Expect(string(output)).To(ContainSubstring("identity"))
		Expect(string(output)).To(ContainSubstring(sourceAddress + "/" + broken.Artifacts[0].Target))

		ginkgo.By("[1.1-09] Refusing to sync a missing artifact from the selected Registry")
		missing := manifest
		missing.Artifacts = append([]release.Artifact(nil), manifest.Artifacts...)
		missing.Artifacts[0].Component.Version += "-missing"
		missing.Artifacts[0].Target += "-missing"
		missingPath := writeManifest("missing-artifact.json", missing)
		assertSourceFailure := func(plan, sourceRef string, reason types.GomegaMatcher) {
			result, runErr := run("sync", "--target", offlineAddress, "--target-scheme", "http", "--source-scheme", "http", "--manifest", plan)
			Expect(runErr).To(BeAssignableToTypeOf(&exec.ExitError{}))
			Expect(string(result)).To(ContainSubstring(sourceRef))
			Expect(string(result)).To(reason)
			_, lookupErr := crane.Digest(offlineAddress+"/"+manifest.Artifacts[0].Target, crane.Insecure, crane.WithContext(ctx))
			Expect(lookupErr).To(HaveOccurred(), "the failure must not publish an artifact from another source")
		}
		assertSourceFailure(missingPath, sourceAddress+"/"+missing.Artifacts[0].Target, ContainSubstring("MANIFEST_UNKNOWN"))

		ginkgo.By("Exporting both real archives and importing the release with its source Registry stopped")
		output, err = run("export", "--manifest", plan, "--source-scheme", "http", "--output", dir)
		Expect(err).NotTo(HaveOccurred(), "%s", output)
		for _, filename := range []string{fmt.Sprintf("kubeclipper-offline-%s.tar.gz", version), "registry-3.1.1.tar.gz"} {
			info, err := os.Stat(filepath.Join(dir, filename))
			Expect(err).NotTo(HaveOccurred())
			Expect(info.Size()).To(BeNumerically(">", 0))
		}
		source.Close()
		ginkgo.By("[1.1-09] Refusing to sync from the same source after the Registry is stopped")
		assertSourceFailure(plan, sourceAddress+"/"+manifest.Artifacts[0].Target, ContainSubstring("connection refused"))
		checkTransfer("import", offlineAddress, "--bundle", filepath.Join(dir, "kubeclipper-offline-"+version+".tar.gz"))
	})
})
