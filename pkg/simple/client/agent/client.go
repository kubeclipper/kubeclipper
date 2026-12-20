/*
 * Copyright KubeClipper Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package agent

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/kubeclipper/kubeclipper/pkg/constatns"
	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

type NodePreflightRequest struct {
	ControlPlane bool                            `json:"controlPlane"`
	DataPaths    []string                        `json:"dataPaths"`
	Containerd   *deliveryapis.ResolvedComponent `json:"containerd"`
}

func NewClient(caFile, certFile, keyFile string, timeout time.Duration) (*http.Client, error) {
	certificate, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	caData, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caData) {
		return nil, fmt.Errorf("agent CA contains no certificates")
	}
	return &http.Client{Timeout: timeout, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS12, RootCAs: roots, Certificates: []tls.Certificate{certificate},
	}}}, nil
}

// ClientForNode connects using the management IP and verifies the serving certificate against the Node name.
func ClientForNode(client *http.Client, nodeName string) *http.Client {
	nodeClient := *client
	if transport, ok := client.Transport.(*http.Transport); ok && transport.TLSClientConfig != nil {
		transport = transport.Clone()
		transport.TLSClientConfig.ServerName = nodeName
		transport.DisableKeepAlives = true
		nodeClient.Transport = transport
	}
	return &nodeClient
}

func Endpoint(node *corev1.Node) (string, error) {
	port := node.Status.AgentLogPort
	if port == 0 {
		port = constatns.DefaultAgentLogPort
	}
	if port < 1 || port > 65535 {
		return "", fmt.Errorf("agent port %d is invalid", port)
	}
	if net.ParseIP(node.Status.Ipv4DefaultIP) == nil {
		return "", fmt.Errorf("node management IP is invalid")
	}
	return "https://" + net.JoinHostPort(node.Status.Ipv4DefaultIP, strconv.Itoa(int(port))), nil
}
