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
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

// TestAppliedConfigEnvCleanupStripsGitHubTokenAndKnownSecrets is a
// mutation-resistant check of the cleanup's per-key decision: GITHUB_TOKEN is
// always removed; a key matching a secret-flagged EnvVar or a secret-store
// entry is removed even though a same-named plain EnvVar also exists; a key
// whose value matches a currently resolvable plain EnvVar is preserved; and
// a key matching no currently resolvable source is removed along with the
// rest (allowlist semantics -- see the decision rules documented on
// AppliedConfigEnvCleanupExecutor).
func TestAppliedConfigEnvCleanupStripsGitHubTokenAndKnownSecrets(t *testing.T) {
	ctx := context.Background()
	memStore := createTestStore(t)

	project := &store.Project{ID: tid("project-cleanup"), Name: "Cleanup Project", Slug: "cleanup-project"}
	if err := memStore.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}

	ownerID := tid("owner-cleanup")

	// A secret-flagged EnvVar at project scope: its matching AppliedConfig.Env
	// key must be stripped.
	if err := memStore.CreateEnvVar(ctx, &store.EnvVar{
		ID:      tid("envvar-secret"),
		Key:     "PROJECT_SECRET_VAR",
		Value:   "does-not-matter",
		Scope:   store.ScopeProject,
		ScopeID: project.ID,
		Secret:  true,
	}); err != nil {
		t.Fatalf("failed to create secret-flagged env var: %v", err)
	}

	// A non-secret EnvVar at project scope: its matching AppliedConfig.Env
	// key is a legitimately plain, user-declared value and must be preserved.
	if err := memStore.CreateEnvVar(ctx, &store.EnvVar{
		ID:      tid("envvar-plain"),
		Key:     "PROJECT_PLAIN_VAR",
		Value:   "plain-value",
		Scope:   store.ScopeProject,
		ScopeID: project.ID,
		Secret:  false,
	}); err != nil {
		t.Fatalf("failed to create plain env var: %v", err)
	}

	secretBackend := &cleanupTestSecretBackend{
		byScope: map[string][]secret.SecretMeta{
			"user/" + ownerID: {
				{Name: "USER_SECRET", SecretType: store.SecretTypeEnvironment},
				// Environment-type secret with a differing Target: the
				// persisted AppliedConfig.Env key is the Target, not Name.
				{Name: "GH_APP_TOKEN_SOURCE", SecretType: "environment", Target: "TARGETED_SECRET_VAR"},
			},
		},
	}

	agent := &store.Agent{
		ID:        tid("agent-cleanup"),
		Slug:      "agent-cleanup",
		Name:      "Cleanup Agent",
		ProjectID: project.ID,
		OwnerID:   ownerID,
		AppliedConfig: &store.AgentAppliedConfig{
			Env: map[string]string{
				"GITHUB_TOKEN":        "value-must-not-appear-in-log-1",
				"PROJECT_SECRET_VAR":  "value-must-not-appear-in-log-2",
				"PROJECT_PLAIN_VAR":   "plain-value",
				"USER_SECRET":         "value-must-not-appear-in-log-3",
				"TARGETED_SECRET_VAR": "value-must-not-appear-in-log-4",
				"UNRECOGNIZED_VAR":    "value-must-not-appear-in-log-5",
			},
		},
	}
	if err := memStore.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	exec := &AppliedConfigEnvCleanupExecutor{Store: memStore, SecretBackend: secretBackend}
	var logBuf bytes.Buffer
	if err := exec.Run(ctx, &logBuf, nil); err != nil {
		t.Fatalf("cleanup Run failed: %v", err)
	}

	updated, err := memStore.GetAgent(ctx, agent.ID)
	if err != nil {
		t.Fatalf("failed to reload agent: %v", err)
	}
	env := updated.AppliedConfig.Env

	// UNRECOGNIZED_VAR matches no currently resolvable plain source (no live
	// EnvVar, secret, template default or InlineConfig entry for that key),
	// so allowlist semantics strip it along with the confirmed secrets --
	// this cleanup cannot tell "orphaned residual value" apart from "value
	// typed directly into config", so it treats both as unsafe to keep.
	for _, stripped := range []string{"GITHUB_TOKEN", "PROJECT_SECRET_VAR", "USER_SECRET", "TARGETED_SECRET_VAR", "UNRECOGNIZED_VAR"} {
		if _, ok := env[stripped]; ok {
			t.Errorf("expected %q to be stripped, but it remains", stripped)
		}
	}
	for _, preserved := range []string{"PROJECT_PLAIN_VAR"} {
		if _, ok := env[preserved]; !ok {
			t.Errorf("expected %q to be preserved, but it was removed", preserved)
		}
	}

	logOutput := logBuf.String()
	if bytes.Contains(logBuf.Bytes(), []byte("value-must-not-appear-in-log")) {
		t.Errorf("cleanup log must never contain env values, got: %s", logOutput)
	}
}

