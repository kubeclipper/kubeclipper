/*
 *
 *  * Copyright 2021 KubeClipper Authors.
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

package auth

import (
	"errors"
	"reflect"
	"testing"

	"github.com/kubeclipper/kubeclipper/pkg/utils/hashutil"

	"github.com/golang/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	authuser "k8s.io/apiserver/pkg/authentication/user"

	iammock "github.com/kubeclipper/kubeclipper/pkg/models/iam/mock"
	"github.com/kubeclipper/kubeclipper/pkg/query"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/iam/v1"
)

func Test_passwordAuthenticator_Authenticate(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	iamMockOpera := iammock.NewMockOperator(ctrl)
	state := v1.UserActive
	pwd, err := hashutil.EncryptPassword("testPWD")
	if err != nil {
		t.Fatal(err)
	}
	user := &v1.User{
		ObjectMeta: metav1.ObjectMeta{Name: "testName"},
		Spec:       v1.UserSpec{EncryptedPassword: pwd},
		Status:     v1.UserStatus{State: &state},
	}
	iamMockOpera.EXPECT().GetUser(gomock.Any(), user.Name).Return(user, nil)

	pwdAuth := &passwordAuthenticator{
		iamOperator: iamMockOpera,
		authOptions: nil,
	}

	type args struct {
		username string
		password string
	}
	tests := []struct {
		name    string
		args    args
		want    authuser.Info
		want1   string
		wantErr bool
	}{
		{
			name: " empty test ",
			args: args{
				username: "",
				password: "",
			},
			want:    nil,
			want1:   "",
			wantErr: true,
		},
		{
			name: " with name pwd test ",
			args: args{
				username: "testName",
				password: "testPWD",
			},
			want: &authuser.DefaultInfo{
				Name: "testName",
				Extra: map[string][]string{
					"phone": {""},
					"email": {""},
				},
			},
			want1:   "",
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, got1, err := pwdAuth.Authenticate(tt.args.username, tt.args.password)
			if (err != nil) != tt.wantErr {
				t.Errorf(" Authenticate() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf(" Authenticate() err: %v, got = %v, want %v", err, got, tt.want)
			}
			if got1 != tt.want1 {
				t.Errorf(" Authenticate() got1 = %v, want %v", got1, tt.want1)
			}
		})
	}

	// A login immediately after disabling the account must read the latest state.
	state = v1.UserDisabled
	iamMockOpera.EXPECT().GetUser(gomock.Any(), user.Name).Return(user, nil)
	iamMockOpera.EXPECT().ListUsers(gomock.Any(), &query.Query{
		Pagination: query.NoPagination(), FieldSelector: "spec.email=test@example.org",
	}).Return(&v1.UserList{Items: []v1.User{*user}}, nil)
	for _, name := range []string{user.Name, "test@example.org"} {
		if _, _, err := pwdAuth.Authenticate(name, "testPWD"); !errors.Is(err, ErrAccountIsNotActive) {
			t.Errorf("disabled login via %s: got %v, want inactive account", name, err)
		}
	}
}
