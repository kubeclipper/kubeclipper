package utils

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

func TestStagePackageKeepsSourceIndependentFromCleanupDirectory(t *testing.T) {
	sourceDir := t.TempDir()
	source := filepath.Join(sourceDir, "kc-amd64.tar.gz")
	contents := []byte("package contents")
	if err := os.WriteFile(source, contents, 0600); err != nil {
		t.Fatalf("write source package: %v", err)
	}

	tempDir := t.TempDir()
	staged, cleanup, err := stagePackage(source, tempDir)
	if err != nil {
		t.Fatalf("stage package: %v", err)
	}
	defer cleanup()
	if staged == source {
		t.Fatalf("staged package reused source path %q", source)
	}
	wantPrefix := filepath.Join(tempDir, "kc-source") + string(filepath.Separator)
	if !strings.HasPrefix(staged, wantPrefix) {
		t.Fatalf("staged package path = %q, want under %q", staged, wantPrefix)
	}

	if removeErr := os.Remove(source); removeErr != nil {
		t.Fatalf("remove source package: %v", removeErr)
	}
	got, err := os.ReadFile(staged)
	if err != nil {
		t.Fatalf("read staged package after source removal: %v", err)
	}
	if !bytes.Equal(got, contents) {
		t.Fatalf("staged package contents = %q, want %q", got, contents)
	}
}

func TestCopyVerifiedPreservesOriginalOnFailure(t *testing.T) {
	dir := t.TempDir()
	src, dest := filepath.Join(dir, "incoming"), filepath.Join(dir, "existing ' && file")
	for file, contents := range map[string]string{src: "new", dest: "old"} {
		if err := os.WriteFile(file, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	s := sshutils.NewSSH()
	if err := copyVerified(s, "127.0.0.1", src, dest, "wrong", nil); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("copy error %v", err)
	}
	if b, err := os.ReadFile(dest); err != nil || string(b) != "old" {
		t.Fatal("overwrote original on failure")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 2 {
		t.Fatal("temporary file left behind")
	}
	sum, err := sshutils.MD5FromLocal(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := copyVerified(s, "127.0.0.1", src, dest, sum, nil); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(dest); err != nil || string(b) != "new" {
		t.Fatal("did not replace destination")
	}
}
func TestCopyVerifiedReplacesSymlink(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "source")
	if err := os.WriteFile(src, []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	sum, err := sshutils.MD5FromLocal(src)
	if err != nil {
		t.Fatal(err)
	}
	s := sshutils.NewSSH()
	link := filepath.Join(dir, "link")
	if err := os.Symlink(src, link); err != nil {
		t.Fatal(err)
	}
	if err := copyVerified(s, "127.0.0.1", src, link, sum, nil); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(link); err != nil || !info.Mode().IsRegular() {
		t.Fatal("matching symlink was not replaced")
	}
}
