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
	c := &DrainOptions{force: true, deployConfig: &options.DeployConfig{}}
	node := &v1.Node{}
	node.Status.Ipv4DefaultIP = "192.0.2.1"
	s := &sshutils.SSH{User: "ops", Port: 22, PkFile: filepath.Join(t.TempDir(), "missing")}
	err := c.removeAgentData(node, s)
	require.Error(t, err)
	require.Contains(t, err.Error(), "remove agent on 192.0.2.1 failed")
}
