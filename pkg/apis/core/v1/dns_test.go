package v1

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/emicklei/go-restful"
	"github.com/golang/mock/gomock"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/user"

	"github.com/kubeclipper/kubeclipper/pkg/authorization/authorizer"
	serverrequest "github.com/kubeclipper/kubeclipper/pkg/server/request"

	mock "github.com/kubeclipper/kubeclipper/pkg/models/cluster/mock"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

func TestDNSCreateStrictContract(t *testing.T) {
	op := mock.NewMockOperator(gomock.NewController(t))
	h := &handler{clusterOperator: op}
	router := restful.NewContainer()
	ws := new(restful.WebService)
	ws.Path("/").Consumes(restful.MIME_JSON).Produces(restful.MIME_JSON)
	ws.Route(ws.POST("/domains").To(h.CreateDomains))
	router.Add(ws)

	domain := &v1.Domain{ObjectMeta: metav1.ObjectMeta{Name: "example.test"}, Spec: v1.DomainSpec{Description: "test"}}
	op.EXPECT().CreateDomain(gomock.Any(), domain).Return(domain, nil)

	tests := []struct {
		body   string
		status int
	}{
		{`{"name":"EXAMPLE.test.","description":"test"}`, http.StatusCreated},
		{`{"name":"example.test","clusterUIDs":[]}`, http.StatusBadRequest},
		{`{"name":"example.test","metadata":{}}`, http.StatusBadRequest},
		{`{"name":"*.example.test"}`, http.StatusBadRequest},
		{`{"name":"svc.cluster.local"}`, http.StatusBadRequest},
		{`{"name":"example.test"}{}`, http.StatusBadRequest},
	}
	for _, tt := range tests {
		record := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/domains", strings.NewReader(tt.body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(record, req)
		if record.Code != tt.status {
			t.Errorf("%s: status=%d want=%d body=%s", tt.body, record.Code, tt.status, record.Body)
		}
	}
}

func TestDNSRecordWriteCheckVersionAndPreserveOtherRecords(t *testing.T) {
	op := mock.NewMockOperator(gomock.NewController(t))
	h := &handler{clusterOperator: op}
	domain := &v1.Domain{ObjectMeta: metav1.ObjectMeta{Name: "example.test", ResourceVersion: "12"}, Spec: v1.DomainSpec{Records: map[string]v1.Record{
		"other": {RR: "other", ParseRecord: []v1.ParseRecord{{Type: "A", IP: "192.0.2.2"}}},
	}}}
	op.EXPECT().GetDomain(gomock.Any(), domain.Name).DoAndReturn(func(context.Context, string) (*v1.Domain, error) { return domain.DeepCopy(), nil }).Times(2)
	op.EXPECT().UpdateDomain(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, updated *v1.Domain) (*v1.Domain, error) {
		if updated.Spec.Intent != 1 || len(updated.Spec.Records) != 2 || updated.Spec.Records["other"].ParseRecord[0].IP != "192.0.2.2" {
			t.Errorf("unexpected stored DNS intent: %+v", updated)
		}
		updated.ResourceVersion = "13"
		return updated, nil
	})
	router := restful.NewContainer()
	ws := new(restful.WebService)
	ws.Path("/").Consumes(restful.MIME_JSON).Produces(restful.MIME_JSON)
	ws.Route(ws.POST("/domains/{name}/records").To(h.CreateRecords))
	router.Add(ws)
	for _, tt := range []struct {
		suffix string
		status int
	}{
		{"", 400}, {"?resourceVersion=11", 409}, {"?resourceVersion=12", 201},
	} {
		record := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/domains/example.test/records"+tt.suffix, strings.NewReader(`{"host":"@","addresses":[{"type":"AAAA","ip":"2001:0DB8::1"}]}`))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(record, req)
		if record.Code != tt.status {
			t.Errorf("%s: status=%d want=%d body=%s", tt.suffix, record.Code, tt.status, record.Body)
		}
		if tt.status == 201 && (!strings.Contains(record.Body.String(), `"host": "@"`) || !strings.Contains(record.Body.String(), "2001:db8::1")) {
			t.Errorf("root record response: %s", record.Body)
		}
	}
}

