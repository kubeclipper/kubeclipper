/*
 * Copyright 2026 KubeClipper Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 */

package server

import (
	"errors"
	"testing"

	"github.com/golang/mock/gomock"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	mockiam "github.com/kubeclipper/kubeclipper/pkg/models/iam/mock"
	iamv1 "github.com/kubeclipper/kubeclipper/pkg/scheme/iam/v1"
)

func TestMigrateRoleConcurrentCreation(t *testing.T) {
	op := mockiam.NewMockOperator(gomock.NewController(t))
	server := &APIServer{}
	op.EXPECT().ListRoles(gomock.Any(), gomock.Any()).Return(&iamv1.GlobalRoleList{}, nil).Times(2)
	duplicate := apierrors.NewAlreadyExists(schema.GroupResource{Resource: "globalroles"}, Roles[0].Name)
	op.EXPECT().CreateRole(gomock.Any(), gomock.Any()).Return(nil, duplicate).Times(len(Roles))
	if err := server.migrateRole(op); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("storage unavailable")
	op.EXPECT().CreateRole(gomock.Any(), gomock.Any()).Return(nil, failure)
	if err := server.migrateRole(op); !errors.Is(err, failure) {
		t.Fatalf("expected storage failure, got %v", err)
	}
}
