package k8s

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/kubeclipper/kubeclipper/pkg/component"
)

type haLocalFixture struct {
	step  *haRecoveryStep
	task  *component.RecoveryTask
	proof RecoveryProof
}

func haRecoveryFixture(t *testing.T) haLocalFixture {
	t.Helper()
	r := recoveryFixture(t)
	writeRecoverySnapshot(t, r)
	writeSnapshotSource(t, r, "snapshot")
	const id = "74a60621-f7fc-4eca-8252-02eb6596aeac"
	r.StoreType = "fs"
	r.NodeNameList = []string{"master-a", "master-b", "master-c"}
	r.NodeIPList = []string{"192.0.2.1", "192.0.2.2", "192.0.2.3"}
	plan := HARecoveryPlan{
		ID: id, ClusterUID: "cluster", BackupUID: "backup", BackupName: "backup",
		BackupPointUID: "point", Recovery: *r, Masters: []RecoveryMaster{
			{ID: "a", UID: "uid-a", Hostname: "master-a", IP: "192.0.2.1", Region: "test"},
			{ID: "b", UID: "uid-b", Hostname: "master-b", IP: "192.0.2.2", Region: "test"},
			{ID: "c", UID: "uid-c", Hostname: "master-c", IP: "192.0.2.3", Region: "test"},
		},
	}
	bin := fakeRecoveryRuntime(t, `if test -d "$TEST_MANIFESTS"; then echo etcd-id; fi`)
	t.Setenv("TEST_MANIFESTS", r.ManifestsYaml)
	writeRecoveryCommand(t, bin, "etcdctl", `echo '{"members":[{"name":"master-a","peerURLs":["https://192.0.2.1:2380"]},
		{"name":"master-b","peerURLs":["https://192.0.2.2:2380"]},{"name":"master-c","peerURLs":["https://192.0.2.3:2380"]}]}'`)
	writeRecoveryCommand(t, bin, "etcdutl", `
		test "$1 $2" = "snapshot restore" || exit 12
		test "$(cat "$3")" = snapshot || exit 13
		for arg do target="$arg"; done
		mkdir -p -- "$target/member/snap" "$target/member/wal" &&
			printf 'fixture db' >"$target/member/snap/db" &&
			printf 'fixture wal' >"$target/member/wal/fixture.wal" &&
			printf 'restored' >"$target/marker"`)
	return haLocalFixture{
		step:  &haRecoveryStep{HARecoveryPlan: plan},
		task:  &component.RecoveryTask{OperationUID: "operation-uid", NodeName: "a", NodeUID: "uid-a", NodeIP: "192.0.2.1"},
		proof: RecoveryProof{ID: id, Size: int64(len("snapshot")), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("snapshot")))},
	}
}

func TestHARecoveryPrepareRejectsDifferentSourceWithoutSwitch(t *testing.T) {
	fixture := haRecoveryFixture(t)
	s, task := fixture.step, fixture.task
	wrong := fixture.proof
	wrong.SHA256 = strings.Repeat("0", 64)
	_, err := s.prepare(t.Context(), task, &s.Masters[0], wrong)
	if err == nil || !strings.Contains(err.Error(), "differs from the recovery digest") {
		t.Fatalf("different source was accepted: %v", err)
	}
	assertHARecoveryOriginals(t, &s.Recovery)
	if _, err := s.switchOver(t.Context(), task, fixture.proof); err == nil {
		t.Fatal("incomplete preparation was reusable")
	}
}

func TestHARecoveryRejectsEmptyOfflineOutput(t *testing.T) {
	fixture := haRecoveryFixture(t)
	tool, err := exec.LookPath("etcdutl")
	if err != nil {
		t.Fatal(err)
	}
	writeRecoveryCommand(t, filepath.Dir(tool), "etcdutl", "exit 0")
	if _, err := fixture.step.prepare(t.Context(), fixture.task, &fixture.step.Masters[0], fixture.proof); err == nil ||
		!strings.Contains(err.Error(), "nonempty member database") {
		t.Fatalf("accepted empty offline output: %v", err)
	}
	assertHARecoveryOriginals(t, &fixture.step.Recovery)
}

