package k8s

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kubeclipper/kubeclipper/pkg/component"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	bs "github.com/kubeclipper/kubeclipper/pkg/simple/backupstore"
	"github.com/kubeclipper/kubeclipper/pkg/utils/cmdutil"
	"github.com/kubeclipper/kubeclipper/pkg/utils/strutil"
)

const (
	RecoveryDigestIdentity  = "RecoveryDigest/v2/step"
	RecoveryPrepareIdentity = "RecoveryPrepare/v2/step"
	RecoverySwitchIdentity  = "RecoverySwitch/v2/step"
	RecoveryVerifyIdentity  = "RecoveryVerify/v2/step"
)

const (
	recoveryDigestTimeout  = 5 * time.Minute
	recoveryPrepareTimeout = 15 * time.Minute
	recoverySwitchTimeout  = 7 * time.Minute
	recoveryVerifyTimeout  = 5 * time.Minute
)

type RecoveryMaster struct {
	ID, UID, Hostname, IP, Region string
}

// HARecoveryPlan is carried by commands that operate on the same immutable
// topology and snapshot descriptor. It does not contain object-store credentials.
type HARecoveryPlan struct {
	ID, ClusterUID, BackupName, BackupUID, BackupPointUID string
	Masters                                               []RecoveryMaster
	Recovery                                              Recovery
}

type RecoveryProof struct {
	ID     string
	Size   int64
	SHA256 string
}

func IsHARecoveryIdentity(identity string) bool {
	switch identity {
	case RecoveryDigestIdentity, RecoveryPrepareIdentity, RecoverySwitchIdentity, RecoveryVerifyIdentity:
		return true
	}
	return false
}

func registerHARecovery() {
	for _, identity := range []string{RecoveryDigestIdentity, RecoveryPrepareIdentity, RecoverySwitchIdentity, RecoveryVerifyIdentity} {
		if err := component.RegisterAgentStep(identity, &haRecoveryStep{identity: identity}); err != nil {
			panic(err)
		}
	}
}

type haRecoveryStep struct {
	HARecoveryPlan
	identity string
}

func (s *haRecoveryStep) NewInstance() component.ObjectMeta {
	return &haRecoveryStep{identity: s.identity}
}

func (*haRecoveryStep) Uninstall(context.Context, component.Options) ([]byte, error) {
	return nil, fmt.Errorf("HA recovery does not support uninstall")
}

func (p *HARecoveryPlan) Validate() error {
	id, err := uuid.Parse(p.ID)
	if err != nil || p.ID != id.String() || p.ClusterUID == "" || p.BackupUID == "" || p.BackupName == "" || p.BackupPointUID == "" {
		return fmt.Errorf("invalid HA recovery identity or backup reference")
	}
	r := &p.Recovery
	if hasObjectStoreParameters(r) {
		return fmt.Errorf("credentials are not allowed in HA recovery plans")
	}
	if r.StoreType != bs.FSStorage && r.StoreType != bs.S3Storage {
		return fmt.Errorf("unsupported HA recovery backup storage")
	}
	if len(p.Masters) < 2 || len(p.Masters) != len(r.NodeNameList) || len(p.Masters) != len(r.NodeIPList) ||
		r.BackupFileSize <= 0 || !validRecoveryChecksum(r.BackupFileMD5) {
		return fmt.Errorf("invalid HA recovery members or snapshot metadata")
	}
	return validateRecoveryMasters(p.Masters, r.NodeNameList, r.NodeIPList)
}

func hasObjectStoreParameters(r *Recovery) bool {
	return r.AccessKeyID != "" || r.AccessKeySecret != "" || r.Endpoint != "" || r.Bucket != ""
}

func validateRecoveryMasters(masters []RecoveryMaster, names, ips []string) error {
	ids, uids, hosts, addresses := make(map[string]bool), make(map[string]bool), make(map[string]bool), make(map[string]bool)
	for i, member := range masters {
		ip := net.ParseIP(member.IP)
		if member.ID == "" || member.UID == "" || member.Hostname == "" || member.Region == "" ||
			ip == nil || ip.To4() == nil || member.IP != ip.String() || names[i] != member.Hostname || ips[i] != member.IP ||
			ids[member.ID] || uids[member.UID] || hosts[member.Hostname] || addresses[member.IP] {
			return fmt.Errorf("invalid or duplicate HA recovery member")
		}
		ids[member.ID], uids[member.UID], hosts[member.Hostname], addresses[member.IP] = true, true, true, true
	}
	return nil
}