// TestAppliedConfigEnvCleanupIsIdempotent verifies that running the cleanup a
// second time against an already-cleaned row is a no-op: no further store
// writes are attempted and the row is unchanged.
func TestAppliedConfigEnvCleanupIsIdempotent(t *testing.T) {
	ctx := context.Background()
	memStore := createTestStore(t)

	project := &store.Project{ID: tid("project-idem"), Name: "Idempotent Project", Slug: "idem-project"}
	if err := memStore.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}

	// KEEP_ME must match a currently resolvable plain source to survive the
	// allowlist; without a live declaration it would be stripped like any
	// other key with no matching source.
	if err := memStore.CreateEnvVar(ctx, &store.EnvVar{
		ID:      tid("envvar-idem-plain"),
		Key:     "KEEP_ME",
		Value:   "plain-value",
		Scope:   store.ScopeProject,
		ScopeID: project.ID,
		Secret:  false,
	}); err != nil {
		t.Fatalf("failed to create plain env var: %v", err)
	}

	agent := &store.Agent{
		ID:        tid("agent-idem"),
		Slug:      "agent-idem",
		Name:      "Idempotent Agent",
		ProjectID: project.ID,
		AppliedConfig: &store.AgentAppliedConfig{
			Env: map[string]string{
				"GITHUB_TOKEN": "gh-token-value",
				"KEEP_ME":      "plain-value",
			},
		},
	}
	if err := memStore.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	exec := &AppliedConfigEnvCleanupExecutor{Store: memStore}

	var buf1 bytes.Buffer
	if err := exec.Run(ctx, &buf1, nil); err != nil {
		t.Fatalf("first cleanup run failed: %v", err)
	}

	afterFirst, err := memStore.GetAgent(ctx, agent.ID)
	if err != nil {
		t.Fatalf("failed to reload agent after first run: %v", err)
	}
	if _, ok := afterFirst.AppliedConfig.Env["GITHUB_TOKEN"]; ok {
		t.Fatal("expected GITHUB_TOKEN to be stripped after first run")
	}
	stateVersionAfterFirst := afterFirst.StateVersion

	var buf2 bytes.Buffer
	if err := exec.Run(ctx, &buf2, nil); err != nil {
		t.Fatalf("second cleanup run failed: %v", err)
	}

	afterSecond, err := memStore.GetAgent(ctx, agent.ID)
	if err != nil {
		t.Fatalf("failed to reload agent after second run: %v", err)
	}
	if afterSecond.StateVersion != stateVersionAfterFirst {
		t.Errorf("expected second run to be a no-op (unchanged StateVersion), got %d -> %d",
			stateVersionAfterFirst, afterSecond.StateVersion)
	}
	if got := afterSecond.AppliedConfig.Env["KEEP_ME"]; got != "plain-value" {
		t.Errorf("expected KEEP_ME to survive both runs unchanged, got %q", got)
	}
}

// TestAppliedConfigEnvCleanupDryRunMakesNoChanges verifies the dryRun=true
// param reports what would change without writing anything.
func TestAppliedConfigEnvCleanupDryRunMakesNoChanges(t *testing.T) {
	ctx := context.Background()
	memStore := createTestStore(t)

	project := &store.Project{ID: tid("project-dryrun"), Name: "DryRun Project", Slug: "dryrun-project"}
	if err := memStore.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}

	agent := &store.Agent{
		ID:        tid("agent-dryrun"),
		Slug:      "agent-dryrun",
		Name:      "DryRun Agent",
		ProjectID: project.ID,
		AppliedConfig: &store.AgentAppliedConfig{
			Env: map[string]string{"GITHUB_TOKEN": "gh-token-value"},
		},
	}
	if err := memStore.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	exec := &AppliedConfigEnvCleanupExecutor{Store: memStore}
	var buf bytes.Buffer
	if err := exec.Run(ctx, &buf, map[string]string{"dryRun": "true"}); err != nil {
		t.Fatalf("dry run failed: %v", err)
	}

	reloaded, err := memStore.GetAgent(ctx, agent.ID)
	if err != nil {
		t.Fatalf("failed to reload agent: %v", err)
	}
	if _, ok := reloaded.AppliedConfig.Env["GITHUB_TOKEN"]; !ok {
		t.Error("dry run must not modify the stored row, but GITHUB_TOKEN was removed")
	}
}

// TestAppliedConfigEnvCleanupStripsHubScopeSecret verifies that a key
// matching a hub-scoped secret is stripped. secretScopeFilters previously
// queried only user/project/runtime-broker scopes, so a hub-scoped secret
// name was invisible to this cleanup and any matching key survived.
func TestAppliedConfigEnvCleanupStripsHubScopeSecret(t *testing.T) {
	ctx := context.Background()
	memStore := createTestStore(t)

	project := &store.Project{ID: tid("project-hubscope"), Name: "Hub Scope Project", Slug: "hubscope-project"}
	if err := memStore.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}

	secretBackend := &cleanupTestSecretBackend{
		byScope: map[string][]secret.SecretMeta{
			// cleanupTestSecretBackend.HubID() returns "test-hub", the scope
			// ID secretScopeFilters must now query under secret.ScopeHub.
			"hub/test-hub": {
				{Name: "HUB_SCOPED_SECRET", SecretType: store.SecretTypeEnvironment},
			},
		},
	}

	agent := &store.Agent{
		ID:        tid("agent-hubscope"),
		Slug:      "agent-hubscope",
		Name:      "Hub Scope Agent",
		ProjectID: project.ID,
		AppliedConfig: &store.AgentAppliedConfig{
			Env: map[string]string{"HUB_SCOPED_SECRET": "value-must-not-appear-in-log"},
		},
	}
	if err := memStore.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	exec := &AppliedConfigEnvCleanupExecutor{Store: memStore, SecretBackend: secretBackend}
	var buf bytes.Buffer
	if err := exec.Run(ctx, &buf, nil); err != nil {
		t.Fatalf("cleanup Run failed: %v", err)
	}

	updated, err := memStore.GetAgent(ctx, agent.ID)
	if err != nil {
		t.Fatalf("failed to reload agent: %v", err)
	}
	if _, ok := updated.AppliedConfig.Env["HUB_SCOPED_SECRET"]; ok {
		t.Error("expected HUB_SCOPED_SECRET (a hub-scope secret match) to be stripped, but it remains")
	}
}

