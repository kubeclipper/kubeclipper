package cluster

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	containerv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"

	delivery "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/indexer"
	deliveryregistry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
)

type ociReleaseLifecycle struct {
	revision string
	manifest *releasemanifest.Manifest
	registry *deliveryregistry.Config
	distro   string
	arch     string
	upgrade  string
}

func validateReleaseRevision(expected, declared string) error {
	if !regexp.MustCompile(`^[a-f0-9]{40}$`).MatchString(expected) {
		return fmt.Errorf("KC_E2E_BACKEND_REVISION must be a 40-character Git SHA")
	}
	if declared != "" && declared != expected {
		return fmt.Errorf("bootstrap/kubeclipper sourceRevision %s differs from KC_E2E_BACKEND_REVISION %s", declared, expected)
	}
	return nil
}

func loadOCIReleaseLifecycle() *ociReleaseLifecycle {
	path := os.Getenv("KC_E2E_RELEASE_MANIFEST")
	Expect(path).To(BeAnExistingFile(), "supply the published ReleaseManifest")
	manifest, err := releasemanifest.Load(path)
	Expect(err).NotTo(HaveOccurred())
	revision := os.Getenv("KC_E2E_BACKEND_REVISION")
	Expect(validateReleaseRevision(revision, manifest.BootstrapKubeClipperArtifact().SourceRevision)).To(Succeed())
	distro := os.Getenv("KC_E2E_RELEASE_OS")
	if distro == "" {
		distro = "ubuntu:24.04"
	}
	Expect(distro).To(MatchRegexp(`^[a-z0-9_-]+:[a-zA-Z0-9._-]+$`))
	arch := os.Getenv("KC_E2E_RELEASE_ARCH")
	if arch == "" {
		arch = releasemanifest.ArchAMD64
	}
	Expect(arch).To(BeElementOf(releasemanifest.ArchAMD64, releasemanifest.ArchARM64))
	Expect(runtime.GOOS+"/"+runtime.GOARCH).To(Equal("linux/"+arch), "run kcctl on the native architecture being qualified")
	upgrade := os.Getenv("KC_E2E_UPGRADE_VERSION")
	Expect(upgrade).To(MatchRegexp(`^v[0-9]+\.[0-9]+\.[0-9]+$`), "select the released Kubernetes upgrade version")
	Expect(upgrade).NotTo(Equal(os.Getenv("KC_E2E_KUBERNETES_VERSION")))
	for _, version := range []string{os.Getenv("KC_E2E_KUBERNETES_VERSION"), upgrade} {
		Expect(slices.ContainsFunc(manifest.Artifacts, func(item releasemanifest.Artifact) bool {
			return item.Component.Kind == "k8s" && item.Component.Name == "k8s" && item.Component.Version == version &&
				slices.Contains(item.Platforms, "linux/"+arch)
		})).To(BeTrue(), "release must provide the native package for %s", version)
	}
	cliSHA := os.Getenv("KC_E2E_RELEASE_KCCTL_SHA256")
	Expect(cliSHA).To(MatchRegexp(`^[a-f0-9]{64}$`), "supply the SHA-256 of the released kcctl for the runner")
	cliPath, err := exec.LookPath("kcctl")
	Expect(err).NotTo(HaveOccurred())
	cli, err := os.Open(cliPath)
	Expect(err).NotTo(HaveOccurred())
	defer cli.Close()
	hash := sha256.New()
	_, err = io.Copy(hash, cli)
	Expect(err).NotTo(HaveOccurred())
	Expect(fmt.Sprintf("%x", hash.Sum(nil))).To(Equal(cliSHA), "kcctl from PATH must be the released binary")
	fmt.Fprintf(ginkgo.GinkgoWriter, "release=%s revision=%s kcctlSHA256=%s\n", manifest.Metadata.Version, revision, cliSHA)
	return &ociReleaseLifecycle{revision: revision, manifest: manifest, distro: distro, arch: arch, upgrade: upgrade}
}

func (r *ociReleaseLifecycle) checkHost(ctx context.Context, host string) {
	native := map[string]string{releasemanifest.ArchAMD64: "x86_64", releasemanifest.ArchARM64: "aarch64"}[r.arch]
	const command = `. /etc/os-release && printf '%s:%s\n' "$ID" "$VERSION_ID" && uname -s && uname -m`
	identity := runOCIHostCommand(ctx, host, command)
	Expect(strings.Split(identity, "\n")).To(Equal([]string{r.distro, "Linux", native}))
	fmt.Fprintf(ginkgo.GinkgoWriter, "host=%s variant=%s linux/%s\n", host, r.distro, r.arch)
}

func (r *ociReleaseLifecycle) checkPackageSource(registry string) {
	var err error
	r.registry, err = deliveryregistry.Resolve(registry)
	Expect(err).NotTo(HaveOccurred())
	r.manifest, err = r.manifest.WithRegistry(registry)
	Expect(err).NotTo(HaveOccurred())
}

