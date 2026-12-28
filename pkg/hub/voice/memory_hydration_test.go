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

package voice

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/voicememory"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
)

type stubMemoryStore struct {
	MemoryStore
	listFn func(ctx context.Context, ownerUserID string, now time.Time) (voicememory.ListResult, error)
}

func (s *stubMemoryStore) ListVoiceMemory(ctx context.Context, ownerUserID string, now time.Time) (voicememory.ListResult, error) {
	if s.listFn != nil {
		return s.listFn(ctx, ownerUserID, now)
	}
	return s.MemoryStore.ListVoiceMemory(ctx, ownerUserID, now)
}

type fakeVoiceMemoryDeps struct {
	*fakeDeps
	mu         sync.RWMutex
	memEnabled bool
	memStore   MemoryStore
	directory  []voiceproto.DirectoryAgent
	projects   map[string]string
	agents     map[string]string
	memWakeCh  chan MemoryWake
}

func (d *fakeVoiceMemoryDeps) ListAuthorizedDirectory(_ context.Context, _ AuthSnapshot) ([]voiceproto.DirectoryAgent, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.directory, nil
}

func (d *fakeVoiceMemoryDeps) MemoryExperimentEnabled() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.memEnabled
}
func (d *fakeVoiceMemoryDeps) MemoryStore() MemoryStore { return d.memStore }
func (d *fakeVoiceMemoryDeps) CheckMemoryProjectRead(_ context.Context, _ AuthSnapshot, projectID string) (bool, string) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	lbl, ok := d.projects[projectID]
	return ok, lbl
}
func (d *fakeVoiceMemoryDeps) CheckMemoryAgentRead(_ context.Context, _ AuthSnapshot, agentID string) (bool, string) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	lbl, ok := d.agents[agentID]
	return ok, lbl
}
func (d *fakeVoiceMemoryDeps) SubscribeMemoryInvalidations(_ string) (<-chan MemoryWake, func()) {
	return d.memWakeCh, func() {}
}

