package component

import (
	"context"
	"io"
)

type recoveryTaskKey struct{}

// RecoveryTask binds recovery commands to the authenticated task execution.
type RecoveryTask struct {
	OperationUID, NodeName, NodeUID, NodeIP string
	Generation                              int64
	Attempt                                 int32
	OpenSnapshot                            func(context.Context) (io.ReadCloser, error)
}

func WithRecoveryTask(ctx context.Context, task *RecoveryTask) context.Context {
	return context.WithValue(ctx, recoveryTaskKey{}, task)
}

func GetRecoveryTask(ctx context.Context) (*RecoveryTask, bool) {
	task, ok := ctx.Value(recoveryTaskKey{}).(*RecoveryTask)
	return task, ok
}
