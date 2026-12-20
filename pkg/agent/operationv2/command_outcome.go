package operationv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/kubeclipper/kubeclipper/pkg/logger"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/downloader"
)

func (w *Worker) commandOutcomePath(task *operations.OperationTask) (string, error) {
	dir, err := w.oplog.GetOperationDir(string(task.UID))
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "execution-outcome.json"), nil
}

func (w *Worker) recoverCommandOutcome(ctx context.Context, task *operations.OperationTask) error {
	path, err := w.commandOutcomePath(task)
	if err == nil {
		var data []byte
		data, err = os.ReadFile(path)
		if err == nil {
			var outcome operations.OperationTaskStatus
			if err = json.Unmarshal(data, &outcome); err == nil && outcome.Result != nil {
				switch outcome.Phase {
				case operations.TaskSucceeded, operations.TaskFailed, operations.TaskTimedOut:
					return w.publishCommandOutcome(ctx, task, path, outcome.Phase, *outcome.Result)
				}
			}
		}
	}
	// A Running task was claimed before this dispatch. Its command may have
	// already changed the host. Only a recorded result can be replayed safely.
	return w.finish(ctx, task, operations.TaskFailed, operations.TaskResult{
		Reason:  operations.TaskReasonExecutionFailed,
		Message: "previous command execution outcome could not be confirmed",
	})
}

func (w *Worker) recordCommandOutcome(ctx context.Context, task *operations.OperationTask, phase operations.TaskPhase, result operations.TaskResult) error {
	path, err := w.commandOutcomePath(task)
	if err != nil {
		return fmt.Errorf("locate Task execution outcome: %w", err)
	}
	data, err := json.Marshal(operations.OperationTaskStatus{Phase: phase, Result: &result})
	if err != nil {
		return fmt.Errorf("encode Task execution outcome: %w", err)
	}
	if err := downloader.AtomicWriteFile(path, data, 0600); err != nil {
		return fmt.Errorf("record Task execution outcome: %w", err)
	}
	if err := downloader.SyncDirectory(filepath.Dir(path)); err != nil {
		return fmt.Errorf("sync Task execution outcome: %w", err)
	}
	return w.publishCommandOutcome(ctx, task, path, phase, result)
}

func (w *Worker) publishCommandOutcome(ctx context.Context, task *operations.OperationTask, path string, phase operations.TaskPhase, result operations.TaskResult) error {
	if err := w.finish(ctx, task, phase, result); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		logger.Errorf("remove acknowledged Task execution outcome for %s: %v", task.Name, err)
	}
	return nil
}
