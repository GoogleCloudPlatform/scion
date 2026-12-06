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

//go:build !no_sqlite

package cmd

import (
	"context"
	"errors"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newBootEnvCleanupHub(t *testing.T, s store.Store, withSecretBackend bool) *hub.Server {
	t.Helper()
	srv, err := hub.New(hub.DefaultServerConfig(), s)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = srv.CloseAuditWriter(context.Background())
	})
	if withSecretBackend {
		srv.SetSecretBackend(secret.NewLocalBackend(s, "test-hub-id", "test-signing-key-32-bytes-long!!"))
	} else {
		srv.SetSecretBackend(nil)
	}
	return srv
}

func TestBootAppliedConfigEnvCleanup_WritesMarkerAdoptsTZLogsKeysAndSkipsNextBoot(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	srv := newBootEnvCleanupHub(t, s, true)

	proj := &store.Project{ID: uuid.NewString(), Name: "p-env-clean", Slug: "p-" + uuid.NewString()[:8]}
	require.NoError(t, s.CreateProject(ctx, proj))
	user := &store.User{
		ID:          uuid.NewString(),
		Email:       "env-clean@test.com",
		DisplayName: "Env Clean",
		Role:        "member",
		Status:      store.UserStatusActive,
	}
	require.NoError(t, s.CreateUser(ctx, user))

	// Register a project-scope secret so it is stripped from both Env and InlineConfig.Env.
	_, _, err := srv.GetSecretBackend().Set(ctx, &secret.SetSecretInput{
		Name:    "PROJECT_API_KEY",
		Value:   "super-secret-api-value-do-not-log",
		Scope:   secret.ScopeProject,
		ScopeID: proj.ID,
	})
	require.NoError(t, err)

	// Plain env var that should be preserved in AppliedConfig.Env.
	require.NoError(t, s.CreateEnvVar(ctx, &store.EnvVar{
		ID:      uuid.NewString(),
		Key:     "KEEP_PLAIN",
		Value:   "plain-ok",
		Scope:   store.ScopeProject,
		ScopeID: proj.ID,
	}))

	agent := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "agent-1",
		Name:      "Agent 1",
		ProjectID: proj.ID,
		OwnerID:   user.ID,
		AppliedConfig: &store.AgentAppliedConfig{
			Env: map[string]string{
				"TZ":              "Asia/Kathmandu",
				"GITHUB_TOKEN":    "ghp_secret_token_never_log",
				"PROJECT_API_KEY": "super-secret-api-value-do-not-log",
				"STALE_RESIDUE":   "stale-residue-value-never-log",
				"KEEP_PLAIN":      "plain-ok",
			},
			InlineConfig: &api.ScionConfig{
				Env: map[string]string{
					"PROJECT_API_KEY": "super-secret-api-value-do-not-log",
					"EXPLICIT_OK":     "keep-me",
				},
			},
		},
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	// Also create a terminal reincarnation record with a leaked secret in previous snapshot.
	reinc := &store.AgentReincarnation{
		ID:      uuid.NewString(),
		AgentID: agent.ID,
		State:   store.AgentReincarnationStateCompleted,
		PreviousAppliedConfig: &store.AgentAppliedConfig{
			Env: map[string]string{
				"GITHUB_TOKEN": "ghp_reinc_secret_never_log",
			},
		},
	}
	require.NoError(t, s.CreateAgentReincarnation(ctx, reinc))

	buf, restore := captureSlog(t)
	defer restore()

	runAppliedConfigEnvCleanup(ctx, s, srv)

	out := buf.String()
	assert.Contains(t, out, "Applied config env cleanup: normalized agent config")
	assert.Contains(t, out, "Applied config env cleanup: normalized reincarnation snapshot")
	assert.Contains(t, out, "Applied config env cleanup: pass completed")
	assert.Contains(t, out, "GITHUB_TOKEN")
	assert.Contains(t, out, "PROJECT_API_KEY")
	assert.Contains(t, out, "STALE_RESIDUE")
	assert.Contains(t, out, "tz_adopted=true")
	// Secret, env, and TZ values must never appear in logs.
	assert.NotContains(t, out, "ghp_secret_token_never_log")
	assert.NotContains(t, out, "super-secret-api-value-do-not-log")
	assert.NotContains(t, out, "stale-residue-value-never-log")
	assert.NotContains(t, out, "ghp_reinc_secret_never_log")
	assert.NotContains(t, out, "Asia/Kathmandu")

	// Marker must be written.
	done, err := IsMigrationComplete(ctx, s, MigrationAppliedConfigEnvCleanup)
	require.NoError(t, err)
	assert.True(t, done)

	// Verify agent state: legacy TZ adopted as pin, leaked keys stripped, plain key kept.
	got, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	require.NotNil(t, got.AppliedConfig)
	assert.Equal(t, "Asia/Kathmandu", got.AppliedConfig.ExplicitTimezone)
	assert.True(t, got.AppliedConfig.ExplicitTimezoneLegacy)
	assert.NotContains(t, got.AppliedConfig.Env, "TZ")
	assert.NotContains(t, got.AppliedConfig.Env, "GITHUB_TOKEN")
	assert.NotContains(t, got.AppliedConfig.Env, "PROJECT_API_KEY")
	assert.NotContains(t, got.AppliedConfig.Env, "STALE_RESIDUE")
	assert.Equal(t, "plain-ok", got.AppliedConfig.Env["KEEP_PLAIN"])
	assert.NotContains(t, got.AppliedConfig.InlineConfig.Env, "PROJECT_API_KEY")
	assert.Equal(t, "keep-me", got.AppliedConfig.InlineConfig.Env["EXPLICIT_OK"])

	// Verify reincarnation snapshot stripped.
	gotReinc, err := s.GetAgentReincarnation(ctx, reinc.ID)
	require.NoError(t, err)
	assert.NotContains(t, gotReinc.PreviousAppliedConfig.Env, "GITHUB_TOKEN")

	// Second boot must skip due to completion marker (idempotency & marker check).
	lateAgent := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "agent-late",
		Name:      "Agent Late",
		ProjectID: proj.ID,
		AppliedConfig: &store.AgentAppliedConfig{
			Env: map[string]string{"GITHUB_TOKEN": "should-not-be-touched-when-marker-set"},
		},
	}
	require.NoError(t, s.CreateAgent(ctx, lateAgent))

	runAppliedConfigEnvCleanup(ctx, s, srv)

	gotLate, err := s.GetAgent(ctx, lateAgent.ID)
	require.NoError(t, err)
	assert.Equal(t, "should-not-be-touched-when-marker-set", gotLate.AppliedConfig.Env["GITHUB_TOKEN"],
		"completion marker must prevent rerun on subsequent boot")
}

