package operationv2

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	operationlister "github.com/kubeclipper/kubeclipper/pkg/client/lister/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/controller-runtime/controller"
	"github.com/kubeclipper/kubeclipper/pkg/controller-runtime/handler"
	"github.com/kubeclipper/kubeclipper/pkg/controller-runtime/predicate"
	"github.com/kubeclipper/kubeclipper/pkg/controller-runtime/reconcile"
	"github.com/kubeclipper/kubeclipper/pkg/logger"
	"github.com/kubeclipper/kubeclipper/pkg/models/cluster"
	builder "github.com/kubeclipper/kubeclipper/pkg/operationv2"
	core "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
)

func TestHARecoveryLatePublicationRequeuesWithoutEvents(t *testing.T) {
	for _, mode := range []string{"canceled", "timed out"} {
		t.Run(mode, func(t *testing.T) {
			f, terminal := recoveryTerminalBeforePublication(t, mode)
			clusters := &publicationTestCluster{current: f.cluster.current}
			business := recoveryPublicationProjector(t, clusters, f.store, terminal)
			ctx, results := runPublicationQueue(t, business, terminal.Name)
			first := nextPublicationResult(t, ctx, results)
			if first.Requeue || first.RequeueAfter != defaultWaitRequeue {
				t.Fatalf("terminal event before UID backfill must schedule a delayed retry, got %+v", first)
			}
			assertRecoveryPublicationPhase(t, clusters, core.ClusterRestoring)
			clusters.storePublishedUID(terminal.UID)
			// The publisher changed the Cluster only. There is no second
			// Operation event for the business controller to consume.
			next := nextPublicationResult(t, ctx, results)
			if next != (reconcile.Result{}) {
				t.Fatalf("projection kept requeuing after backfill: %+v", next)
			}
			assertRecoveryPublicationPhase(t, clusters, core.ClusterRestoreFailed)
			if len(f.store.taskSlice()) != 0 {
				t.Fatal("termination dispatched recovery tasks")
			}
		})
	}
}

