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

package voiceha

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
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

	hubvoice "github.com/GoogleCloudPlatform/scion/pkg/hub/voice"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// =============================================================================
// Offline loopback provider servers (zero paid calls, zero credentials)
// =============================================================================

type providerTurnScript struct {
	toolName   string
	toolArgs   map[string]any
	answerText string
	blockCh    chan struct{} // closed when provider receives the turn
	releaseCh  chan struct{} // provider waits on this before responding
}

func encodeAudioTag(tag uint32) []byte {
	// 20ms @ 24kHz mono pcm16 = 960 bytes; embed tag in bytes 0..4 so the
	// loopback mock provider deterministically identifies the turn.
	buf := make([]byte, 960)
	binary.LittleEndian.PutUint32(buf[0:4], tag)
	for i := 4; i+1 < len(buf); i += 2 {
		binary.LittleEndian.PutUint16(buf[i:i+2], uint16(0x0100+(i&0xFF)))
	}
	return buf
}

func decodeAudioTag(pcm []byte) uint32 {
	if len(pcm) < 4 {
		return 0
	}
	return binary.LittleEndian.Uint32(pcm[0:4])
}

func makeDeterministicPCM(seed uint32, frames int) []byte {
	out := make([]byte, 960*frames)
	x := seed
	for i := 0; i+1 < len(out); i += 2 {
		x = x*1664525 + 1013904223
		binary.LittleEndian.PutUint16(out[i:i+2], uint16(int16(x>>16)/8))
	}
	return out
}

// mockGeminiServer is an offline loopback Gemini Live WebSocket server used by
// Hub A in the two-Hub cross-provider memory HA test.
type mockGeminiServer struct {
	mu         sync.Mutex
	scripts    map[uint32]providerTurnScript
	setupInsts []string
	byCallID   map[string]uint32
	nextCall   int
	wsURL      string
}

func startMockGeminiServer(t *testing.T) *mockGeminiServer {
	t.Helper()
	m := &mockGeminiServer{
		scripts:  make(map[uint32]providerTurnScript),
		byCallID: make(map[string]uint32),
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		var audio bytes.Buffer
		for {
			var raw map[string]json.RawMessage
			if err := conn.ReadJSON(&raw); err != nil {
				return
			}
			if setupRaw, ok := raw["setup"]; ok {
				var sp struct {
					SystemInstruction *struct {
						Parts []struct {
							Text string `json:"text"`
						} `json:"parts"`
					} `json:"systemInstruction"`
				}
				_ = json.Unmarshal(setupRaw, &sp)
				var inst string
				if sp.SystemInstruction != nil && len(sp.SystemInstruction.Parts) > 0 {
					inst = sp.SystemInstruction.Parts[0].Text
				}
				m.mu.Lock()
				m.setupInsts = append(m.setupInsts, inst)
				m.mu.Unlock()
				_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
				continue
			}
			if trRaw, ok := raw["toolResponse"]; ok {
				var payload struct {
					FunctionResponses []struct {
						ID string `json:"id"`
					} `json:"functionResponses"`
				}
				_ = json.Unmarshal(trRaw, &payload)
				for _, fr := range payload.FunctionResponses {
					m.mu.Lock()
					tag := m.byCallID[fr.ID]
					sc := m.scripts[tag]
					m.mu.Unlock()
					ans := sc.answerText
					if ans == "" {
						ans = "Done."
					}
					pcm := makeDeterministicPCM(0xCAFE1001, 3)
					_ = conn.WriteJSON(map[string]any{
						"serverContent": map[string]any{
							"modelTurn": map[string]any{
								"parts": []map[string]any{{
									"inlineData": map[string]any{
										"mimeType": "audio/pcm;rate=24000",
										"data":     base64.StdEncoding.EncodeToString(pcm),
									},
								}},
							},
							"outputTranscription": map[string]any{"text": ans},
							"turnComplete":        true,
						},
					})
				}
				continue
			}
			rtRaw, ok := raw["realtimeInput"]
			if !ok {
				continue
			}
			var rt struct {
				Audio *struct {
					Data string `json:"data"`
				} `json:"audio"`
				ActivityEnd json.RawMessage `json:"activityEnd"`
			}
			if err := json.Unmarshal(rtRaw, &rt); err != nil {
				return
			}
			if rt.Audio != nil {
				dec, _ := base64.StdEncoding.DecodeString(rt.Audio.Data)
				audio.Write(dec)
				continue
			}
			if len(rt.ActivityEnd) > 0 {
				tag := decodeAudioTag(audio.Bytes())
				audio.Reset()
				m.mu.Lock()
				m.nextCall++
				callID := fmt.Sprintf("g_ha_%d", m.nextCall)
				m.byCallID[callID] = tag
				sc := m.scripts[tag]
				m.mu.Unlock()

				if sc.blockCh != nil {
					select {
					case <-sc.blockCh:
					default:
						close(sc.blockCh)
					}
				}
				if sc.releaseCh != nil {
					<-sc.releaseCh
				}
				if sc.toolName != "" {
					_ = conn.WriteJSON(map[string]any{
						"toolCall": map[string]any{
							"functionCalls": []map[string]any{{
								"id":   callID,
								"name": sc.toolName,
								"args": sc.toolArgs,
							}},
						},
					})
					continue
				}
				ans := sc.answerText
				if ans == "" {
					ans = "Acknowledged."
				}
				pcm := makeDeterministicPCM(0xCAFE1002, 3)
				_ = conn.WriteJSON(map[string]any{
					"serverContent": map[string]any{
						"modelTurn": map[string]any{
							"parts": []map[string]any{{
								"inlineData": map[string]any{
									"mimeType": "audio/pcm;rate=24000",
									"data":     base64.StdEncoding.EncodeToString(pcm),
								},
							}},
						},
						"outputTranscription": map[string]any{"text": ans},
						"turnComplete":        true,
					},
				})
			}
		}
	}))
	t.Cleanup(srv.Close)
	m.wsURL = "ws" + strings.TrimPrefix(srv.URL, "http")
	return m
}

func (m *mockGeminiServer) setScript(tag uint32, sc providerTurnScript) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.scripts[tag] = sc
}

func (m *mockGeminiServer) lastInstruction() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.setupInsts) == 0 {
		return ""
	}
	return m.setupInsts[len(m.setupInsts)-1]
}

// mockOpenAIServer is an offline loopback OpenAI Realtime WebSocket server used
// by Hub B in the two-Hub cross-provider memory HA test.
type mockOpenAIServer struct {
	mu            sync.Mutex
	scripts       map[uint32]providerTurnScript
	sessionInsts  []string
	planningInsts []string
	byCallID      map[string]uint32
	seq           int
	wsURL         string
}

