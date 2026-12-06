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

package hub

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cleanupSnapshotFixture is one fully populated config snapshot: every env
// map the cleanup inspects carries GITHUB_TOKEN, a key named after a live
// user-scope secret, and a plain key the rules must keep. Env additionally
// carries a key with no resolvable plain source (UNSOURCED_VAR), which the
// AppliedConfig.Env rule strips and the narrow rule keeps.
func cleanupSnapshotFixture() *store.AgentAppliedConfig {
	return &store.AgentAppliedConfig{
		Image: "example/image:1",
		Env: map[string]string{
			"GITHUB_TOKEN":  "value-must-not-appear-in-log-1",
			"USER_SECRET":   "value-must-not-appear-in-log-2",
			"HUB_SECRET":    "value-must-not-appear-in-log-3",
			"INLINE_PLAIN":  "inline-plain-value",
			"UNSOURCED_VAR": "value-must-not-appear-in-log-4",
		},
		InlineConfig: &api.ScionConfig{
			Env: map[string]string{
				"GITHUB_TOKEN": "value-must-not-appear-in-log-5",
				"USER_SECRET":  "value-must-not-appear-in-log-6",
				"INLINE_PLAIN": "inline-plain-value",
			},
		},
		CreateInputs: &store.AgentCreateInputs{
			InlineConfig: &api.ScionConfig{
				Env: map[string]string{
					"GITHUB_TOKEN": "value-must-not-appear-in-log-7",
					"USER_SECRET":  "value-must-not-appear-in-log-8",
					"INLINE_PLAIN": "inline-plain-value",
				},
			},
		},
	}
}

type reincarnationCleanupFixture struct {
	store   store.Store
	backend *cleanupTestSecretBackend
	agent   *store.Agent
}

// newReincarnationCleanupFixture creates a project and an agent (with no env
// of its own) whose owner scope holds USER_SECRET; the hub scope holds
// HUB_SECRET.
func newReincarnationCleanupFixture(t *testing.T, name string) *reincarnationCleanupFixture {
	t.Helper()
	ctx := context.Background()
	s := createTestStore(t)
	project := &store.Project{ID: tid(name + "-project"), Name: name + " project", Slug: name + "-project"}
	require.NoError(t, s.CreateProject(ctx, project))
	ownerID := tid(name + "-owner")
	agent := &store.Agent{
		ID: tid(name + "-agent"), Slug: name + "-agent", Name: name + " agent",
		ProjectID: project.ID, OwnerID: ownerID,
		AppliedConfig: &store.AgentAppliedConfig{Image: "example/image:2"},
	}
	require.NoError(t, s.CreateAgent(ctx, agent))
	backend := &cleanupTestSecretBackend{byScope: map[string][]secret.SecretMeta{
		"user/" + ownerID: {{Name: "USER_SECRET", SecretType: store.SecretTypeEnvironment}},
		"hub/test-hub":    {{Name: "HUB_SECRET", SecretType: store.SecretTypeEnvironment}},
	}}
	return &reincarnationCleanupFixture{store: s, backend: backend, agent: agent}
}

func (f *reincarnationCleanupFixture) createRecord(t *testing.T, id, agentID, state string) {
	t.Helper()
	rec := &store.AgentReincarnation{
		ID: id, AgentID: agentID, FromGeneration: 1, ToGeneration: 2,
		RequestedAt: time.Now(), State: state,
		PreviousAppliedConfig: cleanupSnapshotFixture(),
		NewAppliedConfig:      cleanupSnapshotFixture(),
	}
	require.NoError(t, f.store.CreateAgentReincarnation(context.Background(), rec))
}

func (f *reincarnationCleanupFixture) run(t *testing.T, params map[string]string) string {
	t.Helper()
	exec := &AppliedConfigEnvCleanupExecutor{Store: f.store, SecretBackend: f.backend}
	var logBuf bytes.Buffer
	require.NoError(t, exec.Run(context.Background(), &logBuf, params))
	assert.NotContains(t, logBuf.String(), "value-must-not-appear-in-log", "the cleanup log must carry key names only")
	return logBuf.String()
}

func (f *reincarnationCleanupFixture) get(t *testing.T, id string) *store.AgentReincarnation {
	t.Helper()
	rec, err := f.store.GetAgentReincarnation(context.Background(), id)
	require.NoError(t, err)
	return rec
}

func assertEnvKeys(t *testing.T, env map[string]string, want []string, field string) {
	t.Helper()
	got := make([]string, 0, len(env))
	for k := range env {
		got = append(got, k)
	}
	assert.ElementsMatch(t, want, got, field)
}