func TestHydrateVoiceMemory_RankingBoundsAuthzAndDegradation(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 2, 0, 0, 0, time.UTC)
	snap := AuthSnapshot{UserID: "user-1"}

	projAlpha := uuid.NewString()
	projBeta := uuid.NewString()
	projRevoked := uuid.NewString()
	agentOK := uuid.NewString()
	agentRevoked := uuid.NewString()

	entries := []voicememory.Entry{
		{ID: "e-unpinned-1", Kind: voicememory.KindFact, NormalizedKey: "k1", NormalizedValue: "v1", DisplayText: "Unpinned 1", RefKind: voicememory.RefKindNone, UpdatedAt: now.Add(-1 * time.Minute)},
		{ID: "e-unpinned-2", Kind: voicememory.KindFact, NormalizedKey: "k2", NormalizedValue: "v2", DisplayText: "Unpinned 2", RefKind: voicememory.RefKindNone, UpdatedAt: now.Add(-2 * time.Minute)},
		{ID: "e-unpinned-3", Kind: voicememory.KindFact, NormalizedKey: "k3", NormalizedValue: "v3", DisplayText: "Unpinned 3", RefKind: voicememory.RefKindNone, UpdatedAt: now.Add(-3 * time.Minute)},
		{ID: "e-pinned-g1", Kind: voicememory.KindPreference, NormalizedKey: "style", NormalizedValue: "concise", DisplayText: "Concise", RefKind: voicememory.RefKindNone, Pinned: true, UpdatedAt: now.Add(-4 * time.Minute)},
		{ID: "e-alpha-1", ProjectID: projAlpha, ScopeKey: projAlpha, Kind: voicememory.KindAlias, NormalizedKey: "release team", NormalizedValue: "Atlas", DisplayText: "Alpha Atlas", RefKind: voicememory.RefKindAgent, RefID: agentOK, Pinned: false, UpdatedAt: now.Add(-5 * time.Minute)},
		{ID: "e-alpha-revoked-ref", ProjectID: projAlpha, ScopeKey: projAlpha, Kind: voicememory.KindAlias, NormalizedKey: "ops", NormalizedValue: "Ghost", DisplayText: "Revoked agent", RefKind: voicememory.RefKindAgent, RefID: agentRevoked, Pinned: true, UpdatedAt: now},
		{ID: "e-beta-1", ProjectID: projBeta, ScopeKey: projBeta, Kind: voicememory.KindFact, NormalizedKey: "beta", NormalizedValue: "val", DisplayText: "Beta fact", RefKind: voicememory.RefKindNone, UpdatedAt: now},
		{ID: "e-revoked-proj", ProjectID: projRevoked, ScopeKey: projRevoked, Kind: voicememory.KindFact, NormalizedKey: "secret", NormalizedValue: "val", DisplayText: "Revoked proj", RefKind: voicememory.RefKindNone, UpdatedAt: now},
	}

	deps := &fakeVoiceMemoryDeps{
		memEnabled: true,
		memStore: &stubMemoryStore{
			listFn: func(_ context.Context, _ string, _ time.Time) (voicememory.ListResult, error) {
				return voicememory.ListResult{
					State:   voicememory.State{OwnerUserID: "user-1", MemoryVersion: 7, Paused: false},
					Entries: entries,
				}, nil
			},
		},
		projects: map[string]string{projAlpha: "Alpha", projBeta: "Beta"},
		agents:   map[string]string{agentOK: "Atlas"},
	}

	// 1. With deliberately selected projAlpha: pinned global -> projAlpha -> unpinned global,
	// capped at 5 entries, unauthorized entries excluded, non-focused projBeta excluded.
	got := HydrateVoiceMemory(ctx, deps, snap, projAlpha, memory.DefaultConfig(), now)
	assert.Equal(t, memory.StateActive, got.State)
	assert.Equal(t, int64(7), got.Version)
	require.Len(t, got.Entries, 5)
	assert.Equal(t, "e-pinned-g1", got.Entries[0].ID)
	assert.Equal(t, "e-alpha-1", got.Entries[1].ID)
	assert.Equal(t, "e-unpinned-1", got.Entries[2].ID)
	assert.Equal(t, "e-unpinned-2", got.Entries[3].ID)
	assert.Equal(t, "e-unpinned-3", got.Entries[4].ID)
	assert.LessOrEqual(t, got.EstimatedTokens, memory.DefaultMaxStartupTokens)
	assert.Greater(t, got.SerializedBytes, 0)

	// 2. Without focused project: NO project-scoped entries are preloaded.
	gotUnfocused := HydrateVoiceMemory(ctx, deps, snap, "", memory.DefaultConfig(), now)
	require.Len(t, gotUnfocused.Entries, 4)
	for _, e := range gotUnfocused.Entries {
		assert.Empty(t, e.ProjectID, "project entry must not preload when unfocused")
	}

	// 3. Slow read (> HydrationTimeout) -> degraded_slow (non-blocking).
	slowDeps := &fakeVoiceMemoryDeps{
		memEnabled: true,
		memStore: &stubMemoryStore{
			listFn: func(lctx context.Context, _ string, _ time.Time) (voicememory.ListResult, error) {
				<-lctx.Done()
				return voicememory.ListResult{}, lctx.Err()
			},
		},
	}
	slowCfg := memory.DefaultConfig()
	slowCfg.HydrationTimeout = 25 * time.Millisecond
	gotSlow := HydrateVoiceMemory(ctx, slowDeps, snap, "", slowCfg, now)
	assert.Equal(t, memory.StateDegradedSlow, gotSlow.State)
	assert.Empty(t, gotSlow.Entries)

	// 4. Storage error -> unavailable.
	errDeps := &fakeVoiceMemoryDeps{
		memEnabled: true,
		memStore: &stubMemoryStore{
			listFn: func(_ context.Context, _ string, _ time.Time) (voicememory.ListResult, error) {
				return voicememory.ListResult{}, errors.New("db down")
			},
		},
	}
	gotErr := HydrateVoiceMemory(ctx, errDeps, snap, "", memory.DefaultConfig(), now)
	assert.Equal(t, memory.StateUnavailable, gotErr.State)

	// 5. Paused -> paused with 0 entries loaded.
	pausedDeps := &fakeVoiceMemoryDeps{
		memEnabled: true,
		memStore: &stubMemoryStore{
			listFn: func(_ context.Context, _ string, _ time.Time) (voicememory.ListResult, error) {
				return voicememory.ListResult{
					State:   voicememory.State{OwnerUserID: "user-1", MemoryVersion: 9, Paused: true},
					Entries: entries,
				}, nil
			},
		},
	}
	gotPaused := HydrateVoiceMemory(ctx, pausedDeps, snap, projAlpha, memory.DefaultConfig(), now)
	assert.Equal(t, memory.StatePaused, gotPaused.State)
	assert.Equal(t, int64(9), gotPaused.Version)
	assert.Equal(t, 0, gotPaused.LoadedCount)
	assert.Empty(t, gotPaused.Entries)
}

