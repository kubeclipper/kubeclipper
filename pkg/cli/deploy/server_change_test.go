package deploy

import (
	"bytes"
	"strings"
	"testing"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/membership"
)

func TestServerCountAdvice(t *testing.T) {
	for _, tc := range []struct {
		before, after int
		answer        string
		yes, ok       bool
	}{
		{0, 2, "", false, false}, {3, 2, "y", false, true}, {3, 4, "no", false, false}, {3, 4, "", true, true}, {3, 5, "", false, true}, {1, 0, "yes", true, false}, {1, 2, "yes", false, true}, {2, 1, "", false, false},
	} {
		var out bytes.Buffer
		err := ConfirmSize(options.IOStreams{In: strings.NewReader(tc.answer + "\n"), ErrOut: &out}, tc.before, tc.after, tc.yes, tc.before > tc.after)
		if (err == nil) != tc.ok || tc.after > 0 && tc.after%2 == 0 && out.Len() == 0 {
			t.Errorf("%+v: %s %v", tc, out.String(), err)
		}
	}
}
func TestServerQuorumChanges(t *testing.T) {
	for _, tc := range []struct {
		voters map[string]bool
		remove []string
		ok     bool
	}{
		{map[string]bool{"a": true}, nil, true},
		{map[string]bool{"a": true}, []string{"a"}, false},
		{map[string]bool{"a": true, "b": false}, []string{"b"}, false},
		{map[string]bool{"a": true, "b": true, "c": false}, []string{"a"}, false},
		{map[string]bool{"a": true, "b": true, "c": false}, []string{"c"}, true},
		{map[string]bool{"a": true, "b": true, "c": true}, []string{"a", "b"}, true},
		{map[string]bool{"a": true, "b": true, "c": true, "d": false}, []string{"a", "b"}, false},
		{map[string]bool{"a": true, "b": true, "c": false, "d": false}, nil, false},
	} {
		if err := checkQuorums(tc.voters, tc.remove); (err == nil) != tc.ok {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

func TestServerTargets(t *testing.T) {
	items := []membership.Server{{ID: "a", Address: "192.0.2.1", Phase: membership.Active, Ready: true}}
	for _, o := range []ServerChange{
		{hosts: []string{"a"}, remove: true},
		{hosts: []string{"missing"}, remove: true},
		{hosts: []string{"192.0.2.1"}},
		{hosts: []string{"192.0.2.2", "192.0.2.2"}},
	} {
		topo := testTopology(items)
		if err := topo.selectHosts(items, "", &o); err == nil {
			t.Errorf("accepted %+v", o)
		}
	}
	topo := testTopology(items)
	if err := topo.selectHosts(items, "", &ServerChange{hosts: []string{"192.0.2.2"}}); err != nil {
		t.Fatal(err)
	}
	if topo.deployment.ServerIDs["192.0.2.2"] == "" {
		t.Fatal("missing server ID")
	}
}
func testTopology(items []membership.Server) *topology {
	d := NewDeployOptions(options.IOStreams{})
	d.deployment.ServerIDs = map[string]string{}
	for i := range items {
		d.deployment.ServerIDs[items[i].Address] = items[i].ID
	}
	return &topology{DeployOptions: d}
}

func TestNewServerUsesExistingEtcdCluster(t *testing.T) {
	d := NewDeployOptions(options.IOStreams{})
	d.servers = map[string]string{"192.0.2.1": "a", "192.0.2.2": "b"}
	text, err := d.renderEtcdConfig("192.0.2.2", false, "existing")
	if err != nil || !strings.Contains(text, "initial-cluster-state: existing") || !strings.Contains(text, "a=https://192.0.2.1:12380,b=https://192.0.2.2:12380") {
		t.Fatal(text, err)
	}
}
func TestServerRemovalSelectsSurvivingAPI(t *testing.T) {
	old := membership.Server{ID: "a", Address: "192.0.2.1", Endpoint: "https://192.0.2.1:8080", Ready: true, Phase: membership.Active}
	survivor := membership.Server{ID: "b", Address: "192.0.2.2", Endpoint: "https://192.0.2.2:8080", Ready: true, Phase: membership.Active}
	items := []membership.Server{old, survivor}
	o := &ServerChange{hosts: []string{old.ID}, remove: true}
	for _, endpoint := range []string{old.Endpoint, "https://localhost:8080", survivor.Endpoint} {
		topo := testTopology(items)
		if err := topo.selectHosts(items, endpoint, o); err != nil {
			t.Fatal(err)
		}
		if topo.switchAPI != (endpoint == old.Endpoint) || topo.source != survivor.Address {
			t.Fatalf("wrong API selection for %s", endpoint)
		}
	}
	items[0].Ready = false
	if err := testTopology(items).selectHosts(items, survivor.Endpoint, o); err == nil {
		t.Fatal("accepted offline member")
	}
}

func TestServerChangeRejectsStaleRoster(t *testing.T) {
	items := []membership.Server{
		{ID: "a", Address: "192.0.2.1", Phase: membership.Active, Ready: true},
		{ID: "b", Address: "192.0.2.2", Phase: membership.Active, Ready: true},
	}
	topo := testTopology(items)
	change := &ServerChange{hosts: []string{"a"}, remove: true}
	if err := topo.selectHosts(items, "", change); err != nil {
		t.Fatal(err)
	}
	items[1].Phase = membership.Draining
	items[1].Ready = false
	if topo.matchRoster(items) == nil {
		t.Fatal("accepted stale removal of the last active server")
	}
	if testTopology(items).selectHosts(items, "", change) == nil {
		t.Fatal("allowed a different drain")
	}
	change.hosts = []string{"b"}
	if err := testTopology(items).selectHosts(items, "", change); err != nil {
		t.Fatal(err)
	}
	items[1].Phase = membership.Joining
	retry := testTopology(items)
	if err := retry.selectHosts(items, "", &ServerChange{hosts: []string{items[1].Address}}); err != nil {
		t.Fatal(err)
	}
	if retry.source != items[0].Address || retry.deployment.ServerIDs[items[1].Address] != "b" {
		t.Fatal("retry replaced identity or used incomplete server")
	}
}
