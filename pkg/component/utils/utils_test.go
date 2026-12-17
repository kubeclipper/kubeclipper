/*
 *
 *  * Copyright 2024 KubeClipper Authors.
 *  *
 *  * Licensed under the Apache License, Version 2.0 (the "License");
 *  * you may not use this file except in compliance with the License.
 *  * You may obtain a copy of the License at
 *  *
 *  *     http://www.apache.org/licenses/LICENSE-2.0
 *  *
 *  * Unless required by applicable law or agreed to in writing, software
 *  * distributed under the License is distributed on an "AS IS" BASIS,
 *  * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *  * See the License for the specific language governing permissions and
 *  * limitations under the License.
 *
 */

package utils

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/golang/mock/gomock"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	mockcluster "github.com/kubeclipper/kubeclipper/pkg/models/cluster/mock"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

func TestResolveClusterImageRegistry(t *testing.T) {
	t.Run("online cluster without registry uses component defaults", func(t *testing.T) {
		registry, err := ResolveClusterImageRegistry(context.Background(), &v1.Cluster{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if registry.Host != "" {
			t.Fatalf("registry host = %q, want empty", registry.Host)
		}
	})

	t.Run("offline cluster without registry uses local images", func(t *testing.T) {
		cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{common.AnnotationOffline: "true"}}}
		registry, err := ResolveClusterImageRegistry(context.Background(), cluster, nil)
		if err != nil {
			t.Fatal(err)
		}
		if registry.Host != "" {
			t.Fatalf("registry host = %q, want empty", registry.Host)
		}
	})
}

