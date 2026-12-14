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

package trigger

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

type noMatchTestCore struct {
	exps map[string]bool
}

func (c *noMatchTestCore) Fire(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
	return hubfire.FireOutcome{Status: hubfire.FireStatusFired}
}

func (c *noMatchTestCore) Experiment(name string) bool {
	return c.exps[name]
}

type noMatchTestStore struct {
	store.TriggerStore
	mu       sync.Mutex
	triggers []store.Trigger
	events   map[string]*store.TriggerEvent
	fires    map[string]*store.TriggerFire
}

func newNoMatchTestStore() *noMatchTestStore {
	return &noMatchTestStore{
		events: make(map[string]*store.TriggerEvent),
		fires:  make(map[string]*store.TriggerFire),
	}
}

func (s *noMatchTestStore) GetTriggerEvent(_ context.Context, id string) (*store.TriggerEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ev, ok := s.events[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *ev
	return &cp, nil
}

func (s *noMatchTestStore) ListTriggers(_ context.Context, filter store.TriggerFilter, _ store.ListOptions) (*store.ListResult[store.Trigger], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.Trigger
	for _, tr := range s.triggers {
		if filter.ProjectID != "" && tr.ProjectID != filter.ProjectID {
			continue
		}
		if filter.SourceKind != "" && tr.SourceKind != filter.SourceKind {
			continue
		}
		if filter.SourceID != "" && tr.SourceID != filter.SourceID {
			continue
		}
		if filter.Status != "" && tr.Status != filter.Status {
			continue
		}
		out = append(out, tr)
	}
	return &store.ListResult[store.Trigger]{Items: out, TotalCount: len(out)}, nil
}

func (s *noMatchTestStore) MarkTriggerEventProcessed(_ context.Context, id string, processedAt time.Time, matchCount, fireCount int, opts ...store.EventProcessedOption) error {
	var summary []byte
	for _, opt := range opts {
		if len(opt.NoMatchSummary) > 0 {
			summary = opt.NoMatchSummary
		}
	}
	if len(summary) > store.MaxTriggerEventNoMatchSummaryBytes {
		return store.ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ev, ok := s.events[id]
	if !ok {
		return store.ErrNotFound
	}
	if ev.Status != store.TriggerEventStatusPending {
		return nil
	}
	ev.Status = store.TriggerEventStatusProcessed
	t := processedAt
	ev.ProcessedAt = &t
	ev.MatchCount = matchCount
	ev.FireCount = fireCount
	if len(summary) > 0 {
		ev.NoMatchSummary = string(summary)
	}
	return nil
}

func (s *noMatchTestStore) ClaimTriggerFire(_ context.Context, fire *store.TriggerFire) (bool, *store.TriggerFire, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *fire
	s.fires[fire.ID] = &cp
	return true, nil, nil
}

func (s *noMatchTestStore) FinishClaimedTriggerFire(_ context.Context, id, status, resultRef, targetAgentID, errMsg string, _ time.Time, _ int, _ ...string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f, ok := s.fires[id]; ok {
		f.Status = status
		f.ResultRef = resultRef
		f.TargetAgentID = targetAgentID
		f.Error = errMsg
	}
	return true, nil
}

func (s *noMatchTestStore) FlushTriggerEventCounters(_ context.Context, _, _ string, _ time.Time, _, _ string, _ ...store.FireCounterOption) error {
	return nil
}

func (s *noMatchTestStore) ListTriggerFires(_ context.Context, _ store.TriggerFireFilter, _ store.ListOptions) (*store.ListResult[store.TriggerFire], error) {
	return &store.ListResult[store.TriggerFire]{}, nil
}

func (s *noMatchTestStore) CountTriggerFiresSince(_ context.Context, _ string, _ time.Time, _ ...string) (int, error) {
	return 0, nil
}

func (s *noMatchTestStore) CountRecentTriggerFires(_ context.Context, _ string, _ time.Time, _ string) (int, error) {
	return 0, nil
}

func (s *noMatchTestStore) HasPendingTriggerFiresForEvent(_ context.Context, _ string) (bool, error) {
	return false, nil
}

func newTestNoMatchDispatcher(t *testing.T, st store.TriggerStore, core *noMatchTestCore, nowFn func() time.Time) *Dispatcher {
	t.Helper()
	celEng, err := celengine.New(triggerrule.Env(), triggerrule.Stage1Limits(), triggerrule.Stage1CacheConfig())
	require.NoError(t, err)
	celDialect, err := ruleengine.NewCELDialect(celEng)
	require.NoError(t, err)
	re := ruleengine.NewEngine()
	require.NoError(t, re.Register(celDialect))
	require.NoError(t, re.AllowConsumerDialects(triggerrule.ConsumerName, ruleengine.Grant(ruleengine.DialectCEL)))
	rules, err := triggerrule.New(re)
	require.NoError(t, err)
	disp, err := NewDispatcher(DispatcherConfig{
		Core:  core,
		Store: st,
		Rules: rules,
		Now:   nowFn,
	})
	require.NoError(t, err)
	return disp
}

func enqueueAndHandleNoMatchEvent(t *testing.T, disp *Dispatcher, st *noMatchTestStore, ev *store.TriggerEvent) durablequeue.Result {
	t.Helper()
	st.mu.Lock()
	cp := *ev
	st.events[ev.ID] = &cp
	st.mu.Unlock()
	payload, err := json.Marshal(EventQueuePayload{Version: EventQueuePayloadVersion, EventID: ev.ID})
	require.NoError(t, err)
	return disp.HandleItem(context.Background(), durablequeue.Item{
		Kind:     EventQueueKind,
		DedupKey: ev.ID,
		Payload:  payload,
	}, nil)
}

func makeNoMatchWebhookEvent(id, epID, evType, payload string, now time.Time) *store.TriggerEvent {
	return &store.TriggerEvent{
		ID:         id,
		ProjectID:  "proj-1",
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   epID,
		Type:       evType,
		Subject:    "webhook:" + epID,
		DedupKey:   "dedup-" + id,
		OccurredAt: now,
		ReceivedAt: now,
		Payload:    payload,
		Status:     store.TriggerEventStatusPending,
		CreatedAt:  now,
	}
}

func TestDispatcher_NoMatchSummary_WrittenOnlyWhenZeroMatchesAndFlagOn(t *testing.T) {
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	st := newNoMatchTestStore()
	st.triggers = []store.Trigger{
		{
			ID:                   "trig-types",
			ProjectID:            "proj-1",
			Name:                 "CANARY_SECRET_NAME_TYPES",
			SourceKind:           store.TriggerSourceKindWebhook,
			SourceID:             "ep-1",
			MatchTypes:           []string{"deploy.started"},
			ActionType:           store.TriggerActionMessage,
			ActionPayload:        `{"agent_id":"a-1","message":"hi"}`,
			Status:               store.TriggerStatusActive,
			InitiatorAttribution: store.InitiatorAttribution{AuthorizationRevision: 3},
			CreatedAt:            now.Add(-2 * time.Minute),
		},
		{
			ID:                   "trig-where",
			ProjectID:            "proj-1",
			Name:                 "CANARY_SECRET_NAME_WHERE",
			SourceKind:           store.TriggerSourceKindWebhook,
			SourceID:             "ep-1",
			MatchTypes:           []string{"webhook.received"},
			MatchRules:           []store.TriggerMatchRule{{Dialect: "cel", Expr: `event.payload.env == "prod"`}},
			ActionType:           store.TriggerActionMessage,
			ActionPayload:        `{"agent_id":"a-1","message":"hi"}`,
			Status:               store.TriggerStatusActive,
			InitiatorAttribution: store.InitiatorAttribution{AuthorizationRevision: 7},
			CreatedAt:            now.Add(-time.Minute),
		},
	}

	core := &noMatchTestCore{exps: map[string]bool{
		experiments.Triggers:            true,
		experiments.TriggerNoMatchTrace: true,
	}}
	disp := newTestNoMatchDispatcher(t, st, core, func() time.Time { return now })

	ev := makeNoMatchWebhookEvent("ev-1", "ep-1", "webhook.received", `{"env":"staging"}`, now)
	res := enqueueAndHandleNoMatchEvent(t, disp, st, ev)
	require.NoError(t, res.Err)
	require.True(t, res.Done)

	got, err := st.GetTriggerEvent(context.Background(), ev.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerEventStatusProcessed, got.Status)
	assert.Equal(t, 0, got.MatchCount)
	require.NotEmpty(t, got.NoMatchSummary)
	assert.NotContains(t, got.NoMatchSummary, "CANARY_SECRET_NAME")
	assert.NotContains(t, got.NoMatchSummary, "staging")
	assert.NotContains(t, got.NoMatchSummary, "hiddenCount")

	var summary NoMatchSummary
	require.NoError(t, json.Unmarshal([]byte(got.NoMatchSummary), &summary))
	assert.Equal(t, 1, summary.Version)
	assert.Equal(t, 2, summary.Evaluated)
	assert.False(t, summary.Sampled)
	assert.False(t, summary.Truncated)
	require.Len(t, summary.Candidates, 2)
	// element_false ranks ahead of types mismatch.
	assert.Equal(t, "trig-where", summary.Candidates[0].TriggerID)
	assert.Equal(t, 7, summary.Candidates[0].Revision)
	assert.Equal(t, CandidateReasonElementFalse, summary.Candidates[0].Reason)
	require.NotNil(t, summary.Candidates[0].RejectedBy)
	assert.Equal(t, 1, summary.Candidates[0].RejectedBy.Index)
	assert.Equal(t, triggerrule.MatchClassFalse, summary.Candidates[0].RejectedBy.Class)

	assert.Equal(t, "trig-types", summary.Candidates[1].TriggerID)
	assert.Equal(t, CandidateReasonTypes, summary.Candidates[1].Reason)
	assert.Nil(t, summary.Candidates[1].RejectedBy)
}

func TestDispatcher_NoMatchSummary_NotWrittenOnMatchedEvent(t *testing.T) {
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	st := newNoMatchTestStore()
	st.triggers = []store.Trigger{
		{
			ID:            "trig-match",
			ProjectID:     "proj-1",
			Name:          "matches",
			SourceKind:    store.TriggerSourceKindWebhook,
			SourceID:      "ep-1",
			MatchTypes:    []string{"webhook.received"},
			ActionType:    store.TriggerActionMessage,
			ActionPayload: `{"agent_id":"a-1","message":"hi"}`,
			Status:        store.TriggerStatusActive,
			CreatedAt:     now.Add(-time.Minute),
		},
		{
			ID:            "trig-miss",
			ProjectID:     "proj-1",
			Name:          "misses",
			SourceKind:    store.TriggerSourceKindWebhook,
			SourceID:      "ep-1",
			MatchTypes:    []string{"other.type"},
			ActionType:    store.TriggerActionMessage,
			ActionPayload: `{"agent_id":"a-1","message":"hi"}`,
			Status:        store.TriggerStatusActive,
			CreatedAt:     now,
		},
	}
	core := &noMatchTestCore{exps: map[string]bool{
		experiments.Triggers:            true,
		experiments.TriggerNoMatchTrace: true,
	}}
	disp := newTestNoMatchDispatcher(t, st, core, func() time.Time { return now })

	ev := makeNoMatchWebhookEvent("ev-matched", "ep-1", "webhook.received", `{"ok":true}`, now)
	res := enqueueAndHandleNoMatchEvent(t, disp, st, ev)
	require.NoError(t, res.Err)
	require.True(t, res.Done)

	got, err := st.GetTriggerEvent(context.Background(), ev.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.MatchCount)
	assert.Empty(t, got.NoMatchSummary, "matched events must never persist a no_match_summary")
}

func TestDispatcher_NoMatchSummary_NotWrittenWhenZeroCandidates(t *testing.T) {
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	st := newNoMatchTestStore()
	core := &noMatchTestCore{exps: map[string]bool{
		experiments.Triggers:            true,
		experiments.TriggerNoMatchTrace: true,
	}}
	disp := newTestNoMatchDispatcher(t, st, core, func() time.Time { return now })

	ev := makeNoMatchWebhookEvent("ev-zero", "ep-1", "webhook.received", `{}`, now)
	res := enqueueAndHandleNoMatchEvent(t, disp, st, ev)
	require.NoError(t, res.Err)
	require.True(t, res.Done)

	got, err := st.GetTriggerEvent(context.Background(), ev.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, got.MatchCount)
	assert.Empty(t, got.NoMatchSummary, "events with zero evaluated candidates must not write a summary")
}

func TestDispatcher_NoMatchSummary_NotWrittenWhenFlagOff(t *testing.T) {
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	st := newNoMatchTestStore()
	st.triggers = []store.Trigger{
		{
			ID:            "trig-1",
			ProjectID:     "proj-1",
			Name:          "t1",
			SourceKind:    store.TriggerSourceKindWebhook,
			SourceID:      "ep-1",
			MatchTypes:    []string{"other.event"},
			ActionType:    store.TriggerActionMessage,
			ActionPayload: `{"agent_id":"a-1","message":"hi"}`,
			Status:        store.TriggerStatusActive,
			CreatedAt:     now,
		},
	}
	core := &noMatchTestCore{exps: map[string]bool{
		experiments.Triggers:            true,
		experiments.TriggerNoMatchTrace: false,
	}}
	disp := newTestNoMatchDispatcher(t, st, core, func() time.Time { return now })

	ev := makeNoMatchWebhookEvent("ev-off", "ep-1", "webhook.received", `{}`, now)
	res := enqueueAndHandleNoMatchEvent(t, disp, st, ev)
	require.NoError(t, res.Err)
	require.True(t, res.Done)

	got, err := st.GetTriggerEvent(context.Background(), ev.ID)
	require.NoError(t, err)
	assert.Empty(t, got.NoMatchSummary, "summary must not be written when hub.trigger_no_match_trace is off")
}

func TestDispatcher_NoMatchSummary_DegradesToSampledBeyondLimit(t *testing.T) {
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	st := newNoMatchTestStore()
	st.triggers = []store.Trigger{
		{
			ID:            "trig-1",
			ProjectID:     "proj-1",
			Name:          "t1",
			SourceKind:    store.TriggerSourceKindWebhook,
			SourceID:      "ep-noisy",
			MatchTypes:    []string{"other.event"},
			ActionType:    store.TriggerActionMessage,
			ActionPayload: `{"agent_id":"a-1","message":"hi"}`,
			Status:        store.TriggerStatusActive,
			CreatedAt:     now,
		},
	}
	core := &noMatchTestCore{exps: map[string]bool{
		experiments.Triggers:            true,
		experiments.TriggerNoMatchTrace: true,
	}}
	disp := newTestNoMatchDispatcher(t, st, core, func() time.Time { return now })

	for i := 0; i < DefaultNoMatchSummaryLimitPerWindow; i++ {
		ev := makeNoMatchWebhookEvent(fmt.Sprintf("ev-%02d", i), "ep-noisy", "webhook.received", `{}`, now)
		res := enqueueAndHandleNoMatchEvent(t, disp, st, ev)
		require.NoError(t, res.Err)
		require.True(t, res.Done)
		got, err := st.GetTriggerEvent(context.Background(), ev.ID)
		require.NoError(t, err)
		var s NoMatchSummary
		require.NoError(t, json.Unmarshal([]byte(got.NoMatchSummary), &s))
		assert.False(t, s.Sampled, "event %d within 60/10m limit must not be sampled", i+1)
		assert.Len(t, s.Candidates, 1)
	}

	// 61st event within the same 10-minute window degrades to sampled:true.
	ev61 := makeNoMatchWebhookEvent("ev-61", "ep-noisy", "webhook.received", `{}`, now)
	res := enqueueAndHandleNoMatchEvent(t, disp, st, ev61)
	require.NoError(t, res.Err)
	require.True(t, res.Done)
	got61, err := st.GetTriggerEvent(context.Background(), ev61.ID)
	require.NoError(t, err)
	assert.JSONEq(t, `{"v":1,"evaluated":1,"sampled":true}`, got61.NoMatchSummary)
}

func TestDispatcher_NoMatchSummary_DropsOversizeWithoutBlockingProcessing(t *testing.T) {
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	st := newNoMatchTestStore()
	st.triggers = []store.Trigger{
		{
			ID:            "trig-1",
			ProjectID:     "proj-1",
			Name:          "t1",
			SourceKind:    store.TriggerSourceKindWebhook,
			SourceID:      "ep-1",
			MatchTypes:    []string{"other.event"},
			ActionType:    store.TriggerActionMessage,
			ActionPayload: `{"agent_id":"a-1","message":"hi"}`,
			Status:        store.TriggerStatusActive,
			CreatedAt:     now,
		},
	}
	core := &noMatchTestCore{exps: map[string]bool{
		experiments.Triggers:            true,
		experiments.TriggerNoMatchTrace: true,
	}}
	disp := newTestNoMatchDispatcher(t, st, core, func() time.Time { return now })
	// Force an oversize return from the summary builder (arch C2):
	// dispatcher must drop it with a warning and still mark the event processed.
	disp.noMatchSummaryFn = func(_ []CandidateTrace, _, _ int) ([]byte, bool) {
		return bytes.Repeat([]byte("x"), store.MaxTriggerEventNoMatchSummaryBytes+1), true
	}

	ev := makeNoMatchWebhookEvent("ev-oversize", "ep-1", "webhook.received", `{}`, now)
	res := enqueueAndHandleNoMatchEvent(t, disp, st, ev)
	require.NoError(t, res.Err)
	require.True(t, res.Done)

	got, err := st.GetTriggerEvent(context.Background(), ev.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerEventStatusProcessed, got.Status)
	assert.Equal(t, 0, got.MatchCount)
	assert.Empty(t, got.NoMatchSummary, "oversize summary must be dropped rather than failing MarkTriggerEventProcessed")
}

type spyNoMatchMetrics struct {
	mu      sync.Mutex
	total   map[string]int
	sampled map[string]int
}

func newSpyNoMatchMetrics() *spyNoMatchMetrics {
	return &spyNoMatchMetrics{
		total:   make(map[string]int),
		sampled: make(map[string]int),
	}
}

func (s *spyNoMatchMetrics) RecordTriggerFire(_, _, _ string) {}

func (s *spyNoMatchMetrics) RecordNoMatchEvent(sourceKind string, sampled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.total[sourceKind]++
	if sampled {
		s.sampled[sourceKind]++
	}
}

func TestDispatcher_NoMatchMetrics_RecordsTotalAndSampled(t *testing.T) {
	now := time.Date(2026, 12, 14, 3, 0, 0, 0, time.UTC)
	st := newNoMatchTestStore()
	st.triggers = []store.Trigger{
		{
			ID:            "trig-1",
			ProjectID:     "proj-1",
			Name:          "t1",
			SourceKind:    store.TriggerSourceKindWebhook,
			SourceID:      "ep-1",
			MatchTypes:    []string{"other.event"},
			ActionType:    store.TriggerActionMessage,
			ActionPayload: `{"agent_id":"a-1","message":"hi"}`,
			Status:        store.TriggerStatusActive,
			CreatedAt:     now,
		},
	}
	core := &noMatchTestCore{exps: map[string]bool{
		experiments.Triggers:            true,
		experiments.TriggerNoMatchTrace: true,
	}}
	metrics := newSpyNoMatchMetrics()
	disp := newTestNoMatchDispatcher(t, st, core, func() time.Time { return now })
	disp.metrics = metrics
	disp.noMatchLimiter = newNoMatchLimiter(2, DefaultNoMatchSummaryWindow, DefaultNoMatchLimiterMaxEntries)

	// Two non-sampled no-match events.
	for i := 0; i < 2; i++ {
		ev := makeNoMatchWebhookEvent(fmt.Sprintf("ev-ok-%d", i), "ep-1", "webhook.received", `{}`, now)
		res := enqueueAndHandleNoMatchEvent(t, disp, st, ev)
		require.NoError(t, res.Err)
		require.True(t, res.Done)
	}
	assert.Equal(t, 2, metrics.total[store.TriggerSourceKindWebhook])
	assert.Equal(t, 0, metrics.sampled[store.TriggerSourceKindWebhook])

	// 3rd event hits the limiter -> increments both total and sampled.
	evSampled := makeNoMatchWebhookEvent("ev-sampled", "ep-1", "webhook.received", `{}`, now)
	res := enqueueAndHandleNoMatchEvent(t, disp, st, evSampled)
	require.NoError(t, res.Err)
	require.True(t, res.Done)
	assert.Equal(t, 3, metrics.total[store.TriggerSourceKindWebhook])
	assert.Equal(t, 1, metrics.sampled[store.TriggerSourceKindWebhook])

	// Matched event does not increment no-match counters.
	evMatch := makeNoMatchWebhookEvent("ev-match", "ep-1", "other.event", `{}`, now)
	res = enqueueAndHandleNoMatchEvent(t, disp, st, evMatch)
	require.NoError(t, res.Err)
	require.True(t, res.Done)
	assert.Equal(t, 3, metrics.total[store.TriggerSourceKindWebhook])
	assert.Equal(t, 1, metrics.sampled[store.TriggerSourceKindWebhook])

	// Oversize-dropped summary is not persisted and must not increment counters.
	disp.noMatchLimiter = newNoMatchLimiter(5, DefaultNoMatchSummaryWindow, DefaultNoMatchLimiterMaxEntries)
	disp.noMatchSummaryFn = func(_ []CandidateTrace, _, _ int) ([]byte, bool) {
		return bytes.Repeat([]byte("x"), store.MaxTriggerEventNoMatchSummaryBytes+1), true
	}
	evOversize := makeNoMatchWebhookEvent("ev-oversize-m", "ep-1", "webhook.received", `{}`, now)
	res = enqueueAndHandleNoMatchEvent(t, disp, st, evOversize)
	require.NoError(t, res.Err)
	require.True(t, res.Done)
	assert.Equal(t, 3, metrics.total[store.TriggerSourceKindWebhook])
	assert.Equal(t, 1, metrics.sampled[store.TriggerSourceKindWebhook])

	// Flag off does not increment counters.
	disp.noMatchSummaryFn = BuildNoMatchSummary
	core.exps[experiments.TriggerNoMatchTrace] = false
	evFlagOff := makeNoMatchWebhookEvent("ev-flag-off", "ep-1", "webhook.received", `{}`, now)
	res = enqueueAndHandleNoMatchEvent(t, disp, st, evFlagOff)
	require.NoError(t, res.Err)
	require.True(t, res.Done)
	assert.Equal(t, 3, metrics.total[store.TriggerSourceKindWebhook])
	assert.Equal(t, 1, metrics.sampled[store.TriggerSourceKindWebhook])
}

type failingMarkNoMatchStore struct {
	*noMatchTestStore
	markErr     error
	markCalls   int
	lastSummary []byte
}

func (s *failingMarkNoMatchStore) MarkTriggerEventProcessed(_ context.Context, _ string, _ time.Time, _, _ int, opts ...store.EventProcessedOption) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markCalls++
	s.lastSummary = nil
	for _, opt := range opts {
		if len(opt.NoMatchSummary) > 0 {
			s.lastSummary = append([]byte(nil), opt.NoMatchSummary...)
		}
	}
	return s.markErr
}

func TestDispatcher_NoMatchMetrics_NotRecordedWhenMarkFails(t *testing.T) {
	now := time.Date(2026, 12, 14, 3, 0, 0, 0, time.UTC)

	tests := []struct {
		name     string
		markErr  error
		sampled  bool
		wantErr  bool
		wantDone bool
	}{
		{
			name:     "non_sampled_store_error",
			markErr:  errors.New("db write failed"),
			sampled:  false,
			wantErr:  true,
			wantDone: false,
		},
		{
			name:     "sampled_store_error",
			markErr:  errors.New("db write failed"),
			sampled:  true,
			wantErr:  true,
			wantDone: false,
		},
		{
			name:     "err_not_found",
			markErr:  store.ErrNotFound,
			sampled:  false,
			wantErr:  false,
			wantDone: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			baseStore := newNoMatchTestStore()
			baseStore.triggers = []store.Trigger{
				{
					ID:            "trig-1",
					ProjectID:     "proj-1",
					Name:          "t1",
					SourceKind:    store.TriggerSourceKindWebhook,
					SourceID:      "ep-1",
					MatchTypes:    []string{"other.event"},
					ActionType:    store.TriggerActionMessage,
					ActionPayload: `{"agent_id":"a-1","message":"hi"}`,
					Status:        store.TriggerStatusActive,
					CreatedAt:     now,
				},
			}
			wrappedStore := &failingMarkNoMatchStore{
				noMatchTestStore: baseStore,
				markErr:          tc.markErr,
			}
			core := &noMatchTestCore{exps: map[string]bool{
				experiments.Triggers:            true,
				experiments.TriggerNoMatchTrace: true,
			}}
			metrics := newSpyNoMatchMetrics()
			disp := newTestNoMatchDispatcher(t, wrappedStore, core, func() time.Time { return now })
			disp.metrics = metrics
			if tc.sampled {
				disp.noMatchLimiter = newNoMatchLimiter(1, DefaultNoMatchSummaryWindow, DefaultNoMatchLimiterMaxEntries)
				require.True(t, disp.noMatchLimiter.Allow("proj-1", store.TriggerSourceKindWebhook, "ep-1", now))
			}

			ev := makeNoMatchWebhookEvent("ev-"+tc.name, "ep-1", "webhook.received", `{}`, now)
			res := enqueueAndHandleNoMatchEvent(t, disp, baseStore, ev)
			if tc.wantErr {
				assert.Error(t, res.Err)
			} else {
				assert.NoError(t, res.Err)
			}
			assert.Equal(t, tc.wantDone, res.Done)

			// Confirm the no-match summary was built and passed to MarkTriggerEventProcessed.
			require.Equal(t, 1, wrappedStore.markCalls)
			require.NotEmpty(t, wrappedStore.lastSummary)
			var summary NoMatchSummary
			require.NoError(t, json.Unmarshal(wrappedStore.lastSummary, &summary))
			assert.Equal(t, tc.sampled, summary.Sampled)

			// Counters must remain zero when MarkTriggerEventProcessed does not succeed.
			assert.Equal(t, 0, metrics.total[store.TriggerSourceKindWebhook])
			assert.Equal(t, 0, metrics.sampled[store.TriggerSourceKindWebhook])
		})
	}
}