// TestAppliedConfigEnvCleanupStripsReincarnationSnapshots covers a terminal
// record of a live agent: each snapshot's Env gets the AppliedConfig.Env rule
// against the agent's scopes (GITHUB_TOKEN, both secret names and the
// unsourced key go; INLINE_PLAIN stays because the snapshot's own
// InlineConfig resolves it), and each InlineConfig.Env and
// CreateInputs.InlineConfig.Env gets the narrow rule.
func TestAppliedConfigEnvCleanupStripsReincarnationSnapshots(t *testing.T) {
	for _, state := range []string{store.AgentReincarnationStateCompleted, store.AgentReincarnationStateFailed} {
		t.Run(state, func(t *testing.T) {
			f := newReincarnationCleanupFixture(t, "reinc-strip-"+state)
			id := tid("reinc-strip-record-" + state)
			f.createRecord(t, id, f.agent.ID, state)

			log := f.run(t, nil)

			rec := f.get(t, id)
			for name, cfg := range map[string]*store.AgentAppliedConfig{"previous": rec.PreviousAppliedConfig, "new": rec.NewAppliedConfig} {
				require.NotNil(t, cfg, name)
				assertEnvKeys(t, cfg.Env, []string{"INLINE_PLAIN"}, name+".env")
				assertEnvKeys(t, cfg.InlineConfig.Env, []string{"INLINE_PLAIN"}, name+".inlineConfig.env")
				assertEnvKeys(t, cfg.CreateInputs.InlineConfig.Env, []string{"INLINE_PLAIN"}, name+".createInputs.inlineConfig.env")
				assert.Equal(t, "inline-plain-value", cfg.Env["INLINE_PLAIN"], name)
				assert.Equal(t, "example/image:1", cfg.Image, name+": non-env fields are untouched")

				for _, field := range []string{"env key=UNSOURCED_VAR", "env key=GITHUB_TOKEN", "inlineConfig.env key=USER_SECRET", "createInputs.inlineConfig.env key=USER_SECRET"} {
					assert.Contains(t, log, "STRIP reincarnation="+id+" agent="+f.agent.ID+" field=reincarnation."+name+"."+field)
				}
			}
			assert.Equal(t, state, rec.State, "state is untouched")
			assert.Contains(t, log, "Scanned 1 reincarnation record(s); normalized 1 (16 field(s)); skipped 0 non-terminal record(s).")
		})
	}
}

// failingSnapshotStore rejects the snapshot update for one record ID and
// passes every other call through.
type failingSnapshotStore struct {
	store.Store
	failID string
}

func (s *failingSnapshotStore) UpdateAgentReincarnationSnapshots(ctx context.Context, r *store.AgentReincarnation, expectState string) (bool, error) {
	if r.ID == s.failID {
		return false, errors.New("update rejected")
	}
	return s.Store.UpdateAgentReincarnationSnapshots(ctx, r, expectState)
}

// TestAppliedConfigEnvCleanupContinuesPastFailedReincarnationUpdate checks
// that a record whose update fails is reported and skipped, the records
// after it are still cleaned, and the summary line is still printed.
func TestAppliedConfigEnvCleanupContinuesPastFailedReincarnationUpdate(t *testing.T) {
	f := newReincarnationCleanupFixture(t, "reinc-fail")
	idA, idB := tid("reinc-fail-record-a"), tid("reinc-fail-record-b")
	f.createRecord(t, idA, f.agent.ID, store.AgentReincarnationStateCompleted)
	f.createRecord(t, idB, f.agent.ID, store.AgentReincarnationStateCompleted)
	// Fail the record the scan reaches first (records are paged by ID).
	failID, okID := idA, idB
	if idB < idA {
		failID, okID = idB, idA
	}

	exec := &AppliedConfigEnvCleanupExecutor{Store: &failingSnapshotStore{Store: f.store, failID: failID}, SecretBackend: f.backend}
	var logBuf bytes.Buffer
	require.NoError(t, exec.Run(context.Background(), &logBuf, nil))
	log := logBuf.String()
	assert.NotContains(t, log, "value-must-not-appear-in-log", "the cleanup log must carry key names only")

	assert.Contains(t, log, "WARN reincarnation="+failID+" - failed to update: update rejected")
	assert.Contains(t, log, "Scanned 2 reincarnation record(s);")

	failed := f.get(t, failID)
	testutil.AssertEnvMapContainsKey(t, failed.PreviousAppliedConfig.Env, "GITHUB_TOKEN", "the failed record is left as it was")
	cleaned := f.get(t, okID)
	for name, cfg := range map[string]*store.AgentAppliedConfig{"previous": cleaned.PreviousAppliedConfig, "new": cleaned.NewAppliedConfig} {
		assertEnvKeys(t, cfg.Env, []string{"INLINE_PLAIN"}, name+".env")
	}
}

