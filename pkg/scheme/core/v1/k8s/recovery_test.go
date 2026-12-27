package k8s

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubeclipper/kubeclipper/pkg/component"
)

func TestRecoveryDownload(t *testing.T) {
	r := Recovery{StoreType: "fs", BackupPointRootDir: t.TempDir(), RestoreDir: t.TempDir(), BackupFileName: "snap"}
	src := filepath.Join(r.BackupPointRootDir, "snap")
	dst := filepath.Join(r.RestoreDir, "snap")
	for _, data := range []string{"long-old", "new"} {
		if err := os.WriteFile(src, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Download(context.Background(), component.Options{}); err != nil {
			t.Fatal(err)
		}
		checkRecoveryFile(t, dst, data)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Download(context.Background(), component.Options{}); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing snapshot: %v", err)
	}
	if _, err := os.Stat(src); !errors.Is(err, os.ErrNotExist) {
		t.Error("download created missing snapshot")
	}
	checkRecoveryFile(t, dst, "new")
}

func TestRecoveryDownloadPreservesVerifiedSnapshot(t *testing.T) {
	r := recoveryFixture(t)
	r.BackupPointRootDir = t.TempDir()
	writeRecoverySnapshot(t, r)
	src := filepath.Join(r.BackupPointRootDir, r.BackupFileName)
	if err := os.WriteFile(src, []byte("damaged!"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Download(context.Background(), component.Options{}); err == nil || !strings.Contains(err.Error(), "md5") {
		t.Fatalf("expected same-size checksum mismatch: %v", err)
	}
	checkRecoveryFile(t, filepath.Join(r.RestoreDir, r.BackupFileName), "snapshot")
}

func checkRecoveryFile(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != want {
		t.Errorf("%s: got %q, %v; want %q", path, data, err, want)
	}
}

func recoveryFixture(t *testing.T) *Recovery {
	t.Helper()
	root := t.TempDir()
	r := &Recovery{RestoreDir: root, BackupFileName: "snap", FileDir: FileDir{
		EtcdDataDir: filepath.Join(root, "data"), ManifestsYaml: filepath.Join(root, "manifests"),
		TmpEtcdDataDir: filepath.Join(root, "old-data"), TmpStaticYaml: filepath.Join(root, "old-manifests"),
	}}
	for _, dir := range []string{r.EtcdDataDir, r.ManifestsYaml} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "marker"), []byte("live"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func TestRecoveryPreflightPreservesLiveData(t *testing.T) {
	r := recoveryFixture(t)
	if _, err := r.BeforeRecovery(context.Background(), component.Options{}); err == nil {
		t.Fatal("missing snapshot accepted")
	}
	for _, dir := range []string{r.EtcdDataDir, r.ManifestsYaml} {
		checkRecoveryFile(t, filepath.Join(dir, "marker"), "live")
	}
}

func TestRecoveryPreflightRuntimeFailurePreservesLiveData(t *testing.T) {
	r := recoveryFixture(t)
	writeRecoverySnapshot(t, r)
	bin := fakeRecoveryRuntime(t, "exit 19")
	marker := filepath.Join(bin, "moved")
	t.Setenv("MOVE_MARKER", marker)
	writeRecoveryCommand(t, bin, "mv", `touch "$MOVE_MARKER"; exit 20`)
	_, err := r.BeforeRecovery(context.Background(), component.Options{})
	if err == nil || !strings.Contains(err.Error(), "check local etcd runtime") {
		t.Fatalf("expected preflight runtime failure: %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("preflight attempted to move a live directory: %v", err)
	}
	for _, dir := range []string{r.EtcdDataDir, r.ManifestsYaml} {
		checkRecoveryFile(t, filepath.Join(dir, "marker"), "live")
	}
}

func TestRecoveryHealthChecks(t *testing.T) {
	for _, check := range []struct {
		name        string
		command     string
		check       func(context.Context) error
		passingArgs string
	}{
		{"etcd", "etcdctl", func(ctx context.Context) error {
			return checkRecoveryEtcd(ctx, false, "https://127.0.0.1:2379")
		}, `test "$ETCDCTL_API" = 3 && test "$5 $6" = "endpoint health"`},
		{"kubelet", "systemctl", func(ctx context.Context) error {
			return checkRecoveryKubelet(ctx, false)
		}, `test "$*" = "is-active kubelet" && echo active`},
	} {
		t.Run(check.name, func(t *testing.T) {
			bin := t.TempDir()
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			ctx := context.Background()
			writeRecoveryCommand(t, bin, check.command, "exit 3")
			if err := check.check(ctx); err == nil {
				t.Error("a failing command with empty stderr reported healthy")
			}
			writeRecoveryCommand(t, bin, check.command, "echo 'not running'; exit 3")
			if err := check.check(ctx); err == nil {
				t.Error("a failing command with stdout reported healthy")
			}
			writeRecoveryCommand(t, bin, check.command, check.passingArgs)
			if err := check.check(ctx); err != nil {
				t.Errorf("healthy command failed: %v", err)
			}
		})
	}
}

func writeRecoveryCommand(t *testing.T, dir, name, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil { //nolint:gosec // The fixture command must be executable.
		t.Fatal(err)
	}
}

func TestRecoveryCanceledDownloadPreservesSnapshot(t *testing.T) {
	r := Recovery{StoreType: "fs", BackupPointRootDir: t.TempDir(), RestoreDir: t.TempDir(), BackupFileName: "snap"}
	for path, content := range map[string]string{
		filepath.Join(r.BackupPointRootDir, "snap"): "new",
		filepath.Join(r.RestoreDir, "snap"):         "old snapshot",
	} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.Download(ctx, component.Options{}); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled download: %v", err)
	}
	checkRecoveryFile(t, filepath.Join(r.RestoreDir, "snap"), "old snapshot")
}
func TestRecoveryRollback(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		etcdMoved, missingBackup bool
	}{
		{"manifests only", false, false},
		{"both directories", true, false},
		{"missing etcd backup", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := recoveryFixture(t)
			if err := os.Rename(r.ManifestsYaml, r.TmpStaticYaml); err != nil {
				t.Fatal(err)
			}
			if tc.etcdMoved {
				prepareFailedRecovery(t, r, tc.missingBackup)
			}
			fakeRecoveryRuntime(t, "exit 0")

			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			cause := errors.New("restore failed")
			err := r.rollback(ctx, component.Options{}, tc.etcdMoved, cause)
			if !errors.Is(err, cause) || strings.Contains(err.Error(), "rollback failed") != tc.missingBackup {
				t.Fatalf("unexpected rollback result: %v", err)
			}
			want := "live"
			if tc.missingBackup {
				want = "failed restore"
			}
			for _, dir := range []string{r.EtcdDataDir, r.ManifestsYaml} {
				checkRecoveryFile(t, filepath.Join(dir, "marker"), want)
			}
			if tc.etcdMoved {
				checkRecoveryFile(t, filepath.Join(r.TmpStaticYaml, "marker"), "live")
			}
			if tc.etcdMoved && !tc.missingBackup {
				checkRecoveryFile(t, filepath.Join(r.TmpEtcdDataDir, "marker"), "live")
				checkRecoveryFile(t, filepath.Join(r.TmpStaticYaml+".failed", "marker"), "failed restore")
			}
		})
	}
}

func prepareFailedRecovery(t *testing.T, r *Recovery, missingBackup bool) {
	t.Helper()
	if !missingBackup {
		if err := os.Rename(r.EtcdDataDir, r.TmpEtcdDataDir); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{r.ManifestsYaml, r.EtcdDataDir} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "marker"), []byte("failed restore"), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRecoveryS3DownloadIsAtomic(t *testing.T) {
	var response atomic.Int32
	const long = "old longer snapshot"
	const short = "new"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("location") {
			if _, err := io.WriteString(w, "<LocationConstraint>us-east-1</LocationConstraint>"); err != nil {
				t.Error(err)
			}
			return
		}
		if r.Method == http.MethodHead {
			return
		}
		payload := long
		switch response.Load() {
		case 1:
			payload = short
		case 2:
			// Advertise complete content and disconnect after a partial write.
			w.Header().Set("Content-Length", strconv.Itoa(len(long)))
			payload = "partial"
		}
		w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
		w.Header().Set("ETag", `"test"`)
		if _, err := io.WriteString(w, payload); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()

	r := Recovery{StoreType: "s3", Endpoint: strings.TrimPrefix(server.URL, "http://"),
		Bucket: "snapshots", RestoreDir: t.TempDir(), BackupFileName: "nested/snap"}
	for i, want := range []string{long, short, short} {
		response.Store(int32(i))
		_, err := r.Download(context.Background(), component.Options{})
		if (err != nil) != (i == 2) {
			t.Fatalf("download %d: %v", i, err)
		}
		checkRecoveryFile(t, filepath.Join(r.RestoreDir, "snap"), want)
	}
	entries, err := os.ReadDir(r.RestoreDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("temporary download files remain: %v, %v", entries, err)
	}
}

func fakeRecoveryRuntime(t *testing.T, script string) string {
	t.Helper()
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeRecoveryCommand(t, bin, "crictl", `test "$*" = "ps --name ^etcd$ -q" || exit 2`+"\n"+script)
	return bin
}

func writeRecoverySnapshot(t *testing.T, r *Recovery) {
	t.Helper()
	const data = "snapshot"
	if err := os.WriteFile(filepath.Join(r.RestoreDir, r.BackupFileName), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	r.BackupFileSize = int64(len(data))
	r.BackupFileMD5 = "c322d3de29d2b0c5e2e011dad5e77df2"
}

func TestRecoveryMoveFailurePreservesLiveAndPriorCopies(t *testing.T) {
	r := recoveryFixture(t)
	writeRecoverySnapshot(t, r)
	if err := os.Mkdir(r.TmpStaticYaml, 0700); err != nil {
		t.Fatal(err)
	}
	prior := filepath.Join(r.TmpStaticYaml, "prior")
	if err := os.WriteFile(prior, []byte("prior"), 0600); err != nil {
		t.Fatal(err)
	}
	bin := fakeRecoveryRuntime(t, "exit 0")
	writeRecoveryCommand(t, bin, "mv", "exit 19")
	if _, err := r.BeforeRecovery(context.Background(), component.Options{}); err == nil {
		t.Fatal("failed manifests move reported success")
	}
	checkRecoveryFile(t, prior, "prior")
	for _, dir := range []string{r.EtcdDataDir, r.ManifestsYaml} {
		checkRecoveryFile(t, filepath.Join(dir, "marker"), "live")
	}
}

func TestRecoveryCancellationRestoresOnlyMovedManifests(t *testing.T) {
	r := recoveryFixture(t)
	writeRecoverySnapshot(t, r)
	bin := fakeRecoveryRuntime(t, "echo running-etcd")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	original, err := os.Stat(r.ManifestsYaml)
	if err != nil {
		t.Fatal(err)
	}
	// Run the real move before signaling cancellation, without relying on probe timing.
	realMove, err := exec.LookPath("mv")
	if err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(bin, "moved")
	t.Setenv("REAL_MV", realMove)
	t.Setenv("MOVE_MARKER", moved)
	writeRecoveryCommand(t, bin, "mv", `"$REAL_MV" "$@" && touch "$MOVE_MARKER"`)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, statErr := os.Stat(moved); statErr == nil {
					cancel()
					return
				}
			}
		}
	}()
	_, err = r.BeforeRecovery(ctx, component.Options{})
	cancel()
	<-done
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled preflight: %v", err)
	}
	info, err := os.Stat(r.ManifestsYaml)
	if err != nil || !os.SameFile(original, info) {
		t.Errorf("original manifests not restored: %v", err)
	}
	checkRecoveryFile(t, filepath.Join(r.EtcdDataDir, "marker"), "live")
	if _, err := os.Stat(r.TmpEtcdDataDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unexpected etcd backup: %v", err)
	}
}

