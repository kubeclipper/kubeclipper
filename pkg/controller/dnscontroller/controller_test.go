package dnscontroller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"

	"strings"
	"testing"

	kubev1 "k8s.io/api/core/v1"

	"github.com/kubeclipper/kubeclipper/pkg/models/cluster"
	"github.com/kubeclipper/kubeclipper/pkg/query"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

const baseCorefile = `# keep this comment
.:53 {
    errors
    health {
        lameduck 5s
    }
    kubernetes cluster.local in-addr.arpa ip6.arpa {
        fallthrough in-addr.arpa ip6.arpa
    }
    forward . /etc/resolv.conf
    cache 30
    reload
}

manual.test:53 {
    forward . 192.0.2.53
}
`

func fixtureDomain(name, uid, host string) *v1.Domain {
	return &v1.Domain{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid)},
		Spec: v1.DomainSpec{Records: map[string]v1.Record{host: {
			RR:          host,
			ParseRecord: []v1.ParseRecord{{Type: "A", IP: "192.0.2.22"}, {Type: "A", IP: "192.0.2.21"}, {Type: "AAAA", IP: "2001:db8::2"}},
		}}},
	}
}

func TestManagedCorefileRoundTrip(t *testing.T) {
	domain := fixtureDomain("example.test", "dns-1", "@")
	updated, digest, err := mergeManagedDNS(baseCorefile, []*v1.Domain{domain})
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"template IN A example.test", "template IN AAAA example.test", "match (?i)^example[.]test[.]$", "192.0.2.21", "192.0.2.22", "2001:db8::2"} {
		if !strings.Contains(updated, token) {
			t.Errorf("missing %q", token)
		}
	}
	adminEdit := strings.Replace(updated, "cache 30", "cache 45 # keep this edit", 1)
	drifted := strings.Replace(adminEdit, "192.0.2.21", "192.0.2.99", 1)
	next, nextDigest, err := mergeManagedDNS(drifted, []*v1.Domain{domain})
	if err != nil || next != adminEdit || nextDigest != digest {
		t.Fatalf("drift repair: digest %q, err %v", nextDigest, err)
	}
	next, nextDigest, err = mergeManagedDNS(adminEdit, []*v1.Domain{domain})
	if err != nil || next != adminEdit || nextDigest != digest {
		t.Fatalf("repeat reconcile: digest %q, err %v", nextDigest, err)
	}
	next, nextDigest, err = mergeManagedDNS(adminEdit, nil)
	if err != nil || nextDigest != "" || next != strings.Replace(baseCorefile, "cache 30", "cache 45 # keep this edit", 1) {
		t.Fatalf("remove: %q, %v", next, err)
	}
}

func TestManagedCorefileRejectsConflict(t *testing.T) {
	domain := fixtureDomain("example.test", "dns-1", "a")
	updated, _, err := mergeManagedDNS(baseCorefile, []*v1.Domain{domain})
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, prior string
		desired     []*v1.Domain
	}{
		{"missing marker", strings.Replace(updated, managedEnd, "", 1), nil},
		{"moved owned fragment", baseCorefile + updated[strings.Index(updated, managedBegin):strings.Index(updated, managedEnd)+len(managedEnd)], nil},
		{"overlapping block", strings.Replace(baseCorefile, "manual.test", "a.example.test", 1), []*v1.Domain{domain}},
		{"no reload", strings.Replace(baseCorefile, "    reload\n", "", 1), []*v1.Domain{domain}},
		{"duplicate FQDN", baseCorefile, []*v1.Domain{domain, fixtureDomain("a.example.test", "dns-2", "@")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, _, err := mergeManagedDNS(tt.prior, tt.desired); err == nil {
				t.Fatal("accepted conflicting input")
			}
		})
	}
}