func TestBootAppliedConfigEnvCleanup_IdempotentWithoutMarker(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	srv := newBootEnvCleanupHub(t, s, true)

	proj := &store.Project{ID: uuid.NewString(), Name: "p-idemp", Slug: "p-" + uuid.NewString()[:8]}
	require.NoError(t, s.CreateProject(ctx, proj))
	agent := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "agent-idemp",
		Name:      "Agent Idemp",
		ProjectID: proj.ID,
		AppliedConfig: &store.AgentAppliedConfig{
			Env: map[string]string{
				"TZ":           "Europe/Paris",
				"GITHUB_TOKEN": "ghp_tok",
			},
		},
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	res1, err := hub.RunAppliedConfigEnvCleanup(ctx, s, srv.GetSecretBackend())
	require.NoError(t, err)
	assert.Equal(t, 1, res1.AgentsUpdated)
	assert.Equal(t, 1, res1.AgentsTZAdopted)
	assert.Equal(t, 1, res1.KeysStripped)

	afterFirst, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)

	res2, err := hub.RunAppliedConfigEnvCleanup(ctx, s, srv.GetSecretBackend())
	require.NoError(t, err)
	assert.Equal(t, 0, res2.AgentsUpdated)
	assert.Equal(t, 0, res2.AgentsTZAdopted)
	assert.Equal(t, 0, res2.KeysStripped)

	afterSecond, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, afterFirst.StateVersion, afterSecond.StateVersion, "second pass must be a no-op")
}

