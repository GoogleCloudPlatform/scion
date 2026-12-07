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

package trigger_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func registerGitHubTestPolicies(t testing.TB) {
	t.Helper()
	// Register GitHub's source-kind and action policies for the duration of
	// this test, mirroring registerGitHubTriggerSource in pkg/hub.
	trigger.RegisterTestSourceKind(t, store.TriggerSourceKindGitHub, trigger.SourceKindPolicy{
		ExperimentName:          experiments.GitHubTriggers,
		RequiredExperiments:     []string{experiments.Triggers, experiments.GitHubTriggers},
		RequiresAssociationAuth: true,
		MatchesAnySourceID:      true,
		ReplayProtected:         true,
	})
	trigger.RegisterTestActionPolicy(t, store.TriggerActionGitHubComment, trigger.ActionPolicy{
		SubjectToPreFireGuards: true,
	})
}

func TestSourceKindPolicy_RegisterLookupAndActionPolicy(t *testing.T) {
	trigger.RegisterTestSourceKind(t, "jira-test", trigger.SourceKindPolicy{
		RequiresAssociationAuth: true,
		MatchesAnySourceID:      true,
	})
	p, ok := trigger.LookupSourceKind("jira-test")
	require.True(t, ok)
	assert.True(t, p.RequiresAssociationAuth)
	assert.True(t, p.MatchesAnySourceID)

	assert.True(t, trigger.ActionSubjectToPreFireGuards(store.TriggerAction{Type: store.TriggerActionDispatchAgent}))
	assert.False(t, trigger.ActionSubjectToPreFireGuards(store.TriggerAction{Type: store.TriggerActionMessage}))
	assert.False(t, trigger.ActionSubjectToPreFireGuards(store.TriggerAction{
		Type:    store.TriggerActionMessage,
		Payload: `{"offline":"queue"}`,
	}))
	assert.True(t, trigger.ActionSubjectToPreFireGuards(store.TriggerAction{
		Type:    store.TriggerActionMessage,
		Payload: `{"offline":"start","template":"triage"}`,
	}))

	assert.True(t, trigger.ActionIsDispatchClass(store.TriggerAction{Type: store.TriggerActionDispatchAgent}))
	assert.True(t, trigger.ActionIsDispatchClass(store.TriggerAction{
		Type:    store.TriggerActionMessage,
		Payload: `{"offline":"start","template":"triage"}`,
	}))
	assert.False(t, trigger.ActionIsDispatchClass(store.TriggerAction{
		Type:    store.TriggerActionMessage,
		Payload: `{"offline":"skip"}`,
	}))
	assert.False(t, trigger.ActionIsDispatchClass(store.TriggerAction{Type: store.TriggerActionExec}))

	assert.True(t, trigger.ActionRequiresReplayProtection(store.TriggerAction{Type: store.TriggerActionDispatchAgent}))
	assert.True(t, trigger.ActionRequiresReplayProtection(store.TriggerAction{Type: store.TriggerActionExec}))
	assert.True(t, trigger.ActionRequiresReplayProtection(store.TriggerAction{
		Type:    store.TriggerActionMessage,
		Payload: `{"offline":"start","template":"triage"}`,
	}))
	assert.False(t, trigger.ActionRequiresReplayProtection(store.TriggerAction{
		Type:    store.TriggerActionMessage,
		Payload: `{"offline":"queue"}`,
	}))

	trigger.RegisterTestActionPolicy(t, "jira.comment", trigger.ActionPolicy{SubjectToPreFireGuards: true})
	assert.True(t, trigger.ActionSubjectToPreFireGuards(store.TriggerAction{Type: "jira.comment"}))
}

