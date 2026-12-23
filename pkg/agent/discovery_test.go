package agent

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/kubeclipper/kubeclipper/pkg/membership"
)

type discoveryTransport func(*http.Request) (*http.Response, error)

func (f discoveryTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

//nolint:gocyclo // Keep the ordered scenario and its assertions together.
func TestDiscoveryFailover(t *testing.T) {
	p := &routePool{}
	for _, method := range []string{"GET", "POST"} {
		p.preferred = ""
		p.install([]membership.Endpoint{{URL: "https://old"}, {URL: "https://a", Ready: true}, {URL: "https://b", Ready: true}})
		var calls []string
		rt := routed{p, discoveryTransport(func(r *http.Request) (*http.Response, error) {
			calls = append(calls, r.URL.Host)
			status := 200
			if r.URL.Host == "a" {
				status = 503
			}
			return &http.Response{StatusCode: status, Body: http.NoBody}, nil
		})}
		req, err := http.NewRequestWithContext(t.Context(), method, "https://old/path", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := rt.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		if err = resp.Body.Close(); err != nil {
			t.Fatal(err)
		}
		if len(p.routes()) != 3 || p.routes()[0] != "https://b" || calls[0] != "a" || method == "GET" && len(calls) != 2 || method == "POST" && len(calls) != 1 {
			t.Fatal(method, calls, p.routes(), err)
		}
	}
	if p.install(nil) || p.install([]membership.Endpoint{{URL: "http://bad"}}) || p.routes()[0] != "https://b" {
		t.Fatal("invalid discovery discarded last routes")
	}
}

func TestDiscoveryKeepsStandbyAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "endpoints")
	if err := os.WriteFile(path, []byte("[{\"url\":\"https://b\"},{\"url\":\"https://a\",\"ready\":true}]"), 0600); err != nil {
		t.Fatal(err)
	}
	p := &routePool{}
	if !p.seed(path, []membership.Endpoint{{URL: "https://retired"}}) || !slices.Equal(p.routes(), []string{"https://a", "https://b"}) {
		t.Fatal(p.routes())
	}
	p.install([]membership.Endpoint{{URL: "https://a"}, {URL: "https://b", Ready: true}})
	if p.routes()[0] != "https://b" {
		t.Fatal(p.routes())
	}
}
