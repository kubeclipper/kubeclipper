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
	"reflect"
	"testing"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
)

func TestAgentFlagsRejectInvalidMappings(t *testing.T) {
	for _, flags := range []AgentFlags{
		{Hosts: []string{"192.0.2.1-"}},
		{Hosts: []string{"192.0.2.3-192.0.2.1"}},
		{Hosts: []string{"a:192.0.2.1", "b:192.0.2.1"}},
		{Hosts: []string{"192.0.2.1"}, FloatIPs: []string{"192.0.2.1:invalid"}},
		{Hosts: []string{"192.0.2.1"}, FloatIPs: []string{"192.0.2.2:192.0.2.3"}},
		{Hosts: []string{"192.0.2.1"}, FloatIPs: []string{"192.0.2.1:192.0.2.3", "192.0.2.1:192.0.2.4"}},
		{Hosts: []string{"192.0.2.1"}, LogPorts: []string{"192.0.2.2:80"}},
		{Hosts: []string{"192.0.2.1"}, LogPorts: []string{"192.0.2.1:0"}},
		{Hosts: []string{"192.0.2.1"}, LogPorts: []string{"192.0.2.1:65536"}},
		{Hosts: []string{"192.0.2.1"}, LogPorts: []string{"192.0.2.1:80", "192.0.2.1:81"}},
	} {
		if _, err := flags.Parse("default"); err == nil {
			t.Errorf("accepted invalid flags: %+v", flags)
		}
	}
}

func TestBuildAgent(t *testing.T) {
	agentRegions := []string{
		"us-west-1:192.168.1.1,192.168.1.2,192.168.1.3-192.168.1.4"}
	fips := []string{
		"192.168.1.1:1.1.1.1",
		"192.168.1.2:2.2.2.2",
		"192.168.1.3:3.3.3.3",
	}
	defaultRegion := "default"
	want := options.Agents{
		"192.168.1.1": options.Metadata{Region: "us-west-1", FloatIP: "1.1.1.1"},
		"192.168.1.2": options.Metadata{Region: "us-west-1", FloatIP: "2.2.2.2"},
		"192.168.1.3": options.Metadata{Region: "us-west-1", FloatIP: "3.3.3.3"},
		"192.168.1.4": options.Metadata{Region: "us-west-1"},
	}
	flags := AgentFlags{Hosts: append(agentRegions, "192.0.2.1"), FloatIPs: fips, LogPorts: []string{"192.0.2.1:1234"}}
	want["192.0.2.1"] = options.Metadata{Region: defaultRegion, AgentLogPort: 1234}
	agent, err := flags.Parse(defaultRegion)
	if err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(agent, want) {
		t.Fatalf("got: %#v want: %#v", agent, want)
	}
}
