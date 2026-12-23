package utils

import (
	"context"
	"errors"
	"testing"

	"github.com/golang/mock/gomock"

	"github.com/kubeclipper/kubeclipper/pkg/constatns"
	mockcluster "github.com/kubeclipper/kubeclipper/pkg/models/cluster/mock"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

func TestExplicitClusterRegistryDoesNotFallBackOnMissingReference(t *testing.T) {
	operator := mockcluster.NewMockOperator(gomock.NewController(t))
	notFound := errors.New("unknown registry")
	operator.EXPECT().GetRegistry(gomock.Any(), "missing").Return(nil, notFound)
	cluster := &v1.Cluster{ImageRegistry: "missing"}
	if err := CompleteClusterImageRegistry(context.Background(), cluster, operator); !errors.Is(err, notFound) {
		t.Fatalf("expected missing reference error, got %v", err)
	}
	if cluster.ImageRegistry != "missing" || cluster.ResolvedImageRegistry != "" {
		t.Fatalf("failed resolution changed the selected Registry")
	}
}

func TestCompleteClusterImageRegistry(t *testing.T) {
	for _, tt := range []struct {
		name, selected, want string
	}{
		{"platform default", "", constatns.DefaultImageRegistryName},
		{"explicit choice", "internal", "internal"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			op := mockcluster.NewMockOperator(gomock.NewController(t))
			op.EXPECT().GetRegistry(gomock.Any(), tt.want).Return(&v1.Registry{RegistrySpec: v1.RegistrySpec{Scheme: "https", Host: "registry.example.com", RepositoryPrefix: "release/team"}}, nil)
			c := &v1.Cluster{ImageRegistry: tt.selected}
			err := CompleteClusterImageRegistry(context.Background(), c, op)
			if err != nil {
				t.Fatal(err)
			}
			if c.ImageRegistry != tt.want || c.ResolvedImageRegistry != "registry.example.com/release/team" {
				t.Fatalf("unexpected source: %s %s", c.ImageRegistry, c.ResolvedImageRegistry)
			}
		})
	}
}
