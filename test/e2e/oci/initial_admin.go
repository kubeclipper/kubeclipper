package oci

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/kubeclipper/kubeclipper/pkg/constatns"
	apierror "github.com/kubeclipper/kubeclipper/pkg/errors"
	serverconfig "github.com/kubeclipper/kubeclipper/pkg/server/config"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/pkg/utils/certs"
)

var _ = ginkgo.Describe("[OCI-InitialAdmin] [Serial]", func() {
	ginkgo.It("[1.3-12] authenticates a fresh platform with the configured initial administrator password", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		server := os.Getenv("KC_E2E_SERVER_BINARY")
		etcd := os.Getenv("KC_E2E_ETCD_BINARY")
		Expect(filepath.IsAbs(server)).To(BeTrue(), "set KC_E2E_SERVER_BINARY to the absolute candidate server executable")
		Expect(filepath.IsAbs(etcd)).To(BeTrue(), "set KC_E2E_ETCD_BINARY to the absolute etcd executable")
		systemConfigs, err := filepath.Glob(filepath.Join(serverconfig.DefaultConfigurationPath, serverconfig.DefaultConfigurationName+".*"))
		Expect(err).NotTo(HaveOccurred())
		Expect(systemConfigs).To(BeEmpty(), "run this fresh-platform spec on a runner without a system-wide kc-server configuration")

		workspace, err := os.MkdirTemp("", "kc-oci-initial-admin-")
		Expect(err).NotTo(HaveOccurred())
		defer os.RemoveAll(workspace)

		// Reserve all three ports together to prevent duplicate assignments.
		listeners := make([]net.Listener, 3)
		for i := range listeners {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			Expect(err).NotTo(HaveOccurred())
			defer listener.Close()
			listeners[i] = listener
		}
		etcdURL := "http://" + listeners[0].Addr().String()
		peerURL := "http://" + listeners[1].Addr().String()
		port := listeners[2].Addr().(*net.TCPAddr).Port
		endpoint := "https://" + listeners[2].Addr().String()
		ca, caKey, err := certs.NewCaCertAndKey(certs.Config{CommonName: "oci-initial-admin-ca", Year: 1})
		Expect(err).NotTo(HaveOccurred())
		Expect(certs.WriteCert(workspace, "ca", ca)).To(Succeed())
		serverCert, serverKey, err := certs.NewCaCertAndKeyFromRoot(certs.Config{
			CommonName: "system:kc-server",
			Year:       1,
			AltNames: certs.AltNames{
				DNSNames: map[string]string{"api": "server.kubeclipper.io"},
				IPs:      map[string]net.IP{"loopback": net.IPv4(127, 0, 0, 1)},
			},
			Usages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		}, ca, caKey)
		Expect(err).NotTo(HaveOccurred())
		Expect(certs.WriteCertAndKey(workspace, "server", serverCert, serverKey)).To(Succeed())
		password := "Kc7-" + string(uuid.NewUUID())[:8]
		config := fmt.Sprintf(`generic:
  bindAddress: 127.0.0.1
  insecurePort: 0
  securePort: %d
  caCertFile: ca.crt
  tlsCertFile: server.crt
  tlsPrivateKey: server.key
authentication:
  jwtSecret: "%s"
  initialPassword: "%s"
etcd:
  serverList:
  - %s
`, port, uuid.NewUUID(), password, etcdURL)
		Expect(os.WriteFile(filepath.Join(workspace, serverconfig.DefaultConfigurationName+".yaml"), []byte(config), 0600)).To(Succeed())

		ginkgo.By("Starting real etcd and the candidate server with an empty database")
		Expect(listeners[0].Close()).To(Succeed())
		Expect(listeners[1].Close()).To(Succeed())
		etcdProcess := exec.CommandContext(ctx, etcd,
			"--name", "initial-admin", "--data-dir", filepath.Join(workspace, "etcd"),
			"--listen-client-urls", etcdURL, "--advertise-client-urls", etcdURL,
			"--listen-peer-urls", peerURL, "--initial-advertise-peer-urls", peerURL,
			"--initial-cluster", "initial-admin="+peerURL)
		etcdDone, stopEtcd := startInitialAdminProcess(etcdProcess, workspace, "etcd")
		defer stopEtcd()
		Expect(listeners[2].Close()).To(Succeed())
		serverProcess := exec.CommandContext(ctx, server, "serve")
		serverDone, stopServer := startInitialAdminProcess(serverProcess, workspace, "kc-server")
		defer stopServer()
		client, err := kc.NewClientWithOpts(kc.WithEndpoint(endpoint), kc.WithCAData(certs.EncodeCertPEM(ca)))
		Expect(err).NotTo(HaveOccurred())
		err = wait.PollImmediateWithContext(ctx, time.Second, time.Minute, func(ctx context.Context) (bool, error) {
			select {
			case <-etcdDone:
				return false, errors.New("the test etcd exited before readiness")
			case <-serverDone:
				return false, errors.New("the candidate server exited before readiness")
			default:
				request, done := context.WithTimeout(ctx, 3*time.Second)
				defer done()
				return client.Healthz(request) == nil, nil
			}
		})
		Expect(err).NotTo(HaveOccurred(), "waiting for the fresh platform")
		requirePlatformCandidate(ctx, client)

		ginkgo.By("Logging in with the configured password and checking the returned identity on a protected API")
		token, err := client.Login(ctx, kc.LoginRequest{Username: constatns.DefaultAdminUser, Password: password})
		Expect(err).NotTo(HaveOccurred())
		Expect(token.AccessToken != "").To(BeTrue(), "login issued an access token")
		authenticated, err := kc.NewClientWithOpts(kc.WithEndpoint(endpoint), kc.WithCAData(certs.EncodeCertPEM(ca)), kc.WithBearerAuth(token.AccessToken))
		Expect(err).NotTo(HaveOccurred())
		users, err := authenticated.DescribeUser(ctx, constatns.DefaultAdminUser)
		Expect(err).NotTo(HaveOccurred())
		Expect(users.Items).To(HaveLen(1))
		Expect(users.Items[0].Name).To(Equal(constatns.DefaultAdminUser))
		Expect(users.Items[0].UID).NotTo(BeEmpty())
		_, err = client.DescribeUser(ctx, constatns.DefaultAdminUser)
		Expect(apierror.CodeForError(err)).To(Equal(int32(http.StatusForbidden)), "the anonymous identity has no IAM access")

		ginkgo.By("Checking that the default and incorrect passwords are rejected")
		for _, badPassword := range []string{constatns.DefaultAdminUserPass, "Wrong1Password"} {
			rejected, err := client.Login(ctx, kc.LoginRequest{Username: constatns.DefaultAdminUser, Password: badPassword})
			Expect(apierror.CodeForError(err)).To(Equal(int32(http.StatusUnauthorized)))
			Expect(rejected == nil).To(BeTrue(), "a refused login must issue no tokens")
		}
	})
})

func startInitialAdminProcess(cmd *exec.Cmd, workspace, name string) (<-chan struct{}, func()) {
	log, err := os.OpenFile(filepath.Join(workspace, name+".log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	Expect(err).NotTo(HaveOccurred())
	cmd.Dir = workspace
	cmd.Stdout, cmd.Stderr = log, log
	err = cmd.Start()
	_ = log.Close()
	Expect(err).NotTo(HaveOccurred(), "start %s", name)
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	return exited, func() {
		err := cmd.Process.Kill()
		<-exited
		if !errors.Is(err, os.ErrProcessDone) {
			Expect(err).NotTo(HaveOccurred(), "stop %s", name)
		}
	}
}