// TestAppliedConfigEnvCleanupHubScopeEnvVarFilter pins the hub scope in
// envVarScopeFilters (ptone/scion#1976). Each assertion depends on the hub
// scope being queried and on nothing else: a hub-scope plain EnvVar is the
// only live source of HUB_PLAIN_VAR (so it is kept only if the hub scope is
// seen), and a hub-scope Secret==true EnvVar is the only reason to strip
// HUB_SECRET_ENVVAR from InlineConfig.Env (the narrow rule strips only known
// secrets, so it would survive if the hub scope were dropped). Stripping by
// default (TestAppliedConfigEnvCleanupStripsHubScopeSecret) cannot pin this,
// because the allowlist strips an unrecognized key anyway.
func TestAppliedConfigEnvCleanupHubScopeEnvVarFilter(t *testing.T) {
	ctx := context.Background()
	memStore := createTestStore(t)

	project := &store.Project{ID: tid("project-hubenv"), Name: "Hub Env Project", Slug: "hubenv-project"}
	if err := memStore.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}
	// cleanupTestSecretBackend.HubID() is "test-hub", the ScopeID
	// envVarScopeFilters queries under store.ScopeHub.
	for _, v := range []*store.EnvVar{
		{ID: tid("envvar-hub-plain"), Key: "HUB_PLAIN_VAR", Value: "hub-plain-value",
			Scope: store.ScopeHub, ScopeID: "test-hub", Secret: false},
		{ID: tid("envvar-hub-secret"), Key: "HUB_SECRET_ENVVAR", Value: "hub-secret-value",
			Scope: store.ScopeHub, ScopeID: "test-hub", Secret: true},
	} {
		if err := memStore.CreateEnvVar(ctx, v); err != nil {
			t.Fatalf("failed to create hub env var %s: %v", v.Key, err)
		}
	}

	agent := &store.Agent{
		ID:        tid("agent-hubenv"),
		Slug:      "agent-hubenv",
		Name:      "Hub Env Agent",
		ProjectID: project.ID,
		OwnerID:   tid("owner-hubenv"),
		AppliedConfig: &store.AgentAppliedConfig{
			Env: map[string]string{"HUB_PLAIN_VAR": "hub-plain-value"},
			InlineConfig: &api.ScionConfig{
				Env: map[string]string{"HUB_SECRET_ENVVAR": "value-must-not-appear-in-log"},
			},
		},
	}
	if err := memStore.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	exec := &AppliedConfigEnvCleanupExecutor{Store: memStore, SecretBackend: &cleanupTestSecretBackend{}}
	var buf bytes.Buffer
	if err := exec.Run(ctx, &buf, nil); err != nil {
		t.Fatalf("cleanup Run failed: %v", err)
	}

	updated, err := memStore.GetAgent(ctx, agent.ID)
	if err != nil {
		t.Fatalf("failed to reload agent: %v", err)
	}
	if got := updated.AppliedConfig.Env["HUB_PLAIN_VAR"]; got != "hub-plain-value" {
		t.Errorf("expected HUB_PLAIN_VAR (matches a hub-scope plain EnvVar) to be kept, got %q", got)
	}
	require.NotNil(t, updated.AppliedConfig.InlineConfig)
	if _, ok := updated.AppliedConfig.InlineConfig.Env["HUB_SECRET_ENVVAR"]; ok {
		t.Error("expected InlineConfig.Env[HUB_SECRET_ENVVAR] (a hub-scope Secret==true EnvVar) to be stripped, but it remains")
	}
}

