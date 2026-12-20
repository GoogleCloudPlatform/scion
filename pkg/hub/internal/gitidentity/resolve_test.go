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

package gitidentity

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type stubUserLookup struct {
	users map[string]*store.User
	err   error
}

func (s *stubUserLookup) GetUser(_ context.Context, id string) (*store.User, error) {
	if s.err != nil {
		return nil, s.err
	}
	u, ok := s.users[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	return u, nil
}

func TestResolve_DefaultAndLegacyBot(t *testing.T) {
	for _, cfg := range []*api.GitIdentityConfig{
		nil,
		{Mode: ""},
		{Mode: "bot"},
		{Mode: api.GitIdentityModeDefault},
	} {
		got, err := Resolve(context.Background(), Input{
			Agent:         &store.Agent{ID: "a1", ProjectID: "p1"},
			ProjectConfig: cfg,
		})
		if err != nil {
			t.Fatalf("cfg %+v: unexpected error: %v", cfg, err)
		}
		if got != nil {
			t.Errorf("cfg %+v: got %v, want nil", cfg, got)
		}
	}
}

func TestResolve_CustomMode(t *testing.T) {
	got, err := Resolve(context.Background(), Input{
		Agent: &store.Agent{ID: "a1", ProjectID: "p1"},
		ProjectConfig: &api.GitIdentityConfig{
			Mode:  api.GitIdentityModeCustom,
			Name:  "Release Bot",
			Email: "release@example.com",
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := map[string]string{
		EnvGitAuthorName:     "Release Bot",
		EnvGitAuthorEmail:    "release@example.com",
		EnvGitCommitterName:  "Release Bot",
		EnvGitCommitterEmail: "release@example.com",
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("got[%s] = %q, want %q", k, got[k], w)
		}
	}
}

func TestResolve_TemplateOverridesProject(t *testing.T) {
	t.Run("template_custom_overrides_project_delegator", func(t *testing.T) {
		got, err := Resolve(context.Background(), Input{
			Agent: &store.Agent{
				ID:        "a1",
				ProjectID: "p1",
				Ancestry:  []string{"u-root"},
				AppliedConfig: &store.AgentAppliedConfig{
					GitIdentity: &api.GitIdentityConfig{
						Mode:  api.GitIdentityModeCustom,
						Name:  "Template Bot",
						Email: "tpl@example.com",
					},
				},
			},
			ProjectConfig: &api.GitIdentityConfig{Mode: api.GitIdentityModeDelegator},
			Users: &stubUserLookup{users: map[string]*store.User{
				"u-root": {ID: "u-root", DisplayName: "Alice", Email: "alice@example.com"},
			}},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got[EnvGitAuthorName] != "Template Bot" || got[EnvGitAuthorEmail] != "tpl@example.com" {
			t.Errorf("got %v, want Template Bot", got)
		}
	})

	t.Run("template_default_overrides_project_custom", func(t *testing.T) {
		got, err := Resolve(context.Background(), Input{
			Agent: &store.Agent{
				ID:        "a1",
				ProjectID: "p1",
				AppliedConfig: &store.AgentAppliedConfig{
					GitIdentity: &api.GitIdentityConfig{Mode: api.GitIdentityModeDefault},
				},
			},
			ProjectConfig: &api.GitIdentityConfig{
				Mode:  api.GitIdentityModeCustom,
				Name:  "Project Bot",
				Email: "proj@example.com",
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != nil {
			t.Errorf("got %v, want nil (template default overrides project custom)", got)
		}
	})
}

func TestResolve_DelegatorMode(t *testing.T) {
	t.Run("subagent_attributes_to_root_human_Ancestry0", func(t *testing.T) {
		got, err := Resolve(context.Background(), Input{
			Agent: &store.Agent{
				ID:        "sub-agent",
				ProjectID: "p1",
				CreatedBy: "parent-agent",
				OwnerID:   "parent-agent",
				Ancestry:  []string{"u-root", "parent-agent"},
			},
			ProjectConfig: &api.GitIdentityConfig{Mode: api.GitIdentityModeDelegator},
			Users: &stubUserLookup{users: map[string]*store.User{
				"u-root": {ID: "u-root", DisplayName: "Alice Dev", Email: "alice@example.com"},
			}},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got[EnvGitAuthorName] != "Alice Dev" {
			t.Errorf("author name = %q, want Alice Dev", got[EnvGitAuthorName])
		}
		if got[EnvGitAuthorEmail] != "alice@example.com" {
			t.Errorf("author email = %q, want alice@example.com", got[EnvGitAuthorEmail])
		}
		if got[EnvGitCommitterName] != api.DefaultGitUserName {
			t.Errorf("committer name = %q, want %q", got[EnvGitCommitterName], api.DefaultGitUserName)
		}
		if got[EnvGitCommitterEmail] != api.DefaultGitUserEmail {
			t.Errorf("committer email = %q, want %q", got[EnvGitCommitterEmail], api.DefaultGitUserEmail)
		}
	})

	t.Run("federated_user_prefers_FederatedEmail", func(t *testing.T) {
		fedEmail := "bob@corp.example"
		got, err := Resolve(context.Background(), Input{
			Agent: &store.Agent{
				ID:        "a1",
				ProjectID: "p1",
				CreatedBy: "u-fed",
			},
			ProjectConfig: &api.GitIdentityConfig{Mode: api.GitIdentityModeDelegator},
			Users: &stubUserLookup{users: map[string]*store.User{
				"u-fed": {
					ID:             "u-fed",
					Kind:           store.UserKindFederated,
					Email:          "synthetic@federated.local",
					FederatedEmail: &fedEmail,
					DisplayName:    "",
				},
			}},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got[EnvGitAuthorEmail] != "bob@corp.example" {
			t.Errorf("author email = %q, want bob@corp.example", got[EnvGitAuthorEmail])
		}
		if got[EnvGitAuthorName] != "bob" {
			t.Errorf("author name = %q, want local part 'bob'", got[EnvGitAuthorName])
		}
	})

	t.Run("headless_agent_falls_back_to_default_with_warning", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&buf, nil))
		got, err := Resolve(context.Background(), Input{
			Agent: &store.Agent{
				ID:        "headless-1",
				ProjectID: "p1",
				CreatedBy: "trigger-service-id",
			},
			ProjectConfig: &api.GitIdentityConfig{Mode: api.GitIdentityModeDelegator},
			Users:         &stubUserLookup{users: map[string]*store.User{}},
			Logger:        logger,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != nil {
			t.Errorf("got %v, want nil fallback", got)
		}
		if !strings.Contains(buf.String(), "no_human_delegator") {
			t.Errorf("expected warning with reason=no_human_delegator, got %q", buf.String())
		}
	})

	t.Run("transient_store_error_returns_error", func(t *testing.T) {
		dbErr := errors.New("connection reset")
		_, err := Resolve(context.Background(), Input{
			Agent:         &store.Agent{ID: "a1", ProjectID: "p1", Ancestry: []string{"u-root"}},
			ProjectConfig: &api.GitIdentityConfig{Mode: api.GitIdentityModeDelegator},
			Users:         &stubUserLookup{err: dbErr},
		})
		if !errors.Is(err, dbErr) {
			t.Errorf("err = %v, want wrapped %v", err, dbErr)
		}
	})
}

func TestApplyToEnv_PreservesExplicitEnvVars(t *testing.T) {
	resolvedEnv := map[string]string{
		EnvGitAuthorName: "Explicit Author",
	}
	overrides := map[string]string{
		EnvGitAuthorName:     "Structured Author",
		EnvGitAuthorEmail:    "structured@example.com",
		EnvGitCommitterName:  api.DefaultGitUserName,
		EnvGitCommitterEmail: api.DefaultGitUserEmail,
	}
	var classified []string
	ApplyToEnv(resolvedEnv, overrides, func(k string) {
		classified = append(classified, k)
	})

	if resolvedEnv[EnvGitAuthorName] != "Explicit Author" {
		t.Errorf("explicit GIT_AUTHOR_NAME was clobbered: got %q", resolvedEnv[EnvGitAuthorName])
	}
	if resolvedEnv[EnvGitAuthorEmail] != "structured@example.com" {
		t.Errorf("GIT_AUTHOR_EMAIL = %q, want structured@example.com", resolvedEnv[EnvGitAuthorEmail])
	}
	if len(classified) != 3 {
		t.Errorf("classified %d keys (%v), want 3 (should not classify preserved key)", len(classified), classified)
	}
}
