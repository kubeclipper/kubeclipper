package kc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/kubeclipper/kubeclipper/pkg/oplog"
	operationsv1alpha1 "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
)

func testClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &Client{host: u.Host, scheme: "http", client: http.DefaultClient}
}

func TestGetOperationTaskLogUsesV2TaskEndpoint(t *testing.T) {
	var request *http.Request
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		request = r
		if err := json.NewEncoder(w).Encode(oplog.LogContentResponse{Content: "log", DeliverySize: 3, LogSize: 3}); err != nil {
			t.Errorf("encode log response: %v", err)
		}
	})
	got, err := client.GetOperationTaskLog(context.Background(), "task-a", 17)
	if err != nil {
		t.Fatal(err)
	}
	if got.Content != "log" {
		t.Fatalf("content = %q", got.Content)
	}
	if request.URL.Path != operationTaskPath+"/task-a/logs" {
		t.Fatalf("path = %q", request.URL.Path)
	}
	if request.URL.Query().Get("offset") != "17" {
		t.Fatalf("offset = %q", request.URL.Query().Get("offset"))
	}
}

func TestListOperationTasksFiltersByOperationUID(t *testing.T) {
	var request *http.Request
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		request = r
		if err := json.NewEncoder(w).Encode(&operationsv1alpha1.OperationTaskList{}); err != nil {
			t.Errorf("encode task list: %v", err)
		}
	})
	if _, err := client.ListOperationTasks(context.Background(), "operation-uid"); err != nil {
		t.Fatal(err)
	}
	if got := request.URL.Query().Get("fieldSelector"); got != "spec.operationRef.uid=operation-uid" {
		t.Fatalf("fieldSelector = %q", got)
	}
}

func TestClusterKubeconfigUsesDirectAndProxyEndpoints(t *testing.T) {
	for _, proxy := range []bool{false, true} {
		var request *http.Request
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			request = r
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("kind: Config\n"))
		})
		data, err := client.ClusterKubeconfig(context.Background(), "demo", proxy)
		if err != nil || string(data) != "kind: Config\n" {
			t.Fatalf("kubeconfig = %q, err = %v", data, err)
		}
		if request.Method != http.MethodGet || request.URL.Path != clustersPath+"/demo/kubeconfig" {
			t.Fatalf("request = %s %s", request.Method, request.URL)
		}
		value := request.URL.Query().Get("proxy")
		if proxy && value != "true" || !proxy && value != "" {
			t.Fatalf("proxy option = %q for proxy=%t", value, proxy)
		}
	}
}

func TestListOperationsUsesV2ListOptions(t *testing.T) {
	var request *http.Request
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		request = r
		if err := json.NewEncoder(w).Encode(&OperationList{
			ListMeta: metav1.ListMeta{Continue: "next-page"},
		}); err != nil {
			t.Errorf("encode operation list: %v", err)
		}
	})

	list, err := client.ListOperations(context.Background(), OperationListOptions{
		LabelSelector:   "kubeclipper.io/cluster=demo",
		FieldSelector:   "metadata.name=operation-a",
		Limit:           10,
		Continue:        "opaque-token",
		ResourceVersion: "42",
	})
	if err != nil {
		t.Fatal(err)
	}
	if list.Continue != "next-page" {
		t.Fatalf("continue = %q", list.Continue)
	}
	query := request.URL.Query()
	if query.Get("labelSelector") != "kubeclipper.io/cluster=demo" {
		t.Fatalf("labelSelector = %q", query.Get("labelSelector"))
	}
	if query.Get("fieldSelector") != "metadata.name=operation-a" {
		t.Fatalf("fieldSelector = %q", query.Get("fieldSelector"))
	}
	if query.Get("limit") != "10" || query.Get("continue") != "opaque-token" || query.Get("resourceVersion") != "42" {
		t.Fatalf("list options = %s", request.URL.RawQuery)
	}
}

func TestOperationControlUsesCASPreconditions(t *testing.T) {
	for _, subresource := range []string{"retry", "cancel"} {
		t.Run(subresource, func(t *testing.T) {
			var request *http.Request
			var body operationsv1alpha1.OperationControlRequest
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				request = r
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if err := json.NewEncoder(w).Encode(&operationsv1alpha1.Operation{ObjectMeta: metav1.ObjectMeta{Name: "op"}}); err != nil {
					t.Errorf("encode operation: %v", err)
				}
			})
			op := &operationsv1alpha1.Operation{ObjectMeta: metav1.ObjectMeta{Name: "op", UID: types.UID("uid"), ResourceVersion: "42"}}
			var err error
			if subresource == "retry" {
				_, err = client.RetryOperation(context.Background(), op)
			} else {
				_, err = client.CancelOperation(context.Background(), op)
			}
			if err != nil {
				t.Fatal(err)
			}
			if request.Method != http.MethodPost || request.URL.Path != operationPath+"/op/"+subresource {
				t.Fatalf("request = %s %s", request.Method, request.URL.Path)
			}
			if body.UID != "uid" || body.ResourceVersion != "42" {
				t.Fatalf("body = %#v", body)
			}
		})
	}
}

func TestSubmitClusterUpgradeReturnsReservation(t *testing.T) {
	cli := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != clustersPath+"/demo/upgrade" {
			t.Errorf("unexpected request: %v", r.URL)
		}
		w.Header().Set("X-Operation-Name", "owned-upgrade")
		w.WriteHeader(http.StatusOK)
	})
	name, err := cli.SubmitClusterUpgrade(context.Background(), "demo", nil)
	if err != nil || name != "owned-upgrade" {
		t.Fatalf("got name %q, err %v", name, err)
	}
}