func TestDispatcher_SourceKindPolicyDrivesNonGitHubProvider(t *testing.T) {
	ctx := context.Background()
	st := newMemTriggerStore()
	now := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)

	tr := &store.Trigger{
		ID:            "trig-jira-1",
		ProjectID:     "proj-1",
		Name:          "jira-comment-rule",
		SourceKind:    "jira",
		SourceID:      "", // MatchesAnySourceID matches empty source_id
		MatchTypes:    []string{"jira.comment.created"},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"agent_id":"a1","message":"hi"}`,
		Status:        store.TriggerStatusActive,
		CreatedAt:     now,
	}
	st.triggers = append(st.triggers, tr)

	ev := &store.TriggerEvent{
		ID:         "ev-jira-1",
		ProjectID:  "proj-1",
		SourceKind: "jira",
		SourceID:   "cloud-site-42",
		Type:       "jira.comment.created",
		Subject:    "jira:PROJ-1",
		Status:     store.TriggerEventStatusPending,
		ReceivedAt: now,
		OccurredAt: now,
	}
	st.events[ev.ID] = ev

	enabled := false
	authorized := false
	core := &fakeCore{
		fireFn: func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired}
		},
		authorizeSourceFn: func(_ context.Context, _ *store.TriggerEvent) (bool, error) {
			return authorized, nil
		},
	}

	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:  core,
		Store: st,
		SourceKinds: map[string]trigger.SourceKindPolicy{
			"jira": {
				Enabled:                 func(context.Context) bool { return enabled },
				RequiresAssociationAuth: true,
				MatchesAnySourceID:      true,
			},
		},
		Now: func() time.Time { return now },
	})
	require.NoError(t, err)

	payload, err := json.Marshal(trigger.EventQueuePayload{
		Version: trigger.EventQueuePayloadVersion,
		EventID: ev.ID,
	})
	require.NoError(t, err)
	item := durablequeue.Item{Kind: trigger.EventQueueKind, DedupKey: ev.ID, Payload: payload, Attempts: 1}

	// 1. Policy Enabled() == false defers without firing.
	resDisabled := disp.HandleItem(ctx, item, nil)
	assert.False(t, resDisabled.Done)
	assert.False(t, resDisabled.RetryAt.IsZero())
	assert.Empty(t, st.fires)

	// 2. Policy Enabled() == true, RequiresAssociationAuth == true, unauthorized -> refused with ErrFireSourceAssociationUnauthorized.
	enabled = true
	resUnauth := disp.HandleItem(ctx, item, nil)
	assert.True(t, resUnauth.Done)
	require.Len(t, st.fires, 1)
	for _, f := range st.fires {
		assert.Equal(t, store.TriggerFireStatusRefused, f.Status)
		assert.Equal(t, trigger.ErrFireSourceAssociationUnauthorized, f.Error)
	}
}

func TestDispatcher_UnregisteredSourceKindFailsClosed(t *testing.T) {
	ctx := context.Background()
	st := newMemTriggerStore()
	now := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)

	tr := &store.Trigger{
		ID:            "trig-unreg-1",
		ProjectID:     "proj-1",
		Name:          "unregistered-source-rule",
		SourceKind:    "unregistered-provider-xyz",
		SourceID:      "src-1",
		MatchTypes:    []string{"custom.event"},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"agent_id":"a1","message":"hi"}`,
		Status:        store.TriggerStatusActive,
		CreatedAt:     now,
	}
	st.triggers = append(st.triggers, tr)

	ev := &store.TriggerEvent{
		ID:         "ev-unreg-1",
		ProjectID:  "proj-1",
		SourceKind: "unregistered-provider-xyz",
		SourceID:   "src-1",
		Type:       "custom.event",
		Subject:    "custom:1",
		Status:     store.TriggerEventStatusPending,
		ReceivedAt: now,
		OccurredAt: now,
	}
	st.events[ev.ID] = ev

	var fired bool
	core := &fakeCore{
		fireFn: func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
			fired = true
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired}
		},
	}

	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:  core,
		Store: st,
		Now:   func() time.Time { return now },
	})
	require.NoError(t, err)

	payload, err := json.Marshal(trigger.EventQueuePayload{
		Version: trigger.EventQueuePayloadVersion,
		EventID: ev.ID,
	})
	require.NoError(t, err)

	res := disp.HandleItem(ctx, durablequeue.Item{Kind: trigger.EventQueueKind, DedupKey: ev.ID, Payload: payload, Attempts: 1}, nil)
	assert.False(t, res.Done, "unregistered source kind must fail closed, not mark done")
	assert.False(t, res.RetryAt.IsZero(), "unregistered source kind should defer with RetryAt")
	assert.Error(t, res.Err)
	assert.False(t, fired, "unregistered source kind must never fire")
	assert.Empty(t, st.fires)
}