func TestResolveImageRegistryDefaultsToKubernetesRegistry(t *testing.T) {
	registry, err := ResolveImageRegistry(context.Background(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if registry.Host != v1.DefaultImageRegistry {
		t.Fatalf("registry host = %q, want %q", registry.Host, v1.DefaultImageRegistry)
	}
}

func TestGetClusterCRIRegistriesUsesLocalImagesForOfflineClusterWithoutRegistry(t *testing.T) {
	cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{common.AnnotationOffline: "true"}}}
	registries, err := GetClusterCRIRegistriesWithContext(context.Background(), cluster, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(registries) != 0 {
		t.Fatalf("registries = %#v, want none", registries)
	}
	if cluster.ResolvedImageRegistry != "" {
		t.Fatalf("resolved image registry = %q, want empty", cluster.ResolvedImageRegistry)
	}
}

func TestGetClusterCRIRegistriesLeavesOnlineDefaultToComponent(t *testing.T) {
	registries, err := GetClusterCRIRegistriesWithContext(context.Background(), &v1.Cluster{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(registries) != 0 {
		t.Fatalf("registries = %#v, want none", registries)
	}
}

func TestGetClusterCRIRegistries(t *testing.T) {
	ctrl := gomock.NewController(t)
	op := mockcluster.NewMockOperator(ctrl)
	auth := &v1.RegistryAuth{Username: "user", Password: "secret"}
	op.EXPECT().GetRegistry(gomock.Any(), "business").Return(&v1.Registry{
		ObjectMeta:   metav1.ObjectMeta{Name: "business"},
		RegistrySpec: v1.RegistrySpec{Scheme: "https", Host: "registry.business.example.com", CA: "ca", RegistryAuth: auth},
	}, nil)
	op.EXPECT().GetRegistry(gomock.Any(), "image-auth").Return(&v1.Registry{
		ObjectMeta:   metav1.ObjectMeta{Name: "image-auth"},
		RegistrySpec: v1.RegistrySpec{Scheme: "https", Host: "harbor.example.com", SkipVerify: true, RegistryAuth: auth},
	}, nil)
	business := "business"
	cluster := &v1.Cluster{
		ImageRegistry: "image-auth",
		ContainerRuntime: v1.ContainerRuntime{Registries: []v1.CRIRegistry{
			{RegistryRef: &business},
		}},
	}
	got, err := GetClusterCRIRegistriesWithContext(context.Background(), cluster, op)
	if err != nil {
		t.Fatal(err)
	}
	want := []v1.RegistrySpec{
		{Scheme: "https", Host: "harbor.example.com", SkipVerify: true, RegistryAuth: auth},
		{Scheme: "https", Host: "registry.business.example.com", CA: "ca", RegistryAuth: auth},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("registries = %#v, want %#v", got, want)
	}
	if cluster.ResolvedImageRegistry != "harbor.example.com" {
		t.Fatalf("resolved image registry = %q", cluster.ResolvedImageRegistry)
	}
}

func TestGetClusterCRIRegistriesRejectsConflictingResources(t *testing.T) {
	ctrl := gomock.NewController(t)
	op := mockcluster.NewMockOperator(ctrl)
	op.EXPECT().GetRegistry(gomock.Any(), "first").Return(&v1.Registry{RegistrySpec: v1.RegistrySpec{Scheme: "https", Host: "registry.example.com"}}, nil)
	op.EXPECT().GetRegistry(gomock.Any(), "second").Return(&v1.Registry{RegistrySpec: v1.RegistrySpec{Scheme: "http", Host: "registry.example.com"}}, nil)
	first, second := "first", "second"
	cluster := &v1.Cluster{ContainerRuntime: v1.ContainerRuntime{Registries: []v1.CRIRegistry{{RegistryRef: &first}, {RegistryRef: &second}}}}
	if _, err := GetClusterCRIRegistriesWithContext(context.Background(), cluster, op); err == nil {
		t.Fatal("expected conflicting registry configuration error")
	}
}

func TestLoadImage(t *testing.T) {

	type args struct {
		ctx     context.Context
		dryRun  bool
		file    string
		criType string
	}
	tests := []struct {
		name string
		args args
	}{
		{
			name: "load a docker image",
			args: args{
				ctx:     context.TODO(),
				dryRun:  true,
				file:    "/demoPath",
				criType: "docker",
			},
		},
		{
			name: "load a containerd image",
			args: args{
				ctx:     context.TODO(),
				dryRun:  true,
				file:    "/demoPath",
				criType: "containerd",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := LoadImage(tt.args.ctx, tt.args.dryRun, tt.args.file, tt.args.criType); err != nil {
				t.Errorf("LoadImage() error = %v", err)
			}
		})
	}
}

func TestReconcileDeletedCRIRegistry(t *testing.T) {
	op := mockcluster.NewMockOperator(gomock.NewController(t))
	gone, keep := "gone", "keep"
	c := &v1.Cluster{ContainerRuntime: v1.ContainerRuntime{Registries: []v1.CRIRegistry{{RegistryRef: &gone}, {RegistryRef: &keep}}}}
	missing := apierrors.NewNotFound(schema.GroupResource{Resource: "registries"}, gone)
	op.EXPECT().GetRegistry(gomock.Any(), gone).Return(nil, missing).Times(2)
	if _, err := GetClusterCRIRegistries(c, op); !apierrors.IsNotFound(err) {
		t.Fatalf("missing registry accepted on create: %v", err)
	}
	op.EXPECT().GetRegistry(gomock.Any(), keep).Return(&v1.Registry{RegistrySpec: v1.RegistrySpec{Host: "registry.example.com", Scheme: "https"}}, nil)
	got, err := ReconcileClusterCRIRegistries(context.Background(), c, op)
	if err != nil || len(got) != 1 || got[0].Host != "registry.example.com" || len(c.ContainerRuntime.Registries) != 1 || *c.ContainerRuntime.Registries[0].RegistryRef != keep {
		t.Fatalf("registry cleanup: %v %v", got, err)
	}
	outage := errors.New("backend unavailable")
	op.EXPECT().GetRegistry(gomock.Any(), keep).Return(nil, outage)
	if _, err = ReconcileClusterCRIRegistries(context.Background(), c, op); !errors.Is(err, outage) || len(c.ContainerRuntime.Registries) != 1 {
		t.Fatalf("lost registry on transient failure: %v", err)
	}
}
