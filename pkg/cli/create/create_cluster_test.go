package create

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/kubeclipper/kubeclipper/pkg/cli/printer"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

func TestCreateClusterRegistryFlags(t *testing.T) {
	out := &bytes.Buffer{}
	streams := options.IOStreams{In: strings.NewReader(""), Out: out, ErrOut: out}
	cmd := NewCmdCreateCluster(streams)
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs([]string{"--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	help := out.String()
	if !strings.Contains(help, "--image-registry string") {
		t.Fatalf("image registry flag missing from help:\n%s", help)
	}
	if strings.Contains(help, "--local-registry") || strings.Contains(help, "--insecure-registry") {
		t.Fatalf("removed registry flags remain in help:\n%s", help)
	}
}

func TestNewClusterLeavesOnlineImageRegistryEmpty(t *testing.T) {
	opts := NewCreateClusterOptions(options.IOStreams{})
	opts.Name = "demo"
	opts.Masters = []string{"node-1"}
	cluster := opts.newCluster()
	if cluster.ImageRegistry != "" {
		t.Fatalf("imageRegistry = %q, want empty", cluster.ImageRegistry)
	}
}

// The Docker CRI entry was removed; --cri docker must fail validation with a
// message that names the removal instead of a generic unsupported-cri error.
// ValidateArgs is called directly: the full Run path connects to the server in
// Complete before validation ever runs.
func TestCreateClusterRejectsDockerCRI(t *testing.T) {
	streams := options.IOStreams{In: strings.NewReader(""), Out: &bytes.Buffer{}, ErrOut: &bytes.Buffer{}}
	cmd := NewCmdCreateCluster(streams)
	o := NewCreateClusterOptions(streams)

	o.CRI = "docker"
	err := o.ValidateArgs(cmd)
	if err == nil || !strings.Contains(err.Error(), "Docker CRI is not supported") {
		t.Fatalf("expected removal-specific error, got: %v", err)
	}

	o.CRI = "cri-o"
	err = o.ValidateArgs(cmd)
	if err == nil || !strings.Contains(err.Error(), "unsupported cri") {
		t.Fatalf("expected unknown CRI rejection, got: %v", err)
	}

	// the help output must no longer offer docker
	out := &bytes.Buffer{}
	cmd2 := NewCmdCreateCluster(streams)
	cmd2.SetOut(out)
	cmd2.SetArgs([]string{"--help"})
	if err := cmd2.Execute(); err != nil {
		t.Fatal(err)
	}
	// the --cri flag help must no longer offer docker (other "docker" mentions
	// in the help, like calico's docker0 bridge note, are unrelated)
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.Contains(line, "--cri string") {
			if strings.Contains(line, "docker") {
				t.Fatalf("--cri flag help still offers docker: %s", line)
			}
			if !strings.Contains(line, "containerd") {
				t.Fatalf("--cri flag help should name containerd: %s", line)
			}
			return
		}
	}
	t.Fatalf("--cri flag not found in help:\n%s", out.String())
}

func TestPolicySlotVersions(t *testing.T) {
	metas := &kc.ComponentMeta{Rules: []map[string]interface{}{
		{
			"name": "k8s", "version": "v1.35.8", "type": "k8s", "arch": "amd64",
			"version_control": map[string]interface{}{
				"cri": []interface{}{
					map[string]interface{}{"name": "containerd", "version": "1.7.29", "type": "cri", "default": true},
				},
				"cni": []interface{}{
					map[string]interface{}{"name": "calico", "version": "v3.29.6", "type": "cni", "default": true},
				},
			},
		},
		{
			"name": "k8s", "version": "v1.37.0", "type": "k8s", "arch": "amd64",
			"version_control": map[string]interface{}{
				"cri": []interface{}{
					map[string]interface{}{"name": "containerd", "version": "2.2.4", "type": "cri", "default": true},
					map[string]interface{}{"name": "containerd", "version": "1.7.29", "type": "cri"},
				},
				"cni": []interface{}{
					map[string]interface{}{"name": "calico", "version": "v3.31.5", "type": "cni", "default": true},
					map[string]interface{}{"name": "calico", "version": "v3.29.6", "type": "cni"},
				},
			},
		},
	}}

	// The default must win even when an older, non-default version sorts first.
	got := policySlotVersions(metas, "v1.37.0", "cri", "containerd")
	want := []string{"2.2.4", "1.7.29"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("policySlotVersions(v1.37.0, cri, containerd) = %v, want %v", got, want)
	}
	got = policySlotVersions(metas, "v1.35.8", "cni", "calico")
	if !reflect.DeepEqual(got, []string{"v3.29.6"}) {
		t.Fatalf("policySlotVersions(v1.35.8, cni, calico) = %v, want [v3.29.6]", got)
	}
	// A Kubernetes version without a matching rule offers no defaults, so the
	// caller falls back to the published-version list.
	if got := policySlotVersions(metas, "v1.99.0", "cri", "containerd"); got != nil {
		t.Fatalf("policySlotVersions(v1.99.0, ...) = %v, want nil", got)
	}
	if got := policySlotVersions(nil, "v1.37.0", "cri", "containerd"); got != nil {
		t.Fatalf("policySlotVersions(nil, ...) = %v, want nil", got)
	}
}

// The legacy node-role.kubernetes.io/master taint must not be applied: modern
// kubeadm-rendered addons (coredns) tolerate only the control-plane taint, so
// a single-master cluster with both taints deadlocked at the health check
// (R21). The default taint is the control-plane one kubeadm applies anyway.
func TestNewClusterDefaultTaintIsControlPlane(t *testing.T) {
	opts := NewCreateClusterOptions(options.IOStreams{})
	opts.Name = "demo"
	opts.Masters = []string{"node-1"}
	cluster := opts.newCluster()
	if len(cluster.Masters) != 1 || len(cluster.Masters[0].Taints) != 1 {
		t.Fatalf("default master taints = %+v, want exactly the control-plane taint", cluster.Masters)
	}
	taint := cluster.Masters[0].Taints[0]
	if taint.Key != "node-role.kubernetes.io/control-plane" || taint.Effect != v1.TaintEffectNoSchedule {
		t.Fatalf("default taint = %+v, want node-role.kubernetes.io/control-plane:NoSchedule", taint)
	}

	untainted := NewCreateClusterOptions(options.IOStreams{})
	untainted.Name = "demo"
	untainted.Masters = []string{"node-1"}
	untainted.UntaintMaster = true
	cluster = untainted.newCluster()
	if len(cluster.Masters[0].Taints) != 0 {
		t.Fatalf("--untaint-master taints = %+v, want none", cluster.Masters[0].Taints)
	}
}

func TestCreateClusterReportsSubmissionWithoutPollutingJSON(t *testing.T) {
	for _, format := range []string{"table", "json", "yaml"} {
		t.Run(format, func(t *testing.T) {
			type clusterRequest struct {
				query string
				body  json.RawMessage
			}
			requests := make(chan clusterRequest, 4)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/api/core.kubeclipper.io/v1/clusters" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				var body json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("invalid cluster request: %v", err)
				}
				requests <- clusterRequest{query: r.URL.RawQuery, body: body}
				if r.URL.Query().Get("dryRun") == "true" {
					fmt.Fprint(w, `{"metadata":{"name":"alpha"},"status":{"packagePlan":{
						"arch":"amd64","components":[{"name":"k8s","version":"v1.37.0"},{"name":"containerd","version":"2.2.4","arch":"arm64"}]
					}}, "confirmation":{"schemaVersion":"v1","planDigest":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","warningDigest":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},"preflight":{"status":"passed","nodes":[{"id":"node-a","checks":[{"name":"ports","status":"passed"}]}]}}`)
					return
				}
				fmt.Fprint(w, `{"metadata":{"name":"alpha"},"status":{"phase":"Installing"}}`)
			}))
			defer server.Close()
			var out bytes.Buffer
			o := NewCreateClusterOptions(options.IOStreams{Out: &out})
			o.Name = "alpha"
			var err error
			o.Client, err = kc.NewClientWithOpts(kc.WithEndpoint(server.URL))
			if err != nil {
				t.Fatal(err)
			}
			o.PrintFlags = printer.NewPrintFlags()
			cmd := &cobra.Command{}
			o.PrintFlags.AddFlags(cmd)
			if err := cmd.Flags().Set("output", format); err != nil {
				t.Fatal(err)
			}
			if err := o.RunCreate(); err != nil {
				t.Fatal(err)
			}
			if len(requests) != 2 {
				t.Fatalf("got %d requests, want preflight and create", len(requests))
			}
			preflight, create := <-requests, <-requests
			if preflight.query != "dryRun=true" || create.query != "" {
				t.Fatalf("queries = %q then %q, want dry-run then create", preflight.query, create.query)
			}
			if !bytes.Equal(preflight.body, create.body) {
				t.Fatal("preflight and create used different cluster configurations")
			}
			if format == "table" {
				output := out.String()
				if !strings.HasPrefix(output, "OCI artifact plan\n") ||
					!strings.Contains(output, "node-a") {
					t.Fatalf("missing preflight summary: %s", output)
				}
				for _, row := range []string{"k8s v1.37.0 amd64", "containerd 2.2.4 arm64"} {
					if !strings.Contains(strings.Join(strings.Fields(output), " "), row) {
						t.Fatalf("missing component row %q: %s", row, output)
					}
				}
				if !strings.Contains(out.String(), "creation requested") || !strings.Contains(out.String(), "operation list --cluster alpha") {
					t.Fatalf("missing progress guidance: %s", out.String())
				}
			} else if format == "json" {
				var object map[string]any
				if err := json.Unmarshal(out.Bytes(), &object); err != nil {
					t.Fatal(err)
				}
				if object["status"].(map[string]any)["phase"] != "Installing" {
					t.Fatalf("lost asynchronous phase: %s", out.String())
				}
			} else if strings.Contains(out.String(), "creation requested") || strings.Contains(out.String(), "OCI artifact plan") {
				t.Fatalf("YAML polluted by human-readable output: %s", out.String())
			}
		})
	}
}