func TestManagedCorefilePrunesOneContribution(t *testing.T) {
	one := fixtureDomain("one.test", "old-domain", "a")
	two := fixtureDomain("two.test", "keep-domain", "@")
	before, digest, err := mergeManagedDNS(baseCorefile, []*v1.Domain{two, one})
	if err != nil {
		t.Fatal(err)
	}
	next, nextDigest, err := pruneManagedDNS(before, digest, []string{"old-domain"})
	if err != nil {
		t.Fatal(err)
	}
	want, wantDigest, err := mergeManagedDNS(baseCorefile, []*v1.Domain{two})
	if err != nil || next != want || nextDigest != wantDigest {
		t.Fatalf("pruned an unexpected fragment: %v", err)
	}
}

type dnsTestStore struct {
	cluster.Operator
	domain  *v1.Domain
	cluster *v1.Cluster
}

func (s *dnsTestStore) ListDomains(_ context.Context, _ *query.Query) (*v1.DomainList, error) {
	return &v1.DomainList{Items: []v1.Domain{*s.domain.DeepCopy()}}, nil
}

func (s *dnsTestStore) GetDomain(_ context.Context, _ string) (*v1.Domain, error) {
	return s.domain.DeepCopy(), nil
}

func (s *dnsTestStore) GetCluster(_ context.Context, _ string) (*v1.Cluster, error) {
	return s.cluster.DeepCopy(), nil
}

func (s *dnsTestStore) UpdateDomain(_ context.Context, domain *v1.Domain) (*v1.Domain, error) {
	s.domain = domain.DeepCopy()
	return s.domain.DeepCopy(), nil
}