func TestBootAppliedConfigEnvCleanup_NilSecretBackendSkipsAndWithholdsMarker(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	srv := newBootEnvCleanupHub(t, s, false)

	proj := &store.Project{ID: uuid.NewString(), Name: "p-nilsb", Slug: "p-" + uuid.NewString()[:8]}
	require.NoError(t, s.CreateProject(ctx, proj))
	agent := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "agent-nilsb",
		Name:      "Agent NilSB",
		ProjectID: proj.ID,
		AppliedConfig: &store.AgentAppliedConfig{
			Env: map[string]string{"GITHUB_TOKEN": "ghp_tok"},
		},
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	buf, restore := captureSlog(t)
	defer restore()

	runAppliedConfigEnvCleanup(ctx, s, srv)

	assert.Contains(t, buf.String(), "secret backend not initialized; skipping and will retry next boot")

	done, err := IsMigrationComplete(ctx, s, MigrationAppliedConfigEnvCleanup)
	require.NoError(t, err)
	assert.False(t, done, "marker must be withheld when SecretBackend is nil")

	// Agent must not have been partially modified.
	got, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Contains(t, got.AppliedConfig.Env, "GITHUB_TOKEN")
}

type failAgentUpdateStore struct {
	store.Store
}

func (f *failAgentUpdateStore) UpdateAgentAppliedConfigMaintenance(ctx context.Context, id string, expectedVersion int64, appliedConfig *store.AgentAppliedConfig) (int64, error) {
	return 0, errors.New("injected agent update failure")
}

func TestBootAppliedConfigEnvCleanup_AgentFailureWithholdsMarker(t *testing.T) {
	ctx := context.Background()
	base := newTestStore(t)
	srv := newBootEnvCleanupHub(t, base, true)

	proj := &store.Project{ID: uuid.NewString(), Name: "p-agfail", Slug: "p-" + uuid.NewString()[:8]}
	require.NoError(t, base.CreateProject(ctx, proj))
	agent := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "agent-fail",
		Name:      "Agent Fail",
		ProjectID: proj.ID,
		AppliedConfig: &store.AgentAppliedConfig{
			Env: map[string]string{"GITHUB_TOKEN": "ghp_tok"},
		},
	}
	require.NoError(t, base.CreateAgent(ctx, agent))

	buf, restore := captureSlog(t)
	defer restore()

	runAppliedConfigEnvCleanup(ctx, &failAgentUpdateStore{Store: base}, srv)

	assert.Contains(t, buf.String(), "marker not written, will retry next boot")
	done, err := IsMigrationComplete(ctx, base, MigrationAppliedConfigEnvCleanup)
	require.NoError(t, err)
	assert.False(t, done, "AgentsFailed > 0 must withhold completion marker")
}

type failReincarnationUpdateStore struct {
	store.Store
	conflict bool
}

func (f *failReincarnationUpdateStore) UpdateAgentReincarnationSnapshots(ctx context.Context, rec *store.AgentReincarnation, expectedState string) (bool, error) {
	if f.conflict {
		return false, nil
	}
	return false, errors.New("injected reincarnation update failure")
}