func TestVoiceHandlerMemory_EndToEndProposeCancelSaveAndAtLimitRetry(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	u, err := client.User.Create().SetEmail("vm-e2e@example.com").SetDisplayName("E2E User").Save(ctx)
	require.NoError(t, err)

	now := time.Date(2026, 12, 23, 2, 0, 0, 0, time.UTC)
	st := entadapter.NewVoiceMemoryStore(client)
	memWakeCh := make(chan MemoryWake, 8)

	// Loopback Gemini server that emits propose_memory on each turn.
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var turnMu sync.Mutex
	turnIdx := 0
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, uerr := upgrader.Upgrade(w, r, nil)
		if uerr != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		var setup json.RawMessage
		if err := conn.ReadJSON(&setup); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})

		for {
			var msg json.RawMessage
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			// Wait for activityEnd or clientContent.
			if !strings.Contains(string(msg), "activityEnd") && !strings.Contains(string(msg), "clientContent") {
				continue
			}
			turnMu.Lock()
			turnIdx++
			cur := turnIdx
			turnMu.Unlock()

			key := fmt.Sprintf("alias %d", cur)
			val := fmt.Sprintf("Target %d", cur)
			_ = conn.WriteJSON(map[string]any{
				"toolCall": map[string]any{
					"functionCalls": []map[string]any{
						{
							"id":   fmt.Sprintf("fc_%d", cur),
							"name": "propose_memory",
							"args": map[string]any{
								"kind":         "alias",
								"key":          key,
								"value":        val,
								"display_text": fmt.Sprintf("By %s I mean %s", key, val),
								"scope_hint":   "global",
							},
						},
					},
				},
			})
			return
		}
	}))
	defer geminiSrv.Close()

	baseDeps := newFakeDeps()
	baseDeps.admit = func(*http.Request) AdmitResult {
		return AdmitResult{Status: http.StatusOK, Snapshot: AuthSnapshot{UserID: u.ID.String()}}
	}
	vDeps := &fakeVoiceMemoryDeps{
		fakeDeps:   baseDeps,
		memEnabled: true,
		memStore:   st,
		memWakeCh:  memWakeCh,
	}

	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeGemini
	cfg.Gemini = GeminiProviderConfig{
		EndpointURL:             "ws" + strings.TrimPrefix(geminiSrv.URL, "http"),
		CredentialLookup:        gemini.StaticCredentialLookup("test-key"),
		AllowInsecureLoopbackWS: true,
		TurnTimeout:             5 * time.Second,
	}
	cfg.Clock = func() time.Time { return now }

	wsHandler := NewHandler(vDeps, cfg)
	wsSrv := httptest.NewServer(wsHandler)
	defer wsSrv.Close()

	// Wire MemoryHandler directly to wsHandler.Registry() as the concrete ProposalVerifier!
	httpDeps := &fakeMemoryHandlerDeps{
		store:      st,
		expEnabled: true,
		admit:      AdmitResult{Status: http.StatusOK, Snapshot: AuthSnapshot{UserID: u.ID.String()}},
		originOK:   true,
		verifier:   wsHandler.Registry(),
		now:        now,
	}
	memHTTP := NewMemoryHandler(httpDeps)

	// Connect browser WS negotiating scion.voice.v1.ext + capability "memory".
	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http")
	dialer := websocket.Dialer{Subprotocols: []string{SubprotocolV1Ext, SubprotocolV1FeedTimeZone, SubprotocolV1}}
	hdr := http.Header{"Origin": {wsSrv.URL}}
	conn, resp, err := dialer.Dial(wsURL, hdr)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	assert.Equal(t, SubprotocolV1Ext, resp.Header.Get("Sec-WebSocket-Protocol"))

	sendJSON := func(msg voiceproto.Message) {
		raw, merr := voiceproto.MarshalMessage(msg)
		require.NoError(t, merr)
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, raw))
	}
	readUntil := func(wantType voiceproto.MessageType) voiceproto.Message {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		for {
			mt, data, rerr := conn.ReadMessage()
			require.NoError(t, rerr)
			if mt != websocket.TextMessage {
				continue
			}
			msg, uerr := voiceproto.UnmarshalMessage(data)
			require.NoError(t, uerr)
			if msg.MessageType() == wantType {
				return msg
			}
		}
	}

	// Send session.hello requesting memory capability.
	sendJSON(voiceproto.SessionHelloMessage{
		V:            voiceproto.ProtocolVersion,
		Type:         voiceproto.TypeSessionHello,
		ClientKind:   voiceproto.ClientKindWeb,
		Audio:        voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityMemory},
	})
	ready := readUntil(voiceproto.TypeSessionReady).(voiceproto.SessionReadyMessage)
	assert.True(t, ready.HasCapability(voiceproto.CapabilityMemory))
	status := readUntil(voiceproto.TypeMemoryStatus).(voiceproto.MemoryStatusMessage)
	assert.Equal(t, memory.StateEmpty, status.State)

	sendTurn := func(uttID string, streamID uint32) voiceproto.MemoryProposalMessage {
		sendJSON(voiceproto.InputStartMessage{
			V:           voiceproto.ProtocolVersion,
			Type:        voiceproto.TypeInputStart,
			Epoch:       ready.Epoch,
			UtteranceID: uttID,
			StreamID:    streamID,
			Trigger:     voiceproto.TriggerPTT,
			Audio:       voiceproto.DefaultAudioFormat(),
		})
		frameBytes, ferr := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
			Version:  voiceproto.ProtocolVersion,
			Kind:     voiceproto.FrameKindInput,
			StreamID: streamID,
			Epoch:    ready.Epoch,
			Sequence: 0,
			Payload:  make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()),
		})
		require.NoError(t, ferr)
		require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, frameBytes))
		sendJSON(voiceproto.InputEndMessage{
			V:           voiceproto.ProtocolVersion,
			Type:        voiceproto.TypeInputEnd,
			Epoch:       ready.Epoch,
			UtteranceID: uttID,
			StreamID:    streamID,
			Disposition: voiceproto.InputDispositionCommit,
			Reason:      voiceproto.InputEndRelease,
		})
		return readUntil(voiceproto.TypeMemoryProposal).(voiceproto.MemoryProposalMessage)
	}

	postMemory := func(payload map[string]any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		require.NoError(t, json.NewEncoder(&buf).Encode(payload))
		req := httptest.NewRequest(http.MethodPost, "/api/v1/voice/memory", &buf)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		memHTTP.HandleCreate(rec, req)
		return rec
	}

	// 1. Proposal 1 -> Cancel -> late Save returns 409 proposal_invalidated with 0 writes.
	prop1 := sendTurn("utt_1", 1)
	assert.Equal(t, "alias 1", prop1.Key)
	sendJSON(voiceproto.CardActionMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeCardAction,
		Epoch:      ready.Epoch,
		ProposalID: prop1.ProposalID,
		Action:     voiceproto.CardActionCancelMemory,
	})
	// Wait deterministically for the WS read loop to process cancel_memory, then
	// verify late Save returns 409 proposal_invalidated with 0 writes.
	require.Eventually(t, func() bool {
		canceled := false
		wsHandler.Registry().ForEachUserSession(u.ID.String(), func(srec *SessionRecord) {
			if srec.Session != nil && srec.Session.ProposalState(prop1.ProposalID) == voiceproto.ProposalStateCanceled {
				canceled = true
			}
		})
		return canceled
	}, 2*time.Second, 10*time.Millisecond)
	rec := postMemory(map[string]any{
		"kind": prop1.Kind, "key": prop1.Key, "value": prop1.Value, "display_text": prop1.DisplayText,
		"scope": "global", "proposal_id": prop1.ProposalID, "proposal_memory_version": prop1.ProposalMemoryVersion,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), "proposal_invalidated")
	listedAfterCancel, err := st.ListVoiceMemory(ctx, u.ID.String(), now)
	require.NoError(t, err)
	assert.Empty(t, listedAfterCancel.Entries, "canceled proposal must write zero rows")

	// 2. Proposal 2 -> Save succeeds with 201 voice_confirmed.
	prop2 := sendTurn("utt_2", 2)
	rec = postMemory(map[string]any{
		"kind": prop2.Kind, "key": prop2.Key, "value": prop2.Value, "display_text": prop2.DisplayText,
		"scope": "global", "proposal_id": prop2.ProposalID, "proposal_memory_version": prop2.ProposalMemoryVersion,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var saved2 MemoryMutationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &saved2))
	assert.Equal(t, "voice_confirmed", saved2.Entry.SourceKind)

	// 3. Fill up to 20 entries, then trigger Proposal 3 -> first Save hits
	// 409 memory_limit_reached, replacement retry with SAME proposal_id succeeds (201 voice_confirmed).
	actor := voicememory.AuditActor{PrincipalKind: "user", PrincipalID: u.ID.String(), ExecutorKind: "http", ExecutorID: "test"}
	for i := 1; i < voicememory.MaxSavedEntries; i++ {
		_, cerr := st.CreateVoiceMemoryEntry(ctx, voicememory.CreateInput{
			OwnerUserID:     u.ID.String(),
			Kind:            voicememory.KindFact,
			NormalizedKey:   fmt.Sprintf("filler-%d", i),
			NormalizedValue: "v",
			DisplayText:     "Filler",
			RefKind:         voicememory.RefKindNone,
			SourceKind:      voicememory.SourceKindWebManual,
			Actor:           actor,
		}, now)
		require.NoError(t, cerr)
	}
	// Trigger Layer 1 push invalidation so session memoryVersion catches up to DB version.
	stVer, err := st.GetVoiceMemoryVersion(ctx, u.ID.String())
	require.NoError(t, err)
	memWakeCh <- MemoryWake{OwnerUserID: u.ID.String(), MemoryVersion: stVer.MemoryVersion, Reason: "updated"}
	_ = readUntil(voiceproto.TypeMemoryInvalidated)
	_ = readUntil(voiceproto.TypeMemoryStatus)

	prop3 := sendTurn("utt_3", 3)
	assert.True(t, prop3.AtLimit)

	rec = postMemory(map[string]any{
		"kind": prop3.Kind, "key": prop3.Key, "value": prop3.Value, "display_text": prop3.DisplayText,
		"scope": "global", "proposal_id": prop3.ProposalID, "proposal_memory_version": prop3.ProposalMemoryVersion,
	})
	require.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), "memory_limit_reached")

	// Replacement retry with SAME proposal_id succeeds!
	rec = postMemory(map[string]any{
		"kind": prop3.Kind, "key": prop3.Key, "value": prop3.Value, "display_text": prop3.DisplayText,
		"scope": "global", "proposal_id": prop3.ProposalID, "proposal_memory_version": prop3.ProposalMemoryVersion,
		"replace_entry_id": saved2.Entry.ID, "replace_revision": saved2.Entry.Revision,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var saved3 MemoryMutationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &saved3))
	assert.Equal(t, "voice_confirmed", saved3.Entry.SourceKind)
}

