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

func (t *DeployOptions) peer(host string) string {
	return "https://" + net.JoinHostPort(host, strconv.Itoa(t.deployment.EtcdConfig.PeerPort))
}
func (t *DeployOptions) clientAddress(host string) string {
	return net.JoinHostPort(host, strconv.Itoa(t.deployment.EtcdConfig.ClientPort))
}
func (t *topology) members(ctx context.Context) (map[string]*clientv3.Member, error) {
	call, cancel := context.WithTimeout(ctx, memberListTimeout)
	defer cancel()
	l, err := t.db.MemberList(call)
	if err != nil {
		return nil, err
	}
	if fmt.Sprintf("%x", l.Header.ClusterId) != t.clusterID {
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
		if result[host] == nil {
			return nil, fmt.Errorf("missing etcd member for %s", host)
		}
	}
	return result, nil
}

// Check every intermediate quorum, including during a dry run.
func checkQuorums(available map[string]bool, retire []string) error {
	voters, live := len(available), 0
	for _, healthy := range available {
		if healthy {
			live++
		}
	}
	if voters == 0 || live < membership.Quorum(voters) {
		return fmt.Errorf("no current quorum (%d/%d available)", live, voters)
	}
	for _, host := range retire {
		healthy, ok := available[host]
		if !ok {
			return fmt.Errorf("membership changed during preflight")
		}
		voters--
		if healthy {
			live--
		}
		if voters < 1 || live < membership.Quorum(voters) {
			return fmt.Errorf("change would lose quorum (%d/%d available)", live, voters)
		}
	}
	return nil
}

// Probe each voter directly. The healthy API endpoint alone cannot prove quorum.
func (t *topology) check(ctx context.Context, retire []string, promote string) error {
	members, err := t.members(ctx)
	if err != nil {
		return err
	}
	available := make(map[string]bool, len(members))
	for host, m := range members {
		if m.IsLearner && host != promote {
			return fmt.Errorf("unexpected etcd learner on %s", host)
		}
		healthy, err := t.healthy(ctx, host, m)
		if err != nil {
			return err
		}

		if m.IsLearner {
			if !healthy {
				return fmt.Errorf("learner not ready")
			}
			continue
		}
		available[host] = healthy
	}
	if promote != "" && (members[promote] == nil || !members[promote].IsLearner) {
		return fmt.Errorf("membership changed during preflight")
	}
	// Only a healthy learner can be promoted. Adding its vote preserves an existing quorum.
	return checkQuorums(available, retire)
}

func (t *topology) addServer(ctx context.Context, h string) error {
	if err := t.cleanTarget(h); err != nil {
		return err
	}
	d := t.single(h)
	if err := d.stageServer(ctx, t.version); err != nil {
		return err
	}
	if err := t.check(ctx, nil, ""); err != nil {
		return err
	}
	resp, err := t.db.MemberAddAsLearner(ctx, []string{t.peer(h)})
	if err != nil {
		return err
	}
	id := resp.Member.ID
	record := t.registration(h, fmt.Sprintf("%x", id), t.clusterID)
	t.current[h] = record
	if startErr := d.startEtcd(h); startErr != nil {
		return startErr
	}
	if promoteErr := t.promote(ctx, h, id); promoteErr != nil {
		return promoteErr
	}
	if startErr := t.startServer(ctx, h, d); startErr != nil {
		return startErr
	}
	saved, err := t.api.ChangeServer(ctx, &record, false)
	if err != nil {
		return err
	}
	t.current[h] = saved
	wait, cancel := context.WithTimeout(ctx, t.deployment.KCServerHealthCheckTimeout)
	defer cancel()
	if stepErr := t.waitServers(wait, t.api, len(t.current)); stepErr != nil {
		return stepErr
	}
	d.removeTempFile()
	return nil
}

func (t *topology) retireHost(ctx context.Context, h string) error {
	s := t.current[h]
	if err := t.check(ctx, []string{h}, ""); err != nil {
		return err
	}
	s.Phase = membership.Draining
	draining, err := t.api.ChangeServer(ctx, &s, false)
	if err != nil {
		return err
	}
	// Allow one discovery cycle before stopping this API.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(drainTimeout):
	}
	if stepErr := t.check(ctx, []string{h}, ""); stepErr != nil {
		return stepErr
	}
	id, err := strconv.ParseUint(s.MemberID, 16, 64)
	if err != nil {
		return err
	}
	if _, err = t.db.MemberRemove(ctx, id); err != nil {
		return err
	}
	if _, err = t.serverFile(h); err != nil {
		return err
	}
	if stepErr := t.run(h, "systemctl disable --now kc-server kc-console kc-etcd"); stepErr != nil {
		return stepErr
	}
	if _, err = t.api.ChangeServer(ctx, &draining, true); err != nil {
		return err
	}
	delete(t.current, h)
	delete(t.servers, h)
	t.db.SetEndpoints(t.addresses(t.source)...)
	fmt.Fprintf(t.ErrOut, "Retired %s. Etcd data and PKI remain on the retired host; secure them before reuse.\n", h)
	return nil
}

func (t *topology) healthy(ctx context.Context, host string, m *clientv3.Member) (bool, error) {
	call, cancel := context.WithTimeout(ctx, statusTimeout)
	st, e := t.db.Status(call, t.clientAddress(host))
	cancel()
	healthy := e == nil && st.Leader != 0 && len(st.Errors) == 0
	if e == nil && (st.Header.MemberId != m.ID || fmt.Sprintf("%x", st.Header.ClusterId) != t.clusterID) {
		return false, fmt.Errorf("etcd endpoint identity mismatch on %s", host)
	}

	return healthy, nil
}

func (t *topology) promote(ctx context.Context, h string, id uint64) error {
	deadline, stop := context.WithTimeout(ctx, 2*time.Minute)
	defer stop()
	for {
		err := t.check(deadline, nil, h)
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
	if !known || s.MemberID != fmt.Sprintf("%x", m.ID) || s.ClusterID != t.clusterID || m.Name != "" && m.Name != t.servers[host] {
		return fmt.Errorf("unexpected etcd identity on %s", host)
	}
	return nil
}
