package v1

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/emicklei/go-restful"
	coordination "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/user"
	apirequest "k8s.io/apiserver/pkg/endpoints/request"

	"github.com/kubeclipper/kubeclipper/pkg/membership"
	"github.com/kubeclipper/kubeclipper/pkg/models/lease"
	"github.com/kubeclipper/kubeclipper/pkg/query"
)

type serverLeaseFixture struct {
	lease.Operator
	item *coordination.Lease
}

func (f *serverLeaseFixture) ListLeases(context.Context, *query.Query) (*coordination.LeaseList, error) {
	return &coordination.LeaseList{Items: []coordination.Lease{*f.item}}, nil
}
func (f *serverLeaseFixture) GetLeaseWithNamespace(context.Context, string, string) (*coordination.Lease, error) {
	return f.item.DeepCopy(), nil
}
func TestAgentDiscoveryIsLimited(t *testing.T) {
	s := membership.Server{ID: "12345678-1234-4321-8234-123456789012", Address: "192.0.2.1", Hostname: "one", Endpoint: "https://192.0.2.1:8080", Phase: membership.Active, MemberID: "ab", ClusterID: "cd"}
	l, err := s.Lease()
	if err != nil {
		t.Fatal(err)
	}
	l.UID = "new"
	now := metav1.NewMicroTime(time.Now())
	l.Spec.RenewTime = &now
	h := &handler{leaseOperator: &serverLeaseFixture{item: l}}
	mux := restful.NewContainer()
	mux.Add(SetupWebService(h))
	get := httptest.NewRequestWithContext(t.Context(), http.MethodGet, membership.Path+"/serverendpoints", http.NoBody)
	get.Header.Set("Accept", "application/json")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, get)
	var items []membership.Endpoint
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &items) != nil || len(items) != 1 || !items[0].Ready || strings.Contains(w.Body.String(), "managementAddress") || strings.Contains(w.Body.String(), "memberID") {
		t.Fatalf("bad discovery response: %d %s", w.Code, w.Body.String())
	}
	s.UID = "new"
	s.Phase = membership.Draining
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	last := httptest.NewRequestWithContext(t.Context(), http.MethodPost, membership.Path+"/servers", strings.NewReader(string(data)))
	last.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, last)
	if w.Code != 409 {
		t.Fatalf("allowed draining last server: %d", w.Code)
	}
	s.UID = "old"
	s.Phase = membership.Draining
	data, err = json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, membership.Path+"/servers", strings.NewReader(string(data)))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != 409 {
		t.Fatalf("stale UID: %d %s", w.Code, w.Body.String())
	}
}
func TestServerLeaseAccess(t *testing.T) {
	ctx := apirequest.WithUser(context.Background(), &user.DefaultInfo{Name: "system:kc-agent:one"})
	if allowLease(ctx, membership.Namespace, "one") || allowLease(ctx, "node-lease", "two") || !allowLease(ctx, "node-lease", "one") {
		t.Fatal("invalid lease authorization boundary")
	}
}