// TestAppliedConfigEnvCleanupReincarnationOfDeletedAgent covers a record
// whose agent row is gone: there are no agent scopes, so Env falls back to
// the narrow rule against the hub scope. GITHUB_TOKEN and the hub secret
// name go; the unsourced key and the name of the former owner's secret stay.
func TestAppliedConfigEnvCleanupReincarnationOfDeletedAgent(t *testing.T) {
	f := newReincarnationCleanupFixture(t, "reinc-gone")
	id := tid("reinc-gone-record")
	f.createRecord(t, id, tid("reinc-gone-missing-agent"), store.AgentReincarnationStateCompleted)

	f.run(t, nil)

	rec := f.get(t, id)
	for name, cfg := range map[string]*store.AgentAppliedConfig{"previous": rec.PreviousAppliedConfig, "new": rec.NewAppliedConfig} {
		assertEnvKeys(t, cfg.Env, []string{"USER_SECRET", "INLINE_PLAIN", "UNSOURCED_VAR"}, name+".env")
		assertEnvKeys(t, cfg.InlineConfig.Env, []string{"USER_SECRET", "INLINE_PLAIN"}, name+".inlineConfig.env")
		assertEnvKeys(t, cfg.CreateInputs.InlineConfig.Env, []string{"USER_SECRET", "INLINE_PLAIN"}, name+".createInputs.inlineConfig.env")
	}
}

// TestAppliedConfigEnvCleanupSkipsNonTerminalReincarnations checks that a
// record a running reincarnation still owns is left alone and counted.
func TestAppliedConfigEnvCleanupSkipsNonTerminalReincarnations(t *testing.T) {
	f := newReincarnationCleanupFixture(t, "reinc-live")
	id := tid("reinc-live-record")
	f.createRecord(t, id, f.agent.ID, store.AgentReincarnationStateProvisioning)

	log := f.run(t, nil)

	rec := f.get(t, id)
	testutil.AssertEnvMapEqual(t, cleanupSnapshotFixture().Env, rec.PreviousAppliedConfig.Env)
	testutil.AssertEnvMapEqual(t, cleanupSnapshotFixture().CreateInputs.InlineConfig.Env, rec.NewAppliedConfig.CreateInputs.InlineConfig.Env)
	assert.Contains(t, log, "skipped 1 non-terminal reincarnation record(s)")
	assert.NotContains(t, log, "reincarnation="+id)
}

// TestAppliedConfigEnvCleanupReincarnationDryRun checks that a dry run
// reports each key in the same form as a real run and writes nothing.
func TestAppliedConfigEnvCleanupReincarnationDryRun(t *testing.T) {
	f := newReincarnationCleanupFixture(t, "reinc-dry")
	id := tid("reinc-dry-record")
	f.createRecord(t, id, f.agent.ID, store.AgentReincarnationStateCompleted)
	before := f.get(t, id)

	log := f.run(t, map[string]string{"dryRun": "true"})

	assert.Contains(t, log, "WOULD STRIP reincarnation="+id+" agent="+f.agent.ID+" field=reincarnation.previous.env key=GITHUB_TOKEN")
	assert.Contains(t, log, "WOULD STRIP reincarnation="+id+" agent="+f.agent.ID+" field=reincarnation.new.createInputs.inlineConfig.env key=USER_SECRET")
	after := f.get(t, id)
	assertCleanupAppliedConfigEqualRedacted(t, before.PreviousAppliedConfig, after.PreviousAppliedConfig)
	assertCleanupAppliedConfigEqualRedacted(t, before.NewAppliedConfig, after.NewAppliedConfig)
	assert.Equal(t, before.UpdatedAt, after.UpdatedAt)
}

