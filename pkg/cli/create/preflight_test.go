package create

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

func TestCreateClusterPreflightCLI(t *testing.T) {
	for _, tc := range []struct {
		name          string
		previewStatus v1.PreflightStatus
		dryRun        bool
		accept        bool
		createStatus  int
		wantError     string
	}{
		{"dry run passes", v1.PreflightPassed, true, false, 0, ""},
		{"dry run reports warning", v1.PreflightWarning, true, false, 0, ""},
		{"dry run fails", v1.PreflightFailed, true, false, 0, ""},
		{"warning requires consent", v1.PreflightWarning, false, false, 0, "--accept-preflight-warnings"},
		{"accepts warning", v1.PreflightWarning, false, true, http.StatusOK, ""},
		{"accept does not bypass unverified", v1.PreflightUnverified, false, true, 0, "unverified"},
		{"changed checks are reported on creation", v1.PreflightPassed, false, true, http.StatusUnprocessableEntity, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			report := v1.ClusterPreflightReport{
				Status: tc.previewStatus,
				Nodes: []v1.NodePreflightResult{{
					ID: "node-one", IP: "192.0.2.10", Status: tc.previewStatus,
					Checks: []v1.PreflightCheck{{Name: "glibc", Status: tc.previewStatus, Expected: "GLIBC_2.34"}},
				}},
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if requests.Add(1) == 1 {
					assert.True(t, strings.HasSuffix(req.URL.Path, "/clusters") && req.URL.Query().Get("dryRun") == "true", "first request must be preflight")
				}
				w.Header().Set("Content-Type", "application/json")
				encoder := json.NewEncoder(w)
				if req.URL.Query().Get("dryRun") == "true" {
					confirmation := v1.PreflightConfirmation{
						SchemaVersion: "v1", PlanDigest: strings.Repeat("a", 64), WarningDigest: strings.Repeat("b", 64),
					}
					assert.NoError(t, encoder.Encode(map[string]any{"preflight": report, "confirmation": confirmation}))
					return
				}
				if tc.createStatus == 0 {
					t.Error("cluster create endpoint must not be called")
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				if tc.accept {
					assert.Equal(t, "true", req.URL.Query().Get(v1.AcceptPreflightWarningsParam))
				}
				w.WriteHeader(tc.createStatus)
				if tc.createStatus == http.StatusOK {
					assert.NoError(t, encoder.Encode(v1.Cluster{}))
				} else {
					changed := report
					changed.Status = v1.PreflightFailed
					assert.NoError(t, encoder.Encode(map[string]any{
						"code": tc.createStatus, "message": "preflight failed", "preflight": changed,
					}))
				}
			}))
			defer server.Close()
			client, err := kc.NewClientWithOpts(kc.WithEndpoint(server.URL), kc.WithHTTPClient(server.Client()))
			require.NoError(t, err)
			var stdout bytes.Buffer
			opts := NewCreateClusterOptions(options.IOStreams{Out: &stdout})
			opts.Client, opts.DryRun, opts.AcceptPreflightWarnings = client, tc.dryRun, tc.accept
			opts.Name, opts.Masters = "demo", []string{"node-one"}
			err = opts.RunCreate()
			if tc.wantError == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.wantError)
			}
			require.NotZero(t, requests.Load())
			if tc.dryRun {
				require.Contains(t, stdout.String(), "192.0.2.10")
			} else if tc.wantError != "" {
				require.Contains(t, stdout.String(), "GLIBC_2.34")
			}
		})
	}
}
