package k8s

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kubeclipper/kubeclipper/pkg/component"
)

func TestRecoveryRejectsAmbiguousEtcdPathBeforeDownload(t *testing.T) {
	r := recoveryFixture(t)
	writeRecoverySnapshot(t, r)
	original := r.EtcdDataDir
	root := filepath.Dir(original)
	other := filepath.Join(root, "volume", "data")
	recoveryMarker(t, other, "original")
	sub := filepath.Join(root, "volume", "sub")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(sub, link); err != nil {
		t.Fatal(err)
	}
	// Keep the literal link/../data, whose kernel resolution differs from Clean.
	r.EtcdDataDir = link + "/../data"
	writeSnapshotSource(t, r, "snapshot")
	if _, err := r.Download(context.Background(), component.Options{}); err == nil || !strings.Contains(err.Error(), "/../") {
		t.Fatalf("ambiguous path reached download: %v", err)
	}
	checkRecoveryFile(t, filepath.Join(original, "marker"), "live")
	checkRecoveryFile(t, filepath.Join(other, "marker"), "original")
	checkRecoveryFile(t, filepath.Join(r.RestoreDir, "snap"), "snapshot")
}

func TestRecoveryRejectsOverlappingAndSymlinkPaths(t *testing.T) {
	for _, name := range []string{"nested cache", "legacy alias", "staging ancestor", "cache symlink", "source symlink", "source hardlink", "parent symlink", "unsafe key", "system directory"} {
		t.Run(name, func(t *testing.T) {
			r := recoveryFixture(t)
			writeRecoverySnapshot(t, r)
			writeSnapshotSource(t, r, "snapshot")
			cache := filepath.Join(r.RestoreDir, "snap")
			absent := invalidateRecoveryLayout(t, r, name, cache)
			if _, err := r.Download(context.Background(), component.Options{}); err == nil {
				t.Fatal("invalid layout accepted")
			}
			checkRecoveryFile(t, filepath.Join(r.EtcdDataDir, "marker"), "live")
			checkRecoveryFile(t, filepath.Join(r.ManifestsYaml, "marker"), "live")
			want := "snapshot"
			if name == "cache symlink" {
				want = "live"
			}
			checkRecoveryFile(t, cache, want)
			if absent != "" {
				if _, err := os.Stat(absent); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("download touched rejected location %s: %v", absent, err)
				}
			}
		})
	}
}

func invalidateRecoveryLayout(t *testing.T, r *Recovery, name, cache string) string {
	t.Helper()
	var absent string
	switch name {
	case "nested cache":
		r.RestoreDir = filepath.Join(r.EtcdDataDir, "cache")
		r.TmpStaticYaml = filepath.Join(r.RestoreDir, "manifests")
		r.TmpEtcdDataDir = filepath.Join(r.RestoreDir, "etcd")
		absent = r.RestoreDir
	case "legacy alias":
		if err := os.Rename(r.EtcdDataDir, r.TmpStaticYaml); err != nil {
			t.Fatal(err)
		}
		r.EtcdDataDir = r.TmpStaticYaml
	case "staging ancestor":
		r.TmpEtcdDataDir = filepath.Dir(r.EtcdDataDir)
	case "cache symlink":
		replaceWithSymlink(t, cache, filepath.Join(r.EtcdDataDir, "marker"))
	case "source symlink":
		replaceWithSymlink(t, filepath.Join(r.BackupPointRootDir, "snap"), cache)
	case "source hardlink":
		source := filepath.Join(r.BackupPointRootDir, "snap")
		if err := os.Remove(source); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(cache, source); err != nil {
			t.Fatal(err)
		}
	case "parent symlink":
		link := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(filepath.Dir(r.RestoreDir), link); err != nil {
			t.Fatal(err)
		}
		r.RestoreDir = filepath.Join(link, "other")
		absent = filepath.Join(filepath.Dir(cache), "..", "other")
	case "unsafe key":
		r.BackupFileName = "sub/../snap"
	case "system directory":
		r.RestoreDir = "/var/lib"
	}
	return absent
}

