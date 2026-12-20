package oci

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"time"

	"github.com/google/uuid"
	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kubeclipper/kubeclipper/pkg/authentication/auth"
	"github.com/kubeclipper/kubeclipper/pkg/authentication/mfa"
	"github.com/kubeclipper/kubeclipper/pkg/authentication/oauth"
	apierror "github.com/kubeclipper/kubeclipper/pkg/errors"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	iamv1 "github.com/kubeclipper/kubeclipper/pkg/scheme/iam/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/test/framework"
)

var _ = ginkgo.Describe("[OCI-MFA] [Serial]", func() {
	f := framework.NewDefaultFramework("oci-mfa")

	ginkgo.It("[4-08c] requires, expires and consumes MFA challenges on the candidate platform", func() {
		Expect(os.Getenv("KC_E2E_DISPOSABLE_PLATFORM")).To(Equal("1"))
		// Read the existing fake-SMS sink from the dedicated server's local journal.
		unit := os.Getenv("KC_E2E_MFA_UNIT")
		Expect(unit).To(MatchRegexp(`^[a-zA-Z0-9][a-zA-Z0-9_.@-]*\.service$`))
		codeTTL, err := time.ParseDuration(os.Getenv("KC_E2E_MFA_CODE_TTL"))
		Expect(err).NotTo(HaveOccurred())
		Expect(codeTTL).To(BeNumerically(">=", 10*time.Second))
		Expect(codeTTL).To(BeNumerically("<=", 60*time.Second))
		ctx, cancel := context.WithTimeout(context.Background(), 17*time.Minute)
		defer cancel()
		version, err := f.Client.Version(ctx)
		Expect(err).NotTo(HaveOccurred())
		revision := os.Getenv("KC_E2E_BACKEND_REVISION")
		Expect(revision).To(MatchRegexp(`^[0-9a-f]{40}$`))
		Expect(version.GitCommit).To(Equal(revision))

		base := f.Client.Scheme() + "://" + f.Client.Host()
		post := func(path, contentType string, body []byte, status int, result interface{}) {
			call, done := context.WithTimeout(ctx, 15*time.Second)
			defer done()
			req, err := http.NewRequestWithContext(call, http.MethodPost, base+path, bytes.NewReader(body))
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Content-Type", contentType)
			res, err := f.Client.HTTPClient().Do(req)
			Expect(err).NotTo(HaveOccurred())
			defer res.Body.Close()
			Expect(res.StatusCode).To(Equal(status), "POST %s", path)
			if result != nil {
				err := json.NewDecoder(res.Body).Decode(result)
				Expect(err == nil).To(BeTrue(), "decode %s response", path)
			}
		}
		jsonPost := func(path string, data interface{}, status int, result interface{}) {
			body, err := json.Marshal(data)
			Expect(err == nil).To(BeTrue(), "encode %s request", path)
			post(path, "application/json", body, status, result)
		}
		challenge := func(login kc.LoginRequest) mfa.UserMFAProvider {
			var response struct {
				auth.UserMFAProviders
				AccessToken string `json:"access_token"`
			}
			jsonPost("/oauth/login", login, http.StatusPreconditionRequired, &response)
			Expect(response.AccessToken == "").To(BeTrue(), "password alone must not issue an access token")
			Expect(response.Providers).To(HaveLen(1))
			provider := response.Providers[0]
			Expect(provider.Type).To(Equal("fake_sms"))
			Expect(provider.Token != "").To(BeTrue(), "MFA challenge is present")
			Expect(provider.Value != "").To(BeTrue(), "MFA challenge identifies the masked recipient")
			return provider
		}
		send := func(provider mfa.UserMFAProvider, status int) {
			jsonPost("/oauth/verification-code", provider, status, nil)
		}
		verify := func(provider mfa.UserMFAProvider, code string, status int) oauth.Token {
			values := url.Values{"grant_type": {"mfa"}, "mfa_provider": {provider.Type}, "token": {provider.Token}, "code": {code}}
			var token oauth.Token
			post("/oauth/token", "application/x-www-form-urlencoded", []byte(values.Encode()), status, &token)
			Expect(token.AccessToken != "").To(Equal(status == http.StatusOK), "access token issuance")
			return token
		}
		var names []string
		defer func() {
			cleanup, done := context.WithTimeout(context.Background(), 30*time.Second)
			defer done()
			for _, name := range names {
				Expect(f.Client.DeleteUser(cleanup, name)).To(Succeed())
			}
		}()
		loginUser := func() (kc.LoginRequest, string) {
			id := uuid.New()
			name := "oci-mfa-" + id.String()[:8]
			phone := fmt.Sprintf("199%08d", binary.BigEndian.Uint32(id[:4])%100000000)
			login := kc.LoginRequest{Username: name, Password: "Kc7-" + uuid.New().String()[:12]}
			_, err := f.Client.CreateUser(ctx, &iamv1.User{
				ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{common.RoleAnnotation: "platform-view"}},
				Spec:       iamv1.UserSpec{Email: name + "@example.test", Phone: phone, EncryptedPassword: login.Password},
			})
			Expect(err).NotTo(HaveOccurred())
			names = append(names, name)
			return login, phone
		}
		readCode := func(phone string, since time.Time) string {
			pattern := regexp.MustCompile(`fake SMS Verification code:([0-9]{6}) phone: ` + phone + `[[:space:]]`)
			var code string
			Eventually(func() error {
				call, done := context.WithTimeout(ctx, 3*time.Second)
				defer done()
				out, err := exec.CommandContext(call, "journalctl", "--unit", unit, "--since", "@"+fmt.Sprint(since.Unix()), "--output=cat", "--no-pager").Output()
				if err != nil {
					return fmt.Errorf("read candidate SMS journal: %w", err)
				}
				codes := pattern.FindAllSubmatch(out, -1)
				if len(codes) == 0 {
					return fmt.Errorf("waiting for the test user's SMS")
				}
				code = string(codes[len(codes)-1][1])
				return nil
			}, 8*time.Second, 250*time.Millisecond).Should(Succeed())
			return code
		}
		waitUntil := func(deadline time.Time) {
			timer := time.NewTimer(time.Until(deadline))
			defer timer.Stop()
			select {
			case <-ctx.Done():
				ginkgo.Fail("timed out waiting for real MFA expiry")
			case <-timer.C:
			}
		}

		ginkgo.By("Obtaining a password challenge without access to the protected API")
		login, phone := loginUser()
		invalid := login
		invalid.Password += "-invalid"
		jsonPost("/oauth/login", invalid, http.StatusUnauthorized, nil)
		expiring := challenge(login)
		issued := time.Now()
		provider := challenge(login)
		viewer := func(token string) *kc.Client {
			client, err := kc.NewClientWithOpts(kc.WithEndpoint(base), kc.WithBearerAuth(token), kc.WithHTTPClient(f.Client.HTTPClient()))
			Expect(err).NotTo(HaveOccurred())
			return client
		}
		_, err = viewer(provider.Token).ListClusters(ctx, kc.Queries{})
		Expect(apierror.CodeForError(err)).To(Equal(int32(http.StatusUnauthorized)))
		since := time.Now()
		send(provider, http.StatusOK)
		code := readCode(phone, since)
		send(provider, http.StatusTooManyRequests)
		incorrect := "000000"
		if code == incorrect {
			incorrect = "999999"
		}
		verify(provider, incorrect, http.StatusUnauthorized)

		ginkgo.By("Using the issued access token and refusing to reuse its challenge")
		token := verify(provider, code, http.StatusOK)
		_, err = viewer(token.AccessToken).ListClusters(ctx, kc.Queries{})
		Expect(err).NotTo(HaveOccurred())
		verify(provider, code, http.StatusUnauthorized)
		consumed := provider

		ginkgo.By("Rejecting an expired SMS and allowing a fresh one after the send interval")
		login, phone = loginUser()
		provider = challenge(login)
		since = time.Now()
		send(provider, http.StatusOK)
		sent := time.Now()
		code = readCode(phone, since)
		waitUntil(sent.Add(codeTTL + time.Second))
		verify(provider, code, http.StatusUnauthorized)
		waitUntil(sent.Add(61 * time.Second))
		send(consumed, http.StatusNotFound)
		since = time.Now()
		send(provider, http.StatusOK)
		token = verify(provider, readCode(phone, since), http.StatusOK)
		_, err = viewer(token.AccessToken).ListClusters(ctx, kc.Queries{})
		Expect(err).NotTo(HaveOccurred())

		ginkgo.By("Rejecting an unconsumed password challenge after its real 15-minute TTL")
		waitUntil(issued.Add(15*time.Minute + 5*time.Second))
		send(expiring, http.StatusNotFound)
	})
})
