package deploy

import (
	"fmt"
	"slices"

	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/bootstrap"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

// VerifyHost checks the actual installation even when the access profile
// resolves to Local. A reused IP or a copied Local profile is not authority.
func VerifyHost(d *options.Deployment, host string, access *sshutils.SSH, run sshutils.SSHRunCmd) error {
	if slices.Contains(d.ServerIPs, host) && d.ServerIDs[host] == "" || d.Agents.Exists(host) && d.Agents[host].AgentID == "" {
		return fmt.Errorf("missing installation identity for %s", host)
	}
	for _, check := range []struct{ path, field, id string }{
		{serverFilePath, "serverID", d.ServerIDs[host]},
		{bootstrap.AgentFile, "agentID", d.Agents[host].AgentID},
	} {
		if check.id == "" {
			continue
		}
		result, err := run(access, host, "cat "+check.path)
		var data map[string]any
		if err != nil || result.ExitCode != 0 || yaml.Unmarshal([]byte(result.Stdout), &data) != nil || data[check.field] != check.id {
			return fmt.Errorf("cannot verify %s on %s; check the platform, SSH route and installed identity", check.field, host)
		}
	}
	return nil
}
