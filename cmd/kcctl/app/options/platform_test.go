package options

import (
	"testing"

	"github.com/kubeclipper/kubeclipper/pkg/membership"
)

func TestRuntimePlanRejectsInconsistentServerSettings(t *testing.T) {
	first := membership.Server{
		ID: "c876bc9d-d05a-4444-81cb-ddb98fecb3eb", Address: "192.0.2.1", Hostname: "one",
		Endpoint: "https://192.0.2.1:8080", Phase: membership.Active, MemberID: "ab", ClusterID: "cd",
	}
	second := first
	second.ID = "c876bc9d-d05a-4444-81cb-ddb98fecb3ec"
	second.Address, second.Hostname, second.Endpoint, second.MemberID = "192.0.2.2", "two", "https://192.0.2.2:8080", "ac"
	servers := []membership.Server{first, second}
	const defaults = `consolePort: 81
tempDir: /tmp/kc
etcd: {clientPort: 12379, peerPort: 12380, metricsPort: 12382, dataDir: /var/lib/kc-etcd}
opLog: {dir: /var/log/kc-agent, threshold: 2048}`
	d, err := RuntimePlan(defaults, servers, "")
	if err != nil {
		t.Fatal(err)
	}
	if d.ConsolePort != 81 || d.EtcdConfig.MetricsPort != 12382 || d.OpLog.Threshold != 2048 {
		t.Fatal("shared settings ignored")
	}
	if _, err = RuntimePlan("{}", servers, ""); err == nil {
		t.Fatal("accepted missing platform settings")
	}
	servers[1].Endpoint = "https://192.0.2.2:8081"
	if _, err = RuntimePlan(defaults, servers, ""); err == nil {
		t.Fatal("accepted different API ports")
	}
}