func runPublicationQueue(
	t *testing.T, business *BusinessReconciler, name string,
) (ctx context.Context, results <-chan publicationResult) {
	t.Helper()
	messages := make(chan publicationResult, 1)
	const waitLimit = 20 * time.Second
	ctx, cancel := context.WithTimeout(t.Context(), waitLimit)
	t.Cleanup(cancel)
	c, err := controller.NewUnmanaged("recovery-publication", controller.Options{
		Reconciler: reconcile.Func(func(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
			result, err := business.Reconcile(ctx, req)
			select {
			case messages <- publicationResult{result: result, err: err}:
			case <-ctx.Done():
			}
			return result, err
		}),
		Log: logger.WithName("recovery-publication-test"),
	})
	if err != nil {
		t.Fatal(err)
	}
	request := reconcile.Request{NamespacedName: types.NamespacedName{Name: name}}
	if err := c.Watch(publicationTestSource{request}, &handler.EnqueueRequestForObject{}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- c.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return ctx, messages
}

func recoveryTerminalBeforePublication(t *testing.T, mode string) (*recoveryEngineFixture, *operations.Operation) {
	t.Helper()
	f := newRecoveryEngineFixture(t)
	delete(f.cluster.current.Annotations, builder.RecoveryPublishedAnnotation)
	want := operations.OperationCancelled
	if mode == "timed out" {
		want = operations.OperationTimedOut
		f.reconciler.Now = func() time.Time { return testNow.Add(2 * time.Hour) }
	} else {
		f.store.operations[f.op.Name].Spec.DesiredState = operations.OperationDesiredStateCancelled
	}
	reconcileOK(t, f.reconciler, f.op.Name)
	terminal := f.store.operation(f.op.Name)
	if terminal.Status.Phase != want || len(f.store.taskSlice()) != 0 {
		t.Fatalf("expected %s without dispatched tasks, got %s and %d tasks", want, terminal.Status.Phase, len(f.store.taskSlice()))
	}
	return f, terminal
}

type publicationTestSource struct{ request reconcile.Request }

func (s publicationTestSource) Start(
	_ context.Context, _ handler.EventHandler, queue workqueue.RateLimitingInterface, _ ...predicate.Predicate,
) error {
	queue.Add(s.request)
	return nil
}

type publicationResult struct {
	result reconcile.Result
	err    error
}

func nextPublicationResult(t *testing.T, ctx context.Context, results <-chan publicationResult) reconcile.Result {
	t.Helper()
	select {
	case message := <-results:
		if message.err != nil {
			t.Fatal(message.err)
		}
		return message.result
	case <-ctx.Done():
		t.Fatal("no delayed publication reconciliation")
		return reconcile.Result{}
	}
}

type publicationTestCluster struct {
	cluster.Operator
	mu      sync.Mutex
	current *core.Cluster
	writes  int
}

func (f *publicationTestCluster) GetClusterEx(context.Context, string, string) (*core.Cluster, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.current.DeepCopy(), nil
}

func (f *publicationTestCluster) UpdateCluster(_ context.Context, c *core.Cluster) (*core.Cluster, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.current = c.DeepCopy()
	f.writes++
	return f.current.DeepCopy(), nil
}

func (f *publicationTestCluster) storePublishedUID(uid types.UID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.current.Annotations[builder.RecoveryPublishedAnnotation] = string(uid)
}

func recoveryPublicationProjector(
	t *testing.T, clusters cluster.Operator, store *fakeStore, event *operations.Operation,
) *BusinessReconciler {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := indexer.Add(event); err != nil {
		t.Fatal(err)
	}
	return &BusinessReconciler{Operations: operationlister.NewOperationLister(indexer), Clusters: clusters, Store: store}
}

func assertRecoveryPublicationPhase(t *testing.T, clusters *publicationTestCluster, want core.ClusterPhase) {
	t.Helper()
	current, err := clusters.GetClusterEx(t.Context(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if current.Status.Phase != want || !builder.RecoveryReserved(current) {
		t.Fatalf("expected %s with the HA reservation retained, got %s", want, current.Status.Phase)
	}
}

func TestHARecoveryProjectionAfterRestartAndDuplicateDelivery(t *testing.T) {
	f, terminal := recoveryTerminalBeforePublication(t, "canceled")
	clusters := &publicationTestCluster{current: f.cluster.current}
	request := reconcile.Request{NamespacedName: types.NamespacedName{Name: terminal.Name}}
	beforeRestart := recoveryPublicationProjector(t, clusters, f.store, terminal)
	if result, err := beforeRestart.Reconcile(t.Context(), request); err != nil || result.RequeueAfter != defaultWaitRequeue {
		t.Fatalf("expected queued work before restart, got %+v, %v", result, err)
	}
	clusters.storePublishedUID(terminal.UID)
	// No queue state is reused. A fresh lister supplies the persisted terminal
	// object, as an informer initial list would on recovery after restart.
	restarted := recoveryPublicationProjector(t, clusters, f.store, terminal)
	for range 2 {
		if result, err := restarted.Reconcile(t.Context(), request); err != nil || result != (reconcile.Result{}) {
			t.Fatalf("unexpected projection after backfill: %+v, %v", result, err)
		}
	}
	if clusters.writes != 1 || len(f.store.taskSlice()) != 0 {
		t.Fatalf("expected one projection and no tasks, got %d writes and %d tasks",
			clusters.writes, len(f.store.taskSlice()))
	}
	assertRecoveryPublicationPhase(t, clusters, core.ClusterRestoreFailed)
}

func TestHARecoveryStaleTerminalEventsDoNotRequeueOrProject(t *testing.T) {
	tests := map[string]func(c *core.Cluster, event, live *operations.Operation){
		"different published UID": func(c *core.Cluster, _, _ *operations.Operation) {
			c.Annotations[builder.RecoveryPublishedAnnotation] = "another-operation"
		},
		"replaced operation before UID backfill": func(_ *core.Cluster, _, live *operations.Operation) {
			live.UID = "another-operation"
		},
		"replaced operation after UID backfill": func(c *core.Cluster, event, live *operations.Operation) {
			c.Annotations[builder.RecoveryPublishedAnnotation] = string(event.UID)
			live.UID = "another-operation"
		},
		"different target UID": func(c *core.Cluster, _, _ *operations.Operation) { c.UID = "another-cluster" },
		"different frozen plan": func(c *core.Cluster, _, _ *operations.Operation) {
			c.Annotations[builder.RecoveryPlanAnnotation] = strings.ReplaceAll(
				c.Annotations[builder.RecoveryPlanAnnotation], "74a60621-f7fc-4eca-8252-02eb6596aeac", "74a60621-f7fc-4eca-8252-02eb6596aeab")
		},
		"expired plan": func(c *core.Cluster, _, _ *operations.Operation) {
			delete(c.Annotations, builder.RecoveryPlanAnnotation)
		},
		"new retry generation": func(_ *core.Cluster, _, live *operations.Operation) { live.Spec.RetryGeneration++ },
		"different observed generation": func(_ *core.Cluster, event, _ *operations.Operation) {
			event.Status.ObservedRetryGeneration++
		},
		"terminal event but active stored operation": func(_ *core.Cluster, _, live *operations.Operation) {
			live.Status.Phase = operations.OperationRunning
		},
		"hold without publication": func(c *core.Cluster, event, _ *operations.Operation) {
			c.Annotations[builder.RecoveryHoldAnnotation] = string(event.UID)
		},
		"hold for another operation": func(c *core.Cluster, event, _ *operations.Operation) {
			c.Annotations[builder.RecoveryPublishedAnnotation] = string(event.UID)
			c.Annotations[builder.RecoveryHoldAnnotation] = "another-operation"
		},
	}
	for name, arrange := range tests {
		t.Run(name, func(t *testing.T) {
			f, event := recoveryTerminalBeforePublication(t, "canceled")
			c := f.cluster.current
			arrange(c, event, f.store.operations[event.Name])
			want := c.DeepCopy()
			clusters := &publicationTestCluster{current: c}
			business := recoveryPublicationProjector(t, clusters, f.store, event)
			request := reconcile.Request{NamespacedName: types.NamespacedName{Name: event.Name}}
			result, err := business.Reconcile(t.Context(), request)
			if err != nil || result != (reconcile.Result{}) || clusters.writes != 0 || !reflect.DeepEqual(want, clusters.current) {
				t.Fatalf("stale terminal event affected recovery: result=%+v err=%v writes=%d", result, err, clusters.writes)
			}
		})
	}
}
