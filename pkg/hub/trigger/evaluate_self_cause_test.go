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
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

type countingSourceAuth struct {
	calls int
	allow bool
}

func (c *countingSourceAuth) AuthorizeEventSource(_ context.Context, _ *store.TriggerEvent) (bool, error) {
	c.calls++
	return c.allow, nil
}

type captureFireAudit struct {
	records []trigger.FireAuditRecord
}

func (c *captureFireAudit) RecordFire(_ context.Context, rec trigger.FireAuditRecord) {
	c.records = append(c.records, rec)
}

func TestEvaluate_SelfCauseSkippedBeforeAuthorizer(t *testing.T) {
	ctx := context.Background()
	rules, err := triggerrule.NewDefault()
	require.NoError(t, err)

	trigSelf := &store.Trigger{
		ID:         uuid.NewString(),
		ProjectID:  uuid.NewString(),
		Name:       "self-trigger",
		Status:     store.TriggerStatusActive,
		SourceKind: store.TriggerSourceKindAgentLifecycle,
		SourceID:   "proj-1",
		MatchTypes: []string{"agent.stopped"},
		ActionType: store.TriggerActionMessage,
	}
	trigOther := &store.Trigger{
		ID:         uuid.NewString(),
		ProjectID:  trigSelf.ProjectID,
		Name:       "other-trigger",
		Status:     store.TriggerStatusActive,
		SourceKind: store.TriggerSourceKindAgentLifecycle,
		SourceID:   "proj-1",
		MatchTypes: []string{"agent.stopped"},
		ActionType: store.TriggerActionMessage,
	}

	ev := &hubfire.FireEvent{
		ID:         uuid.NewString(),
		ProjectID:  trigSelf.ProjectID,
		SourceKind: store.TriggerSourceKindAgentLifecycle,
		SourceID:   "proj-1",
		Type:       "agent.stopped",
		Subject:    "agent:ag-1",
		OccurredAt: time.Now().UTC(),
		ReceivedAt: time.Now().UTC(),
		Attributes: map[string]string{
			"stage":            "stopped",
			"cause_trigger_id": trigSelf.ID,
			"cause_fire_id":    uuid.NewString(),
			"cause_depth":      "1",
		},
		Origin: string(rulefacts.OriginSystem),
	}

	policy := trigger.SourceKindPolicy{
		RequiresAssociationAuth: true,
		AuthoringSupported:      true,
	}

	// Self-only candidate list: SourceAuthorizer must NOT be called (C4).
	auth := &countingSourceAuth{allow: true}
	res, err := trigger.Evaluate(ctx, trigger.EvalInput{
		Event:    ev,
		Triggers: []*store.Trigger{trigSelf},
		Mode:     trigger.EvalLive,
	}, trigger.EvalDeps{
		Rules:            rules,
		SourcePolicy:     &policy,
		SourceAuthorizer: auth,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, auth.calls, "self-cause skip must happen before SourceAuthorizer")
	require.Len(t, res.Candidates, 1)
	c := res.Candidates[0]
	assert.Equal(t, trigger.CandidateOutcomeSkipped, c.Outcome)
	assert.Equal(t, trigger.CandidateReasonSelfCause, c.Reason)
	assert.Equal(t, trigger.ErrFireSelfCause, c.SkipReason)
	assert.Equal(t, trigger.CandidateReasonSelfCause, c.AuditReason)

	// Mixed list: self skipped, other matches.
	auth2 := &countingSourceAuth{allow: true}
	res2, err := trigger.Evaluate(ctx, trigger.EvalInput{
		Event:    ev,
		Triggers: []*store.Trigger{trigSelf, trigOther},
		Mode:     trigger.EvalLive,
	}, trigger.EvalDeps{
		Rules:            rules,
		SourcePolicy:     &policy,
		SourceAuthorizer: auth2,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, auth2.calls)
	require.Len(t, res2.Candidates, 2)
	assert.Equal(t, trigger.CandidateOutcomeSkipped, res2.Candidates[0].Outcome)
	assert.Equal(t, trigger.CandidateReasonSelfCause, res2.Candidates[0].Reason)
	assert.Equal(t, trigger.CandidateOutcomeMatched, res2.Candidates[1].Outcome)
}

func TestDispatcher_SelfCauseNeutralForAutoPause(t *testing.T) {
	ctx := context.Background()
	st := newMemTriggerStore()
	rules, err := triggerrule.NewDefault()
	require.NoError(t, err)

	const testKind = "test-self-cause-kind"
	trigger.RegisterTestSourceKind(t, testKind, trigger.SourceKindPolicy{
		MetricsLabel:       testKind,
		AuthoringSupported: true,
	})

	projID := uuid.NewString()
	trigID := uuid.NewString()
	require.NoError(t, st.CreateTrigger(ctx, &store.Trigger{
		ID:            trigID,
		ProjectID:     projID,
		Name:          "loop-guarded",
		Status:        store.TriggerStatusActive,
		SourceKind:    testKind,
		SourceID:      projID,
		MatchTypes:    []string{"agent.stopped"},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"target":"coord","body":"stopped"}`,
		SubjectMode:   store.TriggerSubjectModeNew,
	}))

	evID := uuid.NewString()
	now := time.Now().UTC()
	require.NoError(t, st.CreateTriggerEvent(ctx, &store.TriggerEvent{
		ID:         evID,
		ProjectID:  projID,
		SourceKind: testKind,
		SourceID:   projID,
		Type:       "agent.stopped",
		Subject:    "agent:ag-1",
		DedupKey:   "dedup-self-1",
		OccurredAt: now,
		ReceivedAt: now,
		Attributes: map[string]string{
			"stage":            "stopped",
			"cause_trigger_id": trigID,
			"cause_fire_id":    uuid.NewString(),
			"cause_depth":      "1",
		},
		Origin:    string(rulefacts.OriginSystem),
		Status:    store.TriggerEventStatusPending,
		CreatedAt: now,
	}))

	fireCalls := 0
	fc := &fakeCore{
		fireFn: func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
			fireCalls++
			return hubfire.FireOutcome{Status: hubfire.FireStatusFired}
		},
	}
	fc.enabled.Store(true)
	core := &repeatedErrorCaptureCore{fakeCore: fc}
	audit := &captureFireAudit{}
	d, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Store:     st,
		Rules:     rules,
		Core:      core,
		FireAudit: audit,
		Now:       func() time.Time { return now },
	})
	require.NoError(t, err)

	res := d.HandleItem(ctx, durablequeue.Item{
		Seq:       1,
		Kind:      trigger.EventQueueKind,
		DedupKey:  evID,
		ProjectID: projID,
		Payload:   []byte(`{"v":1,"event_id":"` + evID + `"}`),
		Attempts:  1,
	}, nil)
	require.NoError(t, res.Err)
	assert.True(t, res.Done)
	assert.Equal(t, 0, fireCalls, "self-caused event must not invoke Core.Fire")
	assert.Empty(t, core.takeErrCalls(), "C4/#8587: self-cause skip must not invoke RepeatedErrorPolicy")

	gotTrig, err := st.GetTrigger(ctx, trigID)
	require.NoError(t, err)
	assert.Equal(t, 0, gotTrig.ConsecutiveErrorCount, "C4/#8587: ConsecutiveErrorCount must remain 0")

	fires, err := st.ListTriggerFires(ctx, store.TriggerFireFilter{TriggerID: trigID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, fires.Items, 1)
	assert.Equal(t, store.TriggerFireStatusSkipped, fires.Items[0].Status)
	assert.Equal(t, trigger.ErrFireSelfCause, fires.Items[0].Error)

	require.Len(t, audit.records, 1)
	assert.Equal(t, trigger.CandidateReasonSelfCause, audit.records[0].Reason)
	assert.Equal(t, store.TriggerFireStatusSkipped, audit.records[0].Status)
}
