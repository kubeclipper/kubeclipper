package oci

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"
	containerv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"

	"sigs.k8s.io/yaml"

	cliconfig "github.com/kubeclipper/kubeclipper/pkg/cli/config"
	registrycli "github.com/kubeclipper/kubeclipper/pkg/cli/registry"
)

var _ = ginkgo.Describe("[OCI-RegistryLifecycle] [Serial]", func() {
	ginkgo.It("[3-19] deploys a real Registry, removes one image, and cleans only the selected service and its data", func() {
		Expect(os.Getenv("KC_E2E_DISPOSABLE_REGISTRY")).To(Equal("1"), "use a dedicated Registry VM")
		host := os.Getenv("KC_E2E_REGISTRY_LIFECYCLE_NODE")
		sshKey := os.Getenv("KC_E2E_REGISTRY_LIFECYCLE_KEY")
		source := os.Getenv("KC_E2E_REGISTRY_LIFECYCLE_PACKAGE_SOURCE")
		Expect(net.ParseIP(host).To4()).NotTo(BeNil())
		Expect(sshKey).To(BeAnExistingFile())
		Expect(filepath.IsAbs(sshKey)).To(BeTrue())
		Expect(source).NotTo(BeEmpty())
		const port = "15678"
		address := net.JoinHostPort(host, port)
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
		defer cancel()
		home, err := os.MkdirTemp("", "kc-oci-registry-cli-")
		Expect(err).NotTo(HaveOccurred())
		defer os.RemoveAll(home)
		run := func(ctx context.Context, args ...string) []byte {
			command := exec.CommandContext(ctx, "kcctl", append([]string{"registry"}, args...)...)
			command.Env = append(os.Environ(), "HOME="+home)
			var stderr bytes.Buffer
			command.Stderr = &stderr
			stdout, err := command.Output()
			Expect(err).NotTo(HaveOccurred(), "kcctl registry %s: %s", args[0], stderr.String())
			return stdout
		}
		hostRun := func(ctx context.Context, command string) string {
			call, done := context.WithTimeout(ctx, 15*time.Second)
			defer done()
			cmd := exec.CommandContext(call, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8", "-i", sshKey, "--", "root@"+host, command)
			output, err := cmd.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), "Registry fixture command on %s (%s): %s", host, command, output)
			return strings.TrimSpace(string(output))
		}

		const assetCheck = `test "$(systemctl show -p LoadState --value kc-registry.service)" = not-found && test ! -e /usr/local/bin/registry && test ! -e /etc/kubeclipper-registry`
		const portCheck = "ss -Hlt '( sport = :" + port + " )'"
		hostRun(ctx, assetCheck)
		Expect(hostRun(ctx, portCheck)).To(BeEmpty())
		inventory := hostRun(ctx, "mktemp -d /var/tmp/kc-oci-registry.XXXXXXXX")
		Expect(inventory).To(MatchRegexp(`^/var/tmp/kc-oci-registry\.[a-zA-Z0-9]+$`))
		data := inventory + "/data"
		marker := inventory + "/keep"
		defer hostRun(context.Background(), "rm -f -- "+marker+"; if test ! -d "+data+"; then rmdir -- "+inventory+"; fi")
		hostRun(ctx, "printf '%s\\n' keep >"+marker)
		const registryPID = "systemctl show -p MainPID --value kc-registry.service"
		const sshPID = "systemctl show -p MainPID --value ssh.service"
		controlPID := hostRun(ctx, sshPID)
		Expect(controlPID).To(MatchRegexp(`^[1-9][0-9]*$`))

		ginkgo.By("Bootstrapping the candidate Registry onto the empty node")
		output := run(ctx, "deploy", "--node", host, "--user", "root", "--pk-file", sshKey,
			"--package-registry", source, "--data-root", data, "--registry-port", port)
		Expect(string(output)).To(ContainSubstring("deploy registry successfully"))
		hostRun(ctx, "systemctl is-active --quiet kc-registry")
		servicePID := hostRun(ctx, registryPID)
		Expect(servicePID).To(MatchRegexp(`^[1-9][0-9]*$`))
		Expect(hostRun(ctx, portCheck)).NotTo(BeEmpty())

		configFile := filepath.Join(home, cliconfig.DefaultConfigPath, registrycli.DefaultRegistryConfigFile)
		readConfig := func() registrycli.RegistryConfig {
			content, err := os.ReadFile(configFile)
			Expect(err).NotTo(HaveOccurred())
			var cfg registrycli.RegistryConfig
			Expect(yaml.Unmarshal(content, &cfg)).To(Succeed())
			return cfg
		}
		saved := readConfig()
		Expect(saved.Current).To(Equal(host))
		Expect(saved.Registries).To(HaveLen(1))
		portNumber, err := strconv.Atoi(port)
		Expect(err).NotTo(HaveOccurred())
		Expect(saved.Registries[0].Port).To(Equal(portNumber))

		ginkgo.By("Pushing two different real OCI images and comparing CLI list with direct pulls")
		const repo = "e2e/registry-lifecycle"
		prefix := address + "/" + repo
		remote := []crane.Option{crane.Insecure, crane.WithContext(ctx)}
		digests := map[string]string{}
		for _, tag := range []string{"remove", "retain"} {
			archive := ociFixtureArchive("content", []byte(tag))
			layer, err := tarball.LayerFromReader(bytes.NewReader(archive))
			Expect(err).NotTo(HaveOccurred())
			image, err := mutate.AppendLayers(empty.Image, layer)
			Expect(err).NotTo(HaveOccurred())
			ref := prefix + ":" + tag
			Expect(crane.Push(image, ref, remote...)).To(Succeed())
			digest, err := image.Digest()
			Expect(err).NotTo(HaveOccurred())
			digests[tag] = digest.String()
		}
		Expect(digests["remove"]).NotTo(Equal(digests["retain"]))
		hostRun(ctx, "test -d "+data)

		var catalog registrycli.Repositories
		Expect(json.Unmarshal(run(ctx, "list", "-o", "json"), &catalog)).To(Succeed())
		Expect(catalog.Repositories).To(ConsistOf(repo))
		listTags := func(tags ...string) {
			var result registrycli.Image
			Expect(json.Unmarshal(run(ctx, "list", "--type", "image", "--name", repo, "-o", "json"), &result)).To(Succeed())
			Expect(result.Name).To(Equal(repo))
			Expect(result.Tags).To(ConsistOf(tags))
		}
		pull := func(tag string) {
			reference := prefix + ":" + tag
			image, err := crane.Pull(reference, remote...)
			Expect(err).NotTo(HaveOccurred())
			digest, err := image.Digest()
			Expect(err).NotTo(HaveOccurred())
			Expect(digest.String()).To(Equal(digests[tag]))
			layers, err := image.Layers()
			Expect(err).NotTo(HaveOccurred())
			Expect(layers).To(HaveLen(1))
			content, err := layers[0].Compressed()
			Expect(err).NotTo(HaveOccurred())
			actual, size, hashErr := containerv1.SHA256(content)
			closeErr := content.Close()
			Expect(hashErr).NotTo(HaveOccurred())
			Expect(closeErr).NotTo(HaveOccurred())
			expected, err := layers[0].Digest()
			Expect(err).NotTo(HaveOccurred())
			Expect(actual).To(Equal(expected))
			Expect(size).To(BeNumerically(">", 0))
		}
		listTags("remove", "retain")
		pull("remove")
		pull("retain")

		ginkgo.By("Deleting a selected tag and checking the other digest, service and data stay available")
		run(ctx, "delete", "--name", repo, "--tag", "remove")
		_, err = crane.Get(prefix+":remove", remote...)
		var status *transport.Error
		Expect(errors.As(err, &status)).To(BeTrue(), "expected a real Registry error for the deleted tag")
		Expect(status.StatusCode).To(Equal(http.StatusNotFound))
		listTags("retain")
		pull("retain")
		Expect(hostRun(ctx, registryPID)).To(Equal(servicePID))

		ginkgo.By("Cleaning the Registry through its saved CLI config and verifying only its resources are removed")
		run(ctx, "clean")
		hostRun(ctx, assetCheck+" && test ! -e "+data)
		Expect(hostRun(ctx, portCheck)).To(BeEmpty())
		Expect(hostRun(ctx, "cat -- "+marker)).To(Equal("keep"))
		Expect(hostRun(ctx, sshPID)).To(Equal(controlPID))
		reloaded := readConfig()
		Expect(reloaded.Current).To(BeEmpty())
		Expect(reloaded.Registries).To(BeEmpty())
		fmt.Fprintf(ginkgo.GinkgoWriter, "verified scoped Registry cleanup on %s:%s\n", host, port)
	})
})
