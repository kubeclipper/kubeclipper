// agentfaultproxy forwards one dedicated Agent's mTLS API connection during E2E fault tests.
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"sigs.k8s.io/yaml"
)

const tasksPath = "/api/operations.kubeclipper.io/v1alpha1/operationtasks"

var dropResponse = errors.New("discard committed fixture response")

type proxyState struct {
	mu          sync.Mutex
	dropTask    string
	dropped     int
	expireNext  bool
	expired     int
	listed      int
	activeWatch context.CancelFunc
	watchID     int
}

func main() {
	if len(os.Args) != 3 {
		log.Fatal("usage: agentfaultproxy <agent config> <private working directory>")
	}
	if err := run(os.Args[1], os.Args[2]); err != nil {
		log.Fatal(err)
	}
}

func run(source, work string) error {
	raw, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	var config map[string]any
	if err := yaml.Unmarshal(raw, &config); err != nil {
		return err
	}
	api, ok := config["apiServer"].(map[string]any)
	if !ok {
		return fmt.Errorf("agent configuration must include apiServer")
	}
	endpoint, _ := api["endpoint"].(string)
	upstreamURL, err := url.Parse(endpoint)
	if err != nil || upstreamURL.Scheme != "https" || upstreamURL.Host == "" {
		return fmt.Errorf("agent upstream must be HTTPS")
	}
	agentID, _ := config["agentID"].(string)
	caFile, _ := api["caFile"].(string)
	certFile, _ := api["certFile"].(string)
	keyFile, _ := api["keyFile"].(string)
	serverName, _ := api["serverName"].(string)
	agentCert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return err
	}
	ca, err := os.ReadFile(caFile)
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return fmt.Errorf("agent upstream CA is empty")
	}
	fixtureCert := filepath.Join(work, "proxy.crt")
	bundleFile := filepath.Join(work, "ca-bundle.crt")
	fixtureCA, err := os.ReadFile(fixtureCert)
	if err != nil {
		return err
	}
	if err := os.WriteFile(bundleFile, append(append(ca, '\n'), fixtureCA...), 0600); err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	proxyURL := "https://" + listener.Addr().String()
	controlListener, err := net.Listen("unix", filepath.Join(work, "control.sock"))
	if err != nil {
		return err
	}
	defer controlListener.Close()

	state := &proxyState{}
	proxy := httputil.NewSingleHostReverseProxy(upstreamURL)
	proxy.Transport = &http.Transport{
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12, RootCAs: roots, Certificates: []tls.Certificate{agentCert}, ServerName: serverName,
		},
	}
	proxy.ModifyResponse = state.handleResponse
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		if errors.Is(err, dropResponse) || errors.Is(err, context.Canceled) {
			panic(http.ErrAbortHandler)
		}
		http.Error(w, "fixture upstream unavailable", http.StatusBadGateway)
	}
	server := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if len(r.TLS.PeerCertificates) == 0 || r.TLS.PeerCertificates[0].Subject.CommonName != "system:kc-agent:"+agentID {
				http.Error(w, "unexpected fixture client", http.StatusForbidden)
				return
			}
			// Discovery must keep the Agent behind the fault proxy.
			if r.URL.Path == "/api/core.kubeclipper.io/v1/serverendpoints" {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `[{"url":%q,"ready":true}]`, proxyURL)
				return
			}
			state.forward(proxy, w, r)
		}),
	}
	control := &http.Server{Handler: http.HandlerFunc(state.control), ReadHeaderTimeout: 3 * time.Second}
	go func() {
		if err := control.Serve(controlListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("fixture control server stopped: %v", err)
		}
	}()

	delete(api, "endpoints")
	api["endpoint"], api["serverName"], api["caFile"] = proxyURL, "127.0.0.1", bundleFile
	rendered, err := yaml.Marshal(config)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(work, "agent.yaml"), rendered, 0600); err != nil {
		return err
	}
	return server.ServeTLS(listener, fixtureCert, filepath.Join(work, "proxy.key"))
}

func (s *proxyState) forward(proxy *httputil.ReverseProxy, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.Path != tasksPath {
		proxy.ServeHTTP(w, r)
		return
	}
	s.mu.Lock()
	if r.URL.Query().Get("watch") != "true" {
		s.listed++
		s.mu.Unlock()
		proxy.ServeHTTP(w, r)
		return
	}
	if s.expireNext {
		s.expireNext = false
		s.expired++
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusGone)
		_, _ = io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Expired","message":"fixture resourceVersion expired","code":410}`)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	s.watchID++
	id := s.watchID
	s.activeWatch = cancel
	s.mu.Unlock()
	defer cancel()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.watchID == id {
			s.activeWatch = nil
		}
	}()
	proxy.ServeHTTP(w, r.WithContext(ctx))
}

func (s *proxyState) handleResponse(response *http.Response) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dropTask == "" || response.StatusCode != http.StatusOK || response.Request.Method != http.MethodPut ||
		response.Request.URL.Path != tasksPath+"/"+s.dropTask+"/status" {
		return nil
	}
	data, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		return err
	}
	var task struct {
		Status struct{ Phase string }
	}
	if json.Unmarshal(data, &task) == nil && task.Status.Phase == "Succeeded" {
		s.dropTask = ""
		s.dropped++
		return dropResponse
	}
	response.Body = io.NopCloser(bytes.NewReader(data))
	return nil
}

func (s *proxyState) control(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Method == http.MethodPost {
		switch {
		case r.URL.Path == "/expire-watch" && s.activeWatch != nil:
			s.expireNext = true
			s.activeWatch()
		case strings.HasPrefix(r.URL.Path, "/drop-task/") && len(strings.Split(r.URL.Path, "/")) == 3:
			s.dropTask = strings.TrimPrefix(r.URL.Path, "/drop-task/")
		default:
			http.Error(w, "no matching active fixture stream", http.StatusConflict)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"dropped": s.dropped, "expired": s.expired, "listed": s.listed,
		"watches": s.watchID, "watchActive": s.activeWatch != nil,
	})
}