func TestRecoveryEtcdMoveFailureCanRetry(t *testing.T) {
	r := recoveryFixture(t)
	writeRecoverySnapshot(t, r)
	bin := fakeRecoveryRuntime(t, "exit 0")
	realMove, err := exec.LookPath("mv")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_MV", realMove)
	t.Setenv("OLD_DATA", r.TmpEtcdDataDir)
	writeRecoveryCommand(t, bin, "mv", `
		for arg do
			test "$arg" != "$OLD_DATA" || exit 19
		done
		exec "$REAL_MV" "$@"`)
	ctx := context.Background()
	if _, err := r.BeforeRecovery(ctx, component.Options{}); err == nil || !strings.Contains(err.Error(), "move etcd data") {
		t.Fatalf("expected etcd move failure: %v", err)
	}
	for _, dir := range []string{r.EtcdDataDir, r.ManifestsYaml} {
		checkRecoveryFile(t, filepath.Join(dir, "marker"), "live")
	}

	writeRecoveryCommand(t, bin, "mv", `exec "$REAL_MV" "$@"`)
	if _, err := r.BeforeRecovery(ctx, component.Options{}); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{r.TmpEtcdDataDir, r.TmpStaticYaml} {
		checkRecoveryFile(t, filepath.Join(dir, "marker"), "live")
	}
}

func TestRecoveryEtcdStopCheck(t *testing.T) {
	bin := fakeRecoveryRuntime(t, "echo running-etcd")
	ctx := context.Background()
	if err := checkRecoveryEtcdStopped(ctx, false); err == nil {
		t.Error("accepted a running etcd container")
	}
	writeRecoveryCommand(t, bin, "crictl", "exit 19")
	if err := checkRecoveryEtcdStopped(ctx, false); err == nil {
		t.Error("accepted a failed runtime query")
	}
	writeRecoveryCommand(t, bin, "crictl", "exit 0")
	if err := checkRecoveryEtcdStopped(ctx, false); err != nil {
		t.Errorf("empty successful runtime query: %v", err)
	}
}