type dnsTargetAuthorizer map[string]bool

func (a dnsTargetAuthorizer) Authorize(_ context.Context, attributes authorizer.Attributes) (authorizer.Decision, string, error) {
	if attributes.GetVerb() == "get" && attributes.GetResource() == "clusters" && a[attributes.GetName()] {
		return authorizer.DecisionAllow, "", nil
	}
	return authorizer.DecisionDeny, "", nil
}

func TestDNSReadAndWriteRespectTargetsWithoutReceipts(t *testing.T) {
	for _, visible := range []bool{true, false} {
		op := mock.NewMockOperator(gomock.NewController(t))
		h := &handler{clusterOperator: op, authz: dnsTargetAuthorizer{"allowed": visible}}
		ctx := serverrequest.WithUser(context.Background(), &user.DefaultInfo{Name: "user"})
		domain := &v1.Domain{
			ObjectMeta: metav1.ObjectMeta{Name: "example.test"},
			Spec:       v1.DomainSpec{ClusterUIDs: []string{"uid-a", "uid-b"}},
			Status: v1.DomainStatus{SyncTargets: []v1.DNSTarget{
				{ClusterUID: "uid-a", ClusterName: "allowed", Phase: "Applied", WriteRevision: "hidden-write"},
			}},
		}
		op.EXPECT().ListClusters(gomock.Any(), gomock.Any()).Return(&v1.ClusterList{Items: []v1.Cluster{{
			ObjectMeta: metav1.ObjectMeta{Name: "private", UID: "uid-b"},
		}}}, nil).Times(2)
		if err := h.authorizeDNSTargets(ctx, domain, domain.Spec.ClusterUIDs); !apierrors.IsForbidden(err) {
			t.Fatalf("record write must check targets without receipts: %v", err)
		}
		result := h.visibleDNSDomain(ctx, domain)
		if len(result.Spec.ClusterUIDs) != len(result.Status.SyncTargets) || !result.Status.TargetsRestricted {
			t.Fatalf("restricted result was reported as unbound: %+v", result)
		}
		if visible {
			if !slices.Equal(result.Spec.ClusterUIDs, []string{"uid-a"}) || result.Status.SyncTargets[0].WriteRevision != "" {
				t.Fatalf("wrong visible subset: %+v", result)
			}
		} else if len(result.Spec.ClusterUIDs) != 0 {
			t.Fatalf("leaked cluster identity: %+v", result)
		}
		if len(domain.Spec.ClusterUIDs) != 2 || domain.Status.SyncTargets[0].WriteRevision == "" {
			t.Fatal("projection changed the stored object")
		}
	}
}

func TestDNSUnbindingLeavesOtherTargetReceipt(t *testing.T) {
	h := &handler{authz: dnsTargetAuthorizer{"one": true, "two": true}}
	ctx := serverrequest.WithUser(context.Background(), &user.DefaultInfo{Name: "user"})
	domain := &v1.Domain{
		Spec: v1.DomainSpec{Intent: 4, ClusterUIDs: []string{"one-uid", "two-uid"}},
		Status: v1.DomainStatus{SyncTargets: []v1.DNSTarget{
			{ClusterUID: "one-uid", ClusterName: "one", Phase: "Applied", DesiredRevision: 2, AppliedRevision: 2},
			{ClusterUID: "two-uid", ClusterName: "two", Phase: "Applied", DesiredRevision: 4, AppliedRevision: 4},
		}},
	}
	before := domain.Status.SyncTargets[0]
	if err := h.updateDNSBindings(ctx, domain, []string{"one-uid"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(domain.Spec.ClusterUIDs, []string{"one-uid"}) || domain.Status.SyncTargets[0] != before ||
		domain.Status.SyncTargets[1].Phase != "PendingRemoval" || domain.Status.SyncTargets[1].DesiredRevision != 5 {
		t.Fatalf("unexpected target versions after unbinding: %+v", domain)
	}
}