func (p *HARecoveryPlan) Steps(ctx context.Context, metadata *component.ExtraMetadata, targets []v1.StepNode) ([]v1.Step, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if len(targets) != len(p.Masters) {
		return nil, fmt.Errorf("incomplete HA recovery targets")
	}
	// Preserve the post-recovery worker and networking steps.
	post := p.Recovery
	if err := post.MakeInstallSteps(ctx, metadata); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	stages := []struct {
		name, identity string
		timeout        time.Duration
		nodes          []v1.StepNode
	}{
		{"recoveryDigest", RecoveryDigestIdentity, recoveryDigestTimeout, targets[:1]},
		{"recoveryPrepare", RecoveryPrepareIdentity, recoveryPrepareTimeout, targets},
		{"recoverySwitch", RecoverySwitchIdentity, recoverySwitchTimeout, targets},
		{"recoveryVerify", RecoveryVerifyIdentity, recoveryVerifyTimeout, targets},
	}
	steps := make([]v1.Step, 0, len(stages)+len(post.installSteps)-1)
	for _, info := range stages {
		steps = append(steps, v1.Step{
			ID: strutil.GetUUID(), Name: info.name, Action: v1.ActionInstall, Nodes: info.nodes,
			Timeout:  metav1.Duration{Duration: info.timeout},
			Commands: []v1.Command{{Type: v1.CommandCustom, Identity: info.identity, CustomCommand: payload}},
		})
	}
	return append(steps, post.installSteps[1:]...), nil
}

func (p *HARecoveryPlan) ParseProof(data []byte) (RecoveryProof, error) {
	var proof RecoveryProof
	if err := json.Unmarshal(data, &proof); err != nil || proof.ID != p.ID ||
		proof.Size != p.Recovery.BackupFileSize || !validRecoverySHA256(proof.SHA256) {
		return RecoveryProof{}, fmt.Errorf("missing or invalid HA recovery proof")
	}
	return proof, nil
}

func validRecoverySHA256(value string) bool {
	return len(value) == sha256.Size*2 && strings.Trim(value, "0123456789abcdef") == ""
}

func (s *haRecoveryStep) Install(ctx context.Context, opts component.Options) ([]byte, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	task, ok := component.GetRecoveryTask(ctx)
	if !ok || task.OperationUID == "" || task.Generation != 0 || task.Attempt != 0 {
		return nil, fmt.Errorf("HA recovery requires an original Operation v2 task")
	}
	member, err := s.taskMember(task)
	if err != nil {
		return nil, err
	}
	if opts.DryRun {
		return nil, fmt.Errorf("HA recovery tasks must come from an admitted operation")
	}
	if memberErr := verifyLocalRecoveryMember(member); memberErr != nil {
		return nil, memberErr
	}

	if s.identity == RecoveryDigestIdentity {
		return s.snapshotDigest(ctx, task)
	}
	proof, err := s.ParseProof(component.GetExtraData(ctx))
	if err != nil {
		return nil, err
	}
	switch s.identity {
	case RecoveryPrepareIdentity:
		return s.prepare(ctx, task, member, proof)
	case RecoverySwitchIdentity:
		return s.switchOver(ctx, task, proof)
	case RecoveryVerifyIdentity:
		return s.verify(ctx, task, member, proof)
	default:
		return nil, fmt.Errorf("unsupported HA recovery stage")
	}
}

func verifyLocalRecoveryMember(member *RecoveryMaster) error {
	host, ip, err := localRecoveryMember()
	if err != nil {
		return err
	}
	if host != member.Hostname || ip != member.IP {
		return fmt.Errorf("local recovery member identity changed")
	}
	return nil
}

func (s *haRecoveryStep) taskMember(task *component.RecoveryTask) (*RecoveryMaster, error) {
	for i := range s.Masters {
		member := &s.Masters[i]
		if member.ID == task.NodeName && member.UID == task.NodeUID && member.IP == task.NodeIP {
			return member, nil
		}
	}
	return nil, fmt.Errorf("task does not target a planned recovery member")
}

func (s *haRecoveryStep) snapshotSource(ctx context.Context, task *component.RecoveryTask, layout *recoveryLayout) (io.ReadCloser, error) {
	if s.Recovery.StoreType == bs.S3Storage {
		if task.OpenSnapshot == nil {
			return nil, fmt.Errorf("missing task snapshot transport")
		}
		return task.OpenSnapshot(ctx)
	}
	if err := layout.checkSource(s.Recovery.BackupPointRootDir, s.Recovery.BackupFileName); err != nil {
		return nil, err
	}
	source, err := inspectRecoveryPath(filepath.Join(s.Recovery.BackupPointRootDir, s.Recovery.BackupFileName), false, true)
	if err != nil {
		return nil, err
	}
	return openRecoverySource(source)
}