func TestRecoveryDownloadSupportsExistingPhysicalPaths(t *testing.T) {
	r := recoveryFixture(t)
	r.RestoreDir = filepath.Join(t.TempDir(), "cluster with spaces") + "/"
	r.EtcdDataDir += "/"
	r.BackupFileName = "nested/snap"
	setRecoverySnapshotMetadata(t, r, "snapshot")
	if err := os.Mkdir(filepath.Join(r.BackupPointRootDir, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	writeSnapshotSource(t, r, "snapshot")
	if _, err := r.Download(context.Background(), component.Options{}); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(r.RestoreDir, "snap")
	checkRecoveryFile(t, snapshot, "snapshot")
	for _, path := range []string{r.RestoreDir, snapshot} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm()&0077 != 0 {
			t.Fatalf("snapshot path is not private: %s, %v", path, err)
		}
	}
}

func TestRecoveryMissingEtcdKeepsLegacyCopiesAndManifests(t *testing.T) {
	r := recoveryFixture(t)
	writeRecoverySnapshot(t, r)
	writeSnapshotSource(t, r, "snapshot")
	recoveryMarker(t, r.TmpEtcdDataDir, "STALE")
	if err := os.RemoveAll(r.EtcdDataDir); err != nil {
		t.Fatal(err)
	}
	_, err := r.Install(context.Background(), component.Options{})
	if err == nil || !strings.Contains(err.Error(), r.EtcdDataDir) || strings.Contains(err.Error(), r.TmpEtcdDataDir) {
		t.Fatalf("incorrect missing-source report: %v", err)
	}
	checkRecoveryFile(t, filepath.Join(r.ManifestsYaml, "marker"), "live")
	checkRecoveryFile(t, filepath.Join(r.TmpEtcdDataDir, "marker"), "STALE")
}

func TestRecoveryInvalidMetadataPreservesCachedSnapshot(t *testing.T) {
	for _, name := range []string{"missing metadata", "zero length", "invalid checksum", "empty payload"} {
		t.Run(name, func(t *testing.T) {
			r := recoveryFixture(t)
			writeRecoverySnapshot(t, r)
			payload := "damaged!"
			switch name {
			case "missing metadata":
				r.BackupFileSize, r.BackupFileMD5 = 0, ""
			case "zero length":
				setRecoverySnapshotMetadata(t, r, "")
			case "invalid checksum":
				r.BackupFileMD5 = "bad"
			case "empty payload":
				payload = ""
			}
			writeSnapshotSource(t, r, payload)
			if _, err := r.Install(context.Background(), component.Options{}); err == nil {
				t.Fatal("invalid backup accepted")
			}
			checkRecoveryFile(t, filepath.Join(r.RestoreDir, "snap"), "snapshot")
			checkRecoveryFile(t, filepath.Join(r.ManifestsYaml, "marker"), "live")
		})
	}
}

func TestRecoveryUncertainMoveDoesNotRepublishManifests(t *testing.T) {
	for _, name := range []string{"partial copy", "rename committed before error"} {
		t.Run(name, func(t *testing.T) {
			r := recoveryFixture(t)
			fakeRecoveryRuntime(t, "exit 0")
			recoveryMarker(t, r.TmpEtcdDataDir, "STALE")
			a := recoveryAttemptFixture(t, r)
			a.rename = func(source, target string) error {
				if source != r.EtcdDataDir {
					return renameRecoveryDirectory(source, target)
				}
				if name == "partial copy" {
					recoveryMarker(t, target, "live")
					if err := os.Remove(filepath.Join(source, "marker")); err != nil {
						t.Fatal(err)
					}
				} else if err := renameRecoveryDirectory(source, target); err != nil {
					t.Fatal(err)
				}
				return errors.New("injected uncertain move")
			}
			err := a.moveOriginals(context.Background(), false)
			if err == nil || !strings.Contains(err.Error(), "outcome uncertain") {
				t.Fatalf("expected uncertainty to halt recovery: %v", err)
			}
			if _, statErr := os.Lstat(r.ManifestsYaml); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("published manifests with uncertain live etcd: %v", statErr)
			}
			checkRecoveryFile(t, filepath.Join(a.manifests.backup(), "marker"), "live")
			checkRecoveryFile(t, filepath.Join(a.etcd.backup(), "marker"), "live")
			checkRecoveryFile(t, filepath.Join(r.TmpEtcdDataDir, "marker"), "STALE")
			if !strings.Contains(err.Error(), a.manifests.backup()) || strings.Contains(err.Error(), r.TmpEtcdDataDir) ||
				strings.Contains(err.Error(), a.etcd.backup()) != (name == "rename committed before error") {
				t.Errorf("reported unverified or stale backup: %v", err)
			}
		})
	}
}

