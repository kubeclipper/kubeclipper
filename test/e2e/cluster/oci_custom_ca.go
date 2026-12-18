package cluster

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"os"
	"path/filepath"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	kubev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/cert"
	"k8s.io/client-go/util/keyutil"
)

func createOCIRootCA(directory, name string) (bundle []byte, certPath, keyPath string) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	Expect(err).NotTo(HaveOccurred())
	root, err := cert.NewSelfSignedCACert(cert.Config{CommonName: name + "-root"}, key)
	Expect(err).NotTo(HaveOccurred())
	bundle = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.Raw})
	privateKey, err := keyutil.MarshalPrivateKeyToPEM(key)
	Expect(err).NotTo(HaveOccurred())

	certPath, keyPath = filepath.Join(directory, "ca.crt"), filepath.Join(directory, "ca.key")
	Expect(os.WriteFile(certPath, bundle, 0600)).To(Succeed())
	Expect(os.WriteFile(keyPath, privateKey, 0600)).To(Succeed())
	return bundle, certPath, keyPath
}

func checkOCICustomRootCA(ctx context.Context, downloaded *rest.Config, name string, bundle []byte, san string) {
	ginkgo.By("[2.1-16] Writing and reading a cluster marker over TLS verified against the caller's CA and SAN")
	config := ociControlPlaneTLSConfig(downloaded, bundle)
	config.ServerName = san
	writeOCIControlPlaneMarker(ctx, config, name)

	ginkgo.By("Rejecting the same endpoint with a hostname absent from the certificate")
	config.ServerName = "unexpected." + san
	client, err := kubernetes.NewForConfig(config)
	Expect(err).NotTo(HaveOccurred())
	_, err = client.CoreV1().ConfigMaps("default").Get(ctx, name, metav1.GetOptions{})
	Expect(err).To(MatchError(ContainSubstring("certificate is valid for")))
}

func checkOCIExternalControlPlane(ctx context.Context, downloaded *rest.Config, name, endpoint string, bundle []byte, san string) {
	ginkgo.By("[2.1-12] Writing a marker via the configured external IP and reading it via the additional DNS SAN")
	config := ociControlPlaneTLSConfig(downloaded, bundle)
	config.Host = endpoint
	config.ServerName = ""
	uid := writeOCIControlPlaneMarker(ctx, config, name)
	config.ServerName = san
	client, err := kubernetes.NewForConfig(config)
	Expect(err).NotTo(HaveOccurred())
	marker, err := client.CoreV1().ConfigMaps("default").Get(ctx, name, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	Expect(string(marker.UID)).To(Equal(uid))
	Expect(marker.Data).To(HaveKeyWithValue("cluster", name))
}

func ociControlPlaneTLSConfig(downloaded *rest.Config, bundle []byte) *rest.Config {
	config := rest.CopyConfig(downloaded)
	config.Insecure = false
	config.CAFile = ""
	config.CAData = bundle
	return config
}

func writeOCIControlPlaneMarker(ctx context.Context, config *rest.Config, name string) string {
	client, err := kubernetes.NewForConfig(config)
	Expect(err).NotTo(HaveOccurred())
	configs := client.CoreV1().ConfigMaps("default")
	created, err := configs.Create(ctx, &kubev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Data:       map[string]string{"cluster": name},
	}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
	marker, err := configs.Get(ctx, name, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	Expect(marker.UID).To(Equal(created.UID))
	Expect(marker.Data).To(HaveKeyWithValue("cluster", name))
	return string(marker.UID)
}
