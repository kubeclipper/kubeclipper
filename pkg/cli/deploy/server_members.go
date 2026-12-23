package deploy

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/kubeclipper/kubeclipper/pkg/membership"
)

const (
	statusTimeout = 4 * time.Second
	drainTimeout  = 75 * time.Second
)

func (t *topology) peer(host string) string {
	return "https://" + net.JoinHostPort(host, strconv.Itoa(t.deployment.EtcdConfig.PeerPort))
}
func (t *topology) clientAddress(host string) string {
	return net.JoinHostPort(host, strconv.Itoa(t.deployment.EtcdConfig.ClientPort))
}
func (t *topology) members(ctx context.Context) (map[string]*clientv3.Member, error) {
	call, cancel := context.WithTimeout(ctx, memberListTimeout)
	defer cancel()
	l, err := t.db.MemberList(call)
	if err != nil {
		return nil, err
	}
	if fmt.Sprintf("%x", l.Header.ClusterId) != t.plan.Original[0].ClusterID {
		return nil, fmt.Errorf("etcd cluster identity changed")
	}
	result := map[string]*clientv3.Member{}
	for _, m := range l.Members {
		var host string
		for h := range t.servers {
			if slices.Equal(m.PeerURLs, []string{t.peer(h)}) {
				host = h
				break
			}
		}
		if host == "" || result[host] != nil {
			return nil, fmt.Errorf("unknown etcd peer %x", m.ID)
		}
		if err := t.verifyMember(host, (*clientv3.Member)(m)); err != nil {
			return nil, err
		}
		result[host] = (*clientv3.Member)(m)
	}
	for host := range t.current {
		s := t.current[host]
		if result[host] == nil && (s.Phase != membership.Draining || !slices.Contains(t.plan.Remove, s.ID)) {
			return nil, fmt.Errorf("missing etcd member for %s", host)
		}
	}
	return result, nil
}

func checkQuorums(voters, live int, retiring, liveTarget, promoting bool) error {
	if voters < 1 || live < membership.Quorum(voters) {
		return fmt.Errorf("no current quorum (%d/%d available)", live, voters)
	}
	if retiring {
		voters--
		if liveTarget {
			live--
		}
	}
	if promoting {
		voters++
		live++
	}
	if voters < 1 || live < membership.Quorum(voters) {
		return fmt.Errorf("change would lose quorum (%d/%d available)", live, voters)
	}
	return nil
}

