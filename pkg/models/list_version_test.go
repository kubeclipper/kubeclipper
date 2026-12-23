package models

import (
	"context"
	"testing"

	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/registry/rest"

	"github.com/kubeclipper/kubeclipper/pkg/query"
)

type snapshotStorage struct{ rest.StandardStorage }

func (snapshotStorage) List(context.Context, *metainternalversion.ListOptions) (runtime.Object, error) {
	return &metav1.List{ListMeta: metav1.ListMeta{ResourceVersion: "42"}}, nil
}

func TestEmptyListRetainsSnapshotVersion(t *testing.T) {
	empty := func(runtime.Object, *query.Query) []runtime.Object { return nil }
	result, err := ListExV2(context.Background(), snapshotStorage{}, query.New(), empty, nil, nil)
	if err != nil || result.ResourceVersion != "42" {
		t.Fatalf("empty list version: %+v, %v", result, err)
	}
}
