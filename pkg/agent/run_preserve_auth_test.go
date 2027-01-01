// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package agent

import (
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

func TestFilterPreserveIfNewerByAuthMeta(t *testing.T) {
	updatedAt := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	codexMeta := &config.HarnessAuthMetadata{
		DefaultType: "api-key",
		Types: map[string]api.HarnessAuthTypeMetadata{
			"auth-file": {
				RequiredFiles: []api.HarnessAuthFileRequirement{
					{
						Name:         "CODEX_AUTH",
						Type:         "file",
						TargetSuffix: "/.codex/auth.json",
						Field:        "CodexAuthFile",
						Refreshable:  true,
					},
					{
						Name:         "gcloud-adc",
						Type:         "file",
						TargetSuffix: "/.config/gcloud/application_default_credentials.json",
						Refreshable:  false,
					},
				},
			},
		},
	}

	input := []api.ResolvedSecret{
		{
			Name:            "CODEX_AUTH",
			Type:            "file",
			Target:          "~/.codex/auth.json",
			Value:           `{"token":"hub"}`,
			UpdatedAt:       updatedAt,
			Version:         3,
			PreserveIfNewer: true,
		},
		{
			Name:            "gcloud-adc",
			Type:            "file",
			Target:          "~/.config/gcloud/application_default_credentials.json",
			Value:           `{"type":"authorized_user"}`,
			UpdatedAt:       updatedAt,
			Version:         1,
			PreserveIfNewer: true,
		},
		{
			Name:            "CUSTOM_TLS_CERT",
			Type:            "file",
			Target:          "~/.certs/tls.pem",
			Value:           "pem-data",
			UpdatedAt:       updatedAt,
			Version:         1,
			PreserveIfNewer: true,
		},
		{
			Name:            "OPENAI_API_KEY",
			Type:            "environment",
			Target:          "OPENAI_API_KEY",
			Value:           "sk-test",
			UpdatedAt:       updatedAt,
			Version:         2,
			PreserveIfNewer: true,
		},
		{
			Name:            "ALT_NAME_BY_SUFFIX",
			Type:            "file",
			Target:          "/home/scion/.codex/auth.json",
			Value:           `{"token":"hub"}`,
			UpdatedAt:       updatedAt,
			Version:         4,
			PreserveIfNewer: true,
		},
	}

	got := filterPreserveIfNewerByAuthMeta(input, codexMeta)

	// Input slice must not be mutated in place.
	if !input[1].PreserveIfNewer || !input[2].PreserveIfNewer || !input[3].PreserveIfNewer {
		t.Fatal("filterPreserveIfNewerByAuthMeta mutated caller input slice")
	}

	wantPreserve := []bool{true, false, false, false, true}
	for i, want := range wantPreserve {
		if got[i].PreserveIfNewer != want {
			t.Errorf("secret[%d] (%s): PreserveIfNewer = %v, want %v", i, got[i].Name, got[i].PreserveIfNewer, want)
		}
		if !got[i].UpdatedAt.Equal(updatedAt) {
			t.Errorf("secret[%d] (%s): UpdatedAt = %v, want %v", i, got[i].Name, got[i].UpdatedAt, updatedAt)
		}
	}

	// Nil authMeta must fail closed and clear PreserveIfNewer on all secrets.
	gotNil := filterPreserveIfNewerByAuthMeta(input, nil)
	for i, s := range gotNil {
		if s.PreserveIfNewer {
			t.Errorf("nil authMeta: secret[%d] (%s) still has PreserveIfNewer=true", i, s.Name)
		}
	}
}

func TestFilterRefreshWritebackByAuthMeta(t *testing.T) {
	codexMeta := &config.HarnessAuthMetadata{
		Types: map[string]config.HarnessAuthTypeMetadata{
			"codex-auth": {
				RequiredFiles: []config.HarnessAuthFileRequirement{
					{Name: "CODEX_AUTH", TargetSuffix: ".codex/auth.json", Refreshable: true},
					{Name: "STATIC_CERT", TargetSuffix: ".codex/ca.pem", Refreshable: false},
				},
			},
		},
	}

	input := []api.ResolvedSecret{
		{Name: "CODEX_AUTH", Type: "file", Target: "~/.codex/auth.json", Source: "project", Version: 5, RefreshWriteback: true},
		{Name: "STATIC_CERT", Type: "file", Target: "~/.codex/ca.pem", Source: "project", Version: 1, RefreshWriteback: true},
		{Name: "OPENAI_API_KEY", Type: "environment", Target: "OPENAI_API_KEY", Source: "project", RefreshWriteback: true},
	}

	got := filterRefreshWritebackByAuthMeta(input, codexMeta)
	want := []bool{true, false, false}
	for i, w := range want {
		if got[i].RefreshWriteback != w {
			t.Errorf("secret[%d] (%s): RefreshWriteback = %v, want %v", i, got[i].Name, got[i].RefreshWriteback, w)
		}
	}

	gotNil := filterRefreshWritebackByAuthMeta(input, nil)
	for i, s := range gotNil {
		if s.RefreshWriteback {
			t.Errorf("nil authMeta: secret[%d] (%s) still has RefreshWriteback=true", i, s.Name)
		}
	}
}
