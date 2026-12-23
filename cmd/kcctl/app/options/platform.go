package options

import (
	"fmt"
	"net/url"
	"strconv"

	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/pkg/membership"
	"github.com/kubeclipper/kubeclipper/pkg/utils/autodetection"
)

// RuntimePlan projects independent sources onto the existing installer inputs.
// It is never serialized to the API.
func RuntimePlan(data string, servers []membership.Server, registry string) (*Deployment, error) {
	var defaults membership.Defaults
	if data == "" {
		return nil, fmt.Errorf("missing platform defaults")
	}
	if err := yaml.Unmarshal([]byte(data), &defaults); err != nil {
		return nil, err
	}
	if len(servers) == 0 {
		return nil, fmt.Errorf("missing server registrations; check server membership")
	}
	d := NewDeployOptions()
	d.ServerIDs = map[string]string{}
	d.Agents = Agents{}
	d.PackageRegistry = registry
	d.IPDetect = defaults.Networking.IPDetect
	if d.IPDetect == "" {
		d.IPDetect = autodetection.MethodFirst
	}
	d.NodeIPDetect = defaults.Networking.NodeIPDetect
	d.CalicoIPDetect = defaults.Networking.CalicoIPDetect
	if defaults.DefaultRegion != "" {
		d.DefaultRegion = defaults.DefaultRegion
	}
	if err := applyServers(d, servers); err != nil {
		return nil, err
	}
	return d, nil
}
func applyServers(d *Deployment, servers []membership.Server) error {
	for idx := range servers {
		s := servers[idx]
		if err := s.Validate(); err != nil {
			return err
		}
		u, err := url.Parse(s.Endpoint)
		if err != nil {
			return err
		}
		port, err := strconv.Atoi(u.Port())
		if err != nil {
			return err
		}
		etcd := Etcd{ClientPort: s.ClientPort, PeerPort: s.PeerPort, MetricsPort: s.MetricsPort, DataDir: s.DataDir}
		log := OpLog{Dir: s.LogDir, Threshold: s.LogThreshold}
		if len(d.ServerIPs) > 0 &&
			(port != d.ServerPort || s.ConsolePort != d.ConsolePort || s.TempDir != d.TempDir || etcd != *d.EtcdConfig || log != *d.OpLog) {
			return fmt.Errorf("server settings differ; inspect server %s", s.ID)
		}
		d.ServerIPs = append(d.ServerIPs, s.Address)
		d.ServerIDs[s.Address] = s.ID
		d.ServerPort = port
		d.ConsolePort = s.ConsolePort
		d.TempDir = s.TempDir
		d.EtcdConfig = &etcd
		d.OpLog = &log
		if s.Ready && s.Phase == membership.Active {
			d.APIEndpoints = append(d.APIEndpoints, s.Endpoint)
		}
	}
	return nil
}
