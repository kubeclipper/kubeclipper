package cluster

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/clusteroperation"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

func TestConvertCLIResolvedNodes(t *testing.T) {
	for _, role := range []string{"master", "worker"} {
		t.Run(role, func(t *testing.T) {
			target, other := "worker-id", "master-id"
			if role == "worker" {
				target, other = other, target
			}
			const ip, unaddressed = "192.0.2.20", "unaddressed-id"
			clu := corev1.Cluster{
				Masters: corev1.WorkerNodeList{{ID: "master-id"}},
				Workers: corev1.WorkerNodeList{{ID: "worker-id"}},
			}
			if role == "master" {
				clu.Workers = append(clu.Workers, corev1.WorkerNode{ID: unaddressed})
			} else {
				clu.Masters = append(clu.Masters, corev1.WorkerNode{ID: unaddressed})
			}
			var nodeLookups, writes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const clusterPath = "/api/core.kubeclipper.io/v1/clusters/demo"
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == clusterPath:
					assert.NoError(t, json.NewEncoder(w).Encode(clu))
				case r.Method == http.MethodGet && r.URL.Path == kc.ListNodesPath:
					nodeLookups.Add(1)
					assert.NoError(t, json.NewEncoder(w).Encode(kc.NodesList{Items: []corev1.Node{{
						ObjectMeta: metav1.ObjectMeta{Name: target},
						Status:     corev1.NodeStatus{Ipv4DefaultIP: ip},
					}, {ObjectMeta: metav1.ObjectMeta{Name: unaddressed}}}}))
				case r.Method == http.MethodPut && r.URL.Path == clusterPath+"/nodes/convert":
					writes.Add(1)
					var patch clusteroperation.PatchConvertNodes
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&patch))
					assert.Equal(t, role, string(patch.Role))
					assert.Equal(t, []string{target}, patch.Nodes.GetNodeIDs())
					assert.NoError(t, json.NewEncoder(w).Encode(clu))
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			client, err := kc.NewClientWithOpts(kc.WithEndpoint(server.URL), kc.WithHTTPClient(server.Client()))
			require.NoError(t, err)
			for _, tc := range []struct {
				name      string
				entries   []string
				errorText string
				useIP     bool
			}{
				{"ID-then-IP", []string{target, ip}, "duplicate node", true},
				{"IP-then-ID", []string{ip, target}, "duplicate node", true},
				{"repeated-ID", []string{target, target}, "duplicate node", false},
				{"empty-token", []string{target, ""}, "empty node", false},
				{"wrong-role", []string{other}, "is not a", true},
				{"valid-ID", []string{target}, "", false},
				{"valid-IP", []string{ip}, "", true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					previousLookups, previousWrites := nodeLookups.Load(), writes.Load()
					opts := NewClusterConvertOpts(options.IOStreams{Out: io.Discard})
					opts.Client, opts.ClusterName, opts.Role, opts.Nodes = client, "demo", role, tc.entries
					err := opts.Validate()
					assert.Equal(t, tc.useIP, nodeLookups.Load() > previousLookups)
					if tc.errorText != "" {
						if assert.Error(t, err) {
							assert.Contains(t, err.Error(), tc.errorText)
						}
						assert.Equal(t, previousWrites, writes.Load())
						return
					}
					require.NoError(t, err)
					assert.Equal(t, []string{target}, opts.Nodes)
					require.NoError(t, opts.Run())
					assert.Equal(t, previousWrites+1, writes.Load())
				})
			}
		})
	}
}
