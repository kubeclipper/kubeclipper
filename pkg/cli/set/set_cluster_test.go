package set

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"

	"github.com/spf13/cobra"
)

func TestSetClusterOptions_Validate(t *testing.T) {
	tests := []struct {
		name    string
		o       *SetClusterOptions
		wantErr bool
	}{
		{
			name: "no flags changed",
			o: &SetClusterOptions{
				changedExternalIP:         false,
				changedExternalDomain:     false,
				changedExternalPort:       false,
				changedExternalDomainPort: false,
			},
			wantErr: true,
		},
		{
			name: "valid external IP",
			o: &SetClusterOptions{
				ExternalIP:        "1.2.3.4",
				changedExternalIP: true,
			},
			wantErr: false,
		},
		{
			name: "invalid external IP",
			o: &SetClusterOptions{
				ExternalIP:        "not-an-ip",
				changedExternalIP: true,
			},
			wantErr: true,
		},
		{
			name: "clear external IP with empty string",
			o: &SetClusterOptions{
				ExternalIP:        "",
				changedExternalIP: true,
			},
			wantErr: false,
		},
		{
			name: "valid external domain",
			o: &SetClusterOptions{
				ExternalDomain:        "api.example.com",
				changedExternalDomain: true,
			},
			wantErr: false,
		},
		{
			name: "invalid external domain",
			o: &SetClusterOptions{
				ExternalDomain:        "invalid!domain",
				changedExternalDomain: true,
			},
			wantErr: true,
		},
		{
			name: "valid external port",
			o: &SetClusterOptions{
				ExternalPort:        "8443",
				changedExternalPort: true,
			},
			wantErr: false,
		},
		{
			name: "invalid external port zero",
			o: &SetClusterOptions{
				ExternalPort:        "0",
				changedExternalPort: true,
			},
			wantErr: true,
		},
		{
			name: "invalid external port too large",
			o: &SetClusterOptions{
				ExternalPort:        "70000",
				changedExternalPort: true,
			},
			wantErr: true,
		},
		{
			name: "valid external domain port",
			o: &SetClusterOptions{
				ExternalDomainPort:        "8443",
				changedExternalDomainPort: true,
			},
			wantErr: false,
		},
		{
			name: "multiple flags changed",
			o: &SetClusterOptions{
				ExternalIP:          "1.2.3.4",
				ExternalPort:        "8443",
				changedExternalIP:   true,
				changedExternalPort: true,
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := &cobra.Command{Use: "test"}
			err := tt.o.Validate(cmd)
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestSetClusterRetriesWithoutLosingConcurrentLabels(t *testing.T) {
	cluster := &v1.Cluster{}
	cluster.Name = "cluster"
	cluster.UID = "cluster-uid"
	cluster.ResourceVersion = "1"
	cluster.Labels = map[string]string{common.LabelExternalPort: "6443"}
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.Method == http.MethodGet {
			if encodeErr := json.NewEncoder(w).Encode(cluster); encodeErr != nil {
				t.Error(encodeErr)
			}
			return
		}
		var updated v1.Cluster
		if err := json.NewDecoder(req.Body).Decode(&updated); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		attempts++
		if attempts == 1 {
			cluster.ResourceVersion = "2"
			cluster.Labels[common.LabelExternalIP] = "192.0.2.8"
			w.WriteHeader(http.StatusConflict)
			if _, writeErr := io.WriteString(w, `{"code":409,"message":"Request conflict"}`); writeErr != nil {
				t.Error(writeErr)
			}
			return
		}
		if updated.ResourceVersion != "2" || updated.Labels[common.LabelExternalIP] != "192.0.2.8" ||
			updated.Labels[common.LabelExternalDomain] != "api.example.test" {
			t.Errorf("retry sent outdated labels or revision: version=%s, labels=%v", updated.ResourceVersion, updated.Labels)
		}
		if _, exists := updated.Labels[common.LabelExternalPort]; exists {
			t.Errorf("cleared external port is still set: %v", updated.Labels)
		}
	}))
	defer server.Close()

	client, err := kc.NewClientWithOpts(kc.WithEndpoint(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	opts := NewSetClusterOptions(options.IOStreams{Out: io.Discard})
	opts.Client = client
	opts.ClusterName = cluster.Name
	opts.ExternalDomain = "api.example.test"
	opts.changedExternalDomain, opts.changedExternalPort = true, true
	if err := opts.Run(); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 {
		t.Fatalf("updated cluster %d times, want 2 attempts", attempts)
	}
}