func startMockOpenAIServer(t *testing.T) *mockOpenAIServer {
	t.Helper()
	m := &mockOpenAIServer{
		scripts:  make(map[uint32]providerTurnScript),
		byCallID: make(map[string]uint32),
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.WriteJSON(map[string]any{"type": "session.created", "session": map[string]any{"type": "realtime"}})

		var audio bytes.Buffer
		var awaitingAnswer bool
		var answerTag uint32
		for {
			var raw map[string]json.RawMessage
			if err := conn.ReadJSON(&raw); err != nil {
				return
			}
			var typ string
			_ = json.Unmarshal(raw["type"], &typ)
			switch typ {
			case "session.update":
				var su struct {
					Session struct {
						Instructions string `json:"instructions"`
					} `json:"session"`
				}
				buf, _ := json.Marshal(raw)
				_ = json.Unmarshal(buf, &su)
				m.mu.Lock()
				m.sessionInsts = append(m.sessionInsts, su.Session.Instructions)
				if !strings.Contains(su.Session.Instructions, "You are a speech renderer") {
					m.planningInsts = append(m.planningInsts, su.Session.Instructions)
				}
				m.mu.Unlock()
				_ = conn.WriteJSON(map[string]any{"type": "session.updated", "session": map[string]any{"type": "realtime"}})
			case "input_audio_buffer.append":
				var ap struct {
					Audio string `json:"audio"`
				}
				buf, _ := json.Marshal(raw)
				_ = json.Unmarshal(buf, &ap)
				dec, _ := base64.StdEncoding.DecodeString(ap.Audio)
				audio.Write(dec)
			case "input_audio_buffer.commit":
				_ = conn.WriteJSON(map[string]any{"type": "input_audio_buffer.committed"})
			case "conversation.item.create":
				var ci struct {
					Item struct {
						Type    string `json:"type"`
						CallID  string `json:"call_id"`
						Content []struct {
							Text string `json:"text"`
						} `json:"content"`
					} `json:"item"`
				}
				buf, _ := json.Marshal(raw)
				_ = json.Unmarshal(buf, &ci)
				if ci.Item.Type == "function_call_output" {
					m.mu.Lock()
					answerTag = m.byCallID[ci.Item.CallID]
					m.mu.Unlock()
					awaitingAnswer = true
				} else if ci.Item.Type == "message" {
					// Isolated Synthesize() connection: speak the provided text verbatim.
					answerTag = 0
					if len(ci.Item.Content) > 0 && ci.Item.Content[0].Text != "" {
						m.mu.Lock()
						m.scripts[0] = providerTurnScript{answerText: ci.Item.Content[0].Text}
						m.mu.Unlock()
					}
					awaitingAnswer = true
				}
			case "response.create":
				m.mu.Lock()
				m.seq++
				respID := fmt.Sprintf("resp_o_%04d", m.seq)
				if awaitingAnswer {
					awaitingAnswer = false
					sc := m.scripts[answerTag]
					m.mu.Unlock()
					ans := sc.answerText
					if ans == "" {
						ans = "Done."
					}
					pcm := makeDeterministicPCM(0xCAFE2001, 3)
					_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": respID}})
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": respID, "delta": base64.StdEncoding.EncodeToString(pcm)})
					_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.delta", "response_id": respID, "delta": ans})
					_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": respID, "status": "completed"}})
					continue
				}
				tag := decodeAudioTag(audio.Bytes())
				audio.Reset()
				sc := m.scripts[tag]
				callID := fmt.Sprintf("o_ha_%d", m.seq)
				m.byCallID[callID] = tag
				m.mu.Unlock()

				if sc.blockCh != nil {
					select {
					case <-sc.blockCh:
					default:
						close(sc.blockCh)
					}
				}
				if sc.releaseCh != nil {
					<-sc.releaseCh
				}
				if sc.toolName != "" {
					argsJSON, _ := json.Marshal(sc.toolArgs)
					if len(argsJSON) == 0 || string(argsJSON) == "null" {
						argsJSON = []byte("{}")
					}
					_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": respID}})
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.output_item.added",
						"response_id": respID,
						"item": map[string]any{
							"id":      "item_" + callID,
							"type":    "function_call",
							"call_id": callID,
							"name":    sc.toolName,
						},
					})
					_ = conn.WriteJSON(map[string]any{
						"type":        "response.function_call_arguments.done",
						"response_id": respID,
						"item_id":     "item_" + callID,
						"call_id":     callID,
						"name":        sc.toolName,
						"arguments":   string(argsJSON),
					})
					_ = conn.WriteJSON(map[string]any{
						"type": "response.done",
						"response": map[string]any{
							"id":     respID,
							"status": "completed",
							"output": []map[string]any{{
								"id":        "item_" + callID,
								"type":      "function_call",
								"call_id":   callID,
								"name":      sc.toolName,
								"arguments": string(argsJSON),
							}},
						},
					})
					continue
				}
				ans := sc.answerText
				if ans == "" {
					ans = "Acknowledged."
				}
				pcm := makeDeterministicPCM(0xCAFE2002, 3)
				_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": respID}})
				_ = conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "response_id": respID, "delta": base64.StdEncoding.EncodeToString(pcm)})
				_ = conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.delta", "response_id": respID, "delta": ans})
				_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": respID, "status": "completed"}})
			}
		}
	}))
	t.Cleanup(srv.Close)
	m.wsURL = "ws" + strings.TrimPrefix(srv.URL, "http")
	return m
}

func (m *mockOpenAIServer) setScript(tag uint32, sc providerTurnScript) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.scripts[tag] = sc
}

func (m *mockOpenAIServer) instructionCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.planningInsts)
}

func (m *mockOpenAIServer) lastInstruction() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.planningInsts) == 0 {
		return ""
	}
	return m.planningInsts[len(m.planningInsts)-1]
}

// =============================================================================
// Voice Memory HA Helpers
// =============================================================================

func enableVoiceMemoryExperiments(t *testing.T, hubA, hubB *HubProc) {
	t.Helper()
	status, raw := hubA.DoJSON(http.MethodGet, "/api/v1/admin/experiments", hubA.DevToken, nil, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var expState map[string]any
	require.NoError(t, json.Unmarshal(raw, &expState))
	status, raw = hubA.DoJSON(http.MethodPut, "/api/v1/admin/experiments", hubA.DevToken, nil, map[string]any{
		"expected_revision": expState["revision"],
		"overrides": map[string]any{
			"hub.voice_mode":   true,
			"hub.voice_recall": true,
			"hub.voice_memory": true,
		},
	})
	require.Equal(t, http.StatusOK, status, string(raw))

	for _, h := range []*HubProc{hubA, hubB} {
		deadline := time.Now().Add(30 * time.Second)
		for {
			st, body := h.DoJSON(http.MethodGet, "/api/v1/admin/experiments", h.DevToken, nil, nil)
			if st == http.StatusOK {
				var state struct {
					Experiments []struct {
						Name    string `json:"name"`
						Enabled bool   `json:"enabled"`
					} `json:"experiments"`
				}
				if json.Unmarshal(body, &state) == nil {
					var vm, vr, mem bool
					for _, e := range state.Experiments {
						if e.Name == "hub.voice_mode" && e.Enabled {
							vm = true
						}
						if e.Name == "hub.voice_recall" && e.Enabled {
							vr = true
						}
						if e.Name == "hub.voice_memory" && e.Enabled {
							mem = true
						}
					}
					if vm && vr && mem {
						break
					}
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s did not observe hub.voice_mode + hub.voice_recall + hub.voice_memory enabled within 30s", h.Name)
			}
			time.Sleep(150 * time.Millisecond)
		}
	}
}

func dialMemoryWS(t *testing.T, h *HubProc, userToken, deviceID string) (*VoiceWSClient, voiceproto.SessionReadyMessage, voiceproto.MemoryStatusMessage) {
	t.Helper()
	ws := DialVoiceWS(t, h, userToken)
	ws.SendControl(voiceproto.SessionHelloMessage{
		V:             voiceproto.ProtocolVersion,
		Type:          voiceproto.TypeSessionHello,
		ClientKind:    voiceproto.ClientKindWeb,
		Audio:         voiceproto.DefaultAudioFormat(),
		Capabilities:  []string{voiceproto.CapabilityContinuity, voiceproto.CapabilityMemory, "recall"},
		DeviceID:      deviceID,
		ClaimPlayback: true,
		Visible:       true,
		AudioReady:    true,
	})
	ready := ReadUntilType[voiceproto.SessionReadyMessage](t, ws, voiceproto.TypeSessionReady, 15*time.Second)
	require.True(t, ready.HasCapability(voiceproto.CapabilityMemory), "Hub %s must grant memory capability", h.Name)
	memStatus := ReadUntilType[voiceproto.MemoryStatusMessage](t, ws, voiceproto.TypeMemoryStatus, 15*time.Second)
	return ws, ready, memStatus
}

func sendTaggedVoiceTurn(t *testing.T, ws *VoiceWSClient, epoch uint64, uttID string, streamID uint32, tag uint32) {
	t.Helper()
	ws.SendControl(voiceproto.InputStartMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputStart,
		Epoch:       epoch,
		UtteranceID: uttID,
		StreamID:    streamID,
		Trigger:     voiceproto.TriggerPTT,
		Audio:       voiceproto.DefaultAudioFormat(),
	})
	frame := voiceproto.AudioFrame{
		Version:  voiceproto.ProtocolVersion,
		Kind:     voiceproto.FrameKindInput,
		StreamID: streamID,
		Epoch:    epoch,
		Sequence: 1,
		Payload:  encodeAudioTag(tag),
	}
	raw, err := voiceproto.EncodeAudioFrame(frame)
	require.NoError(t, err)
	require.NoError(t, ws.Conn.WriteMessage(websocket.BinaryMessage, raw))
	ws.SendControl(voiceproto.InputEndMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputEnd,
		Epoch:       epoch,
		UtteranceID: uttID,
		StreamID:    streamID,
		Disposition: voiceproto.InputDispositionCommit,
		Reason:      voiceproto.InputEndRelease,
	})
}