func (s *haRecoveryStep) snapshotDigest(ctx context.Context, task *component.RecoveryTask) ([]byte, error) {
	layout, err := s.Recovery.recoveryLayout()
	if err != nil {
		return nil, err
	}
	source, err := s.snapshotSource(ctx, task, layout)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	checksum, digest := newSnapshotChecksum(), sha256.New()
	if _, err := io.Copy(io.MultiWriter(checksum, digest), io.LimitReader(source, s.Recovery.BackupFileSize+1)); err != nil {
		return nil, fmt.Errorf("read recovery snapshot: %w", err)
	}
	if err := s.Recovery.checkSnapshot(checksum); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return json.Marshal(RecoveryProof{ID: s.ID, Size: checksum.bytes, SHA256: fmt.Sprintf("%x", digest.Sum(nil))})
}

func (s *haRecoveryStep) endpoints() string {
	endpoints := make([]string, 0, len(s.Masters))
	for _, master := range s.Masters {
		endpoints = append(endpoints, "https://"+master.IP+":2379")
	}
	return strings.Join(endpoints, ",")
}

func (s *haRecoveryStep) checkMembers(ctx context.Context) error {
	result, err := cmdutil.RunCmdWithContext(ctx, false, "env", "ETCDCTL_API=3", "etcdctl",
		"--endpoints="+s.endpoints(), "--cacert="+etcdCACertPath, "--cert="+etcdServerCertPath,
		"--key="+etcdServerKeyPath, "-w", "json", "member", "list")
	if err != nil {
		return fmt.Errorf("read etcd membership: %w", err)
	}
	var cluster struct {
		Members []struct {
			Name      string
			PeerURLs  []string
			IsLearner bool
		}
	}
	if err := json.Unmarshal([]byte(result.StdOut()), &cluster); err != nil || len(cluster.Members) != len(s.Masters) {
		return fmt.Errorf("unexpected etcd member list")
	}
	expected := make(map[string]string, len(s.Masters))
	for _, master := range s.Masters {
		expected[master.Hostname] = "https://" + master.IP + ":2380"
	}
	for _, member := range cluster.Members {
		if member.IsLearner || len(member.PeerURLs) != 1 || expected[member.Name] != member.PeerURLs[0] {
			return fmt.Errorf("etcd member does not match restored topology")
		}
		delete(expected, member.Name)
	}
	return nil
}

func (s *haRecoveryStep) checkClusterIdentity(ctx context.Context) error {
	result, err := cmdutil.RunCmdWithContext(ctx, false, "env", "ETCDCTL_API=3", "etcdctl",
		"--endpoints="+s.endpoints(), "--cacert="+etcdCACertPath, "--cert="+etcdServerCertPath,
		"--key="+etcdServerKeyPath, "-w", "json", "endpoint", "status")
	if err != nil {
		return fmt.Errorf("check restored etcd cluster identity: %w", err)
	}
	return verifyRecoveryEndpointIDs(result.StdOut(), s.Masters)
}

func verifyRecoveryEndpointIDs(status string, masters []RecoveryMaster) error {
	var endpoints []struct {
		Endpoint string
		Status   struct {
			Header struct {
				ClusterID uint64 `json:"cluster_id"`
				MemberID  uint64 `json:"member_id"`
			}
			Errors []string
		}
	}
	if err := json.Unmarshal([]byte(status), &endpoints); err != nil || len(endpoints) != len(masters) {
		return fmt.Errorf("incomplete restored etcd endpoint status")
	}
	expected := make(map[string]bool, len(masters))
	for _, master := range masters {
		expected["https://"+master.IP+":2379"] = true
	}
	clusterID := endpoints[0].Status.Header.ClusterID
	members := make(map[uint64]bool, len(masters))
	for _, endpoint := range endpoints {
		header := endpoint.Status.Header
		if !expected[endpoint.Endpoint] || clusterID == 0 || header.ClusterID != clusterID ||
			header.MemberID == 0 || members[header.MemberID] || len(endpoint.Status.Errors) != 0 {
			return fmt.Errorf("restored endpoints do not share one healthy etcd cluster")
		}
		delete(expected, endpoint.Endpoint)
		members[header.MemberID] = true
	}
	return nil
}
