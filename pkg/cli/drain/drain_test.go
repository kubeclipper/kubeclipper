package drain

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

func TestForceDrainStopsOnSSHFailure(t *testing.T) {
	c := &DrainOptions{force: true, deployment: &options.Deployment{Agents: options.Agents{"192.0.2.1": {AgentID: "agent-one"}}}}
	node := &v1.Node{}
	node.Name = "agent-one"
	node.UID = "existing"
	node.Status.Ipv4DefaultIP = "192.0.2.99"
	s := &sshutils.SSH{User: "ops", Port: 22, PkFile: filepath.Join(t.TempDir(), "missing")}
	err := c.removeAgentData(node, s)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot verify agentID on 192.0.2.1")
}