// TestAppliedConfigEnvCleanupHubScopeSecretFilter pins the hub scope in
// secretScopeFilters (ptone/scion#1976). A hub-scope secret name is the only
// reason to strip either key here: HUB_SECRET_INLINE sits in
// InlineConfig.Env, where the narrow rule strips only known secrets, and
// HUB_SECRET_APPLIED's persisted value matches a live plain source (the
// agent's own InlineConfig), which the allowlist would keep. Dropping the hub
// scope from secretScopeFilters leaves both in place and fails this test.
func TestAppliedConfigEnvCleanupHubScopeSecretFilter(t *testing.T) {
	ctx := context.Background()
	memStore := createTestStore(t)

	project := &store.Project{ID: tid("project-hubsecret"), Name: "Hub Secret Project", Slug: "hubsecret-project"}
	if err := memStore.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}

	secretBackend := &cleanupTestSecretBackend{
		byScope: map[string][]secret.SecretMeta{
			"hub/test-hub": {
				{Name: "HUB_SECRET_INLINE", SecretType: store.SecretTypeEnvironment},
				{Name: "HUB_SECRET_APPLIED", SecretType: store.SecretTypeEnvironment},
			},
		},
	}

	agent := &store.Agent{
		ID:        tid("agent-hubsecret"),
		Slug:      "agent-hubsecret",
		Name:      "Hub Secret Agent",
		ProjectID: project.ID,
		OwnerID:   tid("owner-hubsecret"),
		AppliedConfig: &store.AgentAppliedConfig{
			Env: map[string]string{"HUB_SECRET_APPLIED": "same-value"},
			InlineConfig: &api.ScionConfig{
				Env: map[string]string{
					"HUB_SECRET_INLINE":  "value-must-not-appear-in-log",
					"HUB_SECRET_APPLIED": "same-value",
				},
			},
		},
	}
	if err := memStore.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	exec := &AppliedConfigEnvCleanupExecutor{Store: memStore, SecretBackend: secretBackend}
	var buf bytes.Buffer
	if err := exec.Run(ctx, &buf, nil); err != nil {
		t.Fatalf("cleanup Run failed: %v", err)
	}

	updated, err := memStore.GetAgent(ctx, agent.ID)
	if err != nil {
		t.Fatalf("failed to reload agent: %v", err)
	}
	if _, ok := updated.AppliedConfig.Env["HUB_SECRET_APPLIED"]; ok {
		t.Error("expected Env[HUB_SECRET_APPLIED] (a hub-scope secret name) to be stripped despite matching a plain source, but it remains")
	}
	require.NotNil(t, updated.AppliedConfig.InlineConfig)
	for _, k := range []string{"HUB_SECRET_INLINE", "HUB_SECRET_APPLIED"} {
		if _, ok := updated.AppliedConfig.InlineConfig.Env[k]; ok {
			t.Errorf("expected InlineConfig.Env[%s] (a hub-scope secret name) to be stripped, but it remains", k)
		}
	}
}

// TestAppliedConfigEnvCleanupStripsPlainShadowedSecret verifies the plain-
// shadow case: a live secret and a live plain EnvVar share the same key
// name, and the persisted value is the old secret value (not the plain
// var's current value). The key must still be stripped -- a same-named
// plain declaration must not short-circuit the secret-name check, and a
// value mismatch alone is enough to disqualify it from the allowlist.
func TestAppliedConfigEnvCleanupStripsPlainShadowedSecret(t *testing.T) {
	ctx := context.Background()
	memStore := createTestStore(t)

	project := &store.Project{ID: tid("project-shadow"), Name: "Shadow Project", Slug: "shadow-project"}
	if err := memStore.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}
	ownerID := tid("owner-shadow")

	// A plain project var now exists under the same name as a live user
	// secret, with a different current value than what was persisted.
	if err := memStore.CreateEnvVar(ctx, &store.EnvVar{
		ID:      tid("envvar-shadow-plain"),
		Key:     "SHADOWED_KEY",
		Value:   "current-plain-value",
		Scope:   store.ScopeProject,
		ScopeID: project.ID,
		Secret:  false,
	}); err != nil {
		t.Fatalf("failed to create plain env var: %v", err)
	}

	secretBackend := &cleanupTestSecretBackend{
		byScope: map[string][]secret.SecretMeta{
			"user/" + ownerID: {
				{Name: "SHADOWED_KEY", SecretType: store.SecretTypeEnvironment},
			},
		},
	}

	agent := &store.Agent{
		ID:        tid("agent-shadow"),
		Slug:      "agent-shadow",
		Name:      "Shadow Agent",
		ProjectID: project.ID,
		OwnerID:   ownerID,
		AppliedConfig: &store.AgentAppliedConfig{
			// The persisted value is the old secret value, not the plain
			// var's current value -- proof this came from the secret, not
			// the later-added plain declaration.
			Env: map[string]string{"SHADOWED_KEY": "old-secret-value"},
		},
	}
	if err := memStore.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	exec := &AppliedConfigEnvCleanupExecutor{Store: memStore, SecretBackend: secretBackend}
	var buf bytes.Buffer
	if err := exec.Run(ctx, &buf, nil); err != nil {
		t.Fatalf("cleanup Run failed: %v", err)
	}

	updated, err := memStore.GetAgent(ctx, agent.ID)
	if err != nil {
		t.Fatalf("failed to reload agent: %v", err)
	}
	if _, ok := updated.AppliedConfig.Env["SHADOWED_KEY"]; ok {
		t.Error("expected SHADOWED_KEY to be stripped despite a same-named plain var existing, but it remains")
	}
}