func TestVoiceHandlerMemory_ReconnectOffToOnFencesRevokedAccess(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	u, err := client.User.Create().SetEmail("vm-reconn-offon@example.com").SetDisplayName("OffOn User").Save(ctx)
	require.NoError(t, err)
	projID := uuid.NewString()

	now := time.Date(2026, 12, 23, 4, 0, 0, 0, time.UTC)
	st := entadapter.NewVoiceMemoryStore(client)
	actor := voicememory.AuditActor{PrincipalKind: "user", PrincipalID: u.ID.String(), ExecutorKind: "http", ExecutorID: "test"}
	_, err = st.CreateVoiceMemoryEntry(ctx, voicememory.CreateInput{
		OwnerUserID:     u.ID.String(),
		Kind:            voicememory.KindAlias,
		NormalizedKey:   "release team",
		NormalizedValue: "Alpha",
		DisplayText:     "By release team I mean Alpha",
		RefKind:         voicememory.RefKindProject,
		RefID:           projID,
		SourceKind:      voicememory.SourceKindWebManual,
		Actor:           actor,
	}, now)
	require.NoError(t, err)

	turnEntered := make(chan struct{})
	releaseTurn := make(chan struct{})
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, uerr := upgrader.Upgrade(w, r, nil)
		if uerr != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		var setup json.RawMessage
		if err := conn.ReadJSON(&setup); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		for {
			var msg json.RawMessage
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			if !strings.Contains(string(msg), "activityEnd") && !strings.Contains(string(msg), "clientContent") {
				continue
			}
			close(turnEntered)
			<-releaseTurn
			_ = conn.WriteJSON(map[string]any{
				"serverContent": map[string]any{
					"outputTranscription": map[string]any{"text": "Which project did you mean, Alpha or Beta?"},
					"turnComplete":        true,
				},
			})
			return
		}
	}))
	defer geminiSrv.Close()

	baseDeps := newFakeDeps()
	baseDeps.admit = func(*http.Request) AdmitResult {
		return AdmitResult{Status: http.StatusOK, Snapshot: AuthSnapshot{UserID: u.ID.String()}}
	}
	vDeps := &fakeVoiceMemoryDeps{
		fakeDeps:   baseDeps,
		memEnabled: true,
		memStore:   st,
		directory: []voiceproto.DirectoryAgent{
			{AgentID: "a1", Project: "Alpha", DisplayName: "Alpha", Allowed: true},
			{AgentID: "a2", Project: "Beta", DisplayName: "Beta", Allowed: true},
		},
		projects:  map[string]string{projID: "Alpha"},
		memWakeCh: make(chan MemoryWake, 4),
	}

	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeGemini
	cfg.Gemini = GeminiProviderConfig{
		EndpointURL:             "ws" + strings.TrimPrefix(geminiSrv.URL, "http"),
		CredentialLookup:        gemini.StaticCredentialLookup("test-key"),
		AllowInsecureLoopbackWS: true,
		TurnTimeout:             5 * time.Second,
	}
	cfg.Clock = func() time.Time { return now }

	wsHandler := NewHandler(vDeps, cfg)
	wsSrv := httptest.NewServer(wsHandler)
	defer wsSrv.Close()

	dial := func() *websocket.Conn {
		wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http")
		d := websocket.Dialer{Subprotocols: []string{SubprotocolV1Ext, SubprotocolV1}}
		c, _, derr := d.Dial(wsURL, http.Header{"Origin": {wsSrv.URL}})
		require.NoError(t, derr)
		return c
	}
	sendMsg := func(c *websocket.Conn, msg voiceproto.Message) {
		raw, merr := voiceproto.MarshalMessage(msg)
		require.NoError(t, merr)
		require.NoError(t, c.WriteMessage(websocket.TextMessage, raw))
	}
	readMsg := func(c *websocket.Conn) voiceproto.Message {
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		for {
			mt, data, rerr := c.ReadMessage()
			require.NoError(t, rerr)
			if mt != websocket.TextMessage {
				continue
			}
			m, uerr := voiceproto.UnmarshalMessage(data)
			require.NoError(t, uerr)
			return m
		}
	}

	// 1. Initial connection WITHOUT "memory" capability creates retained session.
	conn1 := dial()
	sendMsg(conn1, voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb,
		Audio:      voiceproto.DefaultAudioFormat(),
	})
	ready1 := readMsg(conn1).(voiceproto.SessionReadyMessage)
	assert.False(t, ready1.HasCapability(voiceproto.CapabilityMemory))
	_ = conn1.Close()

	// 2. Reattach to the SAME session_id WITH "memory" capability -> loads memory and has Layer-3 fence.
	conn2 := dial()
	defer func() { _ = conn2.Close() }()
	sendMsg(conn2, voiceproto.SessionHelloMessage{
		V:            voiceproto.ProtocolVersion,
		Type:         voiceproto.TypeSessionHello,
		SessionID:    ready1.SessionID,
		ClientKind:   voiceproto.ClientKindWeb,
		Audio:        voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityMemory},
	})
	ready2 := readMsg(conn2).(voiceproto.SessionReadyMessage)
	assert.True(t, ready2.HasCapability(voiceproto.CapabilityMemory))
	status2 := readMsg(conn2).(voiceproto.MemoryStatusMessage)
	assert.Equal(t, memory.StateActive, status2.State)
	assert.Equal(t, 1, status2.LoadedCount)

	// 3. Commit a turn, revoke project access while provider is in flight, then release response.
	sendMsg(conn2, voiceproto.InputStartMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputStart,
		Epoch:       ready2.Epoch,
		UtteranceID: "utt_offon",
		StreamID:    1,
		Trigger:     voiceproto.TriggerPTT,
		Audio:       voiceproto.DefaultAudioFormat(),
	})
	frameBytes, ferr := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
		Version:  voiceproto.ProtocolVersion,
		Kind:     voiceproto.FrameKindInput,
		StreamID: 1,
		Epoch:    ready2.Epoch,
		Sequence: 0,
		Payload:  make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()),
	})
	require.NoError(t, ferr)
	require.NoError(t, conn2.WriteMessage(websocket.BinaryMessage, frameBytes))
	sendMsg(conn2, voiceproto.InputEndMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputEnd,
		Epoch:       ready2.Epoch,
		UtteranceID: "utt_offon",
		StreamID:    1,
		Disposition: voiceproto.InputDispositionCommit,
		Reason:      voiceproto.InputEndRelease,
	})

	<-turnEntered
	vDeps.mu.Lock()
	delete(vDeps.projects, projID)
	vDeps.mu.Unlock()
	close(releaseTurn)

	// Expect memory.invalidated (access_changed) and NO stale answer caption.
	var sawInvalidated bool
	for i := 0; i < 4; i++ {
		m := readMsg(conn2)
		switch msg := m.(type) {
		case voiceproto.MemoryInvalidatedMessage:
			sawInvalidated = true
			assert.Equal(t, voiceproto.MemoryInvalidatedAccessChanged, msg.Reason)
		case voiceproto.CaptionUpdateMessage:
			assert.NotContains(t, msg.Text, "Which project did you mean, Alpha or Beta?")
		}
		if sawInvalidated {
			break
		}
	}
	assert.True(t, sawInvalidated, "Layer-3 VerifyBeforeEmit must fence and invalidate revoked access on off->on reconnect")
}

