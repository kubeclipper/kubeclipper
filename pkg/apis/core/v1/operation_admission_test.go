package v1

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/generic"
	"k8s.io/apiserver/pkg/registry/rest"
	"k8s.io/apiserver/pkg/storage"
	"k8s.io/apiserver/pkg/storage/storagebackend"
	"k8s.io/apiserver/pkg/storage/storagebackend/factory"
	"k8s.io/client-go/tools/cache"

	operationstore "github.com/kubeclipper/kubeclipper/pkg/models/operationv2"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	registry "github.com/kubeclipper/kubeclipper/pkg/server/registry/operationv2"
)

type timeoutSpelling struct{ name, raw, canonical string }

func operationTimeoutSpellings() []timeoutSpelling {
	return []timeoutSpelling{
		{"default", "", "5400"},
		{"min", "60", "60"},
		{"max", "86400", "86400"},
		{"short-leading-zeros", "000060", "60"},
		{"with-plus", "+60", "60"},
		{"63-digits", strings.Repeat("0", 61) + "60", "60"},
		{"64-digits", strings.Repeat("0", 62) + "60", "60"},
		{"long-leading-zeros", strings.Repeat("0", 128) + "86400", "86400"},
	}
}

// Exercise the real Store.Create, including its operation strategy and
// rest.BeforeCreate metadata validation, with a memory-only storage backend.
func newPreflightOperationStore(t *testing.T) *preflightOperationStore {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, operations.AddToScheme(scheme))
	backend := &operationCreateBackend{}
	operationREST, err := registry.NewOperationStorage(scheme, generic.RESTOptions{
		ResourcePrefix: operations.ResourceOperations,
		StorageConfig:  &storagebackend.ConfigForResource{},
		Decorator: func(_ *storagebackend.ConfigForResource, _ string, _ func(runtime.Object) (string, error),
			_ func() runtime.Object, _ func() runtime.Object, _ storage.AttrFunc,
			_ storage.IndexerFuncs, _ *cache.Indexers) (storage.Interface, factory.DestroyFunc, error) {
			return backend, func() {}, nil
		},
	})
	require.NoError(t, err)
	t.Cleanup(operationREST.Destroy)
	return &preflightOperationStore{operationREST: operationREST, backend: backend}
}

type operationCreateBackend struct {
	storage.Interface
	created int
}

func (s *operationCreateBackend) Create(_ context.Context, _ string, obj, out runtime.Object, _ uint64) error {
	source, sourceOK := obj.(*operations.Operation)
	destination, destinationOK := out.(*operations.Operation)
	if !sourceOK || !destinationOK {
		return fmt.Errorf("expected Operation, got %T and %T", obj, out)
	}
	source.DeepCopyInto(destination)
	s.created++
	return nil
}

type preflightOperationStore struct {
	operationstore.Store
	operationREST     rest.StandardStorage
	backend           *operationCreateBackend
	created, attempts int
	last              *operations.Operation
}

func (s *preflightOperationStore) CreateOperation(ctx context.Context, op *operations.Operation) (*operations.Operation, error) {
	s.attempts++
	created, err := s.operationREST.Create(request.WithNamespace(ctx, ""), op.DeepCopy(), nil, &metav1.CreateOptions{})
	if err != nil {
		return nil, err
	}
	result, ok := created.(*operations.Operation)
	if !ok {
		return nil, fmt.Errorf("expected Operation, got %T", created)
	}
	s.created++
	s.last = result.DeepCopy()
	return result, nil
}