// TestAppliedConfigEnvCleanupStripsKeyFromDeletedSecret verifies that a key
// whose originating secret has since been deleted is stripped rather than
// left in place. Allowlist semantics mean "no currently resolvable plain
// source" is sufficient on its own to strip, regardless of whether the key
// still matches a live secret name.
func TestAppliedConfigEnvCleanupStripsKeyFromDeletedSecret(t *testing.T) {
	ctx := context.Background()
	memStore := createTestStore(t)

	project := &store.Project{ID: tid("project-deleted"), Name: "Deleted Secret Project", Slug: "deleted-project"}
	if err := memStore.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}

	// No EnvVar, no secret, no template and no InlineConfig declare this key
	// -- it is exactly the state left behind once the originating secret is
	// deleted.
	agent := &store.Agent{
		ID:        tid("agent-deleted"),
		Slug:      "agent-deleted",
		Name:      "Deleted Secret Agent",
		ProjectID: project.ID,
		AppliedConfig: &store.AgentAppliedConfig{
			Env: map[string]string{"NO_LONGER_DECLARED": "value-must-not-appear-in-log"},
		},
	}
	if err := memStore.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	exec := &AppliedConfigEnvCleanupExecutor{Store: memStore, SecretBackend: &cleanupTestSecretBackend{}}
	var buf bytes.Buffer
	if err := exec.Run(ctx, &buf, nil); err != nil {
		t.Fatalf("cleanup Run failed: %v", err)
	}

	updated, err := memStore.GetAgent(ctx, agent.ID)
	if err != nil {
		t.Fatalf("failed to reload agent: %v", err)
	}
	if _, ok := updated.AppliedConfig.Env["NO_LONGER_DECLARED"]; ok {
		t.Error("expected NO_LONGER_DECLARED (no live source) to be stripped, but it remains")
	}
}

// TestStartStillResolvesEnvAfterAppliedConfigStrip confirms the cleanup's
// core safety property directly, rather than by inspection alone: removing a
// key from AppliedConfig.Env does not change what DispatchAgentStart sends
// to the broker, as long as the key still resolves from a live source.
// DispatchAgentStart seeds its resolved-env map from AppliedConfig.Env only
// as a base layer and then re-resolves storage and secrets fresh on every
// call (see resolveEnvFromStorage/resolveSecrets in httpdispatcher.go), so a
// row with no AppliedConfig.Env entry at all for a still-live plain storage
// var must produce the same broker-bound env as a row that still has it.
func TestStartStillResolvesEnvAfterAppliedConfigStrip(t *testing.T) {
	ctx := context.Background()
	memStore := createTestStore(t)

	broker := &store.RuntimeBroker{
		ID:       tid("host-strip"),
		Name:     "test-host-strip",
		Slug:     "test-host-strip",
		Endpoint: "http://localhost:9801",
		Status:   store.BrokerStatusOnline,
	}
	if err := memStore.CreateRuntimeBroker(ctx, broker); err != nil {
		t.Fatalf("failed to create runtime broker: %v", err)
	}
	projectID := tid("project-strip")
	project := &store.Project{ID: projectID, Name: "Strip Project", Slug: "strip-project"}
	if err := memStore.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}
	provider := &store.ProjectProvider{
		ProjectID:  projectID,
		BrokerID:   tid("host-strip"),
		BrokerName: "test-host-strip",
		LocalPath:  "/home/user/projects/stripproject/.scion",
		Status:     store.BrokerStatusOnline,
	}
	if err := memStore.AddProjectProvider(ctx, provider); err != nil {
		t.Fatalf("failed to add project provider: %v", err)
	}

	if err := memStore.CreateEnvVar(ctx, &store.EnvVar{
		ID:            tid("envvar-strip-plain"),
		Key:           "STORAGE_PLAIN_VAR",
		Value:         "storage-plain-value",
		Scope:         store.ScopeProject,
		ScopeID:       projectID,
		InjectionMode: store.InjectionModeAlways,
	}); err != nil {
		t.Fatalf("failed to create plain env var: %v", err)
	}

	mockClient := &mockRuntimeBrokerClient{}
	dispatcher := NewHTTPAgentDispatcherWithClient(memStore, mockClient, false, slog.Default())

	// AppliedConfig.Env is empty, as it would be right after the cleanup
	// migration stripped a stale entry for this same key -- STORAGE_PLAIN_VAR
	// is absent entirely, not merely present with a different value.
	agent := &store.Agent{
		ID:              tid("agent-strip"),
		Name:            "test-agent-strip",
		Slug:            "test-agent-strip",
		ProjectID:       projectID,
		RuntimeBrokerID: tid("host-strip"),
		AppliedConfig: &store.AgentAppliedConfig{
			HarnessConfig: "claude",
			Env:           map[string]string{},
		},
	}
	if err := memStore.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}
	grantLaunchDelivery(t, memStore, dispatcher, agent)

	if err := dispatcher.DispatchAgentStart(ctx, agent, "task", false); err != nil {
		t.Fatalf("DispatchAgentStart failed: %v", err)
	}

	if got := mockClient.lastResolvedEnv["STORAGE_PLAIN_VAR"]; got != "storage-plain-value" {
		t.Errorf("expected start to resolve STORAGE_PLAIN_VAR fresh from storage despite it being absent "+
			"from AppliedConfig.Env, got %q", got)
	}
}

