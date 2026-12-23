package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const nodeFixture = `{"metadata":{"name":"node-a","uid":"u1","resourceVersion":"10"},"status":{"ipv4DefaultIP":"10.0.0.1"}}`

func TestGetColumns(t *testing.T) {
	for _, tc := range []struct{ args, body, want string }{
		{"nodes -c ip,ID", `{"items":[` + nodeFixture + `]}`, "IP         ID\n10.0.0.1   node-a\n"},
		{"node node-a --columns id --no-headers", nodeFixture, "node-a\n"},
		{"node --no-headers -c ip", `{"items":[]}`, ""},
		{"node -c id,ip", `{"items":[]}`, "ID   IP\n"},
		{"cluster -c name,status", `{"items":[{"metadata":{"name":"demo"},"status":{"phase":"Running"}}]}`, "NAME   STATUS\ndemo   Running\n"},
		{"user -c display_name", `{"items":[{"spec":{"displayName":"A\nB\tC"}}]}`, "DISPLAY_NAME\nA\\nB\\tC\n"},
		{"role -c name", `{"items":[{"metadata":{"name":"admin"}}]}`, "NAME\nadmin\n"},
		{"configmap -c name", `{"items":[{"metadata":{"name":"config"}}]}`, "NAME\nconfig\n"},
		{"registries -c name", `{"items":[{"metadata":{"name":"repo"}}]}`, "NAME\nrepo\n"},
	} {
		t.Run(tc.args, func(t *testing.T) {
			cmd, out, _ := releaseCommand(t, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, tc.body) }, strings.Fields("get "+tc.args)...)
			if err := cmd.Execute(); err != nil || out.String() != tc.want {
				t.Fatalf("got %q, %v, want %q", out.String(), err, tc.want)
			}
		})
	}
}

func TestWatchNodeColumns(t *testing.T) {
	cmd, out, _ := releaseCommand(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("labelSelector") != "pool=worker" {
			t.Error("selector lost")
		}
		if r.URL.Query().Get("watch") != "true" {
			fmt.Fprintf(w, `{"items":[%s]}`, nodeFixture)
			return
		}
		for _, event := range []string{"ADDED", "MODIFIED", "DELETED", "ADDED"} {
			fmt.Fprintf(w, `{"type":%q,"object":%s}`, event, nodeFixture)
		}
		fmt.Fprint(w, `{"type":"ERROR","object":{"message":"test end"}}`)
	}, "get", "node", "-l", "pool=worker", "-w", "-c", "id,ip")
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "test end") {
		t.Fatalf("expected watch error, got %v", err)
	}
	var want strings.Builder
	want.WriteString("EVENT\tID\tIP\n")
	for _, event := range []string{"CURRENT", "MODIFIED", "DELETED", "ADDED"} {
		want.WriteString(event + "\tnode-a\t10.0.0.1\n")
	}
	if out.String() != want.String() {
		t.Fatalf("got %q, want %q", out.String(), want.String())
	}
}

func TestCLIRejectsInvalidFlagsBeforeRequest(t *testing.T) {
	for _, args := range []string{
		"get node -c missing", "get node -c ip,IP", "get node --columns=", "get node -c id,",
		"get node -o json -c ip", "get node --no-headers -o yaml", "delivery-policy apply -f missing -o invalid",
		"set cluster demo -o invalid", "version -o invalid",
	} {
		cmd, _, _ := releaseCommand(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }, strings.Fields(args)...)
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "column") && !strings.Contains(err.Error(), "output") {
			t.Errorf("%s: %v", args, err)
		}
	}
}

func TestCLIClientVersion(t *testing.T) {
	cmd, out, _ := releaseCommand(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }, "version", "--client", "-o", "short")
	if err := cmd.Execute(); err != nil || !strings.HasPrefix(out.String(), "kcctl version:") {
		t.Fatalf("client version: %q %v", out, err)
	}
}

func TestCLIUsageErrors(t *testing.T) {
	for _, args := range []string{
		"login typo", "login -H local", "login -u test",
		"version typo", "create typo", "operation typo", "cluster typo", "resource typo", "set typo", "delivery-policy typo",
		"registry delete typo", "registry list --number -1 --node localhost", "cluster convert typo", "completion bad",
	} {
		cmd := NewKubeClipperCommand(strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{})
		cmd.SetArgs(strings.Fields(args))
		if err := cmd.Execute(); err == nil {
			t.Errorf("expected error for %s", args)
		}
	}
}

func TestRegistryHealthFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/" || r.Method != http.MethodGet {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	for _, args := range []string{"list", "delete --name test --tag v1"} {
		cmd := NewKubeClipperCommand(strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{})
		addr := server.Listener.Addr().String()
		host, port, _ := strings.Cut(addr, ":")
		cmd.SetArgs(append(strings.Fields("registry "+args), "--node", host, "--registry-port", port))
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "health check") {
			t.Errorf("%s: %v", args, err)
		}
	}
}

