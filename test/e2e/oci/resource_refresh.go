package oci

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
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

	delivery "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/publisher"
)

var _ = ginkgo.Describe("[OCI-ResourceRefresh]", func() {
	ginkgo.It("[3-22] refreshes inventory after a second OCI package is published", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		registry := httptest.NewServer(containerregistry.New(containerregistry.Logger(log.New(io.Discard, "", 0))))
		defer registry.Close()
		address := strings.TrimPrefix(registry.URL, "http://")
		dir, err := os.MkdirTemp("", "kc-oci-refresh-")
		Expect(err).NotTo(HaveOccurred())
		defer os.RemoveAll(dir)
		defer useOCIPublisherLocks(dir)()

		publish := func(version string) delivery.TransportRef {
			configs := ociFixtureArchive("kubeadm.yaml", []byte("# inventory fixture "+version+"\n"))
			path := filepath.Join(dir, version+".tar.gz")
			archive := ociFixtureArchive(filepath.ToSlash(filepath.Join(version, "amd64", "configs.tar.gz")), configs)
			Expect(os.WriteFile(path, archive, 0600)).To(Succeed())
			result, err := publisher.NewOCIArtifactPublisher().Publish(publisher.PublishRequest{
				PackagePath: path,
				Kind:        "k8s",
				Name:        "k8s",
				Version:     version,
				Arch:        "amd64",
				Registry:    address,
			})
			Expect(err).NotTo(HaveOccurred())
			digest, err := crane.Digest(result.Transport.Ref, crane.Insecure, crane.WithPlatform(&containerv1.Platform{OS: "linux", Architecture: "amd64"}), crane.WithContext(ctx))
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Transport.Digest).To(Equal(digest))
			return result.Transport
		}
		run := func(action string, args ...string) ([]byte, error) {
			cmd := exec.CommandContext(ctx, "kcctl", append([]string{"resource", action, "--registry", address}, args...)...)
			return cmd.CombinedOutput()
		}
		inspect := func(version string) ([]byte, error) {
			return run("inspect", "--type", "k8s", "--name", "k8s", "--version", version, "--arch", "amd64", "-o", "json")
		}
		check := func(version string, want delivery.TransportRef) {
			output, err := inspect(version)
			Expect(err).NotTo(HaveOccurred(), "%s", output)
			var packages []delivery.PackageEntry
			Expect(json.Unmarshal(output, &packages)).To(Succeed())
			Expect(packages).To(HaveLen(1))
			Expect(packages[0].Version).To(Equal(version))
			Expect(packages[0].Arch).To(Equal("amd64"))
			Expect(packages[0].Transport).To(Equal(want))
		}

		firstVersion, secondVersion := "v1.37.4", "v1.37.5"
		first := publish(firstVersion)
		output, err := run("refresh")
		Expect(err).NotTo(HaveOccurred(), "%s", output)
		Expect(string(output)).To(ContainSubstring("refreshed 1 OCI packages"))
		check(firstVersion, first)
		output, err = inspect(secondVersion)
		Expect(err).To(BeAssignableToTypeOf(&exec.ExitError{}))
		Expect(string(output)).To(ContainSubstring("not found in registry inventory"))

		second := publish(secondVersion)
		Expect(second.Digest).NotTo(Equal(first.Digest))
		output, err = run("refresh")
		Expect(err).NotTo(HaveOccurred(), "%s", output)
		Expect(string(output)).To(ContainSubstring("refreshed 2 OCI packages"))
		check(firstVersion, first)
		check(secondVersion, second)
	})
})

func ociFixtureArchive(name string, content []byte) []byte {
	var result bytes.Buffer
	compressed := gzip.NewWriter(&result)
	archive := tar.NewWriter(compressed)
	Expect(archive.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(content))})).To(Succeed())
	_, err := archive.Write(content)
	Expect(err).NotTo(HaveOccurred())
	Expect(archive.Close()).To(Succeed())
	Expect(compressed.Close()).To(Succeed())
	return result.Bytes()
}

func useOCIPublisherLocks(directory string) func() {
	lockDir, err := filepath.Abs(filepath.Join(directory, "publish-locks"))
	Expect(err).NotTo(HaveOccurred())
	previous, hadPrevious := os.LookupEnv(publisher.PublishLockDirEnv)
	Expect(os.Setenv(publisher.PublishLockDirEnv, lockDir)).To(Succeed())
	return func() {
		if hadPrevious {
			Expect(os.Setenv(publisher.PublishLockDirEnv, previous)).To(Succeed())
		} else {
			Expect(os.Unsetenv(publisher.PublishLockDirEnv)).To(Succeed())
		}
	}
}