func TestCreateClusterStopsWhenPreflightFails(t *testing.T) {
	requests := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.RawQuery
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"code":400,"message":"cluster must have one master node"}`)
	}))
	defer server.Close()

	var out bytes.Buffer
	o := NewCreateClusterOptions(options.IOStreams{Out: &out})
	client, err := kc.NewClientWithOpts(kc.WithEndpoint(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	o.Client = client
	err = o.RunCreate()
	if err == nil || !strings.Contains(err.Error(), "cluster preflight failed: cluster must have one master node") {
		t.Fatalf("expected the preflight error with the server reason, got %v", err)
	}
	if len(requests) != 1 || <-requests != "dryRun=true" {
		t.Fatal("expected only the preflight request")
	}
	if out.Len() != 0 {
		t.Fatalf("failed preflight produced output: %s", out.String())
	}
}

func TestCreateClusterDryRunAndWarningConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name           string
		dryRun, accept bool
		wantCreate     bool
		wantError      string
	}{
		{name: "JSON dry run", dryRun: true},
		{name: "warning requires confirmation", wantError: "--accept-preflight-warnings"},
		{name: "server recheck blocks accepted warning", accept: true, wantCreate: true, wantError: "6443"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan string, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests <- r.URL.RawQuery
				if r.URL.Query().Get("dryRun") == "true" {
					_, _ = fmt.Fprint(w, `{"status":{"packagePlan":{"components":[]}},"confirmation":{"schemaVersion":"v1","planDigest":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","warningDigest":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},"preflight":{"status":"warning"}}`)
					return
				}
				if got := r.Header.Get(v1.PreflightConfirmationHeader); got != "v1:"+strings.Repeat("a", 64)+":"+strings.Repeat("b", 64) {
					t.Errorf("incorrect confirmation: %q", got)
				}
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = fmt.Fprint(w, `{"code":422,"message":"Cluster preflight did not pass","reason":"TCP port 6443 is occupied","preflight":{"status":"failed"}}`)
			}))
			defer server.Close()

			var out bytes.Buffer
			o := NewCreateClusterOptions(options.IOStreams{Out: &out})
			o.DryRun, o.AcceptPreflightWarnings = tc.dryRun, tc.accept
			client, err := kc.NewClientWithOpts(kc.WithEndpoint(server.URL))
			require.NoError(t, err)
			o.Client = client
			cmd := &cobra.Command{}
			o.PrintFlags.AddFlags(cmd)
			require.NoError(t, cmd.Flags().Set("output", "json"))
			err = o.RunCreate()
			if tc.wantError == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.wantError)
			}
			require.NotEmpty(t, requests, "expected a preview")
			require.Equal(t, "dryRun=true", <-requests)
			if tc.wantCreate {
				require.NotEmpty(t, requests, "expected explicit warning confirmation")
				require.Equal(t, "acceptPreflightWarnings=true", <-requests)
			}
			require.Empty(t, requests, "unexpected create request")
			if tc.dryRun {
				var report preflightPrinter
				require.NoError(t, json.Unmarshal(out.Bytes(), &report))
				require.NotNil(t, report.PackagePlan)
				require.Equal(t, v1.PreflightWarning, report.Preflight.Status)
			}
		})
	}
}