// TestAppliedConfigEnvCleanupStripsInlineConfigEnv verifies that the cleanup
// also sweeps AppliedConfig.InlineConfig.Env: GITHUB_TOKEN and a key matching
// a live secret name are stripped there too, while a value with no matching
// live source (which would be stripped from AppliedConfig.Env under
// allowlist semantics) is left alone in InlineConfig.Env, since InlineConfig
// is the explicit, user-typed source of truth and has nothing else to match
// against.
func TestAppliedConfigEnvCleanupStripsInlineConfigEnv(t *testing.T) {
	ctx := context.Background()
	memStore := createTestStore(t)

	project := &store.Project{ID: tid("project-inline"), Name: "Inline Project", Slug: "inline-project"}
	if err := memStore.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}
	ownerID := tid("owner-inline")

	secretBackend := &cleanupTestSecretBackend{
		byScope: map[string][]secret.SecretMeta{
			"user/" + ownerID: {
				{Name: "USER_SECRET_INLINE", SecretType: store.SecretTypeEnvironment},
			},
		},
	}

	agent := &store.Agent{
		ID:        tid("agent-inline"),
		Slug:      "agent-inline",
		Name:      "Inline Agent",
		ProjectID: project.ID,
		OwnerID:   ownerID,
		AppliedConfig: &store.AgentAppliedConfig{
			// AppliedConfig.Env is empty here to isolate the InlineConfig.Env
			// behavior -- the aliasing bug this migration cleans up after can
			// leave the two fields out of sync once loaded back from the DB.
			Env: map[string]string{},
			InlineConfig: &api.ScionConfig{
				Env: map[string]string{
					"GITHUB_TOKEN":        "value-must-not-appear-in-log-1",
					"USER_SECRET_INLINE":  "value-must-not-appear-in-log-2",
					"EXPLICIT_INLINE_VAR": "user-typed-value",
				},
			},
		},
	}
	if err := memStore.CreateAgent(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	exec := &AppliedConfigEnvCleanupExecutor{Store: memStore, SecretBackend: secretBackend}
	var buf bytes.Buffer
	if err := exec.Run(ctx, &buf, nil); err != nil {
		t.Fatalf("cleanup Run failed: %v", err)
	}

	updated, err := memStore.GetAgent(ctx, agent.ID)
	if err != nil {
		t.Fatalf("failed to reload agent: %v", err)
	}
	require.NotNil(t, updated.AppliedConfig.InlineConfig)
	inlineEnv := updated.AppliedConfig.InlineConfig.Env

	for _, stripped := range []string{"GITHUB_TOKEN", "USER_SECRET_INLINE"} {
		if _, ok := inlineEnv[stripped]; ok {
			t.Errorf("expected InlineConfig.Env[%q] to be stripped, but it remains", stripped)
		}
	}
	if got := inlineEnv["EXPLICIT_INLINE_VAR"]; got != "user-typed-value" {
		t.Errorf("expected InlineConfig.Env[EXPLICIT_INLINE_VAR] (no matching live secret) to be preserved, got %q", got)
	}
}

// countingEnvVarStore wraps a store.Store and counts ListEnvVars calls per
// scope+scopeID key, embedding the rest of the interface unchanged.
type countingEnvVarStore struct {
	store.Store
	listCalls map[string]int
}

func (s *countingEnvVarStore) ListEnvVars(ctx context.Context, filter store.EnvVarFilter) ([]store.EnvVar, error) {
	s.listCalls[filter.Scope+"/"+filter.ScopeID]++
	return s.Store.ListEnvVars(ctx, filter)
}