func TestTargetReconcilePreservesConcurrentEditAndConfirmsLostReceipt(t *testing.T) {
	// The first PATCH races a manual edit and must be rejected. On the second
	// attempt the server returns success with different content. The third
	// write commits but its response is lost.
	resourceVersion := "42"
	file := baseCorefile
	annotations := map[string]string{}
	attempts := 0
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/api/v1/namespaces/kube-system":
			fmt.Fprint(w, `{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"kube-system","uid":"k8s-uid"}}`)
		case "/api/v1/namespaces/kube-system/services/kube-dns":
			fmt.Fprint(w, `{"apiVersion":"v1","kind":"Service","spec":{"selector":{"k8s-app":"kube-dns"},"ports":[{"port":53,"protocol":"UDP"},{"port":53,"protocol":"TCP"}]}}`)
		case "/apis/apps/v1/namespaces/kube-system/daemonsets":
			fmt.Fprint(w, `{"apiVersion":"apps/v1","kind":"DaemonSetList","items":[]}`)
		case "/apis/apps/v1/namespaces/kube-system/deployments/coredns":
			fmt.Fprint(w, `{"apiVersion":"apps/v1","kind":"Deployment","spec":{"template":{"metadata":{"labels":{"k8s-app":"kube-dns"}},"spec":{"volumes":[{"name":"config","configMap":{"name":"coredns"}}],"containers":[{"name":"coredns","args":["-conf","/etc/coredns/Corefile"],"volumeMounts":[{"name":"config","mountPath":"/etc/coredns"}]}]}}}}`)
		case "/api/v1/namespaces/kube-system/configmaps/coredns":
			switch req.Method {
			case http.MethodGet:
				_ = json.NewEncoder(w).Encode(kubev1.ConfigMap{
					TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
					ObjectMeta: metav1.ObjectMeta{Name: "coredns", UID: "cm-uid", ResourceVersion: resourceVersion, Annotations: annotations},
					Data:       map[string]string{"Corefile": file, "other": "preserve me"},
				})
			case http.MethodPatch:
				attempts++
				var payload struct {
					Metadata metav1.ObjectMeta
					Data     map[string]string
				}
				if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
					t.Errorf("decode patch: %v", err)
				}
				if payload.Metadata.UID != "cm-uid" || payload.Metadata.ResourceVersion != resourceVersion || len(payload.Data) != 1 {
					t.Errorf("unexpected patch: %#v", payload)
				}
				if attempts == 1 {
					resourceVersion = "43"
					file = "# administrator edit\n" + file
					w.WriteHeader(http.StatusConflict)
					fmt.Fprint(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Conflict","code":409}`)
					return
				}
				file = payload.Data["Corefile"]
				annotations = payload.Metadata.Annotations
				resourceVersion = fmt.Sprint(43 + attempts)
				if attempts == 2 {
					file = strings.Replace(file, "192.0.2.21", "192.0.2.99", 1)
					_ = json.NewEncoder(w).Encode(kubev1.ConfigMap{
						ObjectMeta: metav1.ObjectMeta{Name: "coredns", UID: "cm-uid", ResourceVersion: resourceVersion, Annotations: annotations},
						Data:       map[string]string{"Corefile": file},
					})
					return
				}
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"InternalError","code":500}`)
			default:
				t.Errorf("unexpected ConfigMap method: %s", req.Method)
			}
		default:
			t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer remote.Close()
	domain := fixtureDomain("example.test", "domain-uid", "@")
	domain.Spec.ClusterUIDs = []string{"cluster-uid"}
	domain.Status.SyncTargets = []v1.DNSTarget{{ClusterUID: "cluster-uid", ClusterName: "test"}}
	domain.AdvanceDNSIntent([]string{"cluster-uid"})
	store := &dnsTestStore{
		domain: domain,
		cluster: &v1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: "test", UID: "cluster-uid"},
			KubeConfig: []byte(fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: %s
contexts:
- name: test
  context:
    cluster: test
current-context: test
`, remote.URL)),
		},
	}
	reconciler := DNSReconciler{DomainReader: store, DomainWriter: store, ClusterReader: store}
	request := targetRequest(domain.Status.SyncTargets[0])
	if _, err := reconciler.Reconcile(context.Background(), request); err == nil || store.domain.Status.SyncTargets[0].Phase != "Failed" {
		t.Fatalf("expected a failed first attempt: %v, %#v", err, store.domain.Status.SyncTargets)
	}
	if _, err := reconciler.Reconcile(context.Background(), request); err == nil || store.domain.Status.SyncTargets[0].Phase != "Failed" {
		t.Fatalf("expected the modified response to fail: %v, %#v", err, store.domain.Status.SyncTargets)
	}
	if _, err := reconciler.Reconcile(context.Background(), request); err != nil || store.domain.Status.SyncTargets[0].Phase != "Applied" {
		t.Fatalf("expected receipt recovery: %v, %#v", err, store.domain.Status.SyncTargets)
	}
	if attempts != 3 || !strings.HasPrefix(file, "# administrator edit\n") || !strings.Contains(file, "template IN A example.test") {
		t.Fatalf("unexpected reconciled Corefile after %d writes: %s", attempts, file)
	}
	lastAttempt := store.domain.Status.SyncTargets[0].LastAttemptAt
	if _, err := reconciler.Reconcile(context.Background(), request); err != nil || attempts != 3 ||
		store.domain.Status.SyncTargets[0].LastAttemptAt != lastAttempt {
		t.Fatalf("stable inspection rewrote the target: %v", err)
	}
	other := fixtureDomain("other.test", "other-domain", "@")
	other.Spec.ClusterUIDs = []string{"other-cluster"}
	other.Status.SyncTargets = []v1.DNSTarget{{ClusterUID: "other-cluster", ClusterName: "test"}}
	other.AdvanceDNSIntent(other.Spec.ClusterUIDs)
	otherStore := &dnsTestStore{domain: other, cluster: store.cluster.DeepCopy()}
	otherStore.cluster.UID = "other-cluster"
	otherReconciler := DNSReconciler{DomainReader: otherStore, DomainWriter: otherStore, ClusterReader: otherStore}
	if _, err := otherReconciler.Reconcile(context.Background(), targetRequest(other.Status.SyncTargets[0])); err == nil ||
		otherStore.domain.Status.SyncTargets[0].Reason != "OwnershipConflict" || attempts != 3 {
		t.Fatalf("second writer was not rejected: %v", err)
	}
	store.domain.Status.SyncTargets[0].Removing = true
	store.domain.Spec.ClusterUIDs = nil
	store.domain.AdvanceDNSIntent([]string{"cluster-uid"})
	store.cluster.UID = "same-name-replacement"
	if _, err := reconciler.Reconcile(context.Background(), request); err == nil || store.domain.Status.SyncTargets[0].Phase != "RemovalFailed" {
		t.Fatalf("a same-name cluster must not release cleanup: %v, %#v", err, store.domain.Status.SyncTargets)
	}
	if attempts != 3 {
		t.Fatalf("contacted a replacement cluster")
	}
}

