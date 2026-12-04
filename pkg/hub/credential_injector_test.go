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

package hub

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
)

type stubCredentialInjector struct {
	provider string
	id       string
	injectFn func(ctx context.Context, d *HTTPAgentDispatcher, req *CredentialInjectionRequest) (source.CredentialInjectionResult, error)
}

func (s *stubCredentialInjector) Provider() string { return s.provider }

func (s *stubCredentialInjector) Inject(ctx context.Context, d *HTTPAgentDispatcher, req *CredentialInjectionRequest) (source.CredentialInjectionResult, error) {
	if s.injectFn == nil {
		return source.CredentialInjectionResult{}, nil
	}
	return s.injectFn(ctx, d, req)
}

type fakeCredentialMinter struct {
	token       string
	expiry      string
	mintErr     error
	allowSource bool
	calls       int
}

func (m *fakeCredentialMinter) MintGitHubAppTokenForProject(_ context.Context, _ *store.Project) (string, string, error) {
	m.calls++
	if m.mintErr != nil {
		return "", "", m.mintErr
	}
	return m.token, m.expiry, nil
}

func (m *fakeCredentialMinter) AuthorizeGitHubTokenSourceProject(_ context.Context, _ *store.Agent, _ *store.Project) error {
	if m.allowSource {
		return nil
	}
	return errors.New("token source project not authorized")
}

func (m *fakeCredentialMinter) IsGitHubAppConfigured() bool {
	return true
}

func TestCredentialInjectorRegistry_DefaultRegistrations(t *testing.T) {
	assert.Equal(t, []string{githubCredentialProvider, jiraCredentialProvider}, RegisteredCredentialInjectors(),
		"GitHub and Jira must be the production CredentialInjector registrations")

	inj, ok := LookupCredentialInjector(githubCredentialProvider)
	require.True(t, ok)
	assert.Equal(t, githubCredentialInjector{}, inj)

	jiraInj, ok := LookupCredentialInjector(jiraCredentialProvider)
	require.True(t, ok)
	assert.Equal(t, jiraCredentialInjector{}, jiraInj)

	_, missing := LookupCredentialInjector("unregistered-provider")
	assert.False(t, missing)
}

func TestCredentialInjectorRegistry_RegisterLookupOrderAndDuplicates(t *testing.T) {
	reg := newCredentialInjectorRegistry()

	injZeta := &stubCredentialInjector{provider: "zeta", id: "z1"}
	injAlpha := &stubCredentialInjector{provider: "alpha", id: "a1"}
	injMu := &stubCredentialInjector{provider: "mu", id: "m1"}

	reg.Register(injZeta)
	reg.Register(injAlpha)
	reg.Register(injMu)

	// Lookup returns registered injectors (trimming whitespace) and false for unknown.
	got, ok := reg.Lookup("alpha")
	require.True(t, ok)
	assert.Equal(t, injAlpha, got)

	gotTrimmed, ok := reg.Lookup("  zeta  ")
	require.True(t, ok)
	assert.Equal(t, injZeta, gotTrimmed)

	_, ok = reg.Lookup("missing")
	assert.False(t, ok)

	// Deterministic registration order is preserved (not map iteration order).
	assert.Equal(t, []string{"zeta", "alpha", "mu"}, reg.Providers())

	// Identical re-registration is an idempotent no-op and preserves order.
	assert.NotPanics(t, func() {
		reg.Register(injAlpha)
	})
	assert.Equal(t, []string{"zeta", "alpha", "mu"}, reg.Providers())

	// Conflicting registration for an existing provider panics.
	assert.Panics(t, func() {
		reg.Register(&stubCredentialInjector{provider: "alpha", id: "a2"})
	})

	// Nil injector or empty provider key panics.
	assert.Panics(t, func() {
		reg.Register(nil)
	})
	assert.Panics(t, func() {
		reg.Register(&stubCredentialInjector{provider: "   "})
	})
}