// TestAppliedConfigEnvCleanupReincarnationIsIdempotent checks that a second
// run over already-cleaned records finds nothing to do.
func TestAppliedConfigEnvCleanupReincarnationIsIdempotent(t *testing.T) {
	f := newReincarnationCleanupFixture(t, "reinc-idem")
	id := tid("reinc-idem-record")
	f.createRecord(t, id, f.agent.ID, store.AgentReincarnationStateCompleted)

	f.run(t, nil)
	first := f.get(t, id)
	log := f.run(t, nil)
	second := f.get(t, id)

	assert.Contains(t, log, "Scanned 1 reincarnation record(s); normalized 0 (0 field(s)); skipped 0 non-terminal record(s).")
	assert.NotContains(t, log, "STRIP")
	assertCleanupAppliedConfigEqualRedacted(t, first.PreviousAppliedConfig, second.PreviousAppliedConfig)
	assertCleanupAppliedConfigEqualRedacted(t, first.NewAppliedConfig, second.NewAppliedConfig)
}

func assertCleanupAppliedConfigEqualRedacted(t *testing.T, want, got *store.AgentAppliedConfig, msgAndArgs ...any) {
	t.Helper()
	if want == nil || got == nil {
		assert.Equal(t, want == nil, got == nil, msgAndArgs...)
		return
	}
	testutil.AssertEnvMapEqual(t, want.Env, got.Env, msgAndArgs...)

	stripInline := func(c *api.ScionConfig) *api.ScionConfig {
		if c == nil {
			return nil
		}
		cp := *c
		cp.Env = nil
		if c.Telemetry != nil {
			tel := *c.Telemetry
			if c.Telemetry.Cloud != nil {
				cloud := *c.Telemetry.Cloud
				cloud.Headers = nil
				tel.Cloud = &cloud
			}
			cp.Telemetry = &tel
		}
		return &cp
	}
	compareInline := func(w, g *api.ScionConfig) {
		if w == nil || g == nil {
			assert.Equal(t, w == nil, g == nil, msgAndArgs...)
			return
		}
		testutil.AssertEnvMapEqual(t, w.Env, g.Env, msgAndArgs...)
		if w.Telemetry != nil && w.Telemetry.Cloud != nil && g.Telemetry != nil && g.Telemetry.Cloud != nil {
			testutil.AssertEnvMapEqual(t, w.Telemetry.Cloud.Headers, g.Telemetry.Cloud.Headers, msgAndArgs...)
		}
	}

	compareInline(want.InlineConfig, got.InlineConfig)
	if want.CreateInputs != nil && got.CreateInputs != nil {
		compareInline(want.CreateInputs.InlineConfig, got.CreateInputs.InlineConfig)
	}

	wCopy, gCopy := *want, *got
	wCopy.Env, gCopy.Env = nil, nil
	wCopy.InlineConfig, gCopy.InlineConfig = stripInline(want.InlineConfig), stripInline(got.InlineConfig)
	if want.CreateInputs != nil {
		ci := *want.CreateInputs
		ci.InlineConfig = stripInline(want.CreateInputs.InlineConfig)
		wCopy.CreateInputs = &ci
	}
	if got.CreateInputs != nil {
		ci := *got.CreateInputs
		ci.InlineConfig = stripInline(got.CreateInputs.InlineConfig)
		gCopy.CreateInputs = &ci
	}
	assert.Equal(t, &wCopy, &gCopy, msgAndArgs...)
}

// TestAppliedConfigEnvCleanupStripsAgentCreateInputsEnv covers the agent row's
// CreateInputs.InlineConfig.Env, which gets the narrow rule: GITHUB_TOKEN and
// a live secret name go, an explicit plain key stays.
func TestAppliedConfigEnvCleanupStripsAgentCreateInputsEnv(t *testing.T) {
	f := newReincarnationCleanupFixture(t, "agent-ci")
	ctx := context.Background()
	agent, err := f.store.GetAgent(ctx, f.agent.ID)
	require.NoError(t, err)
	agent.AppliedConfig.CreateInputs = cleanupSnapshotFixture().CreateInputs
	require.NoError(t, f.store.UpdateAgent(ctx, agent))

	log := f.run(t, nil)

	updated, err := f.store.GetAgent(ctx, f.agent.ID)
	require.NoError(t, err)
	assertEnvKeys(t, updated.AppliedConfig.CreateInputs.InlineConfig.Env, []string{"INLINE_PLAIN"}, "createInputs.inlineConfig.env")
	assert.Contains(t, log, "STRIP agent="+f.agent.ID+" field=createInputs.inlineConfig.env key=GITHUB_TOKEN")
	assert.Contains(t, log, "STRIP agent="+f.agent.ID+" field=createInputs.inlineConfig.env key=USER_SECRET")

	log = f.run(t, nil)
	assert.NotContains(t, log, "STRIP", "a second run is a no-op")
}

