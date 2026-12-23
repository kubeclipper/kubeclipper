package sshutils

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallStreamAtomic(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "service ' && key")
	s := NewSSH()
	if err := InstallConfig(s, "localhost", dest, "original"); err != nil {
		t.Fatal(err)
	}
	if err := s.installStream("localhost", dest, "0600", strings.NewReader("partial"), 100, "", true); err == nil {
		t.Fatal("accepted truncated input")
	}
	if b, err := os.ReadFile(dest); err != nil || string(b) != "original" {
		t.Fatalf("previous file lost: %q %v", b, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatal("staged file left behind")
	}
	data := "test\x00\n\xff$HOME ' &&"
	src := filepath.Join(dir, "src")
	if err := os.WriteFile(src, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.CopySudoWithTempDir("localhost", src, dest, "/nonexistent/unused"); err != nil {
		t.Fatal(err)
	}
	if err := s.DownloadSudo("localhost", filepath.Join(dir, "readback"), dest); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "readback")); err != nil || string(got) != data {
		t.Fatal("binary contents changed")
	}
}