func TestCredentialInjectorRegistry_RegisterTestCleanup(t *testing.T) {
	before := RegisteredCredentialInjectors()

	t.Run("registers and restores new provider", func(t *testing.T) {
		stub := &stubCredentialInjector{provider: "test-temp-provider", id: "tmp"}
		RegisterTestCredentialInjector(t, stub)
		got, ok := LookupCredentialInjector("test-temp-provider")
		require.True(t, ok)
		assert.Equal(t, stub, got)
	})

	_, ok := LookupCredentialInjector("test-temp-provider")
	assert.False(t, ok, "RegisterTestCredentialInjector must remove temporary registration in t.Cleanup")
	assert.Equal(t, before, RegisteredCredentialInjectors())

	t.Run("overrides and restores existing provider", func(t *testing.T) {
		override := &stubCredentialInjector{provider: githubCredentialProvider, id: "override"}
		RegisterTestCredentialInjector(t, override)
		got, ok := LookupCredentialInjector(githubCredentialProvider)
		require.True(t, ok)
		assert.Equal(t, override, got)
	})

	restored, ok := LookupCredentialInjector(githubCredentialProvider)
	require.True(t, ok)
	assert.Equal(t, githubCredentialInjector{}, restored)
	assert.Equal(t, before, RegisteredCredentialInjectors())
}

