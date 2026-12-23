package deploy

import (
	"bytes"
	"strings"
	"testing"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/membership"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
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
		n, live                     int
		remove, target, promote, ok bool
	}{
		{1, 1, false, false, true, true}, {2, 1, true, false, false, false}, {3, 2, true, true, false, false}, {3, 2, true, false, false, true}, {3, 3, true, true, false, true}, {3, 3, false, false, true, true}, {4, 2, false, false, true, false}, {1, 1, true, true, false, false},
	} {
		if err := checkQuorums(tc.n, tc.live, tc.remove, tc.target, tc.promote); (err == nil) != tc.ok {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}
func TestServerPlanTargets(t *testing.T) {
	s := []membership.Server{{ID: "a", Address: "192.0.2.1", Phase: membership.Active, Ready: true}}
	for _, o := range []ServerChange{{hosts: []string{"a"}, remove: true}, {hosts: []string{"192.0.2.1"}}, {hosts: []string{"192.0.2.2", "192.0.2.2"}}, {hosts: []string{"192.0.2.2"}, replace: "unknown"}} {
		if _, err := o.plan(s); err == nil {
			t.Errorf("accepted %+v", o)
		}
	}
	o := ServerChange{hosts: []string{"192.0.2.2"}, replace: "a"}
	p, err := o.plan(s)
	if err != nil || len(p.Remove) != 1 || p.IDs[o.hosts[0]] == "" {
		t.Fatal(p, err)
	}
}

func TestNewServerUsesExistingEtcdCluster(t *testing.T) {
	d := NewDeployOptions(options.IOStreams{})
	d.servers = map[string]string{"192.0.2.1": "a", "192.0.2.2": "b"}
	text, err := d.renderEtcdConfig("192.0.2.2", false, "existing")
	if err != nil || !strings.Contains(text, "initial-cluster-state: existing") || !strings.Contains(text, "a=https://192.0.2.1:12380,b=https://192.0.2.2:12380") {
		t.Fatal(text, err)
	}
}
func TestOfflineServerNeedsExplicitIsolation(t *testing.T) {
	items := []membership.Server{{ID: "a", Address: "192.0.2.1", Phase: membership.Active, Ready: true}, {ID: "b", Address: "192.0.2.2", Phase: membership.Active}, {ID: "c", Address: "192.0.2.3", Phase: membership.Active, Ready: true}}
	change := ServerChange{hosts: []string{"192.0.2.4"}, replace: "b"}
	if _, err := change.plan(items); err == nil {
		t.Fatal("unfenced replacement")
	}
	change.isolated = "b"
	if _, err := change.plan(items); err != nil {
		t.Fatal(err)
	}
	items[1].Ready = true
	if _, err := change.plan(items); err == nil {
		t.Fatal("live target treated as isolated")
	}
}

func TestServerRemovalSelectsSurvivingAPI(t *testing.T) {
	old := membership.Server{ID: "a", UID: "first", Address: "192.0.2.1", Endpoint: "https://192.0.2.1:8080"}
	survivor := membership.Server{ID: "b", UID: "second", Address: "192.0.2.2", Endpoint: "https://192.0.2.2:8080"}
	plan := serverPlan{Original: []membership.Server{old, survivor}, Remove: []string{old.ID}}
	for _, endpoint := range []string{old.Endpoint, "https://localhost:8080", survivor.Endpoint} {
		topo := topology{plan: plan, current: map[string]membership.Server{}}
		if err := topo.bindRegistrations(&kc.Servers{Items: plan.Original}, endpoint); err != nil {
			t.Fatal(err)
		}
		if topo.switchAPI != (endpoint == old.Endpoint) || topo.source != survivor.Address {
			t.Fatalf("wrong API selection for %s", endpoint)
		}
	}
	old.UID = "replacement"
	topo := topology{plan: plan, current: map[string]membership.Server{}}
	if err := topo.bindRegistrations(&kc.Servers{Items: []membership.Server{old, survivor}}, old.Endpoint); err == nil {
		t.Fatal("accepted replacement registration")
	}
}
