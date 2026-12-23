package options

import (
	"github.com/spf13/pflag"

	deliveryregistry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
)

// FlagAliases maps old spellings to the same flag, preserving Changed and required checks.
func FlagAliases(flags *pflag.FlagSet, names map[string]string) {
	previous := flags.GetNormalizeFunc()
	flags.SetNormalizeFunc(func(set *pflag.FlagSet, name string) pflag.NormalizedName {
		if canonical, ok := names[name]; ok {
			return pflag.NormalizedName(canonical)
		}
		return previous(set, name)
	})
}

const AgentNetworkHelp = `
Each host selects two local IPv4 addresses, which can be the same:
  --ip-detect       Address reported by the agent in 'kcctl get nodes -c id,ip'.
  --node-ip-detect  Address Kubernetes uses for the node.
Both accept first-found (first eligible address), interface=REGEX (match a
device name) or cidr=CIDR (match an address in a subnet). On multi-NIC hosts,
pick a rule that matches one address per host. Calico selects its IP separately.`

func AddAgentFlags(flags *pflag.FlagSet, agents, floats *[]string, ipDetect, nodeIPDetect *string) {
	flags.StringArrayVar(agents, "agent", *agents, "Agent addresses as [REGION:]IP[,IP...]. Repeat for multiple regions")
	flags.StringArrayVar(floats, "float-ip", *floats, "Map an agent to a floating IP as AGENT_IP:FLOATING_IP. Repeat for each mapping")
	flags.StringVar(ipDetect, "ip-detect", *ipDetect, "Select the IPv4 address the agent reports to KubeClipper")
	flags.StringVar(nodeIPDetect, "node-ip-detect", *nodeIPDetect, "Select the Kubernetes node IPv4 address")
}

func AddPackageRegistryFlags(flags *pflag.FlagSet, files *deliveryregistry.FileOptions) {
	flags.StringVar(&files.Scheme, "package-registry-scheme", files.Scheme, "Package registry protocol (https or http)")
	flags.StringVar(&files.Username, "package-registry-username", files.Username, "Package registry username")
	flags.StringVar(&files.PasswordFile, "package-registry-password-file", files.PasswordFile,
		"File containing the package registry password or token")
	flags.StringVar(&files.CAFile, "package-registry-ca-file", files.CAFile, "PEM CA file for the package registry")
	flags.BoolVar(&files.SkipTLSVerify, "package-registry-skip-tls-verify", files.SkipTLSVerify,
		"Skip package registry certificate verification (insecure)")
}
