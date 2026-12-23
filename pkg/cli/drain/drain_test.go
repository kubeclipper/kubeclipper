package drain

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/membership"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

func TestForceDrainStopsOnSSHFailure(t *testing.T) {
	c := &DrainOptions{force: true, deployment: &options.Deployment{Agents: options.Agents{"192.0.2.1": {AgentID: "agent-one"}}}}
	node := &v1.Node{}
	node.Name = "agent-one"
	node.Annotations = map[string]string{membership.Management: "192.0.2.1"}
	node.UID = "existing"
	node.Status.Ipv4DefaultIP = "192.0.2.99"
	s := &sshutils.SSH{User: "ops", Port: 22, PkFile: filepath.Join(t.TempDir(), "missing")}
	err := c.removeAgentData(node, s)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot verify agentID on 192.0.2.1")
}

func TestResolveAgent(t *testing.T) {
	nodes := make([]v1.Node, 2)
	for i, name := range []string{"east", "west"} {
		nodes[i].Name = name
		nodes[i].Status.Ipv4DefaultIP = "10.0.0.1"
	}
	nodes[0].Annotations = map[string]string{membership.Management: "192.0.2.1"}
	nodes[0].Status.NodeIpv4DefaultIP = "10.1.0.1"
	for _, arg := range []string{"east", "192.0.2.1", "10.1.0.1"} {
		n, err := resolveAgent(nodes, arg)
		require.NoError(t, err)
		require.Same(t, &nodes[0], n)
	}
	_, err := resolveAgent(nodes, "10.0.0.1")
	require.Error(t, err)
	require.Contains(t, err.Error(), "multiple nodes")
}
