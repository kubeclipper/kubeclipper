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
		if result[host] == nil && t.current[host].Phase != membership.Draining {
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
		if m.IsLearner && host != promote && t.current[host].Phase == membership.Joining {
			continue
		}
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
	return t.checkSurvivors(members, available, retire)
}

func (t *topology) checkSurvivors(members map[string]*clientv3.Member, available map[string]bool, retire []string) error {
	var pending []string
	for _, h := range retire {
		if members[h] != nil {
			pending = append(pending, h)
		}
	}
	if err := checkQuorums(available, pending); err != nil {
		return err
	}
	if len(pending) > 0 {
		return t.checkPeerLinks(available, pending)
	}
	return nil
}

// Election after retirement depends on the surviving peers reaching each
// other, not just on kcctl reaching each client port.
func (t *topology) checkPeerLinks(available map[string]bool, retire []string) error {
	var survivors []string
	for host, live := range available {
		if live && !slices.Contains(retire, host) {
			survivors = append(survivors, host)
		}
	}
	for _, from := range survivors {
		for _, to := range survivors {
			if from == to {
				continue
			}
			cmd := fmt.Sprintf("timeout 4 bash -c 'exec 3<>/dev/tcp/%s/%d'", net.ParseIP(to).String(), t.deployment.EtcdConfig.PeerPort)
			if err := t.run(from, cmd); err != nil {
				return fmt.Errorf("cannot verify etcd peer link %s to %s: %w", from, to, err)
			}
		}
	}
	return nil
}

func (t *topology) confirmMembership(ctx context.Context) error {
	call, cancel := context.WithTimeout(ctx, memberListTimeout)
	defer cancel()
	if err := t.check(call, nil, ""); err != nil {
		return err
	}
	_, err := t.db.Get(call, "__kc_deploy_healthcheck__", clientv3.WithKeysOnly())
	return err
}

func (t *topology) stageMember(ctx context.Context, h string, d *DeployOptions) error {
	if err := t.cleanTarget(h); err != nil {
		return err
	}
	if err := d.stageServer(ctx, t.version); err != nil {
		return err
	}
	if err := t.check(ctx, nil, ""); err != nil {
		return err
	}
	// Write the installation ID before adding the learner so a retry can
	// verify the same host against its lease.
	t.current[h] = t.registration(h, "", t.clusterID)
	if err := t.writeServer(h, t.source); err != nil {
		return err
	}
	resp, err := t.db.MemberAddAsLearner(ctx, []string{t.peer(h)})
	if err != nil {
		return err
	}
	record := t.registration(h, fmt.Sprintf("%x", resp.Member.ID), t.clusterID)
	record.Phase = membership.Joining
	saved, err := t.api.ChangeServer(ctx, &record, false)
	if err != nil {
		return fmt.Errorf("check registration of learner %x on %s before retrying: %w", resp.Member.ID, h, err)
	}
	t.current[h] = saved
	return nil
}

func (t *topology) addServer(ctx context.Context, h string) error {
	d := t.single(h)
	defer d.removeTempFile()
	if t.current[h].Phase != membership.Joining {
		if err := t.stageMember(ctx, h, d); err != nil {
			return err
		}
	}
	record := t.current[h]
	members, err := t.members(ctx)
	if err != nil {
		return err
	}
	if members[h].IsLearner {
		if stepErr := d.startEtcd(h); stepErr != nil {
			return stepErr
		}
		if stepErr := t.promote(ctx, h, members[h].ID); stepErr != nil {
			return stepErr
		}
	}
	if stepErr := t.confirmMembership(ctx); stepErr != nil {
		return stepErr
	}
	if stepErr := t.startServer(ctx, h, d); stepErr != nil {
		return stepErr
	}
	record.Phase = membership.Active
	saved, err := t.api.ChangeServer(ctx, &record, false)
	if err != nil {
		return err
	}
	t.current[h] = saved
	wait, cancel := context.WithTimeout(ctx, t.deployment.KCServerHealthCheckTimeout)
	defer cancel()
	return t.waitServers(wait, t.api, len(t.current))
}

func (t *topology) retireHost(ctx context.Context, h string) error {
	if err := t.verifyRoster(ctx); err != nil {
		return err
	}
	if err := t.check(ctx, []string{h}, ""); err != nil {
		return err
	}
	s := t.current[h]
	if s.Phase == membership.Active {
		s.Phase = membership.Draining
		draining, err := t.api.ChangeServer(ctx, &s, false)
		if err != nil {
			return err
		}
		t.current[h] = draining
	}
	if err := t.removeVoter(ctx, h); err != nil {
		return err
	}
	if _, err := t.serverFile(h); err != nil {
		return err
	}
	if stepErr := t.run(h, "systemctl disable --now kc-server kc-console kc-etcd"); stepErr != nil {
		return stepErr
	}
	if _, err := t.api.ChangeServer(ctx, &s, true); err != nil {
		return err
	}
	delete(t.current, h)
	delete(t.servers, h)
	fmt.Fprintf(t.ErrOut, "Retired %s. Remove the disabled Server, Console and etcd units "+
		"and archive their configuration and data before installing Server on this host again.\n", h)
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
			if current, e := t.members(deadline); e == nil && current[h] != nil && !current[h].IsLearner {
				return nil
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

func (t *topology) removeVoter(ctx context.Context, h string) error {
	members, err := t.members(ctx)
	if err != nil {
		return err
	}
	if members[h] == nil {
		return t.confirmMembership(ctx)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(drainTimeout):
	}
	if stepErr := t.verifyRoster(ctx); stepErr != nil {
		return stepErr
	}
	if stepErr := t.check(ctx, []string{h}, ""); stepErr != nil {
		return stepErr
	}
	if _, err = t.db.MemberRemove(ctx, members[h].ID); err != nil {
		// An interrupted RPC may already have committed. Never replay it blindly.
		if current, e := t.members(ctx); e != nil || current[h] != nil {
			return err
		}
	}
	delete(t.servers, h) // Reject a stale MemberList still containing the retired peer.
	t.db.SetEndpoints(t.addresses(t.source)...)
	return t.confirmMembership(ctx)
}