func TestPreRunDefaultsToNewestKubernetesVersion(t *testing.T) {
	for _, tc := range []struct {
		name     string
		versions []string
		explicit string
		want     string
	}{
		{"release inventory", []string{"v1.36.8", "v1.38.0", "v1.37.4"}, "", "v1.38.0"},
		{"numeric minor versions", []string{"v1.9.12", "v1.10.2"}, "", "v1.10.2"},
		{"explicit version", []string{"v1.36.8", "v1.38.0"}, "v1.36.8", "v1.36.8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := NewCreateClusterOptions(options.IOStreams{})
			o.K8sVersion = tc.explicit
			o.CRIVersion = "2.3.8"
			o.CNIVersion = "v3.33.1"
			o.componentMetadata = &kc.ComponentMeta{}
			for _, version := range tc.versions {
				o.componentMetadata.Rules = append(o.componentMetadata.Rules, map[string]any{
					"type": "k8s", "version": version,
				})
			}
			require.NoError(t, o.PreRun())
			require.Equal(t, tc.want, o.K8sVersion)
		})
	}
}

func TestCreateMetadataReusedAcrossDefaultsAndValidation(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		fmt.Fprint(w, `{"defaultImageRegistry":"packages","rules":[{"type":"k8s","version":"v1.37.0"}],"addons":[{"name":"containerd","version":"2.2.4"},{"name":"calico","version":"v3.31.5"}]}`)
	}))
	defer server.Close()
	o := NewCreateClusterOptions(options.IOStreams{})
	var err error
	o.Client, err = kc.NewClientWithOpts(kc.WithEndpoint(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	if len(o.componentVersions("k8s", "")) != 1 || len(o.componentVersions("containerd", "")) != 1 || len(o.componentVersions("calico", "")) != 1 || o.componentMeta().DefaultImageRegistry != "packages" {
		t.Fatal("metadata consumers lost versions or default registry")
	}
	if calls != 1 {
		t.Fatalf("metadata requests = %d, want one per command", calls)
	}
}

func TestCreateMetadataFailureIsNotCached(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			http.Error(w, "registry unavailable", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"defaultImageRegistry":"recovered"}`)
	}))
	defer server.Close()
	o := NewCreateClusterOptions(options.IOStreams{})
	o.Client, _ = kc.NewClientWithOpts(kc.WithEndpoint(server.URL))
	if o.componentMeta() != nil {
		t.Fatal("failed request returned metadata")
	}
	if meta := o.componentMeta(); meta == nil || meta.DefaultImageRegistry != "recovered" {
		t.Fatal("failure prevented recovery")
	}
}

func TestCreateClusterStopsOnChangedOrUnsupportedPreview(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		calls := make(chan string, 4)
		confirmation := v1.PreflightConfirmation{SchemaVersion: "v1", PlanDigest: strings.Repeat("a", 64), WarningDigest: strings.Repeat("b", 64)}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls <- r.Header.Get(v1.PreflightConfirmationHeader)
			if legacy {
				fmt.Fprint(w, `{"preflight":{"status":"passed"}}`)
				return
			}
			if r.URL.Query().Get("dryRun") == "true" {
				json.NewEncoder(w).Encode(map[string]any{"confirmation": confirmation, "preflight": map[string]string{"status": "passed"}})
				return
			}
			updated := confirmation
			updated.PlanDigest = strings.Repeat("c", 64)
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]any{"code": 409, "reason": "PreflightChanged", "confirmation": updated, "preflight": map[string]string{"status": "passed"}, "packagePlan": map[string]string{"arch": "arm64"}})
		}))
		var out bytes.Buffer
		o := NewCreateClusterOptions(options.IOStreams{Out: &out})
		client, err := kc.NewClientWithOpts(kc.WithEndpoint(server.URL))
		require.NoError(t, err)
		o.Client = client
		cmd := &cobra.Command{}
		o.PrintFlags.AddFlags(cmd)
		require.NoError(t, cmd.Flags().Set("output", "json"))
		err = o.RunCreate()
		server.Close()
		require.Error(t, err)
		require.NotEmpty(t, calls)
		require.Empty(t, <-calls)
		if legacy {
			require.Contains(t, err.Error(), "server version")
		} else {
			require.Contains(t, err.Error(), "rerun kcctl")
			require.Contains(t, err.Error(), confirmation.PlanDigest+" -> "+strings.Repeat("c", 64))
			require.Contains(t, out.String(), "arm64")
			require.NotEmpty(t, calls)
			require.Equal(t, confirmation.HeaderValue(), <-calls)
		}
		require.Empty(t, calls)
	}
}

func TestTransformNodeIPAmbiguousRegions(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"items":[
			{"metadata":{"name":"a","labels":{"topology.kubernetes.io/region":"east"}},"status":{"ipv4DefaultIP":"10.0.0.1"}},
			{"metadata":{"name":"b","labels":{"topology.kubernetes.io/region":"west"}},"status":{"ipv4DefaultIP":"10.0.0.1"}},
			{"metadata":{"name":"c"},"status":{"ipv4DefaultIP":"10.0.0.2"}}]}`)
	}))
	defer server.Close()
	o := NewCreateClusterOptions(options.IOStreams{})
	client, err := kc.NewClientWithOpts(kc.WithEndpoint(server.URL))
	require.NoError(t, err)
	o.Client, o.createdByIP = client, true
	o.Masters = []string{"10.0.0.2"}
	o.Workers = []string{"10.0.0.1"}
	err = o.transformNodeIP()
	require.Error(t, err)
	require.Contains(t, err.Error(), "use node IDs")
	o.Workers = nil
	require.NoError(t, o.transformNodeIP())
	require.Equal(t, []string{"c"}, o.Masters)
}