// TestAppliedConfigEnvCleanupCachesPerScopeLookups verifies that a sweep
// touching multiple agents that share scopes (the hub scope always, and here
// also the project scope) fetches each scope's env vars and secrets once for
// the whole sweep, not once per agent.
func TestAppliedConfigEnvCleanupCachesPerScopeLookups(t *testing.T) {
	ctx := context.Background()
	baseStore := createTestStore(t)
	countingStore := &countingEnvVarStore{Store: baseStore, listCalls: map[string]int{}}

	project := &store.Project{ID: tid("project-cache"), Name: "Cache Project", Slug: "cache-project"}
	if err := baseStore.CreateProject(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}
	ownerID := tid("owner-cache")

	// A plain project-scope EnvVar and a project-scope secret, each
	// reachable from every agent below.
	if err := baseStore.CreateEnvVar(ctx, &store.EnvVar{
		ID:      tid("envvar-cache-plain"),
		Key:     "SHARED_PLAIN_VAR",
		Value:   "plain-value",
		Scope:   store.ScopeProject,
		ScopeID: project.ID,
		Secret:  false,
	}); err != nil {
		t.Fatalf("failed to create plain env var: %v", err)
	}
	secretBackend := &cleanupTestSecretBackend{
		byScope: map[string][]secret.SecretMeta{
			"project/" + project.ID: {{Name: "SHARED_SECRET", SecretType: store.SecretTypeEnvironment}},
		},
		listCalls: map[string]int{},
	}

	// Three agents in the same project, sharing the same owner, so their
	// user/project/hub scope filters are identical across all three.
	for i := 0; i < 3; i++ {
		agent := &store.Agent{
			ID:        tid(fmt.Sprintf("agent-cache-%d", i)),
			Slug:      fmt.Sprintf("agent-cache-%d", i),
			Name:      fmt.Sprintf("Cache Agent %d", i),
			ProjectID: project.ID,
			OwnerID:   ownerID,
			AppliedConfig: &store.AgentAppliedConfig{
				Env: map[string]string{
					"SHARED_PLAIN_VAR": "plain-value",
					"SHARED_SECRET":    "value-must-not-appear-in-log",
				},
			},
		}
		if err := baseStore.CreateAgent(ctx, agent); err != nil {
			t.Fatalf("failed to create agent %d: %v", i, err)
		}
	}

	exec := &AppliedConfigEnvCleanupExecutor{Store: countingStore, SecretBackend: secretBackend}
	var buf bytes.Buffer
	if err := exec.Run(ctx, &buf, nil); err != nil {
		t.Fatalf("cleanup Run failed: %v", err)
	}

	projectEnvKey := "project/" + project.ID
	if got := countingStore.listCalls[projectEnvKey]; got != 1 {
		t.Errorf("expected ListEnvVars(%q) to be called once for the whole sweep (3 agents share it), got %d calls", projectEnvKey, got)
	}
	projectSecretKey := "project/" + project.ID
	if got := secretBackend.listCalls[projectSecretKey]; got != 1 {
		t.Errorf("expected SecretBackend.List(%q) to be called once for the whole sweep (3 agents share it), got %d calls", projectSecretKey, got)
	}

	// Sanity: the sweep still did its job despite the caching.
	for i := 0; i < 3; i++ {
		updated, err := baseStore.GetAgent(ctx, tid(fmt.Sprintf("agent-cache-%d", i)))
		if err != nil {
			t.Fatalf("failed to reload agent %d: %v", i, err)
		}
		if _, ok := updated.AppliedConfig.Env["SHARED_SECRET"]; ok {
			t.Errorf("agent %d: expected SHARED_SECRET to be stripped, but it remains", i)
		}
		if got := updated.AppliedConfig.Env["SHARED_PLAIN_VAR"]; got != "plain-value" {
			t.Errorf("agent %d: expected SHARED_PLAIN_VAR to be preserved, got %q", i, got)
		}
	}
}

// TestAppliedConfigEnvCleanupPreservesExplicitGHEnvForNonInstallationAgents
// verifies R2 (lifted from p1c4b-review-2 probe): the cleanup migration strips
// blocked GitHub token keys from AppliedConfig.Env merge-back residue, but
// preserves user-typed GH_TOKEN and GH_ENTERPRISE_TOKEN in explicit
// InlineConfig.Env and CreateInputs.InlineConfig.Env for non-installation
// (default / user_preferred) agents.
func TestAppliedConfigEnvCleanupPreservesExplicitGHEnvForNonInstallationAgents(t *testing.T) {
	ctx := context.Background()
	memStore := createTestStore(t)

	project := &store.Project{ID: tid("proj-gh-explicit"), Name: "GH Explicit", Slug: "gh-explicit"}
	require.NoError(t, memStore.CreateProject(ctx, project))

	for _, pref := range []string{"", DispatchAgentGitHubTokenUserPreferred} {
		name := "default"
		if pref != "" {
			name = pref
		}
		t.Run("pref_"+name, func(t *testing.T) {
			explicit := func() map[string]string {
				return map[string]string{
					"GITHUB_TOKEN":        "ghp_explicit_root",
					"GH_TOKEN":            "ghp_user_typed",
					"GH_ENTERPRISE_TOKEN": "ghe_user_typed",
					"PLAIN":               "x",
				}
			}
			agent := &store.Agent{
				ID:        api.NewUUID(),
				Name:      "gh-explicit-" + name,
				Slug:      "gh-explicit-" + name,
				ProjectID: project.ID,
				AppliedConfig: &store.AgentAppliedConfig{
					GitHubTokenPreference: pref,
					Env:                   explicit(),
					InlineConfig:          &api.ScionConfig{Env: explicit()},
					CreateInputs: &store.AgentCreateInputs{
						InlineConfig: &api.ScionConfig{Env: explicit()},
					},
				},
			}
			require.NoError(t, memStore.CreateAgent(ctx, agent))

			exec := &AppliedConfigEnvCleanupExecutor{Store: memStore, SecretBackend: &cleanupTestSecretBackend{}}
			var logBuf bytes.Buffer
			require.NoError(t, exec.Run(ctx, &logBuf, nil))

			updated, err := memStore.GetAgent(ctx, agent.ID)
			require.NoError(t, err)

			// AppliedConfig.Env residue: all blocked GitHub token keys stripped.
			for _, k := range []string{"GITHUB_TOKEN", "GH_TOKEN", "GH_ENTERPRISE_TOKEN"} {
				if _, ok := updated.AppliedConfig.Env[k]; ok {
					t.Errorf("expected AppliedConfig.Env[%q] residue to be stripped", k)
				}
			}
			if got := updated.AppliedConfig.Env["PLAIN"]; got != "x" {
				t.Errorf("expected AppliedConfig.Env[PLAIN]=x, got %q", got)
			}

			// Explicit InlineConfig.Env and CreateInputs.InlineConfig.Env:
			// GITHUB_TOKEN is stripped, while user-typed GH_TOKEN and
			// GH_ENTERPRISE_TOKEN survive.
			for label, m := range map[string]map[string]string{
				"InlineConfig.Env":              updated.AppliedConfig.InlineConfig.Env,
				"CreateInputs.InlineConfig.Env": updated.AppliedConfig.CreateInputs.InlineConfig.Env,
			} {
				if _, ok := m["GITHUB_TOKEN"]; ok {
					t.Errorf("%s: expected GITHUB_TOKEN to be stripped", label)
				}
				if got := m["GH_TOKEN"]; got != "ghp_user_typed" {
					t.Errorf("%s: expected GH_TOKEN to survive, got %q", label, got)
				}
				if got := m["GH_ENTERPRISE_TOKEN"]; got != "ghe_user_typed" {
					t.Errorf("%s: expected GH_ENTERPRISE_TOKEN to survive, got %q", label, got)
				}
				if got := m["PLAIN"]; got != "x" {
					t.Errorf("%s: expected PLAIN=x, got %q", label, got)
				}
			}
		})
	}
}

