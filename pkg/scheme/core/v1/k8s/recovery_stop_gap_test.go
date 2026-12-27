package k8s

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestHARecoveryRejectsPreparedChangesWhileStoppingEtcd(t *testing.T) {
	for _, name := range []string{"etcd", "manifests"} {
		t.Run(name, func(t *testing.T) {
			f := haRecoveryFixture(t)
			s := f.step
			if _, err := s.prepare(t.Context(), f.task, &s.Masters[0], f.proof); err != nil {
				t.Fatal(err)
			}
			dir, state, err := s.loadState(f.task, f.proof)
			if err != nil {
				t.Fatal(err)
			}
			defer dir.Close()
			etcdStage := filepath.Join(state.Etcd.Work, "replacement")
			manifestsStage := filepath.Join(state.Manifests.Work, "replacement")
			stage := etcdStage
			path := filepath.Join(etcdStage, "member", "snap", "db")
			if name == "manifests" {
				stage = manifestsStage
				path = filepath.Join(manifestsStage, "marker")
			}
			t.Setenv("STAGED", path)
			probe, err := exec.LookPath("crictl")
			if err != nil {
				t.Fatal(err)
			}
			// The stub changes a prepared file only after static manifests have
			// been withdrawn and then reports no running etcd container.
			writeRecoveryCommand(t, filepath.Dir(probe), "crictl",
				`test ! -d "$TEST_MANIFESTS" && printf changed >"$STAGED"`)
			_, err = s.switchOver(t.Context(), f.task, f.proof)
			if err == nil || !strings.Contains(err.Error(), "prepared recovery data changed at "+stage) {
				t.Fatalf("expected the late modification to stop cutover, got %v", err)
			}
			checkRecoveryFile(t, path, "changed")
			checkRecoveryFile(t, filepath.Join(s.Recovery.EtcdDataDir, "marker"), "live")
			manifestBackup := filepath.Join(state.Manifests.Work, "original")
			checkRecoveryFile(t, filepath.Join(manifestBackup, "marker"), "live")
			if !strings.Contains(err.Error(), "original directories retained at "+manifestBackup) ||
				strings.Contains(err.Error(), filepath.Join(state.Etcd.Work, "original")) {
				t.Fatalf("failure did not report only the saved original manifests: %v", err)
			}
			if _, err := os.Stat(s.Recovery.ManifestsYaml); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("manifests unexpectedly published: %v", err)
			}
			if _, err := os.Stat(filepath.Join(state.Etcd.Work, "original")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("live etcd was moved despite preparation mismatch: %v", err)
			}
			if _, err := s.switchOver(t.Context(), f.task, f.proof); err == nil {
				t.Fatal("replayed a cutover after late preparation damage")
			}
		})
	}
}