func TestRecoveryFailedRollbackReportsOnlyOwnedCopies(t *testing.T) {
	r := recoveryFixture(t)
	fakeRecoveryRuntime(t, "exit 0")
	recoveryMarker(t, r.TmpEtcdDataDir, "STALE")
	a := recoveryAttemptFixture(t, r)
	ctx := context.Background()
	if err := a.save(ctx, &a.manifests); err != nil {
		t.Fatal(err)
	}
	if err := a.save(ctx, &a.etcd); err != nil {
		t.Fatal(err)
	}
	a.rename = func(_, _ string) error { return syscall.EIO }
	cause := errors.New("failed restore")
	err := a.rollback(ctx, false, cause)
	if !errors.Is(err, cause) || !errors.Is(err, syscall.EIO) || strings.Contains(err.Error(), r.TmpEtcdDataDir) {
		t.Fatalf("incorrect rollback error: %v", err)
	}
	for _, dir := range []recoveryDirectory{a.manifests, a.etcd} {
		if !strings.Contains(err.Error(), dir.backup()) {
			t.Errorf("missing current backup %s: %v", dir.backup(), err)
		}
		checkRecoveryFile(t, filepath.Join(dir.backup(), "marker"), "live")
		if _, err := os.Lstat(dir.live); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("republished live directory despite stalled rollback: %v", err)
		}
	}
}

func TestRecoveryRollbackLeavesUnexpectedLiveDirectory(t *testing.T) {
	r := recoveryFixture(t)
	a := recoveryAttemptFixture(t, r)
	ctx := context.Background()
	if err := a.save(ctx, &a.manifests); err != nil {
		t.Fatal(err)
	}
	if err := a.save(ctx, &a.etcd); err != nil {
		t.Fatal(err)
	}
	// Even an empty directory must not be replaced by an atomic rename.
	if err := os.Mkdir(r.EtcdDataDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := renameRecoveryDirectory(a.etcd.backup(), r.EtcdDataDir); !errors.Is(err, os.ErrExist) {
		t.Fatalf("atomic rename would overwrite an existing directory: %v", err)
	}
	recoveryMarker(t, r.EtcdDataDir, "unrelated data")
	err := a.rollback(ctx, false, errors.New("failed restore"))
	if !strings.Contains(err.Error(), "unexpected directory") {
		t.Fatalf("rollback did not reject unknown live data: %v", err)
	}
	checkRecoveryFile(t, filepath.Join(r.EtcdDataDir, "marker"), "unrelated data")
	checkRecoveryFile(t, filepath.Join(a.etcd.backup(), "marker"), "live")
	checkRecoveryFile(t, filepath.Join(a.manifests.backup(), "marker"), "live")
	if _, err := os.Lstat(r.ManifestsYaml); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("republished manifests despite unknown data directory: %v", err)
	}
}

