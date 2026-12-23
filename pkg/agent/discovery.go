package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"k8s.io/klog/v2"

	"k8s.io/client-go/rest"

	"github.com/kubeclipper/kubeclipper/pkg/membership"
)

// routePool is shared by all client-go transports, including watches. Never
// replay a write: a lost response may mean the server committed the request.
type routePool struct {
	mu        sync.Mutex
	urls      []string
	preferred string
}

func (p *routePool) routes() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	routes := slices.Clone(p.urls)
	if i := slices.Index(routes, p.preferred); i > 0 {
		routes[0], routes[i] = routes[i], routes[0]
	}
	return routes
}
func (p *routePool) install(items []membership.Endpoint) bool {
	var ready, standby []string
	seen := map[string]bool{}
	for _, item := range items {
		if seen[item.URL] {
			continue
		}
		seen[item.URL] = true
		u, err := url.Parse(item.URL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return false
		}
		if item.Ready {
			ready = append(ready, item.URL)
		} else {
			standby = append(standby, item.URL)
		}
	}
	if len(items) == 0 {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(ready) > 0 && !slices.Contains(ready, p.preferred) {
		p.preferred = ""
	}
	// Discovery only returns active installations. Keep temporarily
	// unavailable peers behind ready peers for failover.
	p.urls = slices.Concat(ready, standby)
	return true
}

type routed struct {
	*routePool
	base http.RoundTripper
}

func (t routed) RoundTrip(req *http.Request) (*http.Response, error) {
	routes := t.routes()
	for i, raw := range routes {
		u, err := url.Parse(raw)
		if err != nil {
			return nil, err
		}
		clone := req.Clone(req.Context())
		clone.URL.Host = u.Host
		clone.Host = u.Host
		resp, err := t.base.RoundTrip(clone)
		failed := err != nil || resp.StatusCode == 502 || resp.StatusCode == 503 || resp.StatusCode == 504
		t.mu.Lock()
		if !failed {
			t.preferred = raw
		} else if len(routes) > 1 {
			t.preferred = routes[(i+1)%len(routes)]
		}
		t.mu.Unlock()
		if !failed || req.Method != http.MethodGet || i+1 == len(routes) || req.Context().Err() != nil {
			return resp, err
		}
		if resp != nil {
			resp.Body.Close()
		}
	}
	return nil, fmt.Errorf("missing API endpoints")
}

const (
	discoveryTimeout  = 12 * time.Second
	maxDiscoveryBytes = 64 << 10
)

func (p *routePool) refresh(client *http.Client, path string) {
	ctx, cancel := context.WithTimeout(context.Background(), discoveryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.routes()[0]+membership.Path+"/serverendpoints", http.NoBody)
	if err != nil {
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDiscoveryBytes+1))
	var items []membership.Endpoint
	if err != nil || len(data) > maxDiscoveryBytes || json.Unmarshal(data, &items) != nil || !p.install(items) || path == "" {
		return
	}
	if old, e := os.ReadFile(path); e == nil && bytes.Equal(old, data) {
		return
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".servers-*")
	if err != nil {
		return
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	closeErr := f.Close()
	if err == nil && closeErr == nil {
		if err := os.Rename(f.Name(), path); err != nil {
			klog.Warningf("Cannot cache server endpoints: %v", err)
		}
	}
}
func (s *Server) discover(c *rest.Config, stop <-chan struct{}) error {
	a := s.Config.APIServer
	if a.CAFile == "" || a.ServerName == "" {
		return nil
	}
	p := &routePool{}
	var initial []membership.Endpoint
	for _, endpoint := range append([]string{a.Endpoint}, a.Endpoints...) {
		initial = append(initial, membership.Endpoint{URL: endpoint, Ready: true})
	}
	path := filepath.Join(filepath.Dir(a.CAFile), "server-endpoints.json")
	if !p.seed(path, initial) {
		return fmt.Errorf("invalid HTTPS API endpoints")
	}
	if c.Dial == nil {
		c.Dial = (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	c.Wrap(func(base http.RoundTripper) http.RoundTripper { return routed{p, base} })
	client, err := rest.HTTPClientFor(c)
	if err != nil {
		return err
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	go func() {
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		for {
			p.refresh(client, path)
			select {
			case <-stop:
				return
			case <-tick.C:
			}
		}
	}()
	return nil
}

func (p *routePool) seed(path string, initial []membership.Endpoint) bool {
	data, err := os.ReadFile(path)
	var cached []membership.Endpoint
	if err == nil && json.Unmarshal(data, &cached) == nil && p.install(cached) {
		return true
	}
	return p.install(initial)
}
