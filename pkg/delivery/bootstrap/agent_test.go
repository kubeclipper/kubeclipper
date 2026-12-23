package bootstrap

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	deliveryregistry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"

	certutils "github.com/kubeclipper/kubeclipper/pkg/utils/certs"
)

func TestSignAgentCertsUsesServerCA(t *testing.T) {
	pki := filepath.Join(t.TempDir(), "server", "pki")
	ca, key, err := certutils.NewCaCertAndKey(certutils.Config{Path: pki, BaseName: "ca", CommonName: "platform-ca", Year: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err = certutils.WriteCertAndKey(pki, "ca", ca, key); err != nil {
		t.Fatal(err)
	}
	// No CLI PKI exists: certificates must be signed using the server's CA.
	sources, err := signAgentCerts(pki, "172.16.131.208", "external-node")
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 3 || sources[0] != filepath.Join(pki, "ca.crt") {
		t.Fatalf("unexpected sources: %v", sources)
	}
	if _, err = tls.LoadX509KeyPair(sources[1], sources[2]); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(sources[1])
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(data)
	if block == nil {
		t.Fatal("missing certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if err = cert.CheckSignatureFrom(ca); err != nil {
		t.Fatal(err)
	}
	if err = cert.VerifyHostname("172.16.131.208"); err != nil {
		t.Fatal(err)
	}
	if cert.Subject.CommonName != "system:kc-agent:external-node" {
		t.Fatalf("unexpected subject: %s", cert.Subject.CommonName)
	}
	for _, source := range sources {
		if !strings.HasPrefix(source, pki+string(os.PathSeparator)) {
			t.Fatalf("certificate outside server PKI: %s", source)
		}
	}
}

func TestSignAgentCertsMissingServerCA(t *testing.T) {
	_, err := signAgentCerts(t.TempDir(), "172.16.131.208", "external-node")
	if err == nil || !strings.Contains(err.Error(), "load KubeClipper CA") {
		t.Fatalf("expected explicit missing CA error, got %v", err)
	}
}

func TestInstallRegistryConfig(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "package-registry.json")
	cfg := &deliveryregistry.Config{Registry: "registry.example.test/", Username: "test", Password: "test only"}
	require.NoError(t, InstallRegistryConfig(&sshutils.SSH{}, []string{"localhost"}, cfg, dest))
	info, err := os.Stat(dest)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	got, err := deliveryregistry.Load(dest)
	require.NoError(t, err)
	require.Equal(t, "registry.example.test", got.Registry)
	require.Equal(t, cfg.Password, got.Password)
}

func TestConcurrentHostReservation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "membership")
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make(chan error, 2)
	done := make(chan struct{})
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			release, err := ReserveHost(&sshutils.SSH{}, "localhost", path)
			results <- err
			if err == nil {
				<-done
				release()
			}
		}()
	}
	close(start)
	a, b := <-results, <-results
	close(done)
	wg.Wait()
	if (a == nil) == (b == nil) {
		t.Fatalf("expected one reservation, got %v and %v", a, b)
	}
}

func TestInstalledAgentUsesOriginalPort(t *testing.T) {
	meta, err := agentMetadata([]byte("agentID: original\napiServer:\n  logAddress: ':11223'\n"))
	require.NoError(t, err)
	require.Equal(t, "original", meta.AgentID)
	require.Equal(t, 11223, meta.AgentLogPort)
	_, err = agentMetadata([]byte("agentID: original\napiServer:\n  logAddress: ':0'\n"))
	require.Error(t, err)
}