// Probe each voter directly. The healthy API endpoint alone cannot prove quorum.
func (t *topology) check(ctx context.Context, retire, promote string) error {
	members, err := t.members(ctx)
	if err != nil {
		return err
	}
	var voters, live int
	var liveTarget bool
	for host, m := range members {
		if m.IsLearner && host != promote {
			continue
		}
		healthy, err := t.healthy(ctx, host, m, host == retire)
		if err != nil {
			return err
		}

		if m.IsLearner {
			if !healthy {
				return fmt.Errorf("learner not ready")
			}
			continue
		}
		voters++
		if healthy {
			live++
		}
		if host == retire {
			liveTarget = healthy
		}
	}
	if retire != "" && members[retire] == nil || promote != "" && (members[promote] == nil || !members[promote].IsLearner) {
		return fmt.Errorf("membership changed during preflight")
	}
	return checkQuorums(voters, live, retire != "", liveTarget, promote != "")
}
func (t *topology) add(ctx context.Context, h string) error {
	if s, ok := t.current[h]; ok && s.Ready {
		return nil
	}
	members, err := t.members(ctx)
	if err != nil {
		return err
	}
	m := members[h]
	if m == nil || m.IsLearner {
		if m == nil {
			if err := t.stage(ctx, h); err != nil {
				return err
			}
			if err := t.check(ctx, "", ""); err != nil {
				return err
			}
			resp, e := t.db.MemberAddAsLearner(ctx, []string{t.peer(h)})
			if e != nil {
				return e
			}
			m = (*clientv3.Member)(resp.Member)
		}
		if err := t.startEtcd(h, members); err != nil {
			return err
		}
		if err := t.promote(ctx, h, m.ID); err != nil {
			return err
		}
	}
	return t.activate(ctx, h, m.ID)
}
func (t *topology) activate(ctx context.Context, h string, id uint64) error {
	var err error
	if _, ok := t.current[h]; !ok {
		record := t.registration(h, fmt.Sprintf("%x", id), t.plan.Original[0].ClusterID)
		record.Phase = membership.Pending
		saved, e := t.api.ChangeServer(ctx, &record, false)
		if e != nil {
			return e
		}
		t.current[h] = saved
	}
	if stepErr := ctx.Err(); stepErr != nil {
		return stepErr
	}
	if stepErr := t.startServer(ctx, h); stepErr != nil {
		return stepErr
	}
	s := t.current[h]
	if s.Phase == membership.Pending {
		s.Phase = membership.Active
		s, err = t.api.ChangeServer(ctx, &s, false)
		if err != nil {
			return err
		}
	}
	for range 30 {
		l, e := t.api.Servers(ctx)
		if e == nil {
			for idx := range l.Items {
				item := l.Items[idx]
				if item.UID == s.UID && item.Ready {
					t.current[h] = item
					t.single(h).removeTempFile()
					return nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("server %s missing fresh heartbeat", h)
}
func (t *topology) retire(ctx context.Context, id string) error {
	for h := range t.current {
		s := t.current[h]
		if s.ID == id {
			return t.retireHost(ctx, h)
		}
	}
	return nil
}
func (t *topology) retireHost(ctx context.Context, h string) error {
	s := t.current[h]
	id := s.ID
	members, err := t.members(ctx)
	if err != nil {
		return err
	}
	if m := members[h]; m != nil {
		if stepErr := t.check(ctx, h, ""); stepErr != nil {
			return stepErr
		}
		if s.Phase != membership.Draining {
			s.Phase = membership.Draining
			s, err = t.api.ChangeServer(ctx, &s, false)
			if err != nil {
				return err
			}
			t.current[h] = s
		}
		// Allow at least one discovery cycle before stopping this API.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(drainTimeout):
		}
		if stepErr := t.check(ctx, h, ""); stepErr != nil {
			return stepErr
		}
		if _, err = t.db.MemberRemove(ctx, m.ID); err != nil {
			return err
		}
	}
	if id != t.plan.Isolated {
		if _, err = t.serverFile(h); err != nil {
			return err
		}
		if stepErr := t.run(h, "systemctl disable --now kc-server kc-console kc-etcd"); stepErr != nil {
			return stepErr
		}
	}
	if _, err = t.api.ChangeServer(ctx, &s, true); err != nil {
		return err
	}
	delete(t.current, h)
	delete(t.servers, h)
	t.db.SetEndpoints(t.addresses(t.source)...)
	fmt.Fprintf(t.ErrOut, "Retired %s. Etcd data and PKI remain on the retired host; secure them before reuse.\n", h)
	return nil
}

func (t *topology) healthy(ctx context.Context, host string, m *clientv3.Member, retiring bool) (bool, error) {
	call, cancel := context.WithTimeout(ctx, statusTimeout)
	st, e := t.db.Status(call, t.clientAddress(host))
	cancel()
	healthy := e == nil && st.Leader != 0 && len(st.Errors) == 0
	if e == nil && (st.Header.MemberId != m.ID || fmt.Sprintf("%x", st.Header.ClusterId) != t.plan.Original[0].ClusterID) {
		return false, fmt.Errorf("etcd endpoint identity mismatch on %s", host)
	}

	if retiring && t.current[host].ID == t.plan.Isolated && e == nil {
		return false, fmt.Errorf("isolated server %s still answers etcd requests", host)
	}
	return healthy, nil
}

func (t *topology) promote(ctx context.Context, h string, id uint64) error {
	deadline, stop := context.WithTimeout(ctx, 2*time.Minute)
	defer stop()
	for {
		err := t.check(deadline, "", h)
		if err == nil {
			if _, err = t.db.MemberPromote(deadline, id); err == nil {
				break
			}
		}
		select {
		case <-deadline.Done():
			return fmt.Errorf("promote %s: %w", h, err)
		case <-time.After(2 * time.Second):
		}
	}
	return nil
}

func (t *topology) verifyMember(host string, m *clientv3.Member) error {
	s, known := t.current[host]
	if known && (s.MemberID != fmt.Sprintf("%x", m.ID) || m.IsLearner || s.ClusterID != t.plan.Original[0].ClusterID) ||
		!known && t.plan.IDs[host] == "" ||
		m.Name != "" && m.Name != t.servers[host] {
		return fmt.Errorf("unexpected etcd identity on %s", host)
	}
	return nil
}