func clearAllMemory(t *testing.T, h *HubProc, userToken string) {
	t.Helper()
	// Ensure unpaused first so subsequent creates succeed.
	st, raw := h.DoJSON(http.MethodPut, "/api/v1/voice/memory/pause", userToken, nil, map[string]any{"paused": false})
	require.Equal(t, http.StatusOK, st, string(raw))
	st, raw = h.DoJSON(http.MethodPost, "/api/v1/voice/memory/clear", userToken, nil, map[string]any{"confirm": true})
	require.Equal(t, http.StatusOK, st, string(raw))
}

func listMemoryHTTP(t *testing.T, h *HubProc, userToken string) (int, hubvoice.MemoryListResponse, []byte) {
	t.Helper()
	st, raw := h.DoJSON(http.MethodGet, "/api/v1/voice/memory", userToken, nil, nil)
	var resp hubvoice.MemoryListResponse
	if st == http.StatusOK {
		require.NoError(t, json.Unmarshal(raw, &resp), string(raw))
	}
	return st, resp, raw
}

func countAllMessages(t *testing.T, sqlDB *sql.DB) int {
	t.Helper()
	var n int
	require.NoError(t, sqlDB.QueryRow("SELECT COUNT(*) FROM messages").Scan(&n))
	return n
}

func countMemoryEntries(t *testing.T, sqlDB *sql.DB, ownerUserID string) int {
	t.Helper()
	var n int
	require.NoError(t, sqlDB.QueryRow("SELECT COUNT(*) FROM voice_memory_entries WHERE owner_user_id = $1", ownerUserID).Scan(&n))
	return n
}

// =============================================================================
// Two-Hub PostgreSQL Offline Memory HA Proof (vm-mo-design.md §10.2, 1-9)
// =============================================================================