func TestRegistryListLimit(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/":
			fmt.Fprint(w, "{}")
		case "/v2/_catalog":
			fmt.Fprint(w, `{"repositories":["first","second"]}`)
		case "/v2/demo/tags/list":
			fmt.Fprint(w, `{"name":"demo","tags":["first","second"]}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	host, port, _ := strings.Cut(server.Listener.Addr().String(), ":")
	for _, args := range []string{"--type repository", "--type image --name demo"} {
		out := &bytes.Buffer{}
		cmd := NewKubeClipperCommand(strings.NewReader(""), out, &bytes.Buffer{})
		cmd.SetArgs(append(strings.Fields("registry list "+args), "--node", host, "--registry-port", port, "--number", "1", "-o", "json"))
		if err := cmd.Execute(); err != nil || !strings.Contains(out.String(), "first") || strings.Contains(out.String(), "second") {
			t.Errorf("%s: %q, %v", args, out, err)
		}
	}
}

func TestClusterUpgradeVersionValidation(t *testing.T) {
	cmd, _, _ := releaseCommand(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") },
		"cluster", "upgrade", "--cluster-name", "demo", "--version", "v1x38x0")
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "invalid Kubernetes version") {
		t.Fatalf("expected invalid version, got %v", err)
	}
}

func TestCLISetClusterOutput(t *testing.T) {
	for _, format := range []string{"json", "yaml"} {
		cmd, out, _ := releaseCommand(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				fmt.Fprint(w, `{"metadata":{"name":"demo"}}`)
			case http.MethodPut:
				w.WriteHeader(http.StatusOK)
			default:
				t.Errorf("unexpected method %s", r.Method)
			}
		}, "set", "cluster", "demo", "--external-ip", "10.0.0.1", "-o", format)
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		result := decodeDocument(t, format, out.Bytes())
		if result["name"] != "demo" || result["result"] != "updated" {
			t.Fatalf("unexpected result %v", result)
		}
	}
}

func TestGetDefaultTable(t *testing.T) {
	cmd, out, _ := releaseCommand(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"items":[%s]}`, nodeFixture)
	}, "get", "nodes")
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 || strings.Join(strings.Fields(lines[0]), " ") != "ID HOSTNAME REGION IP OS/ARCH CPU MEM" ||
		strings.Index(lines[0], "IP") != strings.Index(lines[1], "10.0.0.1") {
		t.Fatalf("unexpected table %q", out.String())
	}
}

func TestLoginPasswordFlag(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var login struct{ Username, Password string }
		if err := json.NewDecoder(r.Body).Decode(&login); err != nil || login.Username != "test" || login.Password != "test-only" {
			t.Error("incorrect login request")
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	out, errOut := &bytes.Buffer{}, &bytes.Buffer{}
	cmd := NewKubeClipperCommand(strings.NewReader(""), out, errOut)
	cmd.SetArgs([]string{"login", "-H", server.URL, "-u", "test", "-p", "test-only"})
	if err := cmd.Execute(); err == nil || !strings.Contains(errOut.String(), "WARNING") || out.Len() != 0 || strings.Contains(errOut.String(), "test-only") {
		t.Fatal("expected login failure and a warning on stderr")
	}
}

func TestWatchResumesAndDistinguishesRecreatedNode(t *testing.T) {
	var calls int
	cmd, out, _ := releaseCommand(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("watch") != "true" {
			fmt.Fprintf(w, `{"resourceVersion":"12","items":[%s]}`, nodeFixture)
			return
		}
		calls++
		if calls == 1 {
			if q.Get("resourceVersion") != "12" {
				t.Errorf("expected list version, got %s", r.URL)
			}
			newNode := strings.NewReplacer("u1", "u2", `"10"`, `"14"`).Replace(nodeFixture)
			fmt.Fprintf(w, `{"type":"ADDED","object":%s}`, newNode)
			return
		}
		if q.Get("resourceVersion") != "14" {
			t.Errorf("expected last event version, got %s", r.URL)
		}
		fmt.Fprint(w, `{"type":"ERROR","object":{"message":"stop"}}`)
	}, "get", "nodes", "-w", "-c", "id")
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "stop") {
		t.Fatalf("unexpected watch result: %v", err)
	}
	if !strings.Contains(out.String(), "ADDED\tnode-a") {
		t.Fatalf("missed recreation: %s", out)
	}
}

func TestRejectInvalidNetworkAndSelectors(t *testing.T) {
	for args, want := range map[string]string{
		"get node a -l pool=worker":                                           "selector",
		"get node a -w --field-selector metadata.name=b":                      "selector",
		"join --agent 10.0.0.1 --ip-detect interface=[":                       "--ip-detect",
		"join --agent 10.0.0.1 --node-ip-detect cidr=abc":                     "--node-ip-detect",
		"create cluster --name demo --master a --calico-ip-detect can-reach=": "--calico-ip-detect",
	} {
		cmd, _, _ := releaseCommand(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }, strings.Fields(args)...)
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", args, err)
		}
	}
}

func TestWatchExpiredVersionRefreshesSnapshot(t *testing.T) {
	stage := 0
	cmd, out, _ := releaseCommand(t, func(w http.ResponseWriter, r *http.Request) {
		stage++
		q := r.URL.Query()
		if q.Get("labelSelector") != "pool=worker" {
			t.Error("lost selector")
		}
		switch stage {
		case 1:
			fmt.Fprint(w, `{"resourceVersion":"30","items":[]}`)
		case 2:
			if q.Get("resourceVersion") != "30" {
				t.Error("missing initial resource version")
			}
			http.Error(w, "revision compacted", http.StatusGone)
		case 3:
			if q.Get("watch") != "" || q.Get("resourceVersion") != "" {
				t.Error("expected a fresh list")
			}
			fmt.Fprintf(w, `{"resourceVersion":"40","items":[%s]}`, nodeFixture)
		default:
			if q.Get("resourceVersion") != "40" || q.Get("watch") != "true" {
				t.Errorf("expected a watch from the new version, got %s", r.URL)
			}
			fmt.Fprint(w, `{"type":"ERROR","object":{"message":"stop"}}`)
		}
	}, "get", "nodes", "-l", "pool=worker", "-w", "-c", "id")
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "stop") || !strings.Contains(out.String(), "CURRENT\tnode-a") {
		t.Fatalf("unexpected refresh result: %q, %v", out, err)
	}
}
