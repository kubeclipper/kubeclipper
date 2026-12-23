/*
 *
 *  * Copyright 2021 KubeClipper Authors.
 *  *
 *  * Licensed under the Apache License, Version 2.0 (the "License");
 *  * you may not use this file except in compliance with the License.
 *  * You may obtain a copy of the License at
 *  *
 *  *     http://www.apache.org/licenses/LICENSE-2.0
 *  *
 *  * Unless required by applicable law or agreed to in writing, software
 *  * distributed under the License is distributed on an "AS IS" BASIS,
 *  * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *  * See the License for the specific language governing permissions and
 *  * limitations under the License.
 *
 */

package deploy

import (
	"fmt"
	"io"
	"net/netip"
	"strconv"
	"strings"

	"github.com/spf13/pflag"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
)

// AgentFlags is shared by the deploy and join commands.
type AgentFlags struct {
	Hosts, FloatIPs, LogPorts []string
}

func (a *AgentFlags) AddFlags(flags *pflag.FlagSet, ipDetect, nodeIPDetect *string) {
	flags.StringArrayVar(&a.Hosts, "agent", nil, "Agent addresses as [REGION:]IP[,IP...]. Repeat for multiple regions")
	flags.StringArrayVar(
		&a.FloatIPs,
		"float-ip",
		nil,
		"Kubernetes API address reachable by kc-server (AGENT_IP:FLOATING_IP). Repeat per master",
	)
	flags.StringSliceVar(&a.LogPorts, "agent-log-port", nil, "Agent log port by management IP (IP:PORT, repeatable)")
	flags.StringVar(ipDetect, "ip-detect", *ipDetect, "Select the IPv4 address the agent reports to KubeClipper")
	flags.StringVar(nodeIPDetect, "node-ip-detect", *nodeIPDetect, "Select the Kubernetes node IPv4 address")
}

func (a AgentFlags) Parse(defaultRegion string) (options.Agents, error) {
	agents := make(options.Agents)
	for _, spec := range a.Hosts {
		region, hosts, ok := strings.Cut(spec, ":")
		if !ok {
			region, hosts = defaultRegion, spec
		}
		if region == "" {
			return nil, fmt.Errorf("empty region in --agent %q", spec)
		}
		for item := range strings.SplitSeq(hosts, ",") {
			if err := addRange(agents, item, region); err != nil {
				return nil, err
			}
		}
	}
	if err := a.applyOverrides(agents); err != nil {
		return nil, err
	}
	return agents, nil
}
func (a AgentFlags) applyOverrides(agents options.Agents) error {
	for _, entry := range a.FloatIPs {
		host, raw, _ := strings.Cut(entry, ":")
		ip, err := netip.ParseAddr(raw)
		m, ok := agents[host]
		if err != nil || !ok || !ip.Is4() || m.FloatIP != "" {
			return fmt.Errorf("invalid or repeated --float-ip %q, expected AGENT_IP:FLOATING_IP for a selected agent", entry)
		}
		m.FloatIP = raw
		agents[host] = m
	}
	for _, entry := range a.LogPorts {
		host, raw, _ := strings.Cut(entry, ":")
		port, err := strconv.ParseUint(raw, 10, 16)
		m, ok := agents[host]
		if !ok || err != nil || port == 0 || m.AgentLogPort != 0 {
			return fmt.Errorf("invalid or repeated --agent-log-port %q, expected IP:PORT for a selected agent", entry)
		}
		m.AgentLogPort = int(port)
		agents[host] = m
	}
	return nil
}

func PrintAgentSettings(out io.Writer, m options.Metadata) {
	port, err := m.LogPort()
	if err != nil {
		fmt.Fprintf(out, " invalid port: %v", err)
		return
	}
	fmt.Fprintf(out, "  region=%s log-port=%d", m.Region, port)
	if m.FloatIP != "" {
		fmt.Fprintf(out, " control-plane=%s:6443", m.FloatIP)
	}
}
func PrintNetwork(out io.Writer, agent, node string) {
	if agent == "" {
		agent = "first-found"
	}
	if node == "" {
		node = agent + " (follows agent)"
	}
	fmt.Fprintf(out, "Agent IP rule %s, Kubernetes IP rule %s\n", agent, node)
}

func addRange(agents options.Agents, item, region string) error {
	first, last, ranged := strings.Cut(item, "-")
	if !ranged {
		last = first
	}
	start, startErr := netip.ParseAddr(first)
	end, endErr := netip.ParseAddr(last)
	if startErr != nil || endErr != nil || !start.Is4() || !end.Is4() || end.Less(start) {
		return fmt.Errorf("invalid agent IPv4 address or range %q", item)
	}
	for ip := start; ; ip = ip.Next() {
		host := ip.String()
		if prior, exists := agents[host]; exists && prior.Region != region {
			return fmt.Errorf("agent %s has conflicting regions %q and %q", host, prior.Region, region)
		}
		agents[host] = options.Metadata{Region: region}
		if ip == end {
			break
		}
	}
	return nil
}