func (r *ociReleaseLifecycle) pinnedArtifact(ctx context.Context, artifact releasemanifest.Artifact) (string, []crane.Option) {
	Expect(r.registry.ValidateReference(artifact.Source)).To(Succeed())
	ref, err := name.ParseReference(artifact.Source, name.StrictValidation)
	Expect(err).NotTo(HaveOccurred())
	opts, err := r.registry.CraneOptions(ctx)
	Expect(err).NotTo(HaveOccurred())
	actual, err := crane.Digest(artifact.Source, opts...)
	Expect(err).NotTo(HaveOccurred())
	pinned := ref.Context().Name() + "@" + actual
	return pinned, append(opts, crane.WithPlatform(&containerv1.Platform{OS: "linux", Architecture: r.arch}))
}

func (r *ociReleaseLifecycle) checkRunningPlatform(ctx context.Context, server string, agents []string) {
	ginkgo.By("Comparing running bootstrap binaries with the manifests of the released packages")
	for _, item := range []struct {
		pkg, binary, service string
		hosts                []string
	}{
		{"kubeclipper", "kubeclipper-server", "kc-server", []string{server}},
		{"kubeclipper", "kubeclipper-agent", "kc-agent", agents},
		{"etcd", "etcd", "kc-etcd", []string{server}},
		{"console", "caddy", "kc-console", []string{server}},
	} {
		match := slices.IndexFunc(r.manifest.Artifacts, func(artifact releasemanifest.Artifact) bool {
			return artifact.Type == releasemanifest.ArtifactTypePackage &&
				artifact.Component.Kind == "bootstrap" && artifact.Component.Name == item.pkg
		})
		Expect(match).To(BeNumerically(">=", 0), "release package bootstrap/%s", item.pkg)
		artifact := r.manifest.Artifacts[match]
		Expect(artifact.Platforms).To(ContainElement("linux/" + r.arch))
		pinned, opts := r.pinnedArtifact(ctx, artifact)
		img, err := crane.Pull(pinned, opts...)
		Expect(err).NotTo(HaveOccurred())
		metadata, err := indexer.ReadPackageManifest(img)
		Expect(err).NotTo(HaveOccurred())
		Expect(metadata.Platform.OS).To(Equal("linux"))
		Expect(metadata.Platform.Arch).To(Equal(r.arch))
		Expect(metadata.Version).To(Equal(artifact.Component.Version))
		if item.pkg == "kubeclipper" {
			Expect(metadata.SourceRevision).To(Equal(r.revision))
		}
		content := slices.IndexFunc(metadata.Contents, func(file delivery.PackageManifestFile) bool { return file.Name == item.binary })
		Expect(content).To(BeNumerically(">=", 0), "release payload %s", item.binary)
		expected := metadata.Contents[content].Digest
		Expect(expected).To(MatchRegexp(`^sha256:[a-f0-9]{64}$`))
		for _, host := range item.hosts {
			command := fmt.Sprintf(`pid=$(systemctl show -p MainPID --value %s); test "$pid" -gt 0 && sudo -n sha256sum "/proc/$pid/exe"`, item.service)
			actual := strings.Fields(runOCIHostCommand(ctx, host, command))
			Expect(actual).To(HaveLen(2))
			Expect("sha256:"+actual[0]).To(Equal(expected), "%s running on %s", item.binary, host)
			fmt.Fprintf(ginkgo.GinkgoWriter, "host=%s running=%s sha256=%s package=%s\n", host, item.binary, actual[0], pinned)
		}
	}
}

func (r *ociReleaseLifecycle) checkClusterPlan(ctx context.Context, cluster *corev1.Cluster) {
	plan, err := delivery.DecodeResolvedArtifactPlan(cluster.Status.PackagePlan)
	Expect(err).NotTo(HaveOccurred())
	Expect(plan).NotTo(BeNil())
	Expect(plan.OS).To(Equal("linux"))
	Expect(plan.Arch).To(Equal(r.arch))
	for _, component := range plan.Components {
		r.checkComponent(ctx, component.Kind, component.Name, component.Version, component.Transport)
	}
}

func (r *ociReleaseLifecycle) checkUpgradePackage(ctx context.Context, operation *operations.Operation) {
	pkg := ociUpgradePackage(operation)
	Expect(pkg.Version).To(Equal(r.upgrade))
	Expect(pkg.Arch).To(Equal(r.arch))
	r.checkComponent(ctx, "k8s", "k8s", pkg.Version, pkg.Transport)
}

func (r *ociReleaseLifecycle) checkComponent(ctx context.Context, kind, component, version string, transport delivery.TransportRef) {
	i := slices.IndexFunc(r.manifest.Artifacts, func(artifact releasemanifest.Artifact) bool {
		return artifact.Component.Kind == kind && artifact.Component.Name == component &&
			artifact.Component.Version == version && artifact.Source == transport.Ref
	})
	Expect(i).To(BeNumerically(">=", 0), "resolved %s/%s:%s must be listed in the same release", kind, component, version)
	pinned, opts := r.pinnedArtifact(ctx, r.manifest.Artifacts[i])
	digest, err := crane.Digest(pinned, opts...)
	Expect(err).NotTo(HaveOccurred())
	Expect(transport.Digest).To(Equal(digest))
	fmt.Fprintf(ginkgo.GinkgoWriter, "component=%s/%s:%s ref=%s linux/%s=%s\n", kind, component, version, pinned, r.arch, digest)
}