func TestNodeLocalForwardingUsesTheMostSpecificZone(t *testing.T) {
	corefile := `.:53 {
    forward . __PILLAR__UPSTREAM__SERVERS__
}
example.test:53 {
    forward . __PILLAR__CLUSTER__DNS__ {
        force_tcp
    }
}
external.example.test:53 {
    forward . 192.0.2.5
}
`
	for name, expected := range map[string]bool{
		"api.example.test": true, "api.external.example.test": false, "api.unmanaged.test": false,
	} {
		if got := nodeLocalForwards(corefile, name, []string{"10.96.0.11"}); got != expected {
			t.Errorf("forwarding for %s: got %t, want %t", name, got, expected)
		}
	}
	if nodeLocalForwards(strings.Replace(corefile, "force_tcp", "except api.example.test", 1), "api.example.test", []string{"10.96.0.11"}) {
		t.Fatal("accepted a forwarding exception that bypasses the cluster")
	}
}

func TestManagedTemplateLimit(t *testing.T) {
	domain := fixtureDomain("limit.test", "limit-domain", "@")
	delete(domain.Spec.Records, "@")
	for i := 0; i < maxManagedTemplates/2; i++ {
		host := fmt.Sprintf("rr%d", i)
		domain.Spec.Records[host] = v1.Record{RR: host, ParseRecord: []v1.ParseRecord{
			{Type: "A", IP: "192.0.2.10"},
			{Type: "AAAA", IP: "2001:db8::10"},
		}}
	}
	if _, _, err := renderManagedDNS([]*v1.Domain{domain}); err != nil {
		t.Fatal(err)
	}
	domain.Spec.Records["@"] = v1.Record{RR: "@", ParseRecord: []v1.ParseRecord{{Type: "A", IP: "192.0.2.10"}}}
	if _, _, err := renderManagedDNS([]*v1.Domain{domain}); err == nil || !strings.Contains(err.Error(), "cluster limit") {
		t.Fatalf("expected the cluster-wide template limit: %v", err)
	}
}

func TestForgetDestroyedTargetPreservesOtherBindings(t *testing.T) {
	domain := fixtureDomain("example.test", "domain-uid", "@")
	other := v1.DNSTarget{ClusterUID: "new-uid", ClusterName: "new", Phase: "Applied", DesiredRevision: 4, AppliedRevision: 4}
	domain.Spec.ClusterUIDs = []string{"destroyed-uid", other.ClusterUID}
	domain.Status.SyncTargets = []v1.DNSTarget{{ClusterUID: "destroyed-uid", ClusterName: "old"}, other}
	store := &dnsTestStore{domain: domain}
	for i := 0; i < 2; i++ {
		if err := ForgetDestroyedTarget(context.Background(), store, "destroyed-uid"); err != nil {
			t.Fatal(err)
		}
	}
	if len(store.domain.Spec.ClusterUIDs) != 1 || store.domain.Spec.ClusterUIDs[0] != other.ClusterUID ||
		len(store.domain.Spec.Records) != 1 || len(store.domain.Status.SyncTargets) != 1 || store.domain.Status.SyncTargets[0] != other {
		t.Fatalf("unexpected domain after forgetting a destroyed cluster: %+v", store.domain)
	}
}