func TestBootAppliedConfigEnvCleanup_ReincarnationIssuesWithholdMarker(t *testing.T) {
	cases := []struct {
		name  string
		state string
		wrap  func(store.Store) store.Store
	}{
		{
			name:  "non-terminal reincarnation",
			state: store.AgentReincarnationStateStopping,
			wrap:  func(s store.Store) store.Store { return s },
		},
		{
			name:  "reincarnation update error",
			state: store.AgentReincarnationStateCompleted,
			wrap:  func(s store.Store) store.Store { return &failReincarnationUpdateStore{Store: s} },
		},
		{
			name:  "reincarnation CAS conflict",
			state: store.AgentReincarnationStateCompleted,
			wrap:  func(s store.Store) store.Store { return &failReincarnationUpdateStore{Store: s, conflict: true} },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			base := newTestStore(t)
			srv := newBootEnvCleanupHub(t, base, true)

			proj := &store.Project{ID: uuid.NewString(), Name: "p-reinc", Slug: "p-" + uuid.NewString()[:8]}
			require.NoError(t, base.CreateProject(ctx, proj))
			agent := &store.Agent{
				ID:        uuid.NewString(),
				Slug:      "agent-reinc",
				Name:      "Agent Reinc",
				ProjectID: proj.ID,
			}
			require.NoError(t, base.CreateAgent(ctx, agent))
			reinc := &store.AgentReincarnation{
				ID:      uuid.NewString(),
				AgentID: agent.ID,
				State:   tc.state,
				PreviousAppliedConfig: &store.AgentAppliedConfig{
					Env: map[string]string{"GITHUB_TOKEN": "ghp_tok"},
				},
			}
			require.NoError(t, base.CreateAgentReincarnation(ctx, reinc))

			buf, restore := captureSlog(t)
			defer restore()

			runAppliedConfigEnvCleanup(ctx, tc.wrap(base), srv)

			assert.Contains(t, buf.String(), "marker not written, will retry next boot")
			done, err := IsMigrationComplete(ctx, base, MigrationAppliedConfigEnvCleanup)
			require.NoError(t, err)
			assert.False(t, done, "%s must withhold completion marker", tc.name)
		})
	}
}

type contendedAdvisoryLockStore struct {
	store.Store
	seenKey store.AdvisoryLockKey
}

var _ store.AdvisoryLocker = (*contendedAdvisoryLockStore)(nil)

func (c *contendedAdvisoryLockStore) TryAdvisoryLock(_ context.Context, key store.AdvisoryLockKey) (bool, func() error, error) {
	c.seenKey = key
	return false, func() error { return nil }, nil
}

func (c *contendedAdvisoryLockStore) TryAdvisoryLockObject(_ context.Context, _ store.AdvisoryLockKey, _ int32) (bool, func() error, error) {
	return false, func() error { return nil }, nil
}

func TestBootAppliedConfigEnvCleanup_AdvisoryLockContentionSkipsCleanly(t *testing.T) {
	ctx := context.Background()
	base := newTestStore(t)
	srv := newBootEnvCleanupHub(t, base, true)

	proj := &store.Project{ID: uuid.NewString(), Name: "p-lock", Slug: "p-" + uuid.NewString()[:8]}
	require.NoError(t, base.CreateProject(ctx, proj))
	agent := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "agent-lock",
		Name:      "Agent Lock",
		ProjectID: proj.ID,
		AppliedConfig: &store.AgentAppliedConfig{
			Env: map[string]string{"GITHUB_TOKEN": "ghp_tok"},
		},
	}
	require.NoError(t, base.CreateAgent(ctx, agent))

	wrapped := &contendedAdvisoryLockStore{Store: base}
	buf, restore := captureSlog(t)
	defer restore()

	runAppliedConfigEnvCleanup(ctx, wrapped, srv)

	assert.Equal(t, store.LockDataMigrations, wrapped.seenKey, "must reuse store.LockDataMigrations")
	assert.Contains(t, buf.String(), "Advisory lock held by another replica, skipping")

	done, err := IsMigrationComplete(ctx, base, MigrationAppliedConfigEnvCleanup)
	require.NoError(t, err)
	assert.False(t, done, "contended replica must not write completion marker")

	got, err := base.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	assert.Contains(t, got.AppliedConfig.Env, "GITHUB_TOKEN", "contended replica must not run sweep")
}