func TestRecoveryAcrossMountsUsesSameVolumeBackups(t *testing.T) {
	mount := os.Getenv("KC_TEST_RECOVERY_CROSS_VOLUME")
	if mount == "" {
		t.Skip("set KC_TEST_RECOVERY_CROSS_VOLUME to a writable directory on a separate mount")
	}
	volume, err := os.MkdirTemp(mount, "kc-recovery-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if removeErr := os.RemoveAll(volume); removeErr != nil { //nolint:gosec // This removes only the private directory just created by MkdirTemp.
			t.Error(removeErr)
		}
	})
	r := recoveryFixture(t)
	writeRecoverySnapshot(t, r)
	r.EtcdDataDir = filepath.Join(volume, "data")
	recoveryMarker(t, r.EtcdDataDir, "live across mount")
	recoveryMarker(t, r.TmpEtcdDataDir, "STALE")
	crossVolume := filepath.Join(r.RestoreDir, "cross-volume")
	if renameErr := renameRecoveryDirectory(r.EtcdDataDir, crossVolume); !errors.Is(renameErr, syscall.EXDEV) {
		t.Fatalf("expected cross-mount rename rejection: %v", renameErr)
	}
	fakeRecoveryRuntime(t, "exit 0")
	a, err := prepareRecovery(t, r, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(a.etcd.work) != volume {
		t.Fatalf("backup not beside the original: %s", a.etcd.backup())
	}
	checkRecoveryFile(t, filepath.Join(a.etcd.backup(), "marker"), "live across mount")
	checkRecoveryFile(t, filepath.Join(r.TmpEtcdDataDir, "marker"), "STALE")
	cause := errors.New("restore failed")
	if err := a.rollback(context.Background(), false, cause); err.Error() != cause.Error() {
		t.Fatal(err)
	}
	checkRecoveryFile(t, filepath.Join(r.EtcdDataDir, "marker"), "live across mount")
	checkRecoveryFile(t, filepath.Join(r.ManifestsYaml, "marker"), "live")
}

func TestRecoveryRestoreCommandFailureCanRetry(t *testing.T) {
	r := recoveryFixture(t)
	writeRecoverySnapshot(t, r)
	for _, old := range []string{r.TmpStaticYaml, r.TmpEtcdDataDir} {
		recoveryMarker(t, old, "STALE")
	}
	bin := fakeRecoveryRuntime(t, "exit 0")
	const restoreCommand = `test "$1 $2" = 'snapshot restore' || exit 21
		for arg do last="$arg"; done
		mkdir -- "$last" && echo restored > "$last/marker"`
	writeRecoveryCommand(t, bin, "etcdutl", restoreCommand+"\nexit 19")
	ctx := context.Background()
	a, err := prepareRecovery(t, r, ctx)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(r.RestoreDir, "snap")
	cause := r.restoreSnapshot(ctx, false, snapshot, a, "master", "192.0.2.1")
	if cause == nil || !strings.Contains(cause.Error(), "restore etcd snapshot") {
		t.Fatalf("snapshot restore error lost: %v", cause)
	}
	if rollbackErr := a.rollback(ctx, false, cause); rollbackErr.Error() != cause.Error() {
		t.Fatal(rollbackErr)
	}
	checkRecoveryFile(t, filepath.Join(r.EtcdDataDir, "marker"), "live")
	checkRecoveryFile(t, filepath.Join(r.ManifestsYaml, "marker"), "live")
	checkRecoveryFile(t, filepath.Join(a.etcd.staged(), "marker"), "restored\n")

	writeRecoveryCommand(t, bin, "etcdutl", restoreCommand)
	writeRecoveryCommand(t, bin, "etcdctl", `test "$5 $6" = "endpoint health"`)
	writeRecoveryCommand(t, bin, "systemctl", `case "$*" in "restart kubelet") exit 0;; "is-active kubelet") echo active;; *) exit 2;; esac`)
	retry, err := prepareRecovery(t, r, ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.restoreSnapshot(ctx, false, snapshot, retry, "master", "192.0.2.1"); err != nil {
		t.Fatal(err)
	}
	checkRecoveryFile(t, filepath.Join(r.EtcdDataDir, "marker"), "restored\n")
	checkRecoveryFile(t, filepath.Join(r.ManifestsYaml, "marker"), "live")
	for _, dir := range []recoveryDirectory{retry.manifests, retry.etcd} {
		checkRecoveryFile(t, filepath.Join(dir.backup(), "marker"), "live")
	}
	for _, old := range []string{r.TmpStaticYaml, r.TmpEtcdDataDir} {
		checkRecoveryFile(t, filepath.Join(old, "marker"), "STALE")
	}
}

func TestRecoveryFailedManifestStagingLeavesRollbackAvailable(t *testing.T) {
	r := recoveryFixture(t)
	a := recoveryAttemptFixture(t, r)
	ctx := context.Background()
	for _, dir := range []*recoveryDirectory{&a.manifests, &a.etcd} {
		if err := a.save(ctx, dir); err != nil {
			t.Fatal(err)
		}
	}
	recoveryMarker(t, a.etcd.staged(), "prepared")
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeRecoveryCommand(t, bin, "cp", `echo "No space left on device" >&2; exit 1`)
	cause := a.publish(ctx, false)
	if cause == nil || !strings.Contains(cause.Error(), "stage static manifests") {
		t.Fatalf("failed staging reported success: %v", cause)
	}
	for _, dir := range []recoveryDirectory{a.manifests, a.etcd} {
		checkRecoveryFile(t, filepath.Join(dir.backup(), "marker"), "live")
		if _, err := os.Lstat(dir.live); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("failed staging published a live directory: %v", err)
		}
	}
	if err := a.rollback(ctx, false, cause); strings.Contains(err.Error(), "rollback failed") {
		t.Fatal(err)
	}
	for _, dir := range []recoveryDirectory{a.manifests, a.etcd} {
		checkRecoveryFile(t, filepath.Join(dir.live, "marker"), "live")
		if err := checkDirectoryIdentity(dir.live, dir.original); err != nil {
			t.Fatal(err)
		}
	}
}