func TestVoiceHandlerMemory_ReconnectOnOffOnRestoresMemoryAtSameVersion(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	u, err := client.User.Create().SetEmail("vm-reconn-onoffon@example.com").SetDisplayName("OnOffOn User").Save(ctx)
	require.NoError(t, err)

	now := time.Date(2026, 12, 23, 4, 0, 0, 0, time.UTC)
	st := entadapter.NewVoiceMemoryStore(client)
	actor := voicememory.AuditActor{PrincipalKind: "user", PrincipalID: u.ID.String(), ExecutorKind: "http", ExecutorID: "test"}
	_, err = st.CreateVoiceMemoryEntry(ctx, voicememory.CreateInput{
		OwnerUserID:     u.ID.String(),
		Kind:            voicememory.KindPreference,
		NormalizedKey:   "answer style",
		NormalizedValue: "concise",
		DisplayText:     "Keep answers concise",
		RefKind:         voicememory.RefKindNone,
		SourceKind:      voicememory.SourceKindWebManual,
		Actor:           actor,
	}, now)
	require.NoError(t, err)

	var setupMu sync.Mutex
	var lastSetup string
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, uerr := upgrader.Upgrade(w, r, nil)
		if uerr != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		var setup json.RawMessage
		if err := conn.ReadJSON(&setup); err != nil {
			return
		}
		// Isolated speech-synthesis connections carry the renderer prompt, not
		// the planning setup this test inspects.
		if !strings.Contains(string(setup), "speech renderer for Scion Voice Mode") {
			setupMu.Lock()
			lastSetup = string(setup)
			setupMu.Unlock()
		}
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		for {
			var msg json.RawMessage
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			if !strings.Contains(string(msg), "activityEnd") && !strings.Contains(string(msg), "clientContent") {
				continue
			}
			_ = conn.WriteJSON(map[string]any{
				"serverContent": map[string]any{
					"turnComplete": true,
				},
			})
			return
		}
	}))
	defer geminiSrv.Close()

	baseDeps := newFakeDeps()
	baseDeps.admit = func(*http.Request) AdmitResult {
		return AdmitResult{Status: http.StatusOK, Snapshot: AuthSnapshot{UserID: u.ID.String()}}
	}
	vDeps := &fakeVoiceMemoryDeps{
		fakeDeps:   baseDeps,
		memEnabled: true,
		memStore:   st,
		memWakeCh:  make(chan MemoryWake, 4),
	}

	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeGemini
	cfg.Gemini = GeminiProviderConfig{
		EndpointURL:             "ws" + strings.TrimPrefix(geminiSrv.URL, "http"),
		CredentialLookup:        gemini.StaticCredentialLookup("test-key"),
		AllowInsecureLoopbackWS: true,
		TurnTimeout:             5 * time.Second,
	}
	cfg.Clock = func() time.Time { return now }

	wsHandler := NewHandler(vDeps, cfg)
	wsSrv := httptest.NewServer(wsHandler)
	defer wsSrv.Close()

	dial := func() *websocket.Conn {
		wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http")
		d := websocket.Dialer{Subprotocols: []string{SubprotocolV1Ext, SubprotocolV1}}
		c, _, derr := d.Dial(wsURL, http.Header{"Origin": {wsSrv.URL}})
		require.NoError(t, derr)
		return c
	}
	sendMsg := func(c *websocket.Conn, msg voiceproto.Message) {
		raw, merr := voiceproto.MarshalMessage(msg)
		require.NoError(t, merr)
		require.NoError(t, c.WriteMessage(websocket.TextMessage, raw))
	}
	readMsg := func(c *websocket.Conn) voiceproto.Message {
		// Longer than the provider TurnTimeout so a slow turn surfaces the
		// server's own timeout result instead of a client read deadline.
		_ = c.SetReadDeadline(time.Now().Add(15 * time.Second))
		for {
			mt, data, rerr := c.ReadMessage()
			require.NoError(t, rerr)
			if mt != websocket.TextMessage {
				continue
			}
			m, uerr := voiceproto.UnmarshalMessage(data)
			require.NoError(t, uerr)
			return m
		}
	}

	// 1. ON: initial session with "memory" loads entry at memory_version 1.
	conn1 := dial()
	sendMsg(conn1, voiceproto.SessionHelloMessage{
		V:            voiceproto.ProtocolVersion,
		Type:         voiceproto.TypeSessionHello,
		ClientKind:   voiceproto.ClientKindWeb,
		Audio:        voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityMemory},
	})
	ready1 := readMsg(conn1).(voiceproto.SessionReadyMessage)
	status1 := readMsg(conn1).(voiceproto.MemoryStatusMessage)
	assert.Equal(t, memory.StateActive, status1.State)
	assert.Equal(t, 1, status1.LoadedCount)
	assert.Equal(t, int64(1), status1.MemoryVersion)
	_ = conn1.Close()

	// 2. OFF: reattach to same session_id WITHOUT "memory" clears memory context and resets version to 0.
	conn2 := dial()
	sendMsg(conn2, voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		SessionID:  ready1.SessionID,
		ClientKind: voiceproto.ClientKindWeb,
		Audio:      voiceproto.DefaultAudioFormat(),
	})
	ready2 := readMsg(conn2).(voiceproto.SessionReadyMessage)
	assert.False(t, ready2.HasCapability(voiceproto.CapabilityMemory))
	_ = conn2.Close()

	// 3. ON: reattach to same session_id WITH "memory" while DB memory_version is STILL 1.
	conn3 := dial()
	defer func() { _ = conn3.Close() }()
	sendMsg(conn3, voiceproto.SessionHelloMessage{
		V:            voiceproto.ProtocolVersion,
		Type:         voiceproto.TypeSessionHello,
		SessionID:    ready1.SessionID,
		ClientKind:   voiceproto.ClientKindWeb,
		Audio:        voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityMemory},
	})
	ready3 := readMsg(conn3).(voiceproto.SessionReadyMessage)
	assert.True(t, ready3.HasCapability(voiceproto.CapabilityMemory))
	status3 := readMsg(conn3).(voiceproto.MemoryStatusMessage)
	assert.Equal(t, memory.StateActive, status3.State)
	assert.Equal(t, 1, status3.LoadedCount)
	assert.Equal(t, int64(1), status3.MemoryVersion)

	// Send a turn and verify Gemini setup receives UserMemory with the restored entry.
	sendMsg(conn3, voiceproto.InputStartMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputStart,
		Epoch:       ready3.Epoch,
		UtteranceID: "utt_onoffon",
		StreamID:    1,
		Trigger:     voiceproto.TriggerPTT,
		Audio:       voiceproto.DefaultAudioFormat(),
	})
	frameBytes, ferr := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
		Version:  voiceproto.ProtocolVersion,
		Kind:     voiceproto.FrameKindInput,
		StreamID: 1,
		Epoch:    ready3.Epoch,
		Sequence: 0,
		Payload:  make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()),
	})
	require.NoError(t, ferr)
	require.NoError(t, conn3.WriteMessage(websocket.BinaryMessage, frameBytes))
	sendMsg(conn3, voiceproto.InputEndMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputEnd,
		Epoch:       ready3.Epoch,
		UtteranceID: "utt_onoffon",
		StreamID:    1,
		Disposition: voiceproto.InputDispositionCommit,
		Reason:      voiceproto.InputEndRelease,
	})
	_ = readMsg(conn3)

	setupMu.Lock()
	defer setupMu.Unlock()
	assert.Contains(t, lastSetup, "Keep answers concise")
	assert.Contains(t, lastSetup, "propose_memory")
}

