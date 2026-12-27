package k8s

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/kubeclipper/kubeclipper/pkg/component"
	"github.com/kubeclipper/kubeclipper/pkg/simple/downloader"
	"github.com/kubeclipper/kubeclipper/pkg/utils/cmdutil"
)

const (
	recoveryStateFile = "state.json"
	phasePrepared     = "prepared"
	phaseSwitched     = "switched"
)

type recoveryDiskID struct{ Device, Inode uint64 }

type recoveryDirectoryRecord struct {
	Work                             string
	Workspace, Original, Replacement recoveryDiskID
	StageDigest                      string
}

type recoveryState struct {
	OperationUID, NodeUID, PlanDigest, Phase string
	Proof                                    RecoveryProof
	Manifests, Etcd                          recoveryDirectoryRecord
}

func (s *haRecoveryStep) statePath() string {
	return filepath.Join(filepath.Clean(s.Recovery.RestoreDir), ".ha-recovery-"+s.ID)
}

func (s *haRecoveryStep) planDigest() (string, error) {
	data, err := json.Marshal(&s.HARecoveryPlan)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func (s *haRecoveryStep) prepare(
	ctx context.Context, task *component.RecoveryTask, member *RecoveryMaster, expected RecoveryProof,
) ([]byte, error) {
	layout, err := s.Recovery.recoveryLayout()
	if err != nil {
		return nil, err
	}
	stateDir, err := s.reserveState(layout)
	if err != nil {
		return nil, err
	}
	defer stateDir.Close()
	attempt, err := newRecoveryAttempt(layout, false)
	if err != nil {
		return nil, err
	}
	defer attempt.removeEmptyWorkDirs()
	digest, err := s.planDigest()
	if err != nil {
		return nil, err
	}
	state := recoveryState{OperationUID: task.OperationUID, NodeUID: task.NodeUID, PlanDigest: digest, Proof: expected}
	if stateErr := prepareRecoveryState(ctx, stateDir, &state, attempt); stateErr != nil {
		return nil, stateErr
	}
	if prepareErr := s.prepareOffline(ctx, task, member, expected.SHA256, layout, attempt); prepareErr != nil {
		return nil, prepareErr
	}
	state.Manifests, err = recordRecoveryDirectory(ctx, &attempt.manifests)
	if err != nil {
		return nil, err
	}
	state.Etcd, err = recordRecoveryDirectory(ctx, &attempt.etcd)
	if err != nil {
		return nil, err
	}
	if err := writeHARecoveryState(stateDir, &state, phasePrepared); err != nil {
		return nil, err
	}
	return json.Marshal(expected)
}

func (s *haRecoveryStep) reserveState(layout *recoveryLayout) (*os.File, error) {
	root, err := openRecoveryCache(layout.restore, true)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	const privateMode = 0700
	if err := os.Mkdir(filepath.Join(recoveryFDPath(root.Fd()), filepath.Base(s.statePath())), privateMode); err != nil {
		return nil, fmt.Errorf("reserve HA recovery workspace: %w", err)
	}
	if err := root.Sync(); err != nil {
		return nil, err
	}
	return openHARecoveryState(s.statePath())
}

func prepareRecoveryState(ctx context.Context, dir *os.File, state *recoveryState, a *recoveryAttempt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	state.Manifests.Work, state.Etcd.Work = a.manifests.work, a.etcd.work
	if err := writeHARecoveryState(dir, state, "preparing"); err != nil {
		return err
	}
	for _, d := range []*recoveryDirectory{&a.manifests, &a.etcd} {
		original, err := recoveryIdentity(d.original)
		if err != nil {
			return err
		}
		workspace, err := recoveryIdentity(d.workInfo)
		if err != nil {
			return err
		}
		if original.Device != workspace.Device {
			return fmt.Errorf("recovery workspace is not on the live directory volume")
		}
		if err := probeRecoveryRename(d.work); err != nil {
			return fmt.Errorf("verify atomic directory rename on %s: %w", d.work, err)
		}
	}
	return nil
}

func probeRecoveryRename(work string) error {
	source, err := os.MkdirTemp(work, "rename-probe-")
	if err != nil {
		return err
	}
	target := source + ".new"
	if err := renameRecoveryDirectory(source, target); err != nil {
		_ = os.Remove(source)
		return err
	}
	return os.Remove(target)
}

func (s *haRecoveryStep) prepareOffline(
	ctx context.Context, task *component.RecoveryTask, member *RecoveryMaster, expectedSHA string, layout *recoveryLayout, a *recoveryAttempt,
) error {
	running, err := recoveryEtcdRunning(ctx, false)
	if err != nil {
		return err
	}
	if !running {
		return fmt.Errorf("managed local etcd is not running before HA recovery preparation")
	}
	if memberErr := s.checkMembers(ctx); memberErr != nil {
		return memberErr
	}
	source, err := s.snapshotSource(ctx, task, layout)
	if err != nil {
		return err
	}
	defer source.Close()
	hash := sha256.New()
	if err := s.Recovery.writePrivateSnapshot(a, io.TeeReader(source, hash)); err != nil {
		return err
	}
	if fmt.Sprintf("%x", hash.Sum(nil)) != expectedSHA {
		return fmt.Errorf("snapshot content differs from the recovery digest")
	}
	if err := s.Recovery.restoreOffline(ctx, false, a, member.Hostname, member.IP, s.ID); err != nil {
		return err
	}
	if err := verifyOfflineRecoveryData(a.etcd.staged()); err != nil {
		return err
	}
	if _, err := cmdutil.RunCmdWithContext(ctx, false, "cp", "-aT", "--", a.manifests.live, a.manifests.staged()); err != nil {
		return fmt.Errorf("prepare static manifests: %w", err)
	}
	return ctx.Err()
}

func verifyOfflineRecoveryData(staged string) error {
	db, err := inspectRecoveryPath(filepath.Join(staged, "member", "snap", "db"), false, true)
	if err != nil || db.info.Size() <= 0 {
		return fmt.Errorf("offline etcd restore did not produce a nonempty member database")
	}
	wal, err := inspectRecoveryPath(filepath.Join(staged, "member", "wal"), true, true)
	if err != nil {
		return fmt.Errorf("offline etcd restore did not produce a member WAL")
	}
	entries, err := os.ReadDir(wal.path)
	if err != nil || len(entries) == 0 {
		return fmt.Errorf("offline etcd restore did not produce a member WAL")
	}
	return nil
}

func recordRecoveryDirectory(ctx context.Context, d *recoveryDirectory) (recoveryDirectoryRecord, error) {
	original, err := recoveryIdentity(d.original)
	if err != nil {
		return recoveryDirectoryRecord{}, err
	}
	workspace, err := recoveryIdentity(d.workInfo)
	if err != nil {
		return recoveryDirectoryRecord{}, err
	}
	stage, err := inspectRecoveryPath(d.staged(), true, true)
	if err != nil {
		return recoveryDirectoryRecord{}, err
	}
	replacement, err := recoveryIdentity(stage.info)
	if err != nil {
		return recoveryDirectoryRecord{}, err
	}
	digest, err := digestRecoveryTree(ctx, d.staged())
	return recoveryDirectoryRecord{
		Work: d.work, Workspace: workspace, Original: original, Replacement: replacement, StageDigest: digest,
	}, err
}

func openHARecoveryState(path string) (*os.File, error) {
	dir, err := inspectRecoveryPath(path, true, true)
	if err != nil {
		return nil, err
	}
	return openRecoveryCache(dir, false)
}

func writeHARecoveryState(dir *os.File, state *recoveryState, phase string) error {
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	if identityErr := checkDirectoryIdentity(dir.Name(), info); identityErr != nil {
		return identityErr
	}
	state.Phase = phase
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	const mode = 0600
	if err := downloader.AtomicWriteFile(filepath.Join(recoveryFDPath(dir.Fd()), recoveryStateFile), data, mode); err != nil {
		return err
	}
	return dir.Sync()
}

func (s *haRecoveryStep) loadState(task *component.RecoveryTask, expected RecoveryProof) (*os.File, *recoveryState, error) {
	dir, err := openHARecoveryState(s.statePath())
	if err != nil {
		return nil, nil, err
	}
	file, err := openRecoveryFile(dir, recoveryStateFile)
	if err != nil {
		dir.Close()
		return nil, nil, err
	}
	defer file.Close()
	digest, err := s.planDigest()
	if err != nil {
		dir.Close()
		return nil, nil, err
	}
	state := &recoveryState{}
	const maxState = 32 * 1024
	err = json.NewDecoder(io.LimitReader(file, maxState)).Decode(state)
	if err != nil || state.OperationUID != task.OperationUID || state.NodeUID != task.NodeUID ||
		state.PlanDigest != digest || state.Proof != expected {
		dir.Close()
		return nil, nil, fmt.Errorf("HA recovery state does not match the current operation and node")
	}
	return dir, state, nil
}

func (s *haRecoveryStep) switchOver(ctx context.Context, task *component.RecoveryTask, expected RecoveryProof) ([]byte, error) {
	dir, state, err := s.loadState(task, expected)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if state.Phase != phasePrepared {
		return nil, fmt.Errorf("HA recovery state %s requires operator reconciliation at %s", state.Phase, s.statePath())
	}
	a, err := s.preparedAttempt(ctx, state, false)
	if err != nil {
		return nil, err
	}
	if err := switchRecoveryDirectories(ctx, dir, state, a); err != nil {
		return nil, a.withBackups(fmt.Errorf("HA recovery switch requires operator reconciliation at %s: %w", s.statePath(), err))
	}
	return json.Marshal(expected)
}

func (s *haRecoveryStep) preparedAttempt(ctx context.Context, state *recoveryState, switched bool) (*recoveryAttempt, error) {
	a := &recoveryAttempt{rename: renameRecoveryDirectory}
	for _, target := range []struct {
		dir    *recoveryDirectory
		path   string
		record recoveryDirectoryRecord
	}{
		{&a.manifests, s.Recovery.ManifestsYaml, state.Manifests},
		{&a.etcd, s.Recovery.EtcdDataDir, state.Etcd},
	} {
		if err := bindRecoveryDirectory(target.dir, target.path, &target.record, switched); err != nil {
			return nil, err
		}
		if !switched {
			if err := verifyPreparedRecoveryTree(ctx, target.dir, target.record.StageDigest); err != nil {
				return nil, err
			}
		}
	}
	if switched {
		return a, nil
	}
	digest, err := digestRecoveryTree(ctx, a.manifests.live)
	if err != nil || digest != state.Manifests.StageDigest {
		return nil, fmt.Errorf("live static manifests changed since recovery preparation")
	}
	return a, nil
}

func bindRecoveryDirectory(d *recoveryDirectory, path string, record *recoveryDirectoryRecord, switched bool) error {
	d.live, d.work = filepath.Clean(path), record.Work
	if filepath.Dir(d.work) != filepath.Dir(d.live) || !strings.HasPrefix(filepath.Base(d.work), ".kc-recovery-"+filepath.Base(d.live)+"-") {
		return fmt.Errorf("recovery workspace is not beside its original")
	}
	original, replacement := d.live, d.staged()
	if switched {
		original, replacement = d.backup(), d.live
	}
	for _, item := range []struct {
		path   string
		expect recoveryDiskID
		info   *fs.FileInfo
	}{
		{d.work, record.Workspace, &d.workInfo},
		{original, record.Original, &d.original},
		{replacement, record.Replacement, &d.replacement},
	} {
		current, err := inspectRecoveryPath(item.path, true, true)
		if err != nil {
			return err
		}
		id, err := recoveryIdentity(current.info)
		if err != nil || id != item.expect {
			return fmt.Errorf("recovery directory identity changed at %s", item.path)
		}
		*item.info = current.info
	}
	return nil
}

func verifyPreparedRecoveryTree(ctx context.Context, dir *recoveryDirectory, expected string) error {
	if err := checkDirectoryIdentity(dir.work, dir.workInfo); err != nil {
		return err
	}
	if err := checkDirectoryIdentity(dir.staged(), dir.replacement); err != nil {
		return err
	}
	digest, err := digestRecoveryTree(ctx, dir.staged())
	if err != nil {
		return fmt.Errorf("cannot verify prepared recovery data at %s: %w", dir.staged(), err)
	}
	if digest != expected {
		return fmt.Errorf("prepared recovery data changed at %s", dir.staged())
	}
	return nil
}

func switchRecoveryDirectories(ctx context.Context, journal *os.File, state *recoveryState, a *recoveryAttempt) error {
	if err := writeHARecoveryState(journal, state, "saving-manifests"); err != nil {
		return err
	}
	if err := a.saveHAOriginal(ctx, &a.manifests); err != nil {
		return err
	}
	if err := waitRecoveryEtcdStopped(ctx); err != nil {
		return err
	}
	if err := recheckStoppedRecovery(ctx, state, a); err != nil {
		return err
	}
	if err := writeHARecoveryState(journal, state, "saving-etcd"); err != nil {
		return err
	}
	if err := a.saveHAOriginal(ctx, &a.etcd); err != nil {
		return err
	}
	for _, target := range []struct {
		stage string
		dir   *recoveryDirectory
	}{
		{"publishing-etcd", &a.etcd},
		{"publishing-manifests", &a.manifests},
	} {
		if err := writeHARecoveryState(journal, state, target.stage); err != nil {
			return err
		}
		if err := a.move(ctx, target.dir.staged(), target.dir.live, target.dir.replacement); err != nil {
			return err
		}
		if err := syncRecoveryMove(target.dir); err != nil {
			return err
		}
	}
	return writeHARecoveryState(journal, state, phaseSwitched)
}

// The stop wait can outlast the checks made when entering cutover.
func recheckStoppedRecovery(ctx context.Context, state *recoveryState, a *recoveryAttempt) error {
	if err := checkDirectoryIdentity(a.manifests.live, nil); err != nil {
		return err
	}
	if err := checkDirectoryIdentity(a.manifests.backup(), a.manifests.original); err != nil {
		return err
	}
	if err := verifyPreparedRecoveryTree(ctx, &a.manifests, state.Manifests.StageDigest); err != nil {
		return err
	}
	return verifyPreparedRecoveryTree(ctx, &a.etcd, state.Etcd.StageDigest)
}

func (a *recoveryAttempt) saveHAOriginal(ctx context.Context, dir *recoveryDirectory) error {
	if err := a.save(ctx, dir); err != nil {
		return err
	}
	return syncRecoveryMove(dir)
}

func syncRecoveryMove(dir *recoveryDirectory) error {
	if err := syncRecoveryDirectory(dir.work); err != nil {
		return err
	}
	return syncRecoveryDirectory(filepath.Dir(dir.live))
}

func (s *haRecoveryStep) verify(
	ctx context.Context, task *component.RecoveryTask, member *RecoveryMaster, expected RecoveryProof,
) ([]byte, error) {
	dir, state, err := s.loadState(task, expected)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if state.Phase != phaseSwitched {
		return nil, fmt.Errorf("HA recovery member has not completed its switch")
	}
	if _, err := s.preparedAttempt(ctx, state, true); err != nil {
		return nil, err
	}
	if err := retryFunc(ctx, recoveryPollInterval, "verify restored etcd cluster", func(ctx context.Context) error {
		if err := checkRecoveryEtcd(ctx, false, s.endpoints()); err != nil {
			return err
		}
		if err := s.checkClusterIdentity(ctx); err != nil {
			return err
		}
		return s.checkMembers(ctx)
	}); err != nil {
		return nil, err
	}
	if _, err := cmdutil.RunCmdWithContext(ctx, false, "systemctl", "restart", "kubelet"); err != nil {
		return nil, err
	}
	if err := retryFunc(ctx, recoveryPollInterval, "verify restored kubelet and API", func(ctx context.Context) error {
		if err := checkRecoveryKubelet(ctx, false); err != nil {
			return err
		}
		_, err := cmdutil.RunCmdWithContext(ctx, false, "kubectl",
			"--kubeconfig", "/etc/kubernetes/admin.conf", "--server=https://"+member.IP+":6443", "get", "--raw=/readyz")
		return err
	}); err != nil {
		return nil, err
	}
	return json.Marshal(expected)
}

func digestRecoveryTree(ctx context.Context, root string) (string, error) {
	hash := sha256.New()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		name, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(hash, "%s\x00%d\x00", name, info.Mode())
		if entry.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unexpected file type in recovery directory: %s", path)
		}
		return digestRecoveryFile(hash, path)
	})
	return fmt.Sprintf("%x", hash.Sum(nil)), err
}

func digestRecoveryFile(dst io.Writer, path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	hash := sha256.New()
	_, err = io.Copy(hash, file)
	if err != nil {
		return err
	}
	_, err = dst.Write(hash.Sum(nil))
	return err
}
