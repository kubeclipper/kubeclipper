// Package membership defines KC server discovery. Each installation owns one
// durable record. An expired heartbeat removes a routing candidate, not a host.
package membership

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strconv"
	"time"

	"github.com/google/uuid"
	coordination "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	Namespace    = "server-lease"
	Record       = "kubeclipper.io/server"
	Active       = "active"
	Draining     = "draining"
	Joining      = "joining"
	DefaultsName = "kubeclipper-config"
	DefaultsKey  = "PlatformConfiguration"
	Management   = "kubeclipper.io/management-address"
	Path         = "/api/core.kubeclipper.io/v1"
)

type Etcd struct {
	ClientPort  int    `json:"clientPort" yaml:"clientPort,omitempty"`
	PeerPort    int    `json:"peerPort" yaml:"peerPort,omitempty"`
	MetricsPort int    `json:"metricsPort" yaml:"metricsPort,omitempty"`
	DataDir     string `json:"dataDir" yaml:"dataDir,omitempty"`
}

type OpLog struct {
	Dir       string `json:"dir" yaml:"dir,omitempty"`
	Threshold int    `json:"threshold" yaml:"threshold,omitempty"`
}

type Defaults struct {
	ConsolePort   int     `json:"consolePort"`
	TempDir       string  `json:"tempDir"`
	Etcd          Etcd    `json:"etcd"`
	OpLog         OpLog   `json:"opLog"`
	Networking    Network `json:"networking"`
	DefaultRegion string  `json:"defaultRegion"`
}
type Network struct {
	IPDetect       string `json:"ipDetect"`
	NodeIPDetect   string `json:"nodeIPDetect"`
	CalicoIPDetect string `json:"calicoIPDetect"`
}

type Server struct {
	ID        string            `json:"id"`
	UID       string            `json:"uid,omitempty"`
	Hostname  string            `json:"hostname"`
	Address   string            `json:"managementAddress"`
	Endpoint  string            `json:"endpoint"`
	MemberID  string            `json:"memberID"`
	ClusterID string            `json:"clusterID"`
	Phase     string            `json:"phase"`
	Version   string            `json:"version,omitempty"`
	LastSeen  *metav1.MicroTime `json:"lastSeen,omitempty"`
	Ready     bool              `json:"ready"`
}
type List struct {
	Items           []Server `json:"items"`
	PackageRegistry string   `json:"packageRegistry,omitempty"`
}
type Endpoint struct {
	ID    string `json:"id"`
	URL   string `json:"url"`
	Ready bool   `json:"ready"`
}

// SameInstallation excludes heartbeat, version and lifecycle changes.
func (s *Server) SameInstallation(other *Server) bool {
	return s.ID == other.ID && s.UID == other.UID && s.ClusterID == other.ClusterID && s.MemberID == other.MemberID &&
		s.Address == other.Address && s.Hostname == other.Hostname && s.Endpoint == other.Endpoint
}

func (s *Server) Validate() error {
	if _, err := uuid.Parse(s.ID); err != nil || net.ParseIP(s.Address) == nil || s.Hostname == "" {
		return fmt.Errorf("invalid server identity or management IP")
	}
	if _, err := s.APIPort(); err != nil {
		return err
	}
	for _, id := range []string{s.MemberID, s.ClusterID} {
		if n, e := strconv.ParseUint(id, 16, 64); e != nil || n == 0 {
			return fmt.Errorf("invalid etcd identity")
		}
	}
	switch s.Phase {
	case Active, Draining, Joining:
		return nil
	}
	return fmt.Errorf("invalid server phase")
}
func (record *Server) Lease() (*coordination.Lease, error) {
	s := *record
	if err := s.Validate(); err != nil {
		return nil, err
	}
	s.LastSeen = nil
	s.Ready = false
	s.UID = ""
	s.Version = ""
	body, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	duration := int32(time.Minute / time.Second)
	return &coordination.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: s.ID, Namespace: Namespace, Annotations: map[string]string{Record: string(body)}},
		Spec:       coordination.LeaseSpec{HolderIdentity: &s.ID, LeaseDurationSeconds: &duration},
	}, nil
}
func Decode(l *coordination.Lease, now time.Time) (Server, error) {
	var s Server
	if err := json.Unmarshal([]byte(l.Annotations[Record]), &s); err != nil {
		return s, err
	}
	if l.Namespace != Namespace || s.ID != l.Name || l.Spec.HolderIdentity == nil || *l.Spec.HolderIdentity != s.ID {
		return s, fmt.Errorf("invalid server lease binding")
	}
	s.UID = string(l.UID)
	s.Version = l.Annotations["kubeclipper.io/version"]
	s.LastSeen = l.Spec.RenewTime
	s.Ready = false
	if s.Phase == Active && s.LastSeen != nil && l.Spec.LeaseDurationSeconds != nil {
		age := now.Sub(s.LastSeen.Time)
		s.Ready = age >= -5*time.Second && age < time.Duration(*l.Spec.LeaseDurationSeconds)*time.Second
	}
	if err := s.Validate(); err != nil {
		return Server{}, err
	}
	return s, nil
}
func Members(leases []coordination.Lease, now time.Time) ([]Server, error) {
	out := []Server{}
	seen := map[string]bool{}
	for i := range leases {
		if leases[i].Namespace != Namespace {
			continue
		}
		s, err := Decode(&leases[i], now)
		if err != nil {
			return nil, err
		}
		if seen[s.Address] || seen[s.Endpoint] || seen["id:"+s.MemberID] || len(out) > 0 && s.ClusterID != out[0].ClusterID {
			return nil, fmt.Errorf("inconsistent server membership: %s", s.ID)
		}
		seen[s.Address] = true
		seen[s.Endpoint] = true
		seen["id:"+s.MemberID] = true
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Address < out[j].Address })
	return out, nil
}
func Discover(servers []Server) []Endpoint {
	endpoints := []Endpoint{}
	for idx := range servers {
		s := servers[idx]
		if s.Phase == Active {
			endpoints = append(endpoints, Endpoint{s.ID, s.Endpoint, s.Ready})
		}
	}
	return endpoints
}
func Quorum(n int) int { return n/2 + 1 }
func Advice(n int) string {
	if n < 2 || n%2 != 0 {
		return ""
	}
	if n == 2 {
		return "Both voters must stay online. Restarting either interrupts writes. Consider 3 servers."
	}
	return fmt.Sprintf(
		"%d voters require %d votes and tolerate the same failures as %d. Consider %d or %d servers.",
		n,
		Quorum(n),
		n-1,
		n-1,
		n+1,
	)
}

func (s *Server) APIPort() (int, error) {
	u, err := url.Parse(s.Endpoint)
	if err != nil || u.User != nil || u.Scheme != "https" || u.Port() == "" || net.ParseIP(u.Hostname()) == nil || u.Path != "" ||
		u.RawQuery != "" ||
		u.Fragment != "" {
		return 0, fmt.Errorf("invalid server API endpoint")
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("invalid API port %q", u.Port())
	}
	return port, nil
}
