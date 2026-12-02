package downloader

import (
	"crypto/md5" //nolint:gosec // The package manifest specifies MD5 checksums.
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestValidateConfigDigestMatchesAbsoluteArchivePath(t *testing.T) {
	if _, err := exec.LookPath("md5sum"); err != nil {
		t.Skip("downloader uses the Linux md5sum command")
	}
	dl := &Downloader{ctx: t.Context(), dstDir: t.TempDir()}
	filename := filepath.Join(dl.dstDir, ConfigFilename)
	content := []byte("containerd archive")
	if err := os.WriteFile(filename, content, 0600); err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", md5.Sum(content)) //nolint:gosec // Build a fixture digest in the existing package format.
	manifest := []ManifestElement{{Name: ConfigFilename, Path: "2.2.4/amd64", Digest: digest}}
	if err := dl.validateMd5Digest(manifest, []string{filename}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, []byte("changed containerd archive"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := dl.validateMd5Digest(manifest, []string{filename}); err == nil {
		t.Fatal("accepted an archive with the wrong manifest digest")
	}
}
