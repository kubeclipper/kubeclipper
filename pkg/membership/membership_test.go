package membership

import (
	"testing"
	"time"

	coordination "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestServerLivenessDoesNotChangeIdentity(t *testing.T) {
	s := Server{ID: "c876bc9d-d05a-4444-81cb-ddb98fecb3eb", Address: "192.0.2.1", Hostname: "one", Endpoint: "https://192.0.2.1:8080", Phase: Active, MemberID: "ab", ClusterID: "cd", ClientPort: 12379, PeerPort: 12380, MetricsPort: 12381, ConsolePort: 80, Ready: true}
	l, err := s.Lease()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if entry, e := Decode(l, now); e != nil || entry.Ready {
		t.Fatalf("registration without heartbeat: %+v %v", entry, e)
	}
	beat := metav1.NewMicroTime(now)
	l.Spec.RenewTime = &beat
	l.UID = "one"
	for _, test := range []struct {
		age   time.Duration
		ready bool
	}{{0, true}, {59 * time.Second, true}, {time.Minute, false}, {-time.Minute, false}} {
		entries, e := Members([]coordination.Lease{*l, {}}, now.Add(test.age))
		if e != nil || len(entries) != 1 || entries[0].Ready != test.ready || entries[0].UID != "one" {
			t.Fatalf("age %s: %+v %v", test.age, entries, e)
		}
	}
	if _, err = Members([]coordination.Lease{*l, *l}, now); err == nil {
		t.Fatal("accepted duplicate member")
	}
	l.Name = "new"
	if _, err = Decode(l, now); err == nil {
		t.Fatal("accepted changed identity")
	}
	s.Phase = Draining
	if len(Discover([]Server{s})) != 0 {
		t.Fatal("draining endpoint advertised")
	}
}