// TestAppliedConfigEnvCleanup_ScansAndScrubsSoftDeletedAgent pins ptone/scion#9871:
// soft-deleted agents are retained and restorable, so the env cleanup migration
// must still scrub secret and residue env keys from their AppliedConfig through
// UpdateAgentAppliedConfigMaintenance while preserving DeletedAt unchanged.
func TestAppliedConfigEnvCleanup_ScansAndScrubsSoftDeletedAgent(t *testing.T) {
	ctx := context.Background()
	memStore := createTestStore(t)

	project := &store.Project{ID: tid("proj-env-soft-deleted"), Name: "Env Soft Deleted", Slug: "env-soft-deleted"}
	require.NoError(t, memStore.CreateProject(ctx, project))

	require.NoError(t, memStore.CreateEnvVar(ctx, &store.EnvVar{
		ID:      tid("envvar-soft-plain"),
		Key:     "KEEP_PLAIN",
		Value:   "plain-value",
		Scope:   store.ScopeProject,
		ScopeID: project.ID,
		Secret:  false,
	}))

	deletedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	agent := &store.Agent{
		ID:        tid("agent-env-soft-deleted"),
		Slug:      "agent-env-soft-deleted",
		Name:      "Soft Deleted Agent",
		ProjectID: project.ID,
		DeletedAt: deletedAt,
		AppliedConfig: &store.AgentAppliedConfig{
			Env: map[string]string{
				"GITHUB_TOKEN": "ghp_soft_deleted_secret",
				"KEEP_PLAIN":   "plain-value",
				"ORPHAN_VAR":   "residual-secret",
			},
			InlineConfig: &api.ScionConfig{
				Env: map[string]string{
					"GITHUB_TOKEN": "ghp_soft_deleted_inline",
					"KEEP_PLAIN":   "plain-value",
				},
			},
		},
	}
	require.NoError(t, memStore.CreateAgent(ctx, agent))

	exec := &AppliedConfigEnvCleanupExecutor{Store: memStore, SecretBackend: &cleanupTestSecretBackend{}}
	var logBuf bytes.Buffer
	require.NoError(t, exec.Run(ctx, &logBuf, nil))

	updated, err := memStore.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	require.False(t, updated.DeletedAt.IsZero(), "soft-deleted agent must stay soft-deleted")
	require.True(t, updated.DeletedAt.Equal(deletedAt), "DeletedAt must be preserved unchanged (got %v, want %v)", updated.DeletedAt, deletedAt)

	if _, ok := updated.AppliedConfig.Env["GITHUB_TOKEN"]; ok {
		t.Errorf("expected GITHUB_TOKEN to be stripped from soft-deleted agent AppliedConfig.Env")
	}
	if _, ok := updated.AppliedConfig.Env["ORPHAN_VAR"]; ok {
		t.Errorf("expected ORPHAN_VAR to be stripped from soft-deleted agent AppliedConfig.Env")
	}
	if got := updated.AppliedConfig.Env["KEEP_PLAIN"]; got != "plain-value" {
		t.Errorf("expected KEEP_PLAIN to be preserved on soft-deleted agent, got %q", got)
	}
	if _, ok := updated.AppliedConfig.InlineConfig.Env["GITHUB_TOKEN"]; ok {
		t.Errorf("expected GITHUB_TOKEN to be stripped from soft-deleted agent InlineConfig.Env")
	}
	if got := updated.AppliedConfig.InlineConfig.Env["KEEP_PLAIN"]; got != "plain-value" {
		t.Errorf("expected InlineConfig.Env[KEEP_PLAIN] to be preserved, got %q", got)
	}
	if strings.Contains(logBuf.String(), "WARN") {
		t.Errorf("unexpected WARN in cleanup log for soft-deleted agent: %s", logBuf.String())
	}
}