func recoveryMarker(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "marker"), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func writeSnapshotSource(t *testing.T, r *Recovery, payload string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(r.BackupPointRootDir, r.BackupFileName), []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
}

func replaceWithSymlink(t *testing.T, path, target string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryMissingPublishedManifestsRequiresStop(t *testing.T) {
	for _, check := range []struct {
		name, response string
		stopped        bool
	}{
		{"running", "echo active-etcd", false},
		{"unavailable", "exit 2", false},
		{"stopped", "exit 0", true},
	} {
		t.Run(check.name, func(t *testing.T) {
			r := recoveryFixture(t)
			a := recoveryAttemptFixture(t, r)
			for _, dir := range []*recoveryDirectory{&a.manifests, &a.etcd} {
				if err := a.save(t.Context(), dir); err != nil {
					t.Fatal(err)
				}
			}
			recoveryMarker(t, a.etcd.staged(), "published")
			if err := a.publish(t.Context(), false); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(r.ManifestsYaml, r.ManifestsYaml+".withdrawn"); err != nil {
				t.Fatal(err)
			}
			probe := filepath.Join(t.TempDir(), "query")
			t.Setenv("PROBE", probe)
			fakeRecoveryRuntime(t, `touch "$PROBE"`+"\n"+check.response)
			ctx, cancel := context.WithTimeout(t.Context(), recoveryPollInterval+time.Second)
			defer cancel()
			err := a.restoreOriginals(ctx)
			if (err == nil) != check.stopped {
				t.Fatalf("unexpected stop result: %v", err)
			}
			if _, err := os.Stat(probe); err != nil {
				t.Fatal(err)
			}
			if check.stopped {
				checkRecoveryFile(t, filepath.Join(r.EtcdDataDir, "marker"), "live")
				checkRecoveryFile(t, filepath.Join(r.ManifestsYaml, "marker"), "live")
			} else {
				checkRecoveryFile(t, filepath.Join(r.EtcdDataDir, "marker"), "published")
				checkRecoveryFile(t, filepath.Join(a.etcd.backup(), "marker"), "live")
				checkRecoveryFile(t, filepath.Join(a.manifests.backup(), "marker"), "live")
			}
		})
	}
}