type countingMemoryDeps struct {
	*fakeVoiceMemoryDeps
	projCalls  int
	agentCalls int
}

func (c *countingMemoryDeps) CheckMemoryProjectRead(ctx context.Context, snap AuthSnapshot, projectID string) (bool, string) {
	c.projCalls++
	return c.fakeVoiceMemoryDeps.CheckMemoryProjectRead(ctx, snap, projectID)
}

func (c *countingMemoryDeps) CheckMemoryAgentRead(ctx context.Context, snap AuthSnapshot, agentID string) (bool, string) {
	c.agentCalls++
	return c.fakeVoiceMemoryDeps.CheckMemoryAgentRead(ctx, snap, agentID)
}

func TestHydrateVoiceMemory_DeduplicatesAuthzLookups(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	projectID := uuid.NewString()
	agentID := uuid.NewString()

	entries := []voicememory.Entry{
		{ID: "e-1", ProjectID: projectID, ScopeKey: projectID, Kind: voicememory.KindAlias, NormalizedKey: "alias 0", NormalizedValue: "AgentOne", DisplayText: "Alias 0 -> AgentOne", RefKind: voicememory.RefKindAgent, RefID: agentID, UpdatedAt: now},
		{ID: "e-2", ProjectID: projectID, ScopeKey: projectID, Kind: voicememory.KindAlias, NormalizedKey: "alias 1", NormalizedValue: "AgentOne", DisplayText: "Alias 1 -> AgentOne", RefKind: voicememory.RefKindAgent, RefID: agentID, UpdatedAt: now.Add(time.Minute)},
		{ID: "e-3", ProjectID: projectID, ScopeKey: projectID, Kind: voicememory.KindAlias, NormalizedKey: "alias 2", NormalizedValue: "AgentOne", DisplayText: "Alias 2 -> AgentOne", RefKind: voicememory.RefKindAgent, RefID: agentID, UpdatedAt: now.Add(2 * time.Minute)},
		{ID: "e-4", Kind: voicememory.KindFact, NormalizedKey: "main repo", NormalizedValue: "Alpha", DisplayText: "Main repo is Alpha", RefKind: voicememory.RefKindProject, RefID: projectID, UpdatedAt: now.Add(3 * time.Minute)},
	}

	deps := &countingMemoryDeps{
		fakeVoiceMemoryDeps: &fakeVoiceMemoryDeps{
			memEnabled: true,
			memStore: &stubMemoryStore{
				listFn: func(_ context.Context, _ string, _ time.Time) (voicememory.ListResult, error) {
					return voicememory.ListResult{
						State:   voicememory.State{OwnerUserID: "user-1", MemoryVersion: 4},
						Entries: entries,
					}, nil
				},
			},
			projects: map[string]string{projectID: "Alpha"},
			agents:   map[string]string{agentID: "AgentOne"},
		},
	}

	snap := HydrateVoiceMemory(ctx, deps, AuthSnapshot{UserID: "user-1"}, projectID, memory.DefaultConfig(), now)
	assert.Equal(t, memory.StateActive, snap.State)
	assert.Equal(t, 4, snap.LoadedCount)
	assert.Equal(t, 1, deps.projCalls, "expected project authz to be called once per unique project ID")
	assert.Equal(t, 1, deps.agentCalls, "expected agent authz to be called once per unique agent ID")
}