// TestAppliedConfigEnvCleanupSameTimestampAcrossPageBoundary seeds more agents
// and more reincarnation records than one cleanup page holds (200), all
// sharing one created / requested timestamp, so a page boundary falls inside
// a run of identical timestamps. A keyset cursor on the timestamp alone would
// skip (or repeat) rows there; the cursor must tie-break on id. Every agent's
// Env and CreateInputs env and every record's snapshots must be cleaned in a
// single pass, and each row must be scanned exactly once (ptone/scion#1976).
func TestAppliedConfigEnvCleanupSameTimestampAcrossPageBoundary(t *testing.T) {
	f := newReincarnationCleanupFixture(t, "page-tie")
	ctx := context.Background()
	const extra = 205 // > one page of 200, so the second page is non-empty

	agentIDs := make([]string, 0, extra)
	for i := 0; i < extra; i++ {
		a := &store.Agent{
			ID: tid(fmt.Sprintf("page-tie-agent-%03d", i)), Slug: fmt.Sprintf("page-tie-agent-%03d", i),
			Name: fmt.Sprintf("page tie agent %03d", i), ProjectID: f.agent.ProjectID,
			// Same owner as the fixture agent, so USER_SECRET (a user-scope
			// secret of that owner) is reachable and stripped by the narrow
			// rule from CreateInputs.
			OwnerID: f.agent.OwnerID,
			AppliedConfig: &store.AgentAppliedConfig{
				Image:        "example/image:3",
				Env:          map[string]string{"GITHUB_TOKEN": "value-must-not-appear-in-log"},
				CreateInputs: cleanupSnapshotFixture().CreateInputs,
			},
		}
		require.NoError(t, f.store.CreateAgent(ctx, a))
		agentIDs = append(agentIDs, a.ID)
	}

	// Force one shared created/updated instant on every agent (CreateAgent
	// stamps time.Now() itself, and created has no setter by design).
	dbs, ok := f.store.(interface{ DB() *sql.DB })
	require.True(t, ok, "test store must expose its *sql.DB")
	tie := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	_, err := dbs.DB().ExecContext(ctx, "UPDATE agents SET created = ?, updated = ?", tie, tie)
	require.NoError(t, err)

	recIDs := make([]string, 0, extra)
	for i := 0; i < extra; i++ {
		id := tid(fmt.Sprintf("page-tie-rec-%03d", i))
		rec := &store.AgentReincarnation{
			ID: id, AgentID: f.agent.ID, FromGeneration: 1, ToGeneration: 2,
			RequestedAt: tie, State: store.AgentReincarnationStateCompleted,
			PreviousAppliedConfig: cleanupSnapshotFixture(),
			NewAppliedConfig:      cleanupSnapshotFixture(),
		}
		require.NoError(t, f.store.CreateAgentReincarnation(ctx, rec))
		recIDs = append(recIDs, id)
	}

	log := f.run(t, nil)
	// The fixture's own agent plus the seeded ones, each exactly once.
	assert.Contains(t, log, fmt.Sprintf("Scanned %d agent(s)", extra+1))
	assert.Contains(t, log, fmt.Sprintf("Scanned %d reincarnation record(s)", extra))

	for _, id := range agentIDs {
		a, err := f.store.GetAgent(ctx, id)
		require.NoError(t, err)
		testutil.AssertEnvMapNotContainsKey(t, a.AppliedConfig.Env, "GITHUB_TOKEN", "agent %s env must be cleaned", id)
		require.NotNil(t, a.AppliedConfig.CreateInputs)
		assertEnvKeys(t, a.AppliedConfig.CreateInputs.InlineConfig.Env, []string{"INLINE_PLAIN"},
			"createInputs.inlineConfig.env of "+id)
	}
	for _, id := range recIDs {
		rec := f.get(t, id)
		for name, snap := range map[string]*store.AgentAppliedConfig{
			"previous": rec.PreviousAppliedConfig, "new": rec.NewAppliedConfig,
		} {
			testutil.AssertEnvMapNotContainsKey(t, snap.Env, "GITHUB_TOKEN", "record %s %s snapshot env", id, name)
			assertEnvKeys(t, snap.CreateInputs.InlineConfig.Env, []string{"INLINE_PLAIN"},
				"record "+id+" "+name+" createInputs.inlineConfig.env")
		}
	}

	log = f.run(t, nil)
	assert.NotContains(t, log, "STRIP", "a second run is a no-op once every row was reached")
}
