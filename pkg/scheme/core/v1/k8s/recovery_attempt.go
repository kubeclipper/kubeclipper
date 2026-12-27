package k8s

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/kubeclipper/kubeclipper/pkg/logger"
	"github.com/kubeclipper/kubeclipper/pkg/utils/cmdutil"
)

type recoveryDirectory struct {
	live, work            string
	original, replacement fs.FileInfo
	workInfo              fs.FileInfo
	saved                 bool
}

type recoveryAttempt struct {
	manifests, etcd         recoveryDirectory
	rename                  func(string, string) error
	dryRun                  bool
	manifestsMayBePublished bool
}

func newRecoveryAttempt(l *recoveryLayout, dryRun bool) (*recoveryAttempt, error) {
	a := &recoveryAttempt{
		manifests: recoveryDirectory{live: l.manifests.path, original: l.manifests.info},
		etcd:      recoveryDirectory{live: l.etcd.path, original: l.etcd.info},
		rename:    renameRecoveryDirectory,
		dryRun:    dryRun,
	}
	for _, dir := range []*recoveryDirectory{&a.manifests, &a.etcd} {
		parent := filepath.Dir(dir.live)
		prefix := ".kc-recovery-" + filepath.Base(dir.live) + "-"
		if dryRun {
			dir.work = filepath.Join(parent, prefix+"dry-run")
			continue
		}
		if err := checkDirectoryIdentity(dir.live, dir.original); err != nil {
			a.removeEmptyWorkDirs()
			return nil, err
		}
		work, err := makeRecoveryWorkDir(parent, prefix)
		if err != nil {
			a.removeEmptyWorkDirs()
			return nil, fmt.Errorf("reserve recovery directory beside %s: %w", dir.live, err)
		}
		dir.work = work
		info, err := os.Lstat(work)
		if err != nil {
			a.removeEmptyWorkDirs()
			return nil, err
		}
		dir.workInfo = info
	}
	return a, nil
}

func (a *recoveryAttempt) removeEmptyWorkDirs() {
	if a.dryRun {
		return
	}
	for _, dir := range []*recoveryDirectory{&a.manifests, &a.etcd} {
		if dir.workInfo != nil && checkDirectoryIdentity(dir.work, dir.workInfo) == nil {
			// Remove handles only empty directories. Saved or incomplete data stays available.
			_ = os.Remove(dir.work)
		}
	}
}

func (d *recoveryDirectory) backup() string { return filepath.Join(d.work, "original") }
func (d *recoveryDirectory) staged() string { return filepath.Join(d.work, "replacement") }

func checkDirectoryIdentity(path string, want fs.FileInfo) error {
	got, err := inspectRecoveryPath(path, true, want != nil)
	if err != nil {
		return err
	}
	if want == nil && got.info == nil || want != nil && got.info != nil && os.SameFile(want, got.info) {
		return nil
	}
	return fmt.Errorf("unexpected directory identity at %s", path)
}

func (a *recoveryAttempt) move(ctx context.Context, source, target string, identity fs.FileInfo) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := checkDirectoryIdentity(source, identity); err != nil {
		return err
	}
	if err := a.rename(source, target); err != nil {
		return err
	}
	return checkDirectoryIdentity(target, identity)
}

func (a *recoveryAttempt) save(ctx context.Context, d *recoveryDirectory) error {
	if err := checkDirectoryIdentity(d.work, d.workInfo); err != nil {
		return err
	}
	if err := a.move(ctx, d.live, d.backup(), d.original); err != nil {
		return err
	}
	d.saved = true
	logger.Infof("saved recovery directory %s at %s", d.live, d.backup())
	return nil
}

func (a *recoveryAttempt) moveOriginals(ctx context.Context, dryRun bool) error {
	if dryRun {
		return ctx.Err()
	}
	if err := a.save(ctx, &a.manifests); err != nil {
		return a.withBackups(fmt.Errorf("move static manifests: %w", err))
	}
	if err := waitRecoveryEtcdStopped(ctx); err != nil {
		return a.rollback(ctx, false, err)
	}
	if err := a.save(ctx, &a.etcd); err != nil {
		cause := fmt.Errorf("move etcd data: %w", err)
		if checkDirectoryIdentity(a.etcd.live, a.etcd.original) == nil &&
			checkDirectoryIdentity(a.etcd.backup(), nil) == nil {
			return a.rollback(ctx, false, cause)
		}
		return a.withBackups(fmt.Errorf("%w; etcd move outcome uncertain, manifests remain stopped", cause))
	}
	return nil
}