func TestHARecoveryPreparedStateSurvivesRestartAndSourceChanges(t *testing.T) {
	fixture := haRecoveryFixture(t)
	s, task, proof := fixture.step, fixture.task, fixture.proof
	if _, err := s.prepare(t.Context(), task, &s.Masters[0], proof); err != nil {
		t.Fatal(err)
	}
	assertHARecoveryOriginals(t, &s.Recovery)
	writeSnapshotSource(t, &s.Recovery, "different")
	other := *task
	other.OperationUID = "other-operation"
	restarted := &haRecoveryStep{HARecoveryPlan: s.HARecoveryPlan}
	if _, err := restarted.switchOver(t.Context(), &other, proof); err == nil {
		t.Fatal("a different operation was allowed to switch the prepared state")
	}
	assertHARecoveryOriginals(t, &s.Recovery)
	if _, err := restarted.switchOver(t.Context(), task, proof); err != nil {
		t.Fatal(err)
	}
	checkRecoveryFile(t, filepath.Join(s.Recovery.EtcdDataDir, "marker"), "restored")
	if _, err := restarted.switchOver(t.Context(), task, proof); err == nil {
		t.Fatal("replayed cutover instead of requiring operator reconciliation")
	}
	dir, state, err := restarted.loadState(task, proof)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if state.Phase != phaseSwitched {
		t.Fatalf("phase=%s", state.Phase)
	}
	checkRecoveryFile(t, filepath.Join(state.Etcd.Work, "original", "marker"), "live")
	checkRecoveryFile(t, filepath.Join(state.Manifests.Work, "original", "marker"), "live")
}

func TestHARecoveryPartialPublishRetainsOriginalsAndJournal(t *testing.T) {
	fixture := haRecoveryFixture(t)
	s, task, proof := fixture.step, fixture.task, fixture.proof
	if _, err := s.prepare(t.Context(), task, &s.Masters[0], proof); err != nil {
		t.Fatal(err)
	}
	dir, state, err := s.loadState(task, proof)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	a, err := s.preparedAttempt(t.Context(), state, false)
	if err != nil {
		t.Fatal(err)
	}
	a.rename = func(source, target string) error {
		if target == a.manifests.live {
			return syscall.EIO
		}
		return renameRecoveryDirectory(source, target)
	}
	if err := switchRecoveryDirectories(t.Context(), dir, state, a); !errors.Is(err, syscall.EIO) {
		t.Fatalf("partial switch error: %v", err)
	}
	checkRecoveryFile(t, filepath.Join(a.etcd.live, "marker"), "restored")
	checkRecoveryFile(t, filepath.Join(a.etcd.backup(), "marker"), "live")
	checkRecoveryFile(t, filepath.Join(a.manifests.backup(), "marker"), "live")
	if _, err := os.Stat(a.manifests.live); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("manifests republished: %v", err)
	}
	if _, err := s.switchOver(t.Context(), task, proof); err == nil || !strings.Contains(err.Error(), "publishing-manifests") {
		t.Fatalf("lost acknowledgement allowed unsafe replay: %v", err)
	}
}

func TestHARecoveryRejectsModifiedPreparedData(t *testing.T) {
	fixture := haRecoveryFixture(t)
	s, task, proof := fixture.step, fixture.task, fixture.proof
	if _, err := s.prepare(t.Context(), task, &s.Masters[0], proof); err != nil {
		t.Fatal(err)
	}
	dir, state, err := s.loadState(task, proof)
	if err != nil {
		t.Fatal(err)
	}
	dir.Close()
	recoveryMarker(t, filepath.Join(state.Etcd.Work, "replacement"), "changed!")
	if _, err := s.switchOver(t.Context(), task, proof); err == nil || !strings.Contains(err.Error(), "prepared recovery data changed") {
		t.Fatalf("unexpected cutover error: %v", err)
	}
	assertHARecoveryOriginals(t, &s.Recovery)
}

func TestLegacyMultiMasterRecoveryCommandFailsClosed(t *testing.T) {
	r := recoveryFixture(t)
	r.NodeNameList = []string{"master-1", "master-2"}
	r.NodeIPList = []string{"192.0.2.1", "192.0.2.2"}
	_, err := r.Install(context.Background(), component.Options{})
	if err == nil || !strings.Contains(err.Error(), "requires the HA recovery protocol") {
		t.Fatalf("legacy command was admitted: %v", err)
	}
	assertHARecoveryOriginals(t, r)
}

func assertHARecoveryOriginals(t *testing.T, r *Recovery) {
	t.Helper()
	for _, path := range []string{r.ManifestsYaml, r.EtcdDataDir} {
		checkRecoveryFile(t, filepath.Join(path, "marker"), "live")
	}
}
