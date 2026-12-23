/*
 * Copyright 2026 KubeClipper Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package options

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kubeclipper/kubeclipper/pkg/authentication/oauth"
	authoptions "github.com/kubeclipper/kubeclipper/pkg/authentication/options"
)

func TestAuthenticationOptionsValidateRegistersOIDCProvider(t *testing.T) {
	var issuer string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                issuer,
			"authorization_endpoint":                issuer + "/auth",
			"token_endpoint":                        issuer + "/token",
			"jwks_uri":                              issuer + "/keys",
			"response_types_supported":              []string{"code"},
			"subject_types_supported":               []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	}))
	defer server.Close()
	issuer = server.URL

	name := fmt.Sprintf("kcctl-oidc-test-%p", &server)
	options := authoptions.NewAuthenticateOptions()
	options.JwtSecret = "test-configured-secret"
	options.OAuthOptions.IdentityProviders = []oauth.IdentityProviderOptions{{
		Name:          name,
		Type:          "OIDC",
		MappingMethod: oauth.MappingMethodAuto,
		Provider: oauth.DynamicOptions{
			"issuer":       issuer,
			"clientID":     "kcctl-test-client",
			"clientSecret": "kcctl-test-secret",
			"redirectURL":  issuer + "/callback",
		},
	}}

	if errs := options.Validate(); len(errs) != 0 {
		t.Fatalf("Validate() errors = %v, want none", errs)
	}
}

func TestMetadataLogPort(t *testing.T) {
	tests := []struct {
		name string
		port int
		want int
		ok   bool
	}{
		{name: "default", want: 10260, ok: true},
		{name: "configured", port: 18080, want: 18080, ok: true},
		{name: "zero is default", port: 0, want: 10260, ok: true},
		{name: "negative", port: -1},
		{name: "too large", port: 65536},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := (Metadata{AgentLogPort: tt.port}).LogPort()
			if tt.ok {
				if err != nil || got != tt.want {
					t.Fatalf("LogPort() = (%d, %v), want (%d, nil)", got, err, tt.want)
				}
				return
			}
			if err == nil {
				t.Fatalf("LogPort() = (%d, nil), want validation error", got)
			}
		})
	}
}

func TestAgentsLookupByID(t *testing.T) {
	agents := Agents{"10.0.0.1": {AgentID: "agent-1"}, "10.0.0.2": {}}
	if agents.IPForID("agent-1") != "10.0.0.1" || agents.ExistsByID("10.0.0.1") || agents.ExistsByID("") {
		t.Fatal("expected only a registered ID to match")
	}
}