func waitRecoveryEtcdStopped(ctx context.Context) error {
	return retryFunc(ctx, recoveryPollInterval, "wait for local etcd to stop", func(ctx context.Context) error {
		return checkRecoveryEtcdStopped(ctx, false)
	})
}

func (a *recoveryAttempt) publish(ctx context.Context, dryRun bool) error {
	if dryRun {
		return ctx.Err()
	}
	for _, dir := range []*recoveryDirectory{&a.manifests, &a.etcd} {
		if err := dir.checkBackup(); err != nil {
			return err
		}
	}
	if _, err := cmdutil.RunCmdWithContext(ctx, false, "cp", "-aT", "--", a.manifests.backup(), a.manifests.staged()); err != nil {
		return fmt.Errorf("stage static manifests: %w", err)
	}
	for _, dir := range []*recoveryDirectory{&a.etcd, &a.manifests} {
		staged, err := inspectRecoveryPath(dir.staged(), true, true)
		if err != nil {
			return err
		}
		dir.replacement = staged.info
	}
	for _, dir := range []*recoveryDirectory{&a.etcd, &a.manifests} {
		if err := ctx.Err(); err != nil {
			return err
		}
		if dir == &a.manifests {
			a.manifestsMayBePublished = true
		}
		if err := a.move(ctx, dir.staged(), dir.live, dir.replacement); err != nil {
			return fmt.Errorf("publish prepared directory %s: %w", dir.live, err)
		}
	}
	return nil
}

func (a *recoveryAttempt) withBackups(cause error) error {
	var backups []string
	for _, dir := range []*recoveryDirectory{&a.manifests, &a.etcd} {
		if dir.workInfo != nil && dir.checkBackup() == nil {
			backups = append(backups, dir.backup())
		}
	}
	if len(backups) == 0 {
		return cause
	}
	return fmt.Errorf("%w; original directories retained at %s", cause, strings.Join(backups, ", "))
}

func (a *recoveryAttempt) rollback(ctx context.Context, dryRun bool, cause error) error {
	if dryRun {
		return cause
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recoveryRollbackTimeout)
	defer cancel()
	if err := a.restoreOriginals(ctx); err != nil {
		return a.withBackups(fmt.Errorf("%w; rollback failed: %w", cause, err))
	}
	return cause
}

func (a *recoveryAttempt) restoreOriginals(ctx context.Context) error {
	// Check both originals and both live paths before moving any directories.
	for _, dir := range []*recoveryDirectory{&a.manifests, &a.etcd} {
		if err := dir.checkRollbackPaths(); err != nil {
			return err
		}
	}
	// Stop the replacement static pods before touching any live etcd data.
	movedManifests, err := a.hideReplacement(ctx, &a.manifests)
	if err != nil {
		return err
	}
	if movedManifests || a.manifestsMayBePublished {
		if err := waitRecoveryEtcdStopped(ctx); err != nil {
			return err
		}
		if err := checkDirectoryIdentity(a.manifests.live, nil); err != nil {
			return err
		}
	}
	if _, err := a.hideReplacement(ctx, &a.etcd); err != nil {
		return err
	}
	for _, dir := range []*recoveryDirectory{&a.etcd, &a.manifests} {
		if dir.saved {
			if err := a.move(ctx, dir.backup(), dir.live, dir.original); err != nil {
				return fmt.Errorf("restore original directory %s: %w", dir.live, err)
			}
		}
	}
	return nil
}

func (d *recoveryDirectory) checkRollbackPaths() error {
	if !d.saved {
		return checkDirectoryIdentity(d.live, d.original)
	}
	if err := d.checkBackup(); err != nil {
		return err
	}
	live, err := inspectRecoveryPath(d.live, true, false)
	if err != nil {
		return err
	}
	if live.info != nil && (d.replacement == nil || !os.SameFile(live.info, d.replacement)) {
		return fmt.Errorf("unexpected directory at %s", d.live)
	}
	return nil
}

func (d *recoveryDirectory) checkBackup() error {
	if err := checkDirectoryIdentity(d.work, d.workInfo); err != nil {
		return err
	}
	if err := checkDirectoryIdentity(d.backup(), d.original); err != nil {
		return fmt.Errorf("verify current attempt's original directory: %w", err)
	}
	return nil
}

func (a *recoveryAttempt) hideReplacement(ctx context.Context, d *recoveryDirectory) (bool, error) {
	if d.replacement == nil {
		return false, nil
	}
	live, err := inspectRecoveryPath(d.live, true, false)
	if err != nil || live.info == nil {
		return false, err
	}
	return true, a.move(ctx, d.live, d.staged(), d.replacement)
}