// TestVoiceMemory_TwoProcessHA_Postgres validates all 9 Voice Mode personal
// memory HA scenarios across two real Hub OS processes sharing PostgreSQL:
//   - Hub A configured with Gemini Live adapter (loopback mock WS)
//   - Hub B configured with OpenAI Realtime adapter (loopback mock WS)
//
// Zero paid calls, zero live credentials. Skipped cleanly when neither
// SCION_TEST_POSTGRES_URL nor SCION_TEST_POSTGRES_DSN is set.
func TestVoiceMemory_TwoProcessHA_Postgres(t *testing.T) {
	adminURL := PostgresAdminURL()
	if adminURL == "" {
		t.Skip("set SCION_TEST_POSTGRES_URL (or SCION_TEST_POSTGRES_DSN) to run two-process PostgreSQL Voice Memory HA proof")
	}

	backend, sqlDB := CreateTempPostgresDB(t, adminURL)
	sharedHome := t.TempDir()

	mockGemini := startMockGeminiServer(t)
	mockOpenAI := startMockOpenAIServer(t)

	hubA := StartHub(t, StartHubConfig{
		Name:    "hub-A-gemini",
		Backend: backend,
		Home:    sharedHome,
		ExtraEnv: []string{
			"SCION_HUB_VOICE_PROVIDER=gemini",
			"SCION_HUB_VOICE_GEMINI_ENDPOINT=" + mockGemini.wsURL,
			"GEMINI_API_KEY=offline-test-gemini-key",
		},
	})
	hubB := StartHub(t, StartHubConfig{
		Name:    "hub-B-openai",
		Backend: backend,
		Home:    sharedHome,
		ExtraEnv: []string{
			"SCION_HUB_VOICE_PROVIDER=openai",
			"SCION_HUB_VOICE_OPENAI_ENDPOINT=" + mockOpenAI.wsURL,
			"OPENAI_API_KEY=offline-test-openai-key",
		},
	})

	enableVoiceMemoryExperiments(t, hubA, hubB)

	cs, _ := backend.OpenCompositeStore(t)
	ctx := context.Background()

	// Seed Alice (member) with an explicit project-member RoleBinding on Project Alpha.
	alice := CreateHumanUser(t, cs, testSessionSecret, "alice-memha@example.com", "Alice", store.UserRoleMember)

	// Seed Project Alpha, grant Alice project-member access, seed Agent Atlas,
	// Alice's personal delegate, and a real dated reply from Atlas.
	alphaID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   alphaID,
		Name: "Alpha",
		Slug: "alpha",
	}))
	memberRoleDef, err := cs.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	grantAlphaAccess := func(t *testing.T) string {
		t.Helper()
		rb, gErr := cs.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: memberRoleDef.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      alice.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          alphaID,
			CreatedBy:        "test",
		})
		require.NoError(t, gErr)
		return rb.ID
	}
	alphaBindingID := grantAlphaAccess(t)
	atlasID := uuid.NewString()
	require.NoError(t, cs.CreateAgent(ctx, &store.Agent{
		ID:          atlasID,
		Slug:        "atlas",
		Name:        "Atlas",
		ProjectID:   alphaID,
		Phase:       "running",
		MessageMode: store.MessageModeProject,
	}))
	del, err := cs.GetOrCreatePersonalDelegate(ctx, alice.ID)
	require.NoError(t, err)

	convID := uuid.NewString()
	replyMsgID := uuid.NewString()
	replyRowID := uuid.NewString()
	require.NoError(t, cs.CreateMessage(ctx, &store.Message{
		ID:             replyMsgID,
		ProjectID:      alphaID,
		ConversationID: convID,
		Sender:         "agent:atlas",
		SenderID:       atlasID,
		Recipient:      "delegate:" + del.ID,
		RecipientID:    del.ID,
		Msg:            "I expect the report by three.",
		Type:           "message",
		DispatchState:  "delivered",
	}))
	require.NoError(t, cs.EnqueueDelegateReply(ctx, &store.DelegatePendingReply{
		ID:              replyRowID,
		DelegateID:      del.ID,
		OwnerUserID:     alice.ID,
		ConversationID:  convID,
		MessageID:       replyMsgID,
		SenderAgentID:   atlasID,
		SenderAgentSlug: "atlas",
		ProjectID:       alphaID,
		State:           store.DelegateReplyStateAcknowledged,
	}, store.DefaultMaxDelegatePendingReplies))
	// EnqueueDelegateReply always inserts as "pending"; mark acknowledged so Hub B
	// does not auto-play it on every session connect while ReadRecall still sees it.
	_, err = sqlDB.Exec("UPDATE delegate_pending_replies SET state = 'acknowledged' WHERE id = $1", replyRowID)
	require.NoError(t, err)

	// -------------------------------------------------------------------------
	// Scenario 1: Cross-Hub, cross-provider round trip (Hub A Gemini -> Hub B OpenAI)
	// -------------------------------------------------------------------------
	var savedAliasID string
	t.Run("scenario1_cross_hub_cross_provider_roundtrip", func(t *testing.T) {
		const (
			tagPropose uint32 = 0x1001
			tagRecall  uint32 = 0x1002
		)
		mockGemini.setScript(tagPropose, providerTurnScript{
			toolName: "propose_memory",
			toolArgs: map[string]any{
				"kind":         "alias",
				"key":          "release team",
				"value":        "Atlas",
				"display_text": "release team → Atlas",
				"scope_hint":   "global",
			},
			answerText: "I prepared a preview to remember release team as Atlas.",
		})
		mockOpenAI.setScript(tagRecall, providerTurnScript{
			toolName: recall.ToolName,
			toolArgs: map[string]any{
				"facts": []map[string]any{{
					"kind":        string(recall.KindReplies),
					"target_hint": "release team",
					"limit":       3,
				}},
			},
			answerText: "Atlas said, 'I expect the report by three.'",
		})

		msgsBefore := countAllMessages(t, sqlDB)

		// 1. Connect to Hub A (Gemini) and trigger propose_memory.
		wsA, readyA, stA := dialMemoryWS(t, hubA, alice.Token, "vd_s1_hubA")
		assert.Equal(t, memory.StateEmpty, stA.State)
		sendTaggedVoiceTurn(t, wsA, readyA.Epoch, "utt-s1-propose", 1, tagPropose)

		prop := ReadUntilType[voiceproto.MemoryProposalMessage](t, wsA, voiceproto.TypeMemoryProposal, 15*time.Second)
		assert.Equal(t, "alias", prop.Kind)
		assert.Equal(t, "release team", prop.Key)
		assert.Equal(t, "Atlas", prop.Value)
		assert.Equal(t, "global", prop.Scope)
		assert.NotEmpty(t, prop.ProposalID)
		assert.Equal(t, 0, countMemoryEntries(t, sqlDB, alice.ID), "propose_memory must perform 0 DB writes before Save")

		// 2. Confirm Save on Hub A bound to proposal_id.
		st, raw := hubA.DoJSON(http.MethodPost, "/api/v1/voice/memory", alice.Token, nil, map[string]any{
			"kind":                    prop.Kind,
			"key":                     prop.Key,
			"value":                   prop.Value,
			"display_text":            prop.DisplayText,
			"scope":                   "global",
			"proposal_id":             prop.ProposalID,
			"proposal_memory_version": prop.ProposalMemoryVersion,
		})
		require.Equal(t, http.StatusCreated, st, string(raw))
		var mutResp hubvoice.MemoryMutationResponse
		require.NoError(t, json.Unmarshal(raw, &mutResp))
		assert.Equal(t, "voice_confirmed", mutResp.Entry.SourceKind)
		assert.GreaterOrEqual(t, mutResp.MemoryVersion, int64(1))
		savedAliasID = mutResp.Entry.ID
		_ = wsA.Conn.Close()

		// 3. Start a fresh WS session on Hub B (OpenAI) and recall via alias.
		wsB, readyB, stB := dialMemoryWS(t, hubB, alice.Token, "vd_s1_hubB")
		assert.Equal(t, memory.StateActive, stB.State)
		assert.Equal(t, 1, stB.LoadedCount)
		assert.Equal(t, mutResp.MemoryVersion, stB.MemoryVersion)

		sendTaggedVoiceTurn(t, wsB, readyB.Epoch, "utt-s1-recall", 1, tagRecall)

		// Read answer.source frames until grounded state arrives.
		var grounded voiceproto.AnswerSourceMessage
		deadline := time.Now().Add(15 * time.Second)
		for {
			rem := time.Until(deadline)
			require.Positive(t, rem, "timed out waiting for grounded answer.source on Hub B")
			as := ReadUntilType[voiceproto.AnswerSourceMessage](t, wsB, voiceproto.TypeAnswerSource, rem)
			if as.State.CarriesSources() {
				grounded = as
				break
			}
		}
		require.NotEmpty(t, grounded.MemoryUsed, "answer.source must include memory_used when alias resolved recall")
		assert.Equal(t, savedAliasID, grounded.MemoryUsed[0].EntryID)
		assert.Equal(t, "release team", grounded.MemoryUsed[0].Key)
		assert.Equal(t, "Atlas", grounded.MemoryUsed[0].Value)
		require.NotEmpty(t, grounded.Sources, "dated reply source must be emitted separately from memory_used")
		assert.Equal(t, "atlas", strings.ToLower(grounded.Sources[0].Agent))

		// Verify OpenAI received hydrated memory in session.update instructions.
		assert.Contains(t, mockOpenAI.lastInstruction(), "release team")

		// Verify 0 outbound messages were sent.
		assert.Equal(t, msgsBefore, countAllMessages(t, sqlDB), "recall must send 0 messages")
		_ = wsB.Conn.Close()
	})

	// -------------------------------------------------------------------------
	// Scenario 2: Mid-flight Forget across Hubs (LISTEN/NOTIFY -> discard before speech/caption)
	// -------------------------------------------------------------------------
	t.Run("scenario2_midflight_forget_across_hubs", func(t *testing.T) {
		require.NotEmpty(t, savedAliasID)
		const (
			tagHoldRecall uint32 = 0x2001
			tagAfterTurn  uint32 = 0x2002
		)
		blockCh := make(chan struct{})
		releaseCh := make(chan struct{})
		mockOpenAI.setScript(tagHoldRecall, providerTurnScript{
			toolName: recall.ToolName,
			toolArgs: map[string]any{
				"facts": []map[string]any{{
					"kind":        string(recall.KindReplies),
					"target_hint": "release team",
					"limit":       3,
				}},
			},
			answerText: "STALE_ANSWER_BY_THREE",
			blockCh:    blockCh,
			releaseCh:  releaseCh,
		})
		mockOpenAI.setScript(tagAfterTurn, providerTurnScript{
			toolName:   "list_memory",
			answerText: "Clean post-forget turn.",
		})

		wsB, readyB, stB := dialMemoryWS(t, hubB, alice.Token, "vd_s2_hubB")
		require.Equal(t, memory.StateActive, stB.State)
		instCountBefore := mockOpenAI.instructionCount()

		// Start recall turn on Hub B and wait until mockOpenAI holds the response.
		sendTaggedVoiceTurn(t, wsB, readyB.Epoch, "utt-s2-inflight", 1, tagHoldRecall)
		select {
		case <-blockCh:
		case <-time.After(15 * time.Second):
			t.Fatal("timed out waiting for Hub B recall turn to reach OpenAI mock")
		}

		// Forget the alias on Hub A while Hub B's turn is in flight.
		st, raw := hubA.DoJSON(http.MethodDelete, "/api/v1/voice/memory/"+savedAliasID, alice.Token, nil, nil)
		require.Equal(t, http.StatusOK, st, string(raw))

		// Wait for Postgres LISTEN/NOTIFY to deliver memory.invalidated to Hub B.
		inv := ReadUntilType[voiceproto.MemoryInvalidatedMessage](t, wsB, voiceproto.TypeMemoryInvalidated, 15*time.Second)
		assert.Equal(t, voiceproto.MemoryInvalidatedForgotten, inv.Reason)

		// Release the held provider response and verify Hub B discards stale answer
		// (zero binary audio and zero caption containing STALE_ANSWER_BY_THREE).
		close(releaseCh)
		seen := AssertNoBinaryFor(t, wsB, 800*time.Millisecond)
		for _, m := range seen {
			if capMsg, ok := m.(voiceproto.CaptionUpdateMessage); ok {
				assert.NotContains(t, capMsg.Text, "STALE_ANSWER_BY_THREE",
					"stale answer must be discarded before caption")
			}
		}

		// Next turn on Hub B must rebuild provider context omitting "release team".
		sendTaggedVoiceTurn(t, wsB, readyB.Epoch, "utt-s2-after", 2, tagAfterTurn)
		_ = ReadUntilType[voiceproto.CaptionUpdateMessage](t, wsB, voiceproto.TypeCaptionUpdate, 15*time.Second)
		assert.Greater(t, mockOpenAI.instructionCount(), instCountBefore, "provider context must rebuild after forget")
		assert.NotContains(t, mockOpenAI.lastInstruction(), "release team", "rebuilt OpenAI context must omit forgotten memory")

		// Original message from Atlas must still exist in DB.
		var msgExists int
		require.NoError(t, sqlDB.QueryRow("SELECT COUNT(*) FROM messages WHERE id = $1", replyMsgID).Scan(&msgExists))
		assert.Equal(t, 1, msgExists, "forgetting memory must never delete original conversation message")
		_ = wsB.Conn.Close()
	})

	// -------------------------------------------------------------------------
	// Scenario 3: Access revocation (Alpha-scoped + Alpha-linked alias excluded)
	// -------------------------------------------------------------------------
	t.Run("scenario3_access_revocation", func(t *testing.T) {
		clearAllMemory(t, hubA, alice.Token)

		// Seed an Alpha-scoped memory and a global alias linked to Atlas (ref_kind=agent).
		st, raw := hubA.DoJSON(http.MethodPost, "/api/v1/voice/memory", alice.Token, nil, map[string]any{
			"kind":         "fact",
			"key":          "deploy window",
			"value":        "Tuesdays 2pm",
			"display_text": "deploy window → Tuesdays 2pm",
			"scope":        "project",
			"project_id":   alphaID,
		})
		require.Equal(t, http.StatusCreated, st, string(raw))

		st, raw = hubA.DoJSON(http.MethodPost, "/api/v1/voice/memory", alice.Token, nil, map[string]any{
			"kind":         "alias",
			"key":          "alpha lead",
			"value":        "Atlas",
			"display_text": "alpha lead → Atlas",
			"scope":        "project",
			"project_id":   alphaID,
			"ref_kind":     "agent",
			"ref_id":       atlasID,
		})
		require.Equal(t, http.StatusCreated, st, string(raw))

		// Confirm both are active before revocation.
		st, listBefore, raw := listMemoryHTTP(t, hubB, alice.Token)
		require.Equal(t, http.StatusOK, st, string(raw))
		require.Len(t, listBefore.Entries, 2)
		for _, e := range listBefore.Entries {
			assert.Equal(t, hubvoice.VoiceMemoryAccessActive, e.AccessStatus)
		}

		// Revoke Alice's access to Project Alpha by deleting her project-member RoleBinding.
		require.NoError(t, cs.DeleteRoleBinding(ctx, alphaBindingID))
		t.Cleanup(func() {
			alphaBindingID = grantAlphaAccess(t)
		})

		// GET /api/v1/voice/memory on Hub B must redact both as inaccessible.
		st, listAfter, raw := listMemoryHTTP(t, hubB, alice.Token)
		require.Equal(t, http.StatusOK, st, string(raw))
		require.Len(t, listAfter.Entries, 2)
		for _, e := range listAfter.Entries {
			assert.Equal(t, hubvoice.VoiceMemoryAccessInaccessible, e.AccessStatus)
			assert.NotContains(t, e.ProjectLabel, "Alpha")
			assert.NotContains(t, e.RefLabel, "Atlas")
		}

		// Fresh session on Hub B must exclude both from hydration and OpenAI prompt.
		const tagRevoked uint32 = 0x3001
		mockOpenAI.setScript(tagRevoked, providerTurnScript{
			toolName:   "list_memory",
			answerText: "Neutral response.",
		})
		wsB, readyB, stB := dialMemoryWS(t, hubB, alice.Token, "vd_s3_hubB")
		assert.Equal(t, memory.StateEmpty, stB.State)
		assert.Equal(t, 0, stB.LoadedCount)
		sendTaggedVoiceTurn(t, wsB, readyB.Epoch, "utt-s3-revoked", 1, tagRevoked)
		_ = ReadUntilType[voiceproto.CaptionUpdateMessage](t, wsB, voiceproto.TypeCaptionUpdate, 15*time.Second)
		assert.NotContains(t, mockOpenAI.lastInstruction(), "deploy window")
		assert.NotContains(t, mockOpenAI.lastInstruction(), "alpha lead")
		_ = wsB.Conn.Close()
	})

	// -------------------------------------------------------------------------
	// Scenario 4: Concurrent edit conflict + parallel 20-entry cap contention (D-5)
	// -------------------------------------------------------------------------
	t.Run("scenario4_concurrent_edit_conflict_and_cap_contention", func(t *testing.T) {
		clearAllMemory(t, hubA, alice.Token)

		st, raw := hubA.DoJSON(http.MethodPost, "/api/v1/voice/memory", alice.Token, nil, map[string]any{
			"kind":         "preference",
			"key":          "answer style",
			"value":        "concise",
			"display_text": "answer style → concise",
			"scope":        "global",
		})
		require.Equal(t, http.StatusCreated, st, string(raw))
		var created hubvoice.MemoryMutationResponse
		require.NoError(t, json.Unmarshal(raw, &created))
		require.Equal(t, int64(1), created.Entry.Revision)

		// Race PATCH with expected_revision=1 on Hub A and Hub B simultaneously.
		type patchResult struct {
			status int
			body   []byte
		}
		results := make([]patchResult, 2)
		startCh := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-startCh
			s, b := hubA.DoJSON(http.MethodPatch, "/api/v1/voice/memory/"+created.Entry.ID, alice.Token, nil, map[string]any{
				"expected_revision": 1,
				"value":             "bullet points from Hub A",
				"display_text":      "answer style → bullet points from Hub A",
			})
			results[0] = patchResult{status: s, body: b}
		}()
		go func() {
			defer wg.Done()
			<-startCh
			s, b := hubB.DoJSON(http.MethodPatch, "/api/v1/voice/memory/"+created.Entry.ID, alice.Token, nil, map[string]any{
				"expected_revision": 1,
				"value":             "one sentence from Hub B",
				"display_text":      "answer style → one sentence from Hub B",
			})
			results[1] = patchResult{status: s, body: b}
		}()
		close(startCh)
		wg.Wait()

		var okCount, conflictCount int
		for _, r := range results {
			switch r.status {
			case http.StatusOK:
				okCount++
				var mr hubvoice.MemoryMutationResponse
				require.NoError(t, json.Unmarshal(r.body, &mr))
				assert.Equal(t, int64(2), mr.Entry.Revision)
			case http.StatusConflict:
				conflictCount++
				var errResp struct {
					Error struct {
						Code string `json:"code"`
					} `json:"error"`
					CurrentEntry *hubvoice.MemoryEntryDTO `json:"current_entry"`
				}
				require.NoError(t, json.Unmarshal(r.body, &errResp), string(r.body))
				assert.Equal(t, "version_conflict", errResp.Error.Code)
				require.NotNil(t, errResp.CurrentEntry)
				assert.Equal(t, int64(2), errResp.CurrentEntry.Revision)
			default:
				t.Fatalf("unexpected PATCH status %d: %s", r.status, string(r.body))
			}
		}
		assert.Equal(t, 1, okCount, "exactly one concurrent PATCH must win")
		assert.Equal(t, 1, conflictCount, "exactly one concurrent PATCH must receive 409 version_conflict")

		// Parallel creates at the 20-entry cap across Hub A and Hub B (D-5).
		for i := 2; i <= 18; i++ {
			s, b := hubA.DoJSON(http.MethodPost, "/api/v1/voice/memory", alice.Token, nil, map[string]any{
				"kind":         "fact",
				"key":          fmt.Sprintf("cap-seed-%02d", i),
				"value":        fmt.Sprintf("val-%02d", i),
				"display_text": fmt.Sprintf("cap-seed-%02d → val-%02d", i, i),
				"scope":        "global",
			})
			require.Equal(t, http.StatusCreated, s, string(b))
		}
		require.Equal(t, 18, countMemoryEntries(t, sqlDB, alice.ID))

		const racers = 6
		raceStatuses := make([]int, racers)
		capStart := make(chan struct{})
		var capWG sync.WaitGroup
		capWG.Add(racers)
		for i := 0; i < racers; i++ {
			idx := i
			targetHub := hubA
			if idx%2 == 1 {
				targetHub = hubB
			}
			go func() {
				defer capWG.Done()
				<-capStart
				s, _ := targetHub.DoJSON(http.MethodPost, "/api/v1/voice/memory", alice.Token, nil, map[string]any{
					"kind":         "fact",
					"key":          fmt.Sprintf("cap-race-%02d", idx),
					"value":        fmt.Sprintf("race-val-%02d", idx),
					"display_text": fmt.Sprintf("cap-race-%02d → race-val-%02d", idx, idx),
					"scope":        "global",
				})
				raceStatuses[idx] = s
			}()
		}
		close(capStart)
		capWG.Wait()

		var created201, limit409 int
		for _, s := range raceStatuses {
			switch s {
			case http.StatusCreated:
				created201++
			case http.StatusConflict:
				limit409++
			default:
				t.Fatalf("unexpected cap-race status %d", s)
			}
		}
		assert.Equal(t, 2, created201, "only 2 creates may fit before reaching the 20-entry cap")
		assert.Equal(t, racers-2, limit409, "remaining concurrent creates must fail with 409 memory_limit_reached")
		assert.Equal(t, 20, countMemoryEntries(t, sqlDB, alice.ID), "DB must never exceed 20 entries under contention")
	})

	// -------------------------------------------------------------------------
	// Scenario 5: Expiry & unavailable storage
	// -------------------------------------------------------------------------
	t.Run("scenario5_expiry_and_unavailable_storage", func(t *testing.T) {
		clearAllMemory(t, hubA, alice.Token)

		futureExp := time.Now().UTC().Add(48 * time.Hour).Format(time.RFC3339)
		st, raw := hubA.DoJSON(http.MethodPost, "/api/v1/voice/memory", alice.Token, nil, map[string]any{
			"kind":         "fact",
			"key":          "expired-note",
			"value":        "old sprint",
			"display_text": "expired-note → old sprint",
			"scope":        "global",
			"expires_at":   futureExp,
		})
		require.Equal(t, http.StatusCreated, st, string(raw))
		var expCreated hubvoice.MemoryMutationResponse
		require.NoError(t, json.Unmarshal(raw, &expCreated))

		st, raw = hubA.DoJSON(http.MethodPost, "/api/v1/voice/memory", alice.Token, nil, map[string]any{
			"kind":         "fact",
			"key":          "fresh-note",
			"value":        "current sprint",
			"display_text": "fresh-note → current sprint",
			"scope":        "global",
		})
		require.Equal(t, http.StatusCreated, st, string(raw))

		// Backdate expires_at into the past directly in Postgres.
		_, err := sqlDB.Exec("UPDATE voice_memory_entries SET expires_at = $1 WHERE id = $2",
			time.Now().UTC().Add(-2*time.Hour), expCreated.Entry.ID)
		require.NoError(t, err)

		// Expired entry must be omitted from GET and from Hub B hydration/prompt.
		st, listResp, raw := listMemoryHTTP(t, hubB, alice.Token)
		require.Equal(t, http.StatusOK, st, string(raw))
		require.Len(t, listResp.Entries, 1)
		assert.Equal(t, "fresh-note", listResp.Entries[0].Key)

		const tagFresh uint32 = 0x5001
		mockOpenAI.setScript(tagFresh, providerTurnScript{
			toolName:   "list_memory",
			answerText: "Fresh ok.",
		})
		wsB, readyB, stB := dialMemoryWS(t, hubB, alice.Token, "vd_s5_exp")
		assert.Equal(t, memory.StateActive, stB.State)
		assert.Equal(t, 1, stB.LoadedCount)
		sendTaggedVoiceTurn(t, wsB, readyB.Epoch, "utt-s5-fresh", 1, tagFresh)
		_ = ReadUntilType[voiceproto.CaptionUpdateMessage](t, wsB, voiceproto.TypeCaptionUpdate, 15*time.Second)
		assert.Contains(t, mockOpenAI.lastInstruction(), "fresh-note")
		assert.NotContains(t, mockOpenAI.lastInstruction(), "expired-note")
		_ = wsB.Conn.Close()

		// Unavailable storage: temporarily rename voice_memory_entries in Postgres.
		_, err = sqlDB.Exec("ALTER TABLE voice_memory_entries RENAME TO voice_memory_entries_outage")
		require.NoError(t, err)
		restored := false
		restoreTable := func() {
			if !restored {
				_, _ = sqlDB.Exec("ALTER TABLE voice_memory_entries_outage RENAME TO voice_memory_entries")
				restored = true
			}
		}
		t.Cleanup(restoreTable)

		st, _, raw = listMemoryHTTP(t, hubB, alice.Token)
		assert.Equal(t, http.StatusServiceUnavailable, st, string(raw))
		assert.Contains(t, string(raw), "memory_unavailable")

		wsOut, _, stOut := dialMemoryWS(t, hubB, alice.Token, "vd_s5_outage")
		assert.Equal(t, memory.StateUnavailable, stOut.State, "unavailable storage must degrade cleanly without crashing")
		assert.Equal(t, 0, stOut.LoadedCount)
		_ = wsOut.Conn.Close()

		restoreTable()
	})

	// -------------------------------------------------------------------------
	// Scenario 6: Missed invalidation on reconnect (DB memory_version catch-up)
	// -------------------------------------------------------------------------
	t.Run("scenario6_missed_invalidation_on_reconnect", func(t *testing.T) {
		// Use a fresh user so this scenario has an independent provider-turn
		// rate-limit bucket from Scenarios 1-5 on Hub B.
		carol := CreateHumanUser(t, cs, testSessionSecret, "carol-memha@example.com", "Carol", store.UserRoleMember)

		st, raw := hubA.DoJSON(http.MethodPost, "/api/v1/voice/memory", carol.Token, nil, map[string]any{
			"kind":         "alias",
			"key":          "ops bot",
			"value":        "Atlas",
			"display_text": "ops bot → Atlas",
			"scope":        "global",
		})
		require.Equal(t, http.StatusCreated, st, string(raw))
		var created hubvoice.MemoryMutationResponse
		require.NoError(t, json.Unmarshal(raw, &created))

		ws1, _, st1 := dialMemoryWS(t, hubB, carol.Token, "vd_s6_1")
		assert.Equal(t, memory.StateActive, st1.State)
		assert.Equal(t, 1, st1.LoadedCount)
		_ = ws1.Conn.Close()

		// While disconnected, Hub A forgets the entry (Hub B has no active WS for Carol).
		st, raw = hubA.DoJSON(http.MethodDelete, "/api/v1/voice/memory/"+created.Entry.ID, carol.Token, nil, nil)
		require.Equal(t, http.StatusOK, st, string(raw))
		var delResp hubvoice.MemoryDeleteResponse
		require.NoError(t, json.Unmarshal(raw, &delResp))
		assert.Greater(t, delResp.MemoryVersion, st1.MemoryVersion)
		// Let the cross-Hub LISTEN/NOTIFY settle while Carol is disconnected so
		// ws2 proves DB memory_version catch-up on reconnect without racing the
		// prior DELETE notification.
		time.Sleep(150 * time.Millisecond)

		// Reconnect to Hub B -> must observe latest DB memory_version and omit forgotten entry.
		const tagRecon uint32 = 0x6001
		mockOpenAI.setScript(tagRecon, providerTurnScript{
			toolName:   "list_memory",
			answerText: "Reconnected cleanly.",
		})
		ws2, ready2, st2 := dialMemoryWS(t, hubB, carol.Token, "vd_s6_2")
		assert.Equal(t, memory.StateEmpty, st2.State)
		assert.Equal(t, 0, st2.LoadedCount)
		assert.Equal(t, delResp.MemoryVersion, st2.MemoryVersion)

		sendTaggedVoiceTurn(t, ws2, ready2.Epoch, "utt-s6-recon", 1, tagRecon)
		_ = ReadUntilType[voiceproto.CaptionUpdateMessage](t, ws2, voiceproto.TypeCaptionUpdate, 15*time.Second)
		assert.NotContains(t, mockOpenAI.lastInstruction(), "ops bot")
		_ = ws2.Conn.Close()
	})

	// -------------------------------------------------------------------------
	// Scenario 7 (Mandatory Extra #2): Late / racing Retry memory vs Pause
	// -------------------------------------------------------------------------
	t.Run("scenario7_late_racing_retry_memory_vs_pause", func(t *testing.T) {
		clearAllMemory(t, hubA, alice.Token)

		st, raw := hubA.DoJSON(http.MethodPost, "/api/v1/voice/memory", alice.Token, nil, map[string]any{
			"kind":         "fact",
			"key":          "standup time",
			"value":        "9:30 AM",
			"display_text": "standup time → 9:30 AM",
			"scope":        "global",
		})
		require.Equal(t, http.StatusCreated, st, string(raw))

		// Helper to acquire an exclusive lock on voice_memory_entries so Hub B's
		// HydrateVoiceMemory exceeds its 500ms HydrationTimeout cleanly.
		lockEntries := func(t *testing.T) func() {
			t.Helper()
			tx, err := sqlDB.BeginTx(ctx, nil)
			require.NoError(t, err)
			_, err = tx.Exec("LOCK TABLE voice_memory_entries IN ACCESS EXCLUSIVE MODE")
			require.NoError(t, err)
			var once sync.Once
			unlock := func() {
				once.Do(func() { _ = tx.Rollback() })
			}
			t.Cleanup(unlock)
			return unlock
		}

		// (7a) Hub B starts in degraded_slow -> Hub A pauses -> Hub B receives retry_memory.
		unlock7a := lockEntries(t)
		wsA7, ready7a, st7a := dialMemoryWS(t, hubB, alice.Token, "vd_s7a")
		assert.Equal(t, memory.StateDegradedSlow, st7a.State, "locked table must trigger degraded_slow")
		assert.Equal(t, 0, st7a.LoadedCount)
		unlock7a()

		// Pause memory on Hub A before Retry is clicked.
		st, raw = hubA.DoJSON(http.MethodPut, "/api/v1/voice/memory/pause", alice.Token, nil, map[string]any{"paused": true})
		require.Equal(t, http.StatusOK, st, string(raw))
		var pause7a hubvoice.MemoryPauseResponse
		require.NoError(t, json.Unmarshal(raw, &pause7a))

		// Trigger retry_memory on Hub B -> must observe paused=true, 0 entries, 0 audio.
		wsA7.SendControl(voiceproto.CardActionMessage{
			V:      voiceproto.ProtocolVersion,
			Type:   voiceproto.TypeCardAction,
			Epoch:  ready7a.Epoch,
			Action: voiceproto.CardActionRetryMemory,
		})
		var final7a voiceproto.MemoryStatusMessage
		deadline7a := time.Now().Add(10 * time.Second)
		for {
			rem := time.Until(deadline7a)
			require.Positive(t, rem, "timed out waiting for paused memory.status after retry_memory")
			ms := ReadUntilType[voiceproto.MemoryStatusMessage](t, wsA7, voiceproto.TypeMemoryStatus, rem)
			if ms.State == memory.StatePaused && ms.MemoryVersion >= pause7a.MemoryVersion {
				final7a = ms
				break
			}
		}
		assert.Equal(t, memory.StatePaused, final7a.State)
		assert.Equal(t, 0, final7a.LoadedCount)
		AssertNoBinaryFor(t, wsA7, 400*time.Millisecond)
		_ = wsA7.Conn.Close()

		// (7b) Retry memory already in flight when Pause wins (higher memory_version).
		st, raw = hubA.DoJSON(http.MethodPut, "/api/v1/voice/memory/pause", alice.Token, nil, map[string]any{"paused": false})
		require.Equal(t, http.StatusOK, st, string(raw))

		unlock7bStart := lockEntries(t)
		ws7b, ready7b, st7b := dialMemoryWS(t, hubB, alice.Token, "vd_s7b")
		assert.Equal(t, memory.StateDegradedSlow, st7b.State)
		unlock7bStart()

		// Re-lock voice_memory_entries so RetryHydrate blocks in DB while Pause
		// updates voice_memory_states (separate table -> commits immediately!).
		unlock7bRace := lockEntries(t)
		ws7b.SendControl(voiceproto.CardActionMessage{
			V:      voiceproto.ProtocolVersion,
			Type:   voiceproto.TypeCardAction,
			Epoch:  ready7b.Epoch,
			Action: voiceproto.CardActionRetryMemory,
		})
		time.Sleep(80 * time.Millisecond)

		st, raw = hubA.DoJSON(http.MethodPut, "/api/v1/voice/memory/pause", alice.Token, nil, map[string]any{"paused": true})
		require.Equal(t, http.StatusOK, st, string(raw))
		var pause7b hubvoice.MemoryPauseResponse
		require.NoError(t, json.Unmarshal(raw, &pause7b))

		// Release lock so the in-flight RetryHydrate finishes after Pause won.
		unlock7bRace()

		// Observe all memory.status messages for 600ms; final settled state MUST be paused.
		msgs7b := AssertNoBinaryFor(t, ws7b, 800*time.Millisecond)
		var lastStatus *voiceproto.MemoryStatusMessage
		for _, m := range msgs7b {
			if ms, ok := m.(voiceproto.MemoryStatusMessage); ok {
				cp := ms
				lastStatus = &cp
			}
		}
		if lastStatus == nil || lastStatus.State != memory.StatePaused {
			ms := ReadUntilType[voiceproto.MemoryStatusMessage](t, ws7b, voiceproto.TypeMemoryStatus, 10*time.Second)
			lastStatus = &ms
		}
		assert.Equal(t, memory.StatePaused, lastStatus.State, "Pause must supersede racing in-flight Retry memory")
		assert.Equal(t, 0, lastStatus.LoadedCount)
		assert.GreaterOrEqual(t, lastStatus.MemoryVersion, pause7b.MemoryVersion)
		_ = ws7b.Conn.Close()

		// Restore unpaused state.
		st, raw = hubA.DoJSON(http.MethodPut, "/api/v1/voice/memory/pause", alice.Token, nil, map[string]any{"paused": false})
		require.Equal(t, http.StatusOK, st, string(raw))
	})

	// -------------------------------------------------------------------------
	// Scenario 8 (Mandatory Extra #1): Cross-Hub proposal-bound Save & atomic replace-at-limit
	// -------------------------------------------------------------------------
	t.Run("scenario8_cross_hub_proposal_save_and_atomic_replace", func(t *testing.T) {
		clearAllMemory(t, hubA, alice.Token)

		const (
			tagProp1 uint32 = 0x8001
			tagProp2 uint32 = 0x8002
		)
		mockGemini.setScript(tagProp1, providerTurnScript{
			toolName: "propose_memory",
			toolArgs: map[string]any{
				"kind":         "alias",
				"key":          "build bot",
				"value":        "Atlas",
				"display_text": "build bot → Atlas",
				"scope_hint":   "global",
			},
			answerText: "Preview ready.",
		})
		mockGemini.setScript(tagProp2, providerTurnScript{
			toolName: "propose_memory",
			toolArgs: map[string]any{
				"kind":         "alias",
				"key":          "qa bot",
				"value":        "Atlas",
				"display_text": "qa bot → Atlas",
				"scope_hint":   "global",
			},
			answerText: "Second preview ready.",
		})

		wsA, readyA, _ := dialMemoryWS(t, hubA, alice.Token, "vd_s8_hubA")
		sendTaggedVoiceTurn(t, wsA, readyA.Epoch, "utt-s8-p1", 1, tagProp1)
		prop1 := ReadUntilType[voiceproto.MemoryProposalMessage](t, wsA, voiceproto.TypeMemoryProposal, 15*time.Second)
		require.NotEmpty(t, prop1.ProposalID)

		// (8a) Route Save with Hub A's proposal_id to Hub B -> 409 proposal_invalidated, 0 writes.
		st, raw := hubB.DoJSON(http.MethodPost, "/api/v1/voice/memory", alice.Token, nil, map[string]any{
			"kind":                    prop1.Kind,
			"key":                     prop1.Key,
			"value":                   prop1.Value,
			"display_text":            prop1.DisplayText,
			"scope":                   "global",
			"proposal_id":             prop1.ProposalID,
			"proposal_memory_version": prop1.ProposalMemoryVersion,
		})
		assert.Equal(t, http.StatusConflict, st, string(raw))
		assert.Contains(t, string(raw), "proposal_invalidated")
		assert.Equal(t, 0, countMemoryEntries(t, sqlDB, alice.ID), "cross-Hub unverifiable proposal must write 0 rows")

		// (8b-i) Cancel prop1 on Hub A, then attempt late Save on Hub A -> 409 proposal_invalidated, 0 writes.
		wsA.SendControl(voiceproto.CardActionMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypeCardAction,
			Epoch:      readyA.Epoch,
			Action:     voiceproto.CardActionCancelMemory,
			ProposalID: prop1.ProposalID,
		})
		time.Sleep(150 * time.Millisecond)

		st, raw = hubA.DoJSON(http.MethodPost, "/api/v1/voice/memory", alice.Token, nil, map[string]any{
			"kind":                    prop1.Kind,
			"key":                     prop1.Key,
			"value":                   prop1.Value,
			"display_text":            prop1.DisplayText,
			"scope":                   "global",
			"proposal_id":             prop1.ProposalID,
			"proposal_memory_version": prop1.ProposalMemoryVersion,
		})
		assert.Equal(t, http.StatusConflict, st, string(raw))
		assert.Contains(t, string(raw), "proposal_invalidated")
		assert.Equal(t, 0, countMemoryEntries(t, sqlDB, alice.ID))

		// (8b-ii) Create prop2 on Hub A, Pause on Hub B, then attempt Save on Hub A -> 409, 0 writes.
		sendTaggedVoiceTurn(t, wsA, readyA.Epoch, "utt-s8-p2", 2, tagProp2)
		prop2 := ReadUntilType[voiceproto.MemoryProposalMessage](t, wsA, voiceproto.TypeMemoryProposal, 15*time.Second)

		st, raw = hubB.DoJSON(http.MethodPut, "/api/v1/voice/memory/pause", alice.Token, nil, map[string]any{"paused": true})
		require.Equal(t, http.StatusOK, st, string(raw))
		_ = ReadUntilType[voiceproto.MemoryInvalidatedMessage](t, wsA, voiceproto.TypeMemoryInvalidated, 15*time.Second)

		st, raw = hubA.DoJSON(http.MethodPost, "/api/v1/voice/memory", alice.Token, nil, map[string]any{
			"kind":                    prop2.Kind,
			"key":                     prop2.Key,
			"value":                   prop2.Value,
			"display_text":            prop2.DisplayText,
			"scope":                   "global",
			"proposal_id":             prop2.ProposalID,
			"proposal_memory_version": prop2.ProposalMemoryVersion,
		})
		assert.Equal(t, http.StatusConflict, st, string(raw))
		assert.True(t, strings.Contains(string(raw), "memory_paused") || strings.Contains(string(raw), "proposal_invalidated"), string(raw))
		assert.Equal(t, 0, countMemoryEntries(t, sqlDB, alice.ID))
		_ = wsA.Conn.Close()

		// (8b-iii) Atomic replace-at-limit with stale replace_revision -> rollback leaving 20 entries.
		clearAllMemory(t, hubA, alice.Token)
		var entry2ID string
		for i := 1; i <= 20; i++ {
			s, b := hubA.DoJSON(http.MethodPost, "/api/v1/voice/memory", alice.Token, nil, map[string]any{
				"kind":         "fact",
				"key":          fmt.Sprintf("limit-item-%02d", i),
				"value":        fmt.Sprintf("v%02d", i),
				"display_text": fmt.Sprintf("limit-item-%02d → v%02d", i, i),
				"scope":        "global",
				"pinned":       i == 1,
			})
			require.Equal(t, http.StatusCreated, s, string(b))
			if i == 2 {
				var mr hubvoice.MemoryMutationResponse
				require.NoError(t, json.Unmarshal(b, &mr))
				entry2ID = mr.Entry.ID
			}
		}
		require.Equal(t, 20, countMemoryEntries(t, sqlDB, alice.ID))

		// Bump entry #2's revision from 1 -> 2 on Hub B.
		st, raw = hubB.DoJSON(http.MethodPatch, "/api/v1/voice/memory/"+entry2ID, alice.Token, nil, map[string]any{
			"expected_revision": 1,
			"value":             "v02-edited",
			"display_text":      "limit-item-02 → v02-edited",
		})
		require.Equal(t, http.StatusOK, st, string(raw))

		// Attempt replace with stale replace_revision=1 on Hub A -> 409 version_conflict, count stays 20.
		st, raw = hubA.DoJSON(http.MethodPost, "/api/v1/voice/memory", alice.Token, nil, map[string]any{
			"kind":             "fact",
			"key":              "limit-replacement",
			"value":            "new-val",
			"display_text":     "limit-replacement → new-val",
			"scope":            "global",
			"replace_entry_id": entry2ID,
			"replace_revision": 1,
		})
		assert.Equal(t, http.StatusConflict, st, string(raw))
		assert.Contains(t, string(raw), "version_conflict")
		assert.Equal(t, 20, countMemoryEntries(t, sqlDB, alice.ID), "stale replace_revision must roll back atomically")

		// Retry with current replace_revision=2 -> 201 Created, count stays 20.
		st, raw = hubA.DoJSON(http.MethodPost, "/api/v1/voice/memory", alice.Token, nil, map[string]any{
			"kind":             "fact",
			"key":              "limit-replacement",
			"value":            "new-val",
			"display_text":     "limit-replacement → new-val",
			"scope":            "global",
			"replace_entry_id": entry2ID,
			"replace_revision": 2,
		})
		require.Equal(t, http.StatusCreated, st, string(raw))
		assert.Equal(t, 20, countMemoryEntries(t, sqlDB, alice.ID))
	})

	// -------------------------------------------------------------------------
	// Scenario 9: Measurement telemetry (hydration_ms, context_tokens, context_bytes at 5 entries)
	// -------------------------------------------------------------------------
	t.Run("scenario9_measurement_telemetry", func(t *testing.T) {
		clearAllMemory(t, hubA, alice.Token)

		entries := []map[string]any{
			{"kind": "alias", "key": "release team", "value": "Atlas", "display_text": "release team → Atlas", "scope": "global", "pinned": true},
			{"kind": "preference", "key": "answer style", "value": "Keep answers under two sentences", "display_text": "answer style → Keep answers under two sentences", "scope": "global", "pinned": true},
			{"kind": "fact", "key": "timezone", "value": "America/New_York", "display_text": "timezone → America/New_York", "scope": "global"},
			{"kind": "alias", "key": "design lead", "value": "Designer", "display_text": "design lead → Designer", "scope": "global"},
			{"kind": "preference", "key": "summary format", "value": "Lead with blockers first", "display_text": "summary format → Lead with blockers first", "scope": "global"},
		}
		for _, e := range entries {
			s, b := hubA.DoJSON(http.MethodPost, "/api/v1/voice/memory", alice.Token, nil, e)
			require.Equal(t, http.StatusCreated, s, string(b))
		}

		// Measure direct Postgres ListVoiceMemory + token/byte serialization.
		memStore := cs.VoiceMemory()
		t0 := time.Now()
		listed, err := memStore.ListVoiceMemory(ctx, alice.ID, time.Now().UTC().Truncate(time.Microsecond))
		require.NoError(t, err)
		hydrationMs := time.Since(t0).Milliseconds()
		require.Len(t, listed.Entries, 5)

		hydrated := make([]memory.HydratedEntry, 0, len(listed.Entries))
		contextTokens := memory.HeaderFramingTokens
		for _, e := range listed.Entries {
			he := memory.HydratedEntry{
				ID:              e.ID,
				Kind:            string(e.Kind),
				Scope:           e.Scope(),
				ScopeLabel:      "Global",
				NormalizedKey:   e.NormalizedKey,
				NormalizedValue: e.NormalizedValue,
				DisplayText:     e.DisplayText,
				Pinned:          e.Pinned,
			}
			contextTokens += memory.EstimateEntryTokens(he)
			hydrated = append(hydrated, he)
		}
		serialized, err := memory.SerializeUserMemoryJSON(hydrated)
		require.NoError(t, err)
		contextBytes := len(serialized)

		// Also measure full real-Hub WS startup to memory.status{active, loaded_count=5}.
		wsStart := time.Now()
		wsB, _, stB := dialMemoryWS(t, hubB, alice.Token, "vd_s9_telemetry")
		wsStartupMs := time.Since(wsStart).Milliseconds()
		_ = wsB.Conn.Close()

		assert.Equal(t, memory.StateActive, stB.State)
		assert.Equal(t, 5, stB.LoadedCount)
		assert.LessOrEqual(t, contextTokens, memory.DefaultMaxStartupTokens,
			"5 hydrated entries must stay within 600-token startup budget")
		assert.Greater(t, contextBytes, 0)

		t.Logf("TELEMETRY: hydration_ms=%d ws_startup_ms=%d loaded_count=%d context_tokens=%d context_bytes=%d",
			hydrationMs, wsStartupMs, stB.LoadedCount, contextTokens, contextBytes)
	})
}
