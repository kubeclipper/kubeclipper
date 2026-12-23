package kc

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"

	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/pkg/membership"
)

type Servers membership.List

func (c *Client) Servers(ctx context.Context) (*Servers, error) {
	r, err := c.get(ctx, membership.Path+"/servers", nil, nil)
	defer ensureReaderClosed(r)
	if err != nil {
		return nil, err
	}
	list := new(Servers)
	if err := json.NewDecoder(r.body).Decode(list); err != nil {
		return nil, err
	}
	for idx := range list.Items {
		s := list.Items[idx]
		if err := s.Validate(); err != nil {
			return nil, err
		}
	}
	return list, nil
}
func (c *Client) ChangeServer(ctx context.Context, s *membership.Server, retire bool) (membership.Server, error) {
	q := url.Values{}
	if retire {
		q.Set("retire", "true")
	}
	r, err := c.post(ctx, membership.Path+"/servers", q, s, nil)
	defer ensureReaderClosed(r)
	if err != nil {
		return *s, err
	}
	var out membership.Server
	err = json.NewDecoder(r.body).Decode(&out)
	return out, err
}
func (l *Servers) Find(id string) (*Servers, error) {
	for idx := range l.Items {
		s := l.Items[idx]
		if s.ID == id {
			return &Servers{Items: []membership.Server{s}}, nil
		}
	}
	return nil, fmt.Errorf("server %q not found", id)
}
func (l *Servers) JSONPrint() ([]byte, error) { return json.MarshalIndent(l, "", "  ") }
func (l *Servers) YAMLPrint() ([]byte, error) { return yaml.Marshal(l) }
func (l *Servers) TablePrint() (columns []string, rows [][]string) {
	for idx := range l.Items {
		s := l.Items[idx]
		status := s.Phase
		if s.Phase == membership.Active {
			status = "NotReady"
			if s.Ready {
				status = "Ready"
			}
		}
		rows = append(rows, []string{s.ID, s.Hostname, s.Address, s.Endpoint, s.Version, status})
	}
	return []string{"ID", "HOSTNAME", "IP", "ENDPOINT", "VERSION", "STATUS"}, rows
}
