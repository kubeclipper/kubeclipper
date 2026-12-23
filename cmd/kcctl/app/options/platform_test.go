package options

import (
	"testing"

	"github.com/kubeclipper/kubeclipper/pkg/membership"
)

func TestRuntimePlanRejectsInconsistentServerSettings(t *testing.T) {
	first := membership.Server{
		ID: "c876bc9d-d05a-4444-81cb-ddb98fecb3eb", Address: "192.0.2.1", Hostname: "one",
		Endpoint: "https://192.0.2.1:8080", Phase: membership.Active, MemberID: "ab", ClusterID: "cd",
		ClientPort: 12379, PeerPort: 12380, MetricsPort: 12381, ConsolePort: 80,
	}
	second := first
	second.ID = "c876bc9d-d05a-4444-81cb-ddb98fecb3ec"
	second.Address, second.Hostname, second.Endpoint, second.MemberID = "192.0.2.2", "two", "https://192.0.2.2:8080", "ac"
	servers := []membership.Server{first, second}
	if _, err := RuntimePlan("{}", servers, ""); err != nil {
		t.Fatal(err)
	}
	servers[1].MetricsPort++
	if _, err := RuntimePlan("{}", servers, ""); err == nil {
		t.Fatal("accepted different metrics ports")
	}
	servers[1] = second
	servers[1].LogThreshold++
	if _, err := RuntimePlan("{}", servers, ""); err == nil {
		t.Fatal("accepted different log thresholds")
	}
}