func TestCredentialInjectorRegistry_FailureIsolationAndOrder(t *testing.T) {
	reg := newCredentialInjectorRegistry()

	var callOrder []string
	reg.Register(&stubCredentialInjector{
		provider: "first",
		injectFn: func(_ context.Context, _ *HTTPAgentDispatcher, req *CredentialInjectionRequest) (source.CredentialInjectionResult, error) {
			callOrder = append(callOrder, "first")
			req.ResolvedEnv["FIRST_VAR"] = "ok"
			classifyEnv(&req.EnvClassifications, "FIRST_VAR", api.EnvKindPlain)
			return source.CredentialInjectionResult{OwnProjectToken: "first-own-token"}, nil
		},
	})
	reg.Register(&stubCredentialInjector{
		provider: "failing",
		injectFn: func(_ context.Context, _ *HTTPAgentDispatcher, _ *CredentialInjectionRequest) (source.CredentialInjectionResult, error) {
			callOrder = append(callOrder, "failing")
			// Even if a failing injector returns a non-empty token alongside an error,
			// the runner must discard it.
			return source.CredentialInjectionResult{OwnProjectToken: "secret-should-not-surface"}, errors.New("provider unavailable")
		},
	})
	reg.Register(&stubCredentialInjector{
		provider: "third",
		injectFn: func(_ context.Context, _ *HTTPAgentDispatcher, req *CredentialInjectionRequest) (source.CredentialInjectionResult, error) {
			callOrder = append(callOrder, "third")
			req.ResolvedEnv["THIRD_SECRET"] = "val"
			classifyEnv(&req.EnvClassifications, "THIRD_SECRET", api.EnvKindSecretInjected)
			// Verify an injector can clone/update InlineConfig without mutating
			// Agent.AppliedConfig.InlineConfig.
			var cloned api.ScionConfig
			if req.InlineConfig != nil {
				cloned = *req.InlineConfig
				cloned.MCPServers = maps.Clone(req.InlineConfig.MCPServers)
			}
			if cloned.MCPServers == nil {
				cloned.MCPServers = make(map[string]api.MCPServerConfig)
			}
			cloned.MCPServers["provider-mcp"] = api.MCPServerConfig{URL: "https://mcp.example.test"}
			req.InlineConfig = &cloned
			return source.CredentialInjectionResult{OwnProjectToken: "third-own-token"}, nil
		},
	})

	var logBuf bytes.Buffer
	disp := &HTTPAgentDispatcher{
		log: slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	storedInline := &api.ScionConfig{
		MCPServers: map[string]api.MCPServerConfig{
			"existing": {URL: "https://existing.example.test"},
		},
	}
	req := &CredentialInjectionRequest{
		Agent: &store.Agent{
			ID:        "agent-1",
			ProjectID: "proj-1",
			AppliedConfig: &store.AgentAppliedConfig{
				InlineConfig: storedInline,
			},
		},
		Operation:    "buildCreateRequest",
		ResolvedEnv:  map[string]string{},
		InlineConfig: storedInline,
	}

	res := reg.Run(t.Context(), disp, req)

	assert.Equal(t, []string{"first", "failing", "third"}, callOrder, "all injectors must run in registration order despite middle failure")
	assert.Equal(t, "ok", req.ResolvedEnv["FIRST_VAR"])
	assert.Equal(t, api.EnvKindPlain, req.EnvClassifications["FIRST_VAR"])
	assert.Equal(t, "val", req.ResolvedEnv["THIRD_SECRET"])
	assert.Equal(t, api.EnvKindSecretInjected, req.EnvClassifications["THIRD_SECRET"])

	assert.Equal(t, []string{"first-own-token", "third-own-token"}, res.ProjectBoundTokens(),
		"ProjectBoundTokens must return non-empty own-project tokens in registration order, excluding failed injectors")

	// Verify nil ResolvedEnv and EnvClassifications are initialized by Run.
	nilReq := &CredentialInjectionRequest{
		Agent:     &store.Agent{ID: "agent-nil", ProjectID: "proj-1"},
		Operation: "buildCreateRequest",
	}
	reg.Run(t.Context(), disp, nilReq)
	assert.NotNil(t, nilReq.ResolvedEnv)
	assert.NotNil(t, nilReq.EnvClassifications)
	assert.Equal(t, "ok", nilReq.ResolvedEnv["FIRST_VAR"])

	// InlineConfig on the dispatch request received the new MCP entry, while
	// the stored Agent.AppliedConfig.InlineConfig was never mutated.
	require.NotNil(t, req.InlineConfig)
	assert.Contains(t, req.InlineConfig.MCPServers, "provider-mcp")
	assert.Contains(t, req.InlineConfig.MCPServers, "existing")
	assert.NotContains(t, storedInline.MCPServers, "provider-mcp")

	// Warning logged for failing injector with redacted error class and without
	// leaking raw error text or its discarded token.
	logText := logBuf.String()
	assert.Contains(t, logText, "provider=failing")
	assert.Contains(t, logText, "error_code=unclassified_error")
	assert.NotContains(t, logText, "provider unavailable")
	assert.NotContains(t, logText, "secret-should-not-surface")
}

func TestGitHubCredentialInjector_MatchesDeliverGitHubToken(t *testing.T) {
	installID := int64(4242)
	ownProject := &store.Project{
		ID:                   "proj-own",
		Name:                 "own",
		Slug:                 "own",
		GitHubInstallationID: &installID,
	}
	noInstallProject := &store.Project{
		ID:   "proj-no-install",
		Name: "no-install",
		Slug: "no-install",
	}
	sourceProject := &store.Project{
		ID:                   "proj-source",
		Name:                 "source",
		Slug:                 "source",
		GitHubInstallationID: &installID,
	}

	projects := map[string]*store.Project{
		ownProject.ID:       ownProject,
		noInstallProject.ID: noInstallProject,
		sourceProject.ID:    sourceProject,
	}

	makeStore := func() store.Store {
		return &hubstorefakes.HookStore{
			OnGetProject: func(_ context.Context, id string) (*store.Project, error) {
				p, ok := projects[id]
				if !ok {
					return nil, store.ErrNotFound
				}
				return p, nil
			},
		}
	}

	type testCase struct {
		name         string
		agent        *store.Agent
		env          map[string]string
		classes      map[string]api.EnvKind
		secrets      []ResolvedSecret
		asNeeded     []string
		minter       func() GitHubAppTokenMinter
		operation    string
		wantOwnToken string
		wantEnvKey   string
		wantEnvVal   string
	}

	cases := []testCase{
		{
			name: "shell agent early return",
			agent: &store.Agent{
				ID:            "ag-shell",
				ProjectID:     ownProject.ID,
				HarnessConfig: config.ShellHarnessConfigName,
				AppliedConfig: &store.AgentAppliedConfig{
					HarnessConfig:         config.ShellHarnessConfigName,
					GitHubTokenPreference: DispatchAgentGitHubTokenInstallation,
				},
			},
			env:      map[string]string{"GITHUB_TOKEN": "user-pat", "KEEP": "1"},
			classes:  map[string]api.EnvKind{"GITHUB_TOKEN": api.EnvKindSecretFetchable},
			secrets:  []ResolvedSecret{{Name: "GITHUB_TOKEN", Target: "GITHUB_TOKEN", Type: store.SecretTypeEnvironment, Value: "user-pat"}},
			asNeeded: []string{"GITHUB_TOKEN", "OTHER_KEY"},
			minter: func() GitHubAppTokenMinter {
				return &fakeCredentialMinter{token: "ghs_minted", expiry: "2026-11-30T17:00:00Z"}
			},
			operation:    "buildCreateRequest",
			wantOwnToken: "",
			wantEnvKey:   "GITHUB_TOKEN",
			wantEnvVal:   "user-pat",
		},
		{
			name: "installation-only strips PATs and injects minted token",
			agent: &store.Agent{
				ID:        "ag-inst",
				ProjectID: ownProject.ID,
				AppliedConfig: &store.AgentAppliedConfig{
					GitHubTokenPreference: DispatchAgentGitHubTokenInstallation,
				},
			},
			env: map[string]string{
				"GITHUB_TOKEN":            "ghp_secret_pat",
				"GH_TOKEN":                "ghp_alias",
				"SCION_USER_GITHUB_TOKEN": "true",
				"OTHER_VAR":               "keep",
			},
			classes: map[string]api.EnvKind{
				"GITHUB_TOKEN": api.EnvKindSecretFetchable,
				"GH_TOKEN":     api.EnvKindSecretFetchable,
				"OTHER_VAR":    api.EnvKindPlain,
			},
			secrets: []ResolvedSecret{
				{Name: "GITHUB_TOKEN", Target: "GITHUB_TOKEN", Type: store.SecretTypeEnvironment, Value: "ghp_secret_pat"},
				{Name: "gh-hosts", Target: "~/.config/gh/hosts.yml", Type: store.SecretTypeFile, Value: "oauth_token: pat"},
				{Name: "OTHER_SECRET", Target: "OTHER_SECRET", Type: store.SecretTypeEnvironment, Value: "keep-secret"},
			},
			asNeeded: []string{"GITHUB_TOKEN", "GH_TOKEN", "OTHER_NEEDED"},
			minter: func() GitHubAppTokenMinter {
				return &fakeCredentialMinter{token: "ghs_install_tok", expiry: "2026-11-30T17:00:00Z"}
			},
			operation:    "buildCreateRequest",
			wantOwnToken: "ghs_install_tok",
			wantEnvKey:   "GITHUB_TOKEN",
			wantEnvVal:   "ghs_install_tok",
		},
		{
			name: "installation-only with mint failure still strips PATs and returns empty token",
			agent: &store.Agent{
				ID:        "ag-inst-fail",
				ProjectID: ownProject.ID,
				AppliedConfig: &store.AgentAppliedConfig{
					GitHubTokenPreference: DispatchAgentGitHubTokenInstallation,
				},
			},
			env:      map[string]string{"GITHUB_TOKEN": "ghp_secret_pat", "OTHER_VAR": "keep"},
			classes:  map[string]api.EnvKind{"GITHUB_TOKEN": api.EnvKindSecretFetchable},
			secrets:  []ResolvedSecret{{Name: "GITHUB_TOKEN", Target: "GITHUB_TOKEN", Type: store.SecretTypeEnvironment, Value: "ghp_secret_pat"}},
			asNeeded: []string{"GITHUB_TOKEN", "OTHER_NEEDED"},
			minter: func() GitHubAppTokenMinter {
				return &fakeCredentialMinter{mintErr: errors.New("github 502")}
			},
			operation:    "DispatchAgentStart",
			wantOwnToken: "",
			wantEnvKey:   "OTHER_VAR",
			wantEnvVal:   "keep",
		},
		{
			name: "user-preferred path preserves user GITHUB_TOKEN and stamps flags",
			agent: &store.Agent{
				ID:        "ag-user-pref",
				ProjectID: ownProject.ID,
			},
			env:     map[string]string{"GITHUB_TOKEN": "ghp_user_token"},
			classes: map[string]api.EnvKind{"GITHUB_TOKEN": api.EnvKindSecretFetchable},
			minter: func() GitHubAppTokenMinter {
				return &fakeCredentialMinter{token: "ghs_should_not_mint", expiry: "2026-11-30T17:00:00Z"}
			},
			operation:    "DispatchAgentRestart",
			wantOwnToken: "",
			wantEnvKey:   "SCION_USER_GITHUB_TOKEN",
			wantEnvVal:   "true",
		},
		{
			name: "default path mints token for own project",
			agent: &store.Agent{
				ID:        "ag-default",
				ProjectID: ownProject.ID,
			},
			env: map[string]string{"KEEP": "1"},
			minter: func() GitHubAppTokenMinter {
				return &fakeCredentialMinter{token: "ghs_default_tok", expiry: "2026-11-30T17:00:00Z"}
			},
			operation:    "buildCreateRequest",
			wantOwnToken: "ghs_default_tok",
			wantEnvKey:   "GITHUB_TOKEN",
			wantEnvVal:   "ghs_default_tok",
		},
		{
			name: "cross-project token source mints env but omits OwnProjectToken",
			agent: &store.Agent{
				ID:        "ag-cross",
				ProjectID: noInstallProject.ID,
				Labels: map[string]string{
					githubTokenSourceProjectLabel: sourceProject.ID,
				},
			},
			env: map[string]string{},
			minter: func() GitHubAppTokenMinter {
				return &fakeCredentialMinter{token: "ghs_cross_tok", expiry: "2026-11-30T17:00:00Z", allowSource: true}
			},
			operation:    "DispatchAgentStart",
			wantOwnToken: "",
			wantEnvKey:   "GITHUB_TOKEN",
			wantEnvVal:   "ghs_cross_tok",
		},
		{
			name: "mint failure on default path does not fail or stamp env",
			agent: &store.Agent{
				ID:        "ag-mint-fail",
				ProjectID: ownProject.ID,
			},
			env: map[string]string{"KEEP": "1"},
			minter: func() GitHubAppTokenMinter {
				return &fakeCredentialMinter{mintErr: errors.New("upstream timeout")}
			},
			operation:    "DispatchAgentStart",
			wantOwnToken: "",
			wantEnvKey:   "KEEP",
			wantEnvVal:   "1",
		},
		{
			name: "nil minter leaves default env untouched",
			agent: &store.Agent{
				ID:        "ag-nil-minter",
				ProjectID: ownProject.ID,
			},
			env:          map[string]string{"KEEP": "1"},
			minter:       func() GitHubAppTokenMinter { return nil },
			operation:    "buildCreateRequest",
			wantOwnToken: "",
			wantEnvKey:   "KEEP",
			wantEnvVal:   "1",
		},
		{
			name: "nil minter with installation-only still strips PATs",
			agent: &store.Agent{
				ID:        "ag-nil-minter-inst",
				ProjectID: ownProject.ID,
				AppliedConfig: &store.AgentAppliedConfig{
					GitHubTokenPreference: DispatchAgentGitHubTokenInstallation,
				},
			},
			env:          map[string]string{"GITHUB_TOKEN": "ghp_pat", "KEEP": "1"},
			secrets:      []ResolvedSecret{{Name: "GITHUB_TOKEN", Target: "GITHUB_TOKEN", Type: store.SecretTypeEnvironment, Value: "ghp_pat"}},
			asNeeded:     []string{"GITHUB_TOKEN", "KEEP_NEEDED"},
			minter:       func() GitHubAppTokenMinter { return nil },
			operation:    "buildCreateRequest",
			wantOwnToken: "",
			wantEnvKey:   "KEEP",
			wantEnvVal:   "1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()

			noTimeOpts := &slog.HandlerOptions{
				Level: slog.LevelDebug,
				ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
					if a.Key == slog.TimeKey {
						return slog.Attr{}
					}
					return a
				},
			}

			// Baseline: direct deliverGitHubToken call.
			var directLog bytes.Buffer
			directDisp := NewHTTPAgentDispatcherWithClient(makeStore(), nil, true,
				slog.New(slog.NewTextHandler(&directLog, noTimeOpts)))
			directMinter := tc.minter()
			if directMinter != nil {
				directDisp.SetGitHubAppMinter(directMinter)
			}
			directEnv := maps.Clone(tc.env)
			directClasses := maps.Clone(tc.classes)
			directSecrets := slices.Clone(tc.secrets)
			directAsNeeded := slices.Clone(tc.asNeeded)
			gotDirectSecrets, gotDirectAsNeeded, gotDirectToken := directDisp.deliverGitHubToken(
				ctx, tc.agent, directEnv, &directClasses, directSecrets, directAsNeeded, tc.operation,
			)

			// Under test: default CredentialInjector registry via runCredentialInjectors.
			var injLog bytes.Buffer
			injDisp := NewHTTPAgentDispatcherWithClient(makeStore(), nil, true,
				slog.New(slog.NewTextHandler(&injLog, noTimeOpts)))
			injMinter := tc.minter()
			if injMinter != nil {
				injDisp.SetGitHubAppMinter(injMinter)
			}
			injReq := CredentialInjectionRequest{
				Agent:                 tc.agent,
				Operation:             tc.operation,
				ResolvedEnv:           maps.Clone(tc.env),
				EnvClassifications:    maps.Clone(tc.classes),
				ResolvedSecrets:       slices.Clone(tc.secrets),
				AvailableAsNeededKeys: slices.Clone(tc.asNeeded),
			}
			injRes := injDisp.runCredentialInjectors(ctx, &injReq)

			// Assert exact parity between deliverGitHubToken and CredentialInjector.
			// Run initializes nil maps before invoking injectors, so treat nil and
			// empty maps as equivalent when no entries were written.
			if len(directEnv) == 0 {
				testutil.AssertEnvMapEmpty(t, injReq.ResolvedEnv, "ResolvedEnv mismatch")
			} else {
				testutil.AssertEnvMapEqual(t, directEnv, injReq.ResolvedEnv, "ResolvedEnv mismatch")
			}
			if len(directClasses) == 0 {
				assert.Empty(t, injReq.EnvClassifications, "EnvClassifications mismatch")
			} else {
				assert.Equal(t, directClasses, injReq.EnvClassifications, "EnvClassifications mismatch")
			}
			assert.Equal(t, gotDirectSecrets, injReq.ResolvedSecrets, "ResolvedSecrets mismatch")
			assert.Equal(t, gotDirectAsNeeded, injReq.AvailableAsNeededKeys, "AvailableAsNeededKeys mismatch")
			if gotDirectToken == "" {
				assert.Empty(t, injRes.ProjectBoundTokens(), "ProjectBoundTokens mismatch")
			} else {
				assert.Equal(t, []string{gotDirectToken}, injRes.ProjectBoundTokens(), "ProjectBoundTokens mismatch")
			}
			assert.Equal(t, directLog.String(), injLog.String(), "log output mismatch")

			// Spot-check expected outcome for the scenario.
			if tc.wantOwnToken == "" {
				assert.Empty(t, injRes.ProjectBoundTokens())
			} else {
				assert.Equal(t, []string{tc.wantOwnToken}, injRes.ProjectBoundTokens())
			}
			assert.Equal(t, tc.wantEnvVal, injReq.ResolvedEnv[tc.wantEnvKey])
		})
	}
}
