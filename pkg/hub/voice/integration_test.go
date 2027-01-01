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
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	hubdelegate "github.com/GoogleCloudPlatform/scion/pkg/hub/delegate"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/sourceref"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/openai"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// --- Offline loopback mock Gemini Live server (zero external network/credentials) ---

type mockGeminiServer struct {
	srv *httptest.Server

	mu                 sync.Mutex
	payloadRoutes      map[string]mockRoute // key = base64(first 8 bytes of PCM16)
	failSynthesis      bool
	planCalls          int
	synthesisCalls     int
	synthesisToolsSeen []int
	planToolsJSON      []string // declared planning tools, one entry per planning connection
	openConns          atomic.Int32
	closedConns        atomic.Int32
	promptCapture      *providertest.PromptCapture

	// receiptTextOverride, when it returns non-empty text, replaces the
	// spoken answer to a tool response; omitReceiptAudio answers it without
	// audio.
	receiptTextOverride func(resp map[string]any) string
	omitReceiptAudio    bool
}

type mockRoute struct {
	targetHint      string
	projectHint     string
	body            string
	inputTranscript string
	evidenceMode    providertest.EvidenceMode
	evidenceDelay   time.Duration
	// toolName/toolArgs, when set, replace the default send_agent_message call.
	toolName string
	toolArgs map[string]any
}

func newMockGeminiServer(t *testing.T) *mockGeminiServer {
	t.Helper()
	m := &mockGeminiServer{
		payloadRoutes: make(map[string]mockRoute),
		promptCapture: &providertest.PromptCapture{},
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		m.openConns.Add(1)
		defer func() {
			_ = conn.Close()
			m.openConns.Add(-1)
			m.closedConns.Add(1)
		}()

		var setup struct {
			Setup struct {
				Tools             []any `json:"tools"`
				SystemInstruction *struct {
					Parts []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"systemInstruction"`
			} `json:"setup"`
		}
		if err := conn.ReadJSON(&setup); err != nil {
			return
		}
		isSynthConn := len(setup.Setup.Tools) == 0
		if isSynthConn {
			m.mu.Lock()
			m.synthesisToolsSeen = append(m.synthesisToolsSeen, len(setup.Setup.Tools))
			m.mu.Unlock()
		} else {
			tb, _ := json.Marshal(setup.Setup.Tools)
			m.mu.Lock()
			m.planToolsJSON = append(m.planToolsJSON, string(tb))
			m.mu.Unlock()
		}
		if !isSynthConn && setup.Setup.SystemInstruction != nil {
			for _, p := range setup.Setup.SystemInstruction.Parts {
				if p.Text != "" {
					m.promptCapture.RecordSystemInstruction(p.Text)
				}
			}
		}
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})

		var audioBuf bytes.Buffer
		for {
			var raw map[string]json.RawMessage
			if err := conn.ReadJSON(&raw); err != nil {
				return
			}

			if isSynthConn {
				if ccRaw, ok := raw["clientContent"]; ok {
					m.mu.Lock()
					m.synthesisCalls++
					fail := m.failSynthesis
					m.mu.Unlock()
					if fail {
						// Return turnComplete with zero audio -> ErrSpeechUnavailable.
						_ = conn.WriteJSON(map[string]any{
							"serverContent": map[string]any{"turnComplete": true},
						})
						continue
					}
					var cc struct {
						Turns []struct {
							Parts []struct {
								Text string `json:"text"`
							} `json:"parts"`
						} `json:"turns"`
					}
					_ = json.Unmarshal(ccRaw, &cc)
					var spokenText string
					if len(cc.Turns) > 0 && len(cc.Turns[0].Parts) > 0 {
						spokenText = cc.Turns[0].Parts[0].Text
						// Delayed replies arrive as a JSON-quoted read-aloud
						// prompt; a faithful provider speaks the decoded text.
						if nl := strings.IndexByte(spokenText, '\n'); nl >= 0 {
							var decoded string
							if json.Unmarshal([]byte(spokenText[nl+1:]), &decoded) == nil {
								spokenText = decoded
							}
						}
					}
					pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()*2)
					sc := map[string]any{
						"modelTurn": map[string]any{
							"parts": []map[string]any{
								{"inlineData": map[string]any{"mimeType": "audio/pcm;rate=24000", "data": base64.StdEncoding.EncodeToString(pcm)}},
							},
						},
						"turnComplete": true,
					}
					if spokenText != "" {
						sc["outputTranscription"] = map[string]any{"text": spokenText}
					}
					_ = conn.WriteJSON(map[string]any{"serverContent": sc})
				}
				continue
			}

			if rtRaw, ok := raw["realtimeInput"]; ok {
				var rt struct {
					ActivityStart *struct{} `json:"activityStart"`
					ActivityEnd   *struct{} `json:"activityEnd"`
					Audio         *struct {
						MimeType string `json:"mimeType"`
						Data     string `json:"data"`
					} `json:"audio"`
				}
				if err := json.Unmarshal(rtRaw, &rt); err != nil {
					return
				}
				if rt.ActivityStart != nil {
					audioBuf.Reset()
					continue
				}
				if rt.Audio != nil {
					if decoded, decErr := base64.StdEncoding.DecodeString(rt.Audio.Data); decErr == nil {
						audioBuf.Write(decoded)
					}
					continue
				}
				if rt.ActivityEnd != nil {
					m.mu.Lock()
					m.planCalls++
					sig := ""
					if audioBuf.Len() >= 8 {
						sig = base64.StdEncoding.EncodeToString(audioBuf.Bytes()[:8])
					}
					route, matched := m.payloadRoutes[sig]
					m.mu.Unlock()

					if !matched {
						route = mockRoute{targetHint: "unknown-target", body: "unmatched audio"}
					}
					evMode := route.evidenceMode
					if evMode == "" && route.inputTranscript != "" {
						evMode = providertest.EvidenceBeforeTool
					}
					if evMode == providertest.EvidenceBeforeTool && route.inputTranscript != "" {
						_ = conn.WriteJSON(map[string]any{
							"serverContent": map[string]any{
								"inputTranscription": map[string]any{
									"text":     route.inputTranscript,
									"finished": true,
								},
							},
						})
					} else if evMode == providertest.EvidencePartialOnly && route.inputTranscript != "" {
						_ = conn.WriteJSON(map[string]any{
							"serverContent": map[string]any{
								"inputTranscription": map[string]any{
									"text":     route.inputTranscript,
									"finished": false,
								},
							},
						})
					}
					callName := "send_agent_message"
					callArgs := map[string]any{
						"target_hint":  route.targetHint,
						"project_hint": route.projectHint,
						"body":         route.body,
					}
					if route.toolName != "" {
						callName, callArgs = route.toolName, route.toolArgs
					}
					_ = conn.WriteJSON(map[string]any{
						"toolCall": map[string]any{
							"functionCalls": []map[string]any{
								{
									"id":   "fc_" + route.targetHint,
									"name": callName,
									"args": callArgs,
								},
							},
						},
					})
					if evMode == providertest.EvidenceAfterToolInDeadline && route.inputTranscript != "" {
						if route.evidenceDelay > 0 {
							time.Sleep(route.evidenceDelay)
						}
						_ = conn.WriteJSON(map[string]any{
							"serverContent": map[string]any{
								"inputTranscription": map[string]any{
									"text":     route.inputTranscript,
									"finished": true,
								},
							},
						})
					}
				}
				continue
			}

			if trRaw, ok := raw["toolResponse"]; ok {
				var tr struct {
					FunctionResponses []struct {
						Response map[string]any `json:"response"`
					} `json:"functionResponses"`
				}
				_ = json.Unmarshal(trRaw, &tr)
				text := "Unable to confirm delivery status with the hub."
				if len(tr.FunctionResponses) > 0 {
					resp := tr.FunctionResponses[0].Response
					outcome, _ := resp["outcome"].(string)
					recip, _ := resp["recipient"].(string)
					proj, _ := resp["project"].(string)
					switch outcome {
					case string(voiceproto.ToolOutcomeAccepted):
						text = "Sent to " + recip + " in project " + proj + "."
					case string(voiceproto.ToolOutcomeAmbiguous):
						cands, _ := resp["candidates"].([]any)
						names := make([]string, 0, len(cands))
						for _, c := range cands {
							if cm, ok := c.(map[string]any); ok {
								aid, _ := cm["agent_id"].(string)
								cp, _ := cm["project"].(string)
								names = append(names, aid+" ("+cp+")")
							}
						}
						text = "Which agent should I contact: " + strings.Join(names, " or ") + "?"
					case string(voiceproto.ToolOutcomeDenied):
						reason, _ := resp["reason"].(string)
						text = "Cannot send to " + recip + ": " + reason + "."
					default:
						text = "Delivery status for " + recip + " is unknown; checking with the hub."
					}
				}
				m.mu.Lock()
				overrideFn := m.receiptTextOverride
				omitAudio := m.omitReceiptAudio
				m.mu.Unlock()
				if overrideFn != nil && len(tr.FunctionResponses) > 0 {
					if custom := overrideFn(tr.FunctionResponses[0].Response); custom != "" {
						text = custom
					}
				}
				sc := map[string]any{
					"outputTranscription": map[string]any{"text": text},
					"turnComplete":        true,
				}
				if !omitAudio {
					pcm := make([]byte, voiceproto.DefaultAudioFormat().BytesPerFrame()*2)
					sc["modelTurn"] = map[string]any{
						"parts": []map[string]any{
							{"inlineData": map[string]any{"mimeType": "audio/pcm;rate=24000", "data": base64.StdEncoding.EncodeToString(pcm)}},
						},
					}
				}
				_ = conn.WriteJSON(map[string]any{"serverContent": sc})
			}
		}
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockGeminiServer) wsURL() string {
	return "ws" + strings.TrimPrefix(m.srv.URL, "http")
}

func (m *mockGeminiServer) registerPCMRoute(pcm []byte, route mockRoute) {
	sig := base64.StdEncoding.EncodeToString(pcm[:8])
	m.mu.Lock()
	m.payloadRoutes[sig] = route
	m.mu.Unlock()
}

// --- Integrated real-store + real-delegate + real-voice-WS harness ---

func newIntUser(id string) principal.Identity {
	return principal.NewAuthenticatedUser(id, id+"@example.com", id, "member", "web")
}

type integratedHubDeps struct {
	st            store.Store
	delegateH     *hubdelegate.Handlers
	mu            sync.Mutex
	enabled       bool
	autoTurns     bool
	replyRenderer bool
	standing      map[string]StandingResult
	allowed       map[string]map[string]bool // userID -> agentID -> bool
	wakeSubs      map[string][]chan ReplyWake
	stateSubs     map[string][]chan ReplyStateChanged
	unsubCount    atomic.Int32
	dispatched    []*messages.StructuredMessage
	dispatchSnaps []AuthSnapshot
	dispatchErr   error
}

func newIntegratedHubDeps(t *testing.T) *integratedHubDeps {
	t.Helper()
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	d := &integratedHubDeps{
		st:        st,
		enabled:   true,
		standing:  make(map[string]StandingResult),
		allowed:   make(map[string]map[string]bool),
		wakeSubs:  make(map[string][]chan ReplyWake),
		stateSubs: make(map[string][]chan ReplyStateChanged),
	}
	d.delegateH = hubdelegate.NewHandlers(&integratedDelegateDeps{hub: d})
	return d
}

func (d *integratedHubDeps) setAllowed(userID, agentID string, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.allowed[userID] == nil {
		d.allowed[userID] = make(map[string]bool)
	}
	d.allowed[userID][agentID] = ok
}

func (d *integratedHubDeps) isAllowed(userID, agentID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.allowed[userID][agentID]
}

func (d *integratedHubDeps) setEnabled(v bool) {
	d.mu.Lock()
	d.enabled = v
	d.mu.Unlock()
}

func (d *integratedHubDeps) setStanding(userID string, res StandingResult) {
	d.mu.Lock()
	d.standing[userID] = res
	d.mu.Unlock()
}

func (d *integratedHubDeps) publishWake(ownerUserID string, evt hubdelegate.ReplyWakeEvent) {
	d.mu.Lock()
	subs := append([]chan ReplyWake(nil), d.wakeSubs[ownerUserID]...)
	d.mu.Unlock()
	w := ReplyWake{
		ReplyID:         evt.ReplyID,
		DelegateID:      evt.DelegateID,
		ConversationID:  evt.ConversationID,
		MessageID:       evt.MessageID,
		SenderAgentID:   evt.SenderAgentID,
		SenderAgentSlug: evt.SenderAgentSlug,
	}
	for _, ch := range subs {
		select {
		case ch <- w:
		default:
		}
	}
}

func (d *integratedHubDeps) publishStateChanged(ownerUserID string, evt hubdelegate.ReplyStateChangedEvent) {
	d.mu.Lock()
	subs := append([]chan ReplyStateChanged(nil), d.stateSubs[ownerUserID]...)
	d.mu.Unlock()
	sc := ReplyStateChanged{
		DelegateID:              evt.DelegateID,
		Revision:                evt.Revision,
		Kind:                    evt.Kind,
		DismissedMessageIDs:     evt.DismissedMessageIDs,
		CompletedMessageIDs:     evt.CompletedMessageIDs,
		ClearedPlayedMessageIDs: evt.ClearedPlayedMessageIDs,
	}
	for _, ch := range subs {
		select {
		case ch <- sc:
		default:
		}
	}
}

type integratedDelegateDeps struct {
	hub *integratedHubDeps
}

func (d *integratedDelegateDeps) Store() store.Store { return d.hub.st }
func (d *integratedDelegateDeps) ExperimentEnabled(_ string) bool {
	d.hub.mu.Lock()
	defer d.hub.mu.Unlock()
	return d.hub.enabled
}
func (d *integratedDelegateDeps) CallerIdentity(_ context.Context) principal.Identity { return nil }
func (d *integratedDelegateDeps) RequireSessionCredential(_ http.ResponseWriter, _ context.Context) bool {
	return true
}
func (d *integratedDelegateDeps) AllowHumanSend(_ http.ResponseWriter, _ string) bool { return true }
func (d *integratedDelegateDeps) AllowHumanSendCheck(_ string) bool                   { return true }
func (d *integratedDelegateDeps) AuthorizeCallerToAgent(_ context.Context, caller principal.Identity, target *store.Agent) (bool, string) {
	if caller == nil || target == nil {
		return false, "denied"
	}
	if d.hub.isAllowed(caller.ID(), target.ID) {
		return true, ""
	}
	return false, "access denied"
}
func (d *integratedDelegateDeps) AuthorizeOwnerStandingForAgent(_ context.Context, owner *store.User, target *store.Agent) (bool, string) {
	if owner == nil || target == nil {
		return false, "denied"
	}
	if d.hub.isAllowed(owner.ID, target.ID) {
		return true, ""
	}
	return false, "access denied"
}
func (d *integratedDelegateDeps) ResolveProjectListScope(_ context.Context, _ principal.Identity) (hubdelegate.ProjectListScope, error) {
	return hubdelegate.ProjectListScope{All: true}, nil
}
func (d *integratedDelegateDeps) DispatchToAgent(_ context.Context, _ *store.Message, _ *store.Agent, msg *messages.StructuredMessage) error {
	d.hub.mu.Lock()
	defer d.hub.mu.Unlock()
	if d.hub.dispatchErr != nil {
		return d.hub.dispatchErr
	}
	d.hub.dispatched = append(d.hub.dispatched, msg)
	return nil
}
func (d *integratedDelegateDeps) RecordAudit(_ context.Context, _, _, _, _, _ string, _ map[string]any) {
}
func (d *integratedDelegateDeps) PublishReplyWake(ownerUserID string, evt hubdelegate.ReplyWakeEvent) {
	d.hub.publishWake(ownerUserID, evt)
}
func (d *integratedDelegateDeps) PublishReplyStateChanged(ownerUserID string, evt hubdelegate.ReplyStateChangedEvent) {
	d.hub.publishStateChanged(ownerUserID, evt)
}
func (d *integratedDelegateDeps) ResolveAuthorizedSourceRef(_ context.Context, _ principal.Identity, _ *store.Message) (*sourceref.View, bool) {
	return nil, false
}

// Implement voice.Deps on *integratedHubDeps.
func (d *integratedHubDeps) AutoTurnsEnabled() bool { return d.autoTurns }

func (d *integratedHubDeps) ReplyRendererEnabled() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.enabled && d.replyRenderer
}

func (d *integratedHubDeps) ExperimentEnabled() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.enabled
}
func (d *integratedHubDeps) CheckOrigin(_ *http.Request) bool { return true }
func (d *integratedHubDeps) AdmitRequest(r *http.Request) AdmitResult {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if tok == "" {
		return AdmitResult{Status: http.StatusUnauthorized, Code: "unauthorized"}
	}
	snap := AuthSnapshot{
		UserID:   tok,
		Identity: newIntUser(tok),
	}
	if genHeader := r.Header.Get("X-Test-Session-Gen"); genHeader != "" {
		snap.HasSessionGeneration = true
		for _, ch := range genHeader {
			if ch >= '0' && ch <= '9' {
				snap.SessionGeneration = snap.SessionGeneration*10 + int64(ch-'0')
			}
		}
	}
	return AdmitResult{
		Status:   http.StatusOK,
		Snapshot: snap,
	}
}
func (d *integratedHubDeps) RecheckStanding(_ context.Context, snap AuthSnapshot) StandingResult {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.enabled {
		return StandingExperimentDisabled
	}
	if res, ok := d.standing[snap.UserID]; ok {
		return res
	}
	return StandingAllowed
}
func (d *integratedHubDeps) Logger() *slog.Logger { return slog.Default() }
func (d *integratedHubDeps) ListAuthorizedDirectory(ctx context.Context, snap AuthSnapshot) ([]voiceproto.DirectoryAgent, error) {
	agents, err := d.delegateH.ListAuthorizedAgents(ctx, snap.Identity.(principal.Identity))
	if err != nil {
		return nil, err
	}
	out := make([]voiceproto.DirectoryAgent, 0, len(agents))
	for _, a := range agents {
		out = append(out, voiceproto.DirectoryAgent{
			AgentID: a.Agent.Slug, Project: a.ProjectSlug, DisplayName: a.Agent.Name, Allowed: true,
		})
	}
	return out, nil
}
func (d *integratedHubDeps) ResolveDelegateTarget(ctx context.Context, snap AuthSnapshot, req voiceproto.ResolveTargetRequest) (voiceproto.ResolveTargetResult, error) {
	if d.RecheckStanding(ctx, snap) != StandingAllowed {
		return voiceproto.ResolveTargetResult{Outcome: voiceproto.ResolveOutcomeDenied, Reason: "revoked"}, nil
	}
	caller := snap.Identity.(principal.Identity)
	var (
		resolved *hubdelegate.TargetResolution
		err      error
	)
	if req.PinnedAgentID != "" {
		if strings.TrimSpace(req.PinnedFingerprint) == "" {
			resolved, err = d.delegateH.LookupAuthorizedAgent(ctx, caller, req.PinnedAgentID)
		} else {
			resolved, err = d.delegateH.VerifyPinnedTarget(ctx, caller, req.PinnedAgentID, req.PinnedFingerprint)
		}
	} else {
		resolved, err = d.delegateH.ResolveAuthorizedTargetWithOptions(ctx, caller, req.TargetHint, req.ProjectHint, hubdelegate.ResolveOptions{Voice: true})
	}
	if err != nil || resolved == nil {
		return voiceproto.ResolveTargetResult{Outcome: voiceproto.ResolveOutcomeDenied, Reason: "unable to resolve target agent"}, nil
	}
	mk := voiceproto.MatchKind(resolved.MatchKind)
	if resolved.StaleDestination {
		return voiceproto.ResolveTargetResult{Outcome: voiceproto.ResolveOutcomeStaleDestination, MatchKind: mk, Reason: resolved.Reason}, nil
	}
	if resolved.Denied {
		return voiceproto.ResolveTargetResult{Outcome: voiceproto.ResolveOutcomeDenied, MatchKind: mk, Reason: resolved.Reason}, nil
	}
	cands := make([]voiceproto.RecipientCandidate, 0, len(resolved.Candidates))
	for _, c := range resolved.Candidates {
		cands = append(cands, voiceproto.RecipientCandidate{AgentID: c.Agent.Slug, Project: c.ProjectSlug, DisplayName: c.Agent.Name})
	}
	if resolved.Ambiguous {
		return voiceproto.ResolveTargetResult{Outcome: voiceproto.ResolveOutcomeAmbiguous, MatchKind: mk, Candidates: cands, Reason: resolved.Reason}, nil
	}
	if resolved.Target == nil {
		return voiceproto.ResolveTargetResult{Outcome: voiceproto.ResolveOutcomeSubstringOnly, MatchKind: mk, Candidates: cands, Reason: resolved.Reason}, nil
	}
	t := resolved.Target
	return voiceproto.ResolveTargetResult{
		Outcome:   voiceproto.ResolveOutcomeResolved,
		MatchKind: mk,
		Target: &voiceproto.ResolvedTarget{
			AgentID:     t.Agent.ID,
			AgentSlug:   t.Agent.Slug,
			DisplayName: t.Agent.Name,
			ProjectID:   t.Agent.ProjectID,
			ProjectSlug: t.ProjectSlug,
			ProjectName: t.ProjectName,
			MatchKind:   mk,
			Fingerprint: resolved.Fingerprint,
		},
	}, nil
}
func (d *integratedHubDeps) DispatchDelegate(ctx context.Context, snap AuthSnapshot, req voiceproto.DispatchRequest) (voiceproto.DispatchReceipt, error) {
	d.mu.Lock()
	d.dispatchSnaps = append(d.dispatchSnaps, snap)
	d.mu.Unlock()
	if !req.Authorization.Valid() || req.RequestID == "" || req.Authorization.RequestID() != req.RequestID || req.Authorization.AgentID() != req.PinnedAgentID {
		return voiceproto.DispatchReceipt{RequestID: req.RequestID, Outcome: voiceproto.ToolOutcomeDenied, Reason: "dispatch authorization required"}, nil
	}
	if d.RecheckStanding(ctx, snap) != StandingAllowed {
		return voiceproto.DispatchReceipt{RequestID: req.RequestID, Outcome: voiceproto.ToolOutcomeDenied, Reason: "revoked"}, nil
	}
	caller := snap.Identity.(principal.Identity)
	var (
		resolved *hubdelegate.TargetResolution
		err      error
	)
	if req.PinnedAgentID != "" {
		resolved, err = d.delegateH.VerifyPinnedTarget(ctx, caller, req.PinnedAgentID, req.PinnedFingerprint)
	} else {
		resolved, err = d.delegateH.ResolveAuthorizedTargetWithOptions(ctx, caller, req.TargetHint, req.ProjectHint, hubdelegate.ResolveOptions{Voice: true})
	}
	if err != nil || resolved.Denied {
		return voiceproto.DispatchReceipt{RequestID: req.RequestID, Outcome: voiceproto.ToolOutcomeDenied, Recipient: req.TargetHint, Project: req.ProjectHint, Reason: "no accessible agent matched request"}, nil
	}
	if resolved.Ambiguous {
		cands := make([]voiceproto.RecipientCandidate, 0, len(resolved.Candidates))
		for _, c := range resolved.Candidates {
			cands = append(cands, voiceproto.RecipientCandidate{AgentID: c.Agent.Slug, Project: c.ProjectSlug, DisplayName: c.Agent.Name})
		}
		return voiceproto.DispatchReceipt{RequestID: req.RequestID, Outcome: voiceproto.ToolOutcomeAmbiguous, Candidates: cands, Reason: resolved.Reason}, nil
	}
	if resolved.Target == nil {
		return voiceproto.DispatchReceipt{RequestID: req.RequestID, Outcome: voiceproto.ToolOutcomeDenied, Recipient: req.TargetHint, Project: req.ProjectHint, Reason: resolved.Reason}, nil
	}
	res, sendErr := d.delegateH.SendMessage(ctx, hubdelegate.SendInput{
		Caller: caller, AgentID: resolved.Target.Agent.ID, Message: req.Body, RequestID: req.RequestID,
	})
	if sendErr != nil {
		return voiceproto.DispatchReceipt{RequestID: req.RequestID, Outcome: voiceproto.ToolOutcomeUnknown, Recipient: resolved.Target.Agent.Slug, Project: resolved.Target.ProjectSlug, Reason: "delivery status unknown"}, nil
	}
	return voiceproto.DispatchReceipt{
		RequestID: req.RequestID, Outcome: voiceproto.ToolOutcomeAccepted,
		MessageID: res.MessageID, Recipient: res.RecipientSlug, Project: resolved.Target.ProjectSlug,
	}, nil
}
func (d *integratedHubDeps) ReconcileDelegate(ctx context.Context, snap AuthSnapshot, requestID string) (voiceproto.DispatchReceipt, error) {
	res, err := d.delegateH.ReconcileSend(ctx, snap.Identity.(principal.Identity), requestID)
	if err != nil {
		return voiceproto.DispatchReceipt{RequestID: requestID, Outcome: voiceproto.ToolOutcomeUnknown}, nil
	}
	if res.Status == "sent" {
		return voiceproto.DispatchReceipt{RequestID: requestID, Outcome: voiceproto.ToolOutcomeAccepted, MessageID: res.MessageID, Recipient: res.RecipientSlug, Project: res.ProjectID}, nil
	}
	return voiceproto.DispatchReceipt{RequestID: requestID, Outcome: voiceproto.ToolOutcomeUnknown, Recipient: res.RecipientSlug, Project: res.ProjectID}, nil
}
func (d *integratedHubDeps) SubscribeReplyWakes(ownerUserID string) (<-chan ReplyWake, func()) {
	ch := make(chan ReplyWake, 16)
	d.mu.Lock()
	d.wakeSubs[ownerUserID] = append(d.wakeSubs[ownerUserID], ch)
	d.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			d.unsubCount.Add(1)
			d.mu.Lock()
			list := d.wakeSubs[ownerUserID]
			for i, c := range list {
				if c == ch {
					d.wakeSubs[ownerUserID] = append(list[:i], list[i+1:]...)
					break
				}
			}
			d.mu.Unlock()
		})
	}
}
func (d *integratedHubDeps) SubscribeReplyStateChanges(ownerUserID string) (<-chan ReplyStateChanged, func()) {
	ch := make(chan ReplyStateChanged, 16)
	d.mu.Lock()
	d.stateSubs[ownerUserID] = append(d.stateSubs[ownerUserID], ch)
	d.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			d.mu.Lock()
			list := d.stateSubs[ownerUserID]
			for i, c := range list {
				if c == ch {
					d.stateSubs[ownerUserID] = append(list[:i], list[i+1:]...)
					break
				}
			}
			d.mu.Unlock()
		})
	}
}

func (d *integratedHubDeps) ListPendingReplies(ctx context.Context, snap AuthSnapshot) ([]ResolvedReply, error) {
	del, err := d.st.GetPersonalDelegateByOwner(ctx, snap.UserID)
	if err != nil {
		return nil, nil
	}
	pending, err := d.st.ListDelegatePendingReplies(ctx, del.ID, 50)
	if err != nil {
		return nil, err
	}
	var out []ResolvedReply
	for _, rep := range pending {
		if r, ok, _ := d.ResolvePendingReply(ctx, snap, rep.ID); ok && r != nil {
			out = append(out, *r)
		}
	}
	return out, nil
}
func (d *integratedHubDeps) ResolvePendingReply(ctx context.Context, snap AuthSnapshot, replyID string) (*ResolvedReply, bool, error) {
	if d.RecheckStanding(ctx, snap) != StandingAllowed {
		return nil, false, nil
	}
	rep, err := d.st.GetDelegatePendingReply(ctx, replyID)
	if err != nil || rep == nil || rep.OwnerUserID != snap.UserID {
		return nil, false, nil
	}
	if !d.isAllowed(snap.UserID, rep.SenderAgentID) {
		return nil, false, nil
	}
	msg, err := d.st.GetMessage(ctx, rep.MessageID)
	if err != nil || msg == nil {
		return nil, false, nil
	}
	projLabel := rep.ProjectID
	if p, pErr := d.st.GetProject(ctx, rep.ProjectID); pErr == nil && p != nil {
		projLabel = p.Slug
	}
	return &ResolvedReply{
		ReplyID:       rep.ID,
		DelegateID:    rep.DelegateID,
		SenderAgentID: rep.SenderAgentID,
		Incoming: voiceproto.IncomingReply{
			MessageID: rep.MessageID,
			Sender:    rep.SenderAgentSlug,
			Project:   projLabel,
			Summary:   msg.Msg,
		},
	}, true, nil
}
func (d *integratedHubDeps) CheckReplyAccess(_ context.Context, snap AuthSnapshot, senderAgentID string) bool {
	if d.RecheckStanding(context.Background(), snap) != StandingAllowed {
		return false
	}
	return d.isAllowed(snap.UserID, senderAgentID)
}
func (d *integratedHubDeps) RecallEnabled() bool { return false }
func (d *integratedHubDeps) ReadRecall(context.Context, AuthSnapshot, recall.Query) (recall.Facts, error) {
	return recall.Facts{Status: recall.StatusUnavailable}, nil
}
func (d *integratedHubDeps) AckPendingReply(ctx context.Context, snap AuthSnapshot, replyID string, action string, detail string) error {
	rep, err := d.st.GetDelegatePendingReply(ctx, replyID)
	if err != nil || rep == nil || rep.OwnerUserID != snap.UserID {
		return nil
	}
	now := time.Now().UTC()
	if action == store.DelegateReplyStatePresented {
		return d.st.MarkDelegateReplyPresented(ctx, rep.ID, now)
	}
	if action == store.DelegateReplyStateAcknowledged {
		reason := ""
		if detail == store.DelegateReplyAckReasonCompleted || detail == store.DelegateReplyAckReasonDismissed {
			reason = detail
		}
		return d.st.AckDelegateReply(ctx, rep.ID, now, reason)
	}
	return nil
}

func (d *integratedHubDeps) MarkRepliesRecapped(ctx context.Context, snap AuthSnapshot, replyIDs []string, outcome string) error {
	if len(replyIDs) == 0 {
		return nil
	}
	owned := make([]string, 0, len(replyIDs))
	for _, rid := range replyIDs {
		rep, err := d.st.GetDelegatePendingReply(ctx, rid)
		if err != nil || rep == nil || rep.OwnerUserID != snap.UserID {
			continue
		}
		owned = append(owned, rep.ID)
	}
	if len(owned) == 0 {
		return nil
	}
	_, err := d.st.MarkDelegateRepliesRecapped(ctx, owned, time.Now().UTC(), outcome)
	return err
}

func seedIntEntity(t *testing.T, st store.Store, userID, projSlug, agentSlug string) (*store.User, *store.Project, *store.Agent) {
	t.Helper()
	ctx := context.Background()
	u := &store.User{ID: userID, Email: userID + "@example.com", DisplayName: userID, Status: store.UserStatusActive, Role: "member"}
	_ = st.CreateUser(ctx, u)
	p := &store.Project{ID: uuid.NewString(), Name: projSlug, Slug: projSlug}
	require.NoError(t, st.CreateProject(ctx, p))
	ag := &store.Agent{ID: uuid.NewString(), Slug: agentSlug, Name: agentSlug, ProjectID: p.ID, MessageMode: store.MessageModeDirect}
	require.NoError(t, st.CreateAgent(ctx, ag))
	return u, p, ag
}

func dialVoiceWS(t *testing.T, srvURL, userID string) (*websocket.Conn, voiceproto.SessionReadyMessage) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(srvURL, "http") + "/api/v1/voice/ws"
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer "+userID)
	d := websocket.Dialer{Subprotocols: []string{SubprotocolV1}}
	conn, resp, err := d.Dial(wsURL, hdr)
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	hello, err := voiceproto.MarshalMessage(voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
	})
	require.NoError(t, err)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, hello))
	_, raw, err := conn.ReadMessage()
	require.NoError(t, err)
	msg, err := voiceproto.UnmarshalMessage(raw)
	require.NoError(t, err)
	ready, ok := msg.(voiceproto.SessionReadyMessage)
	require.True(t, ok, "expected session.ready, got %T", msg)
	return conn, ready
}

func sendPCMUtterance(t *testing.T, conn *websocket.Conn, epoch uint64, uttID string, streamID uint32, pcm []byte, disp voiceproto.InputDisposition) {
	t.Helper()
	startRaw, err := voiceproto.MarshalMessage(voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: epoch,
		UtteranceID: uttID, StreamID: streamID, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
	})
	require.NoError(t, err)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, startRaw))

	frameRaw, err := voiceproto.EncodeAudioFrame(voiceproto.AudioFrame{
		Version: voiceproto.ProtocolVersion, Kind: voiceproto.FrameKindInput,
		StreamID: streamID, Epoch: epoch, Sequence: 0, Payload: pcm,
	})
	require.NoError(t, err)
	require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, frameRaw))

	reason := voiceproto.InputEndRelease
	if disp == voiceproto.InputDispositionDiscard {
		reason = voiceproto.InputEndCancel
	}
	endRaw, err := voiceproto.MarshalMessage(voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: epoch,
		UtteranceID: uttID, StreamID: streamID, Disposition: disp, Reason: reason,
	})
	require.NoError(t, err)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, endRaw))
}

func readUntilGeneratedPlaybackEnd(t *testing.T, conn *websocket.Conn, timeout time.Duration) (voiceproto.PlaybackEndMessage, []voiceproto.Message, int) {
	t.Helper()
	var msgs []voiceproto.Message
	binFrames := 0
	var generatedEnd voiceproto.PlaybackEndMessage
	var gotEnd bool
	deadline := time.Now().Add(timeout)
	for {
		_ = conn.SetReadDeadline(deadline)
		mt, data, err := conn.ReadMessage()
		require.NoError(t, err, "timed out waiting for generated playback.end (saw %d msgs=%+v, %d bin frames)", len(msgs), msgs, binFrames)
		if mt == websocket.BinaryMessage {
			binFrames++
			if gotEnd && binFrames >= 2 {
				return generatedEnd, msgs, binFrames
			}
			continue
		}
		m, err := voiceproto.UnmarshalMessage(data)
		require.NoError(t, err)
		msgs = append(msgs, m)
		if pe, ok := m.(voiceproto.PlaybackEndMessage); ok && pe.Reason == voiceproto.PlaybackEndGenerated {
			generatedEnd = pe
			gotEnd = true
			// Frames are written in emitted order, so they precede their end.
			if binFrames >= 2 {
				return generatedEnd, msgs, binFrames
			}
		}
	}
}

func readUntilMessage[T voiceproto.Message](t *testing.T, conn *websocket.Conn, timeout time.Duration) (T, []voiceproto.Message, int) {
	t.Helper()
	var zero T
	var msgs []voiceproto.Message
	binFrames := 0
	deadline := time.Now().Add(timeout)
	for {
		_ = conn.SetReadDeadline(deadline)
		mt, data, err := conn.ReadMessage()
		require.NoError(t, err, "timed out waiting for %T (saw %d msgs=%+v, %d bin frames)", zero, len(msgs), msgs, binFrames)
		if mt == websocket.BinaryMessage {
			binFrames++
			continue
		}
		m, err := voiceproto.UnmarshalMessage(data)
		require.NoError(t, err)
		msgs = append(msgs, m)
		if target, ok := m.(T); ok {
			return target, msgs, binFrames
		}
	}
}

func TestIntegration_ExplicitProviderModeFailsClosed(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "should-never-auto-enable")
	hub := newIntegratedHubDeps(t)
	h := NewHandler(hub, DefaultConfig()) // ProviderModeUnconfigured
	srv := httptest.NewServer(h)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/voice/ws"
	hdr := http.Header{"Authorization": {"Bearer " + uuid.NewString()}}
	conn, _, err := (&websocket.Dialer{Subprotocols: []string{SubprotocolV1}}).Dial(wsURL, hdr)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	hello, _ := voiceproto.MarshalMessage(voiceproto.SessionHelloMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindCLI, Audio: voiceproto.DefaultAudioFormat(),
	})
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, hello))
	_, raw, err := conn.ReadMessage()
	require.NoError(t, err)
	msg, err := voiceproto.UnmarshalMessage(raw)
	require.NoError(t, err)
	errMsg, ok := msg.(voiceproto.SessionErrorMessage)
	require.True(t, ok, "expected session.error when unconfigured, got %T", msg)
	assert.Equal(t, voiceproto.ErrCodeProviderError, errMsg.Code)
	assert.NotContains(t, errMsg.Message, "GEMINI_API_KEY")
}

func TestIntegration_TwoAudioPayloadsBothOrdersDiscardDeniedAmbiguous(t *testing.T) {
	mock := newMockGeminiServer(t)
	hub := newIntegratedHubDeps(t)

	aliceID := uuid.NewString()
	_, _, agAlpha := seedIntEntity(t, hub.st, aliceID, "alpha", "agent-alpha")
	_, _, agBeta := seedIntEntity(t, hub.st, aliceID, "beta", "agent-beta")
	_, _, agBuild1 := seedIntEntity(t, hub.st, aliceID, "red", "builder")
	_, _, agBuild2 := seedIntEntity(t, hub.st, aliceID, "blue", "builder")
	_, _, agSecret := seedIntEntity(t, hub.st, uuid.NewString(), "secret", "secret-agent")

	hub.setAllowed(aliceID, agAlpha.ID, true)
	hub.setAllowed(aliceID, agBeta.ID, true)
	hub.setAllowed(aliceID, agBuild1.ID, true)
	hub.setAllowed(aliceID, agBuild2.ID, true)
	// agSecret is deliberately NOT allowed for alice.

	pcmAlpha := []byte{0xA1, 0xA2, 0xA3, 0xA4, 0xA5, 0xA6, 0xA7, 0xA8, 0x01, 0x02}
	pcmBeta := []byte{0xB1, 0xB2, 0xB3, 0xB4, 0xB5, 0xB6, 0xB7, 0xB8, 0x03, 0x04}
	pcmDiscard := []byte{0xD1, 0xD2, 0xD3, 0xD4, 0xD5, 0xD6, 0xD7, 0xD8, 0x05, 0x06}
	pcmDenied := []byte{0xE1, 0xE2, 0xE3, 0xE4, 0xE5, 0xE6, 0xE7, 0xE8, 0x07, 0x08}
	pcmAmbig := []byte{0xF1, 0xF2, 0xF3, 0xF4, 0xF5, 0xF6, 0xF7, 0xF8, 0x09, 0x0A}

	mock.registerPCMRoute(pcmAlpha, mockRoute{
		targetHint:      "agent-alpha",
		projectHint:     "alpha",
		body:            "hello alpha",
		inputTranscript: "Tell agent-alpha in alpha hello alpha",
		evidenceMode:    providertest.EvidenceBeforeTool,
	})
	mock.registerPCMRoute(pcmBeta, mockRoute{
		targetHint:      "agent-beta",
		projectHint:     "beta",
		body:            "hello beta",
		inputTranscript: "Tell agent-beta in beta hello beta",
		evidenceMode:    providertest.EvidenceBeforeTool,
	})
	mock.registerPCMRoute(pcmDenied, mockRoute{
		targetHint:      agSecret.Slug,
		projectHint:     "secret",
		body:            "probe secret",
		inputTranscript: "Tell secret-agent in secret probe secret",
		evidenceMode:    providertest.EvidenceBeforeTool,
	})
	mock.registerPCMRoute(pcmAmbig, mockRoute{
		targetHint:      "builder",
		body:            "ambiguous build",
		inputTranscript: "Tell builder ambiguous build",
		evidenceMode:    providertest.EvidenceBeforeTool,
	})

	cfg := DefaultConfig()
	cfg.EnforcePreSendGround = false // exercises direct Gemini audio routing/discard/denied/ambiguous transport
	cfg.ProviderMode = ProviderModeGemini
	cfg.MaxProviderTurnsPerMinute = 120
	cfg.MaxProviderTurnsBurst = 30
	cfg.Gemini = GeminiProviderConfig{
		EndpointURL:             mock.wsURL(),
		CredentialLookup:        gemini.StaticCredentialLookup("offline-test-key"),
		AllowInsecureLoopbackWS: true,
	}
	h := NewHandler(hub, cfg)
	srv := httptest.NewServer(h)
	defer srv.Close()

	// Forward order: Alpha then Beta
	conn1, ready1 := dialVoiceWS(t, srv.URL, aliceID)
	defer func() { _ = conn1.Close() }()

	// Discard first -> zero planning, zero dispatch.
	sendPCMUtterance(t, conn1, ready1.Epoch, "u_disc", 1, pcmDiscard, voiceproto.InputDispositionDiscard)
	time.Sleep(50 * time.Millisecond)
	mock.mu.Lock()
	assert.Equal(t, 0, mock.planCalls, "discard must produce zero provider planning calls")
	mock.mu.Unlock()
	hub.mu.Lock()
	assert.Empty(t, hub.dispatched, "discard must produce zero dispatches")
	hub.mu.Unlock()

	sendPCMUtterance(t, conn1, ready1.Epoch, "u_a1", 2, pcmAlpha, voiceproto.InputDispositionCommit)
	pbEnd1, msgs1, frames1 := readUntilGeneratedPlaybackEnd(t, conn1, 3*time.Second)
	assert.Equal(t, voiceproto.PlaybackEndGenerated, pbEnd1.Reason)
	assert.Greater(t, frames1, 0)
	var trAlpha voiceproto.ToolResultMessage
	for _, m := range msgs1 {
		if tr, ok := m.(voiceproto.ToolResultMessage); ok {
			trAlpha = tr
		}
	}
	assert.Equal(t, voiceproto.ToolOutcomeAccepted, trAlpha.Outcome)
	assert.Equal(t, "agent-alpha", trAlpha.Recipient)
	assert.NotEmpty(t, trAlpha.MessageID)

	sendPCMUtterance(t, conn1, ready1.Epoch, "u_b1", 3, pcmBeta, voiceproto.InputDispositionCommit)
	_, msgs2, _ := readUntilGeneratedPlaybackEnd(t, conn1, 3*time.Second)
	var trBeta voiceproto.ToolResultMessage
	for _, m := range msgs2 {
		if tr, ok := m.(voiceproto.ToolResultMessage); ok {
			trBeta = tr
		}
	}
	assert.Equal(t, voiceproto.ToolOutcomeAccepted, trBeta.Outcome)
	assert.Equal(t, "agent-beta", trBeta.Recipient)

	// Reversed order on fresh connection: Beta then Alpha
	conn2, ready2 := dialVoiceWS(t, srv.URL, aliceID)
	defer func() { _ = conn2.Close() }()
	sendPCMUtterance(t, conn2, ready2.Epoch, "u_b2", 1, pcmBeta, voiceproto.InputDispositionCommit)
	_, msgsRev1, _ := readUntilGeneratedPlaybackEnd(t, conn2, 3*time.Second)
	for _, m := range msgsRev1 {
		if tr, ok := m.(voiceproto.ToolResultMessage); ok {
			assert.Equal(t, "agent-beta", tr.Recipient)
		}
	}
	sendPCMUtterance(t, conn2, ready2.Epoch, "u_a2", 2, pcmAlpha, voiceproto.InputDispositionCommit)
	_, msgsRev2, _ := readUntilGeneratedPlaybackEnd(t, conn2, 3*time.Second)
	for _, m := range msgsRev2 {
		if tr, ok := m.(voiceproto.ToolResultMessage); ok {
			assert.Equal(t, "agent-alpha", tr.Recipient)
		}
	}

	// Denied target -> no false success, zero dispatch, sender_kind="live_agent" on prior dispatches.
	hub.mu.Lock()
	dispatchedBefore := len(hub.dispatched)
	for _, dm := range hub.dispatched {
		assert.Equal(t, messages.SenderKindLiveAgent, dm.Metadata[messages.MetadataSenderKind])
	}
	hub.mu.Unlock()

	sendPCMUtterance(t, conn2, ready2.Epoch, "u_denied", 3, pcmDenied, voiceproto.InputDispositionCommit)
	_, msgsDenied, _ := readUntilGeneratedPlaybackEnd(t, conn2, 3*time.Second)
	for _, m := range msgsDenied {
		if tr, ok := m.(voiceproto.ToolResultMessage); ok {
			assert.Equal(t, voiceproto.ToolOutcomeDenied, tr.Outcome)
			assert.Empty(t, tr.MessageID)
		}
	}

	// Ambiguous target -> tool.result ambiguous with 2 authorized candidates, zero dispatch.
	sendPCMUtterance(t, conn2, ready2.Epoch, "u_ambig", 4, pcmAmbig, voiceproto.InputDispositionCommit)
	_, msgsAmbig, _ := readUntilGeneratedPlaybackEnd(t, conn2, 3*time.Second)
	for _, m := range msgsAmbig {
		if tr, ok := m.(voiceproto.ToolResultMessage); ok {
			assert.Equal(t, voiceproto.ToolOutcomeAmbiguous, tr.Outcome)
			assert.Len(t, tr.Candidates, 2)
		}
	}

	hub.mu.Lock()
	assert.Equal(t, dispatchedBefore, len(hub.dispatched), "denied and ambiguous turns must produce zero dispatches")
	hub.mu.Unlock()
}

func TestIntegration_DelayedReplyReturnPathFencePresenceRevocationAndIsolation(t *testing.T) {
	ctx := context.Background()
	mock := newMockGeminiServer(t)
	hub := newIntegratedHubDeps(t)

	aliceID := uuid.NewString()
	bobID := uuid.NewString()
	_, projA, agA := seedIntEntity(t, hub.st, aliceID, "proj-a", "agent-a")
	_, _, agB := seedIntEntity(t, hub.st, bobID, "proj-b", "agent-b")
	hub.setAllowed(aliceID, agA.ID, true)
	hub.setAllowed(bobID, agB.ID, true)

	// Ensure alice's personal delegate exists.
	delAlice, err := hub.st.GetOrCreatePersonalDelegate(ctx, aliceID)
	require.NoError(t, err)

	cfg := DefaultConfig()
	cfg.ProviderMode = ProviderModeGemini
	cfg.RecheckInterval = 30 * time.Millisecond
	cfg.MaxProviderTurnsPerMinute = 120
	cfg.MaxProviderTurnsBurst = 30
	cfg.Gemini = GeminiProviderConfig{
		EndpointURL:             mock.wsURL(),
		CredentialLookup:        gemini.StaticCredentialLookup("offline-test-key"),
		AllowInsecureLoopbackWS: true,
	}
	h := NewHandler(hub, cfg)
	srv := httptest.NewServer(h)
	defer srv.Close()

	// Concurrent multi-user sessions: alice + bob.
	connAlice, readyAlice := dialVoiceWS(t, srv.URL, aliceID)
	defer func() { _ = connAlice.Close() }()
	connBob, _ := dialVoiceWS(t, srv.URL, bobID)
	defer func() { _ = connBob.Close() }()

	// 1. Delayed reply arrives for alice without a new user turn.
	convID := uuid.NewString()
	replyMsg1 := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projA.ID,
		ConversationID: convID,
		Sender:         "agent:" + agA.Slug,
		SenderID:       agA.ID,
		Recipient:      "delegate:" + delAlice.ID,
		RecipientID:    delAlice.ID,
		Msg:            "Tests are green.",
		Type:           messages.TypeInstruction,
		DispatchState:  store.MessageDispatchDelivered,
	}
	pendingRep, err := hub.delegateH.DeliverReply(ctx, hubdelegate.DeliverReplyInput{
		DelegateID:     delAlice.ID,
		ConversationID: convID,
		Message:        replyMsg1,
		SenderAgent:    agA,
	})
	require.NoError(t, err)

	// Alice receives reply.card + cue + isolated synthesis audio (0 tools declared) + playback.end(generated) for reply.
	var pbStart voiceproto.PlaybackStartMessage
	var pbEnd voiceproto.PlaybackEndMessage
	var sawCard bool
	var binFrames int
	deadline := time.Now().Add(3 * time.Second)
	for {
		_ = connAlice.SetReadDeadline(deadline)
		mt, data, rErr := connAlice.ReadMessage()
		require.NoError(t, rErr)
		if mt == websocket.BinaryMessage {
			binFrames++
			continue
		}
		m, uErr := voiceproto.UnmarshalMessage(data)
		require.NoError(t, uErr)
		if c, ok := m.(voiceproto.ReplyCardMessage); ok && c.MessageID == replyMsg1.ID {
			sawCard = true
		}
		if ps, ok := m.(voiceproto.PlaybackStartMessage); ok && ps.Kind == voiceproto.PlaybackKindReply {
			pbStart = ps
		}
		if pe, ok := m.(voiceproto.PlaybackEndMessage); ok && pbStart.PlaybackID != "" && pe.PlaybackID == pbStart.PlaybackID {
			pbEnd = pe
			// Frames are written in emitted order, before their end.
			break
		}
	}
	assert.Equal(t, voiceproto.PlaybackEndGenerated, pbEnd.Reason)
	assert.Greater(t, binFrames, 0)
	// The playing-state card update follows the playback end on the wire.
	_, _, _ = readUntilMessage[voiceproto.ReplyCardMessage](t, connAlice, 2*time.Second)
	require.True(t, sawCard, "expected reply.card for delayed reply")
	require.NotEmpty(t, pbStart.PlaybackID)

	// Verify isolated synthesis connection declared 0 tools.
	mock.mu.Lock()
	require.NotEmpty(t, mock.synthesisToolsSeen)
	for _, n := range mock.synthesisToolsSeen {
		assert.Equal(t, 0, n, "isolated delayed-reply synthesis must declare zero tools")
	}
	mock.mu.Unlock()

	// Decision (5): After card write & playback.end(generated), DB row is "presented" (still recoverable), NOT "acknowledged".
	storedRep, err := hub.st.GetDelegatePendingReply(ctx, pendingRep.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DelegateReplyStatePresented, storedRep.State)

	// Sending exact playback.ack(completed) matching epoch, playback_id, generation, and final seq completes it.
	ackRaw, err := voiceproto.MarshalMessage(voiceproto.PlaybackAckMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck,
		Epoch: readyAlice.Epoch, PlaybackID: pbStart.PlaybackID, Generation: pbStart.Generation,
		Seq: pbEnd.LastSentSeq, Status: voiceproto.PlaybackAckCompleted,
	})
	require.NoError(t, err)
	require.NoError(t, connAlice.WriteMessage(websocket.TextMessage, ackRaw))
	_, _, _ = readUntilMessage[voiceproto.ReplyCardMessage](t, connAlice, 2*time.Second)

	require.Eventually(t, func() bool {
		r, gErr := hub.st.GetDelegatePendingReply(ctx, pendingRep.ID)
		return gErr == nil && r.State == store.DelegateReplyStateAcknowledged
	}, 2*time.Second, 20*time.Millisecond, "exact playback.ack(completed) must terminally acknowledge reply")

	// 2. Presence away -> delayed reply emits card silently with zero synthesis calls.
	awayRaw, _ := voiceproto.MarshalMessage(voiceproto.ActivityUpdateMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate,
		Epoch: readyAlice.Epoch, Presence: voiceproto.PresenceAway, ActiveView: "chat",
	})
	require.NoError(t, connAlice.WriteMessage(websocket.TextMessage, awayRaw))
	time.Sleep(40 * time.Millisecond)

	mock.mu.Lock()
	synthBeforeAway := mock.synthesisCalls
	mock.mu.Unlock()

	replyMsg2 := &store.Message{
		ID: uuid.NewString(), ProjectID: projA.ID, ConversationID: convID,
		Sender: "agent:" + agA.Slug, SenderID: agA.ID, Recipient: "delegate:" + delAlice.ID, RecipientID: delAlice.ID,
		Msg: "Away reply", Type: messages.TypeInstruction, DispatchState: store.MessageDispatchDelivered,
	}
	_, err = hub.delegateH.DeliverReply(ctx, hubdelegate.DeliverReplyInput{
		DelegateID: delAlice.ID, ConversationID: convID, Message: replyMsg2, SenderAgent: agA,
	})
	require.NoError(t, err)

	cardAway, _, _ := readUntilMessage[voiceproto.ReplyCardMessage](t, connAlice, 2*time.Second)
	assert.Equal(t, replyMsg2.ID, cardAway.MessageID)
	time.Sleep(50 * time.Millisecond)
	mock.mu.Lock()
	assert.Equal(t, synthBeforeAway, mock.synthesisCalls, "away presence must hold synthesis (zero wasted synthesis)")
	mock.mu.Unlock()

	// 3. Revoke alice's access to agA -> card.action(selected) replay is blocked with ErrCodeForbidden.
	activeRaw, _ := voiceproto.MarshalMessage(voiceproto.ActivityUpdateMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate,
		Epoch: readyAlice.Epoch, Presence: voiceproto.PresenceActive, ActiveView: "chat",
	})
	require.NoError(t, connAlice.WriteMessage(websocket.TextMessage, activeRaw))
	time.Sleep(40 * time.Millisecond)

	hub.setAllowed(aliceID, agA.ID, false)
	selRaw, _ := voiceproto.MarshalMessage(voiceproto.CardActionMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
		Epoch: readyAlice.Epoch, MessageID: replyMsg2.ID, Action: voiceproto.CardActionSelected,
	})
	require.NoError(t, connAlice.WriteMessage(websocket.TextMessage, selRaw))
	errEnv, _, _ := readUntilMessage[voiceproto.SessionErrorMessage](t, connAlice, 2*time.Second)
	assert.Equal(t, voiceproto.ErrCodeForbidden, errEnv.Code)

	// 4. Speech-failure fallback preserves visible card on forced synthesis failure.
	hub.setAllowed(aliceID, agA.ID, true)
	mock.mu.Lock()
	mock.failSynthesis = true
	mock.mu.Unlock()
	replyMsg3 := &store.Message{
		ID: uuid.NewString(), ProjectID: projA.ID, ConversationID: convID,
		Sender: "agent:" + agA.Slug, SenderID: agA.ID, Recipient: "delegate:" + delAlice.ID, RecipientID: delAlice.ID,
		Msg: "Fallback reply", Type: messages.TypeInstruction, DispatchState: store.MessageDispatchDelivered,
	}
	_, err = hub.delegateH.DeliverReply(ctx, hubdelegate.DeliverReplyInput{
		DelegateID: delAlice.ID, ConversationID: convID, Message: replyMsg3, SenderAgent: agA,
	})
	require.NoError(t, err)
	sfErr, _, _ := readUntilMessage[voiceproto.SessionErrorMessage](t, connAlice, 2*time.Second)
	assert.Equal(t, voiceproto.ErrCodeSpeechFailed, sfErr.Code)
	sfCard, _, _ := readUntilMessage[voiceproto.ReplyCardMessage](t, connAlice, 2*time.Second)
	assert.Equal(t, voiceproto.CardPlaybackSpeechFailed, sfCard.PlaybackState)

	// 5. Revoking alice's standing closes her WS (4401), unsubscribes wakes, and immediately evicts SessionRegistry
	//    while bob's concurrent session remains intact!
	hub.setStanding(aliceID, StandingRevoked)
	require.Eventually(t, func() bool {
		return h.Registry().SessionCountForUser(aliceID) == 0
	}, 2*time.Second, 20*time.Millisecond, "revoked session must be immediately evicted from SessionRegistry")
	assert.Equal(t, 1, h.Registry().SessionCountForUser(bobID), "bob's concurrent session must remain isolated and active")
	assert.GreaterOrEqual(t, hub.unsubCount.Load(), int32(1), "reply wake subscription must be unsubscribed on teardown")

	// 6. Disabling hub.voice_mode closes bob's session and evicts it immediately.
	hub.setEnabled(false)
	require.Eventually(t, func() bool {
		return h.Registry().SessionCountForUser(bobID) == 0
	}, 2*time.Second, 20*time.Millisecond, "experiment-off session must be immediately evicted from SessionRegistry")
}

func TestIntegration_ReconnectRefreshesDispatcherAuthSnapshot(t *testing.T) {
	mock := newMockGeminiServer(t)
	hub := newIntegratedHubDeps(t)

	aliceID := uuid.NewString()
	_, _, agAlpha := seedIntEntity(t, hub.st, aliceID, "alpha", "agent-alpha")
	hub.setAllowed(aliceID, agAlpha.ID, true)

	pcmAlpha := []byte{0xA1, 0xA2, 0xA3, 0xA4, 0xA5, 0xA6, 0xA7, 0xA8, 0x01, 0x02}
	mock.registerPCMRoute(pcmAlpha, mockRoute{targetHint: "agent-alpha", projectHint: "alpha", body: "ping alpha"})

	cfg := DefaultConfig()
	cfg.EnforcePreSendGround = false // exercises direct Gemini audio routing/discard/denied/ambiguous transport
	cfg.ProviderMode = ProviderModeGemini
	cfg.MaxProviderTurnsPerMinute = 120
	cfg.MaxProviderTurnsBurst = 30
	cfg.Gemini = GeminiProviderConfig{
		EndpointURL:             mock.wsURL(),
		CredentialLookup:        gemini.StaticCredentialLookup("offline-test-key"),
		AllowInsecureLoopbackWS: true,
	}
	h := NewHandler(hub, cfg)
	srv := httptest.NewServer(h)
	defer srv.Close()

	dialWithGen := func(sessionID, gen string) (*websocket.Conn, voiceproto.SessionReadyMessage) {
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/voice/ws"
		hdr := http.Header{
			"Authorization":      {"Bearer " + aliceID},
			"X-Test-Session-Gen": {gen},
		}
		conn, resp, err := (&websocket.Dialer{Subprotocols: []string{SubprotocolV1}}).Dial(wsURL, hdr)
		require.NoError(t, err)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		hello, err := voiceproto.MarshalMessage(voiceproto.SessionHelloMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello,
			SessionID: sessionID, ClientKind: voiceproto.ClientKindWeb, Audio: voiceproto.DefaultAudioFormat(),
		})
		require.NoError(t, err)
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, hello))
		_, raw, err := conn.ReadMessage()
		require.NoError(t, err)
		msg, err := voiceproto.UnmarshalMessage(raw)
		require.NoError(t, err)
		ready, ok := msg.(voiceproto.SessionReadyMessage)
		require.True(t, ok, "expected session.ready, got %T", msg)
		return conn, ready
	}

	// 1. Initial connection with session generation 1.
	conn1, ready1 := dialWithGen("", "1")
	sendPCMUtterance(t, conn1, ready1.Epoch, "u_gen1", 1, pcmAlpha, voiceproto.InputDispositionCommit)
	_, _, _ = readUntilGeneratedPlaybackEnd(t, conn1, 3*time.Second)
	_ = conn1.Close()

	// 2. Same-user reconnect to retained session_id with refreshed session generation 2.
	conn2, ready2 := dialWithGen(ready1.SessionID, "2")
	defer func() { _ = conn2.Close() }()
	assert.Equal(t, ready1.SessionID, ready2.SessionID)
	assert.Greater(t, ready2.Epoch, ready1.Epoch)

	sendPCMUtterance(t, conn2, ready2.Epoch, "u_gen2", 2, pcmAlpha, voiceproto.InputDispositionCommit)
	_, _, _ = readUntilGeneratedPlaybackEnd(t, conn2, 3*time.Second)

	hub.mu.Lock()
	defer hub.mu.Unlock()
	require.Len(t, hub.dispatchSnaps, 2)
	assert.Equal(t, int64(1), hub.dispatchSnaps[0].SessionGeneration)
	assert.Equal(t, int64(2), hub.dispatchSnaps[1].SessionGeneration)
}

func seedIntEntityWithDisplayName(t *testing.T, st store.Store, userID, projSlug, agentSlug, displayName string) (*store.User, *store.Project, *store.Agent) {
	t.Helper()
	ctx := context.Background()
	u := &store.User{ID: userID, Email: userID + "@example.com", DisplayName: userID, Status: store.UserStatusActive, Role: "member"}
	_ = st.CreateUser(ctx, u)
	p := &store.Project{ID: uuid.NewString(), Name: projSlug, Slug: projSlug}
	require.NoError(t, st.CreateProject(ctx, p))
	ag := &store.Agent{ID: uuid.NewString(), Slug: agentSlug, Name: displayName, ProjectID: p.ID, MessageMode: store.MessageModeDirect}
	require.NoError(t, st.CreateAgent(ctx, ag))
	return u, p, ag
}

// TestIntegration_GeminiAndOpenAI_SameNameReportersAndDelayedReply exercises
// BOTH ProviderModeGemini and ProviderModeOpenAI through Handler.buildSession
// against local fake WebSocket upstreams and real ResolveAuthorizedTarget:
//   - OpenAI proposing display name "Reporter" + project "Beta" resolves to
//     reporter-beta and speaks "Okay, I sent that to Reporter in Beta." without
//     false invariant suppression.
//   - Gemini proposing synthetic slug "reporter-beta" + project "beta" resolves
//     identically to reporter-beta.
//   - Omitted project hint ("Reporter") resolves to ToolOutcomeAmbiguous with
//     both candidates and zero dispatches.
//   - Denied target and discarded turns produce zero dispatches.
//   - OpenAI delayed reply uses isolated tool-free synthesis (0 tools declared).
func TestIntegration_GeminiAndOpenAI_SameNameReportersAndDelayedReply(t *testing.T) {
	ctx := context.Background()
	mockGemini := newMockGeminiServer(t)
	mockOpenAI := newMockOpenAIServer(t)
	hub := newIntegratedHubDeps(t)

	aliceID := uuid.NewString()
	_, projAlpha, agRepAlpha := seedIntEntityWithDisplayName(t, hub.st, aliceID, "alpha", "reporter-alpha", "Reporter")
	_, projBeta, agRepBeta := seedIntEntityWithDisplayName(t, hub.st, aliceID, "beta", "reporter-beta", "Reporter")
	_, _, agSecret := seedIntEntity(t, hub.st, uuid.NewString(), "secret", "secret-agent")

	hub.setAllowed(aliceID, agRepAlpha.ID, true)
	hub.setAllowed(aliceID, agRepBeta.ID, true)
	// agSecret is deliberately NOT allowed for alice.

	delAlice, err := hub.st.GetOrCreatePersonalDelegate(ctx, aliceID)
	require.NoError(t, err)

	pcmBeta := []byte{0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x01, 0x02}
	pcmAmbig := []byte{0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28, 0x03, 0x04}
	pcmDenied := []byte{0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x37, 0x38, 0x05, 0x06}
	pcmDiscard := []byte{0x41, 0x42, 0x43, 0x44, 0x45, 0x46, 0x47, 0x48, 0x07, 0x08}

	// OpenAI proposes DisplayName "Reporter" + project "Beta" and speaks display-name confirmation.
	mockOpenAI.registerPCMRoute(pcmBeta, mockOpenAIRoute{targetHint: "Reporter", projectHint: "Beta", body: "is the report ready"})
	mockOpenAI.registerPCMRoute(pcmAmbig, mockOpenAIRoute{targetHint: "Reporter", projectHint: "", body: "is the report ready"})
	mockOpenAI.registerPCMRoute(pcmDenied, mockOpenAIRoute{targetHint: agSecret.Slug, projectHint: "secret", body: "probe secret"})
	mockOpenAI.receiptTextOverride = func(resp map[string]any) string {
		if outcome, _ := resp["outcome"].(string); outcome == string(voiceproto.ToolOutcomeAccepted) {
			return "Okay, I sent that to Reporter in Beta."
		}
		return ""
	}

	// Gemini proposes synthetic slug "reporter-beta" + project "beta".
	mockGemini.registerPCMRoute(pcmBeta, mockRoute{targetHint: "reporter-beta", projectHint: "beta", body: "is the report ready"})

	// 1. OpenAI session via Handler.buildSession + ProviderConfig.
	oaCfg := DefaultConfig()
	oaCfg.EnforcePreSendGround = false // exercises cross-provider routing & delayed reply transport
	oaCfg.MaxProviderTurnsPerMinute = 120
	oaCfg.MaxProviderTurnsBurst = 30
	oaCfg.ProviderConfig = func() ProviderSelectionConfig {
		return ProviderSelectionConfig{
			Mode: ProviderModeOpenAI,
			OpenAI: OpenAIProviderConfig{
				EndpointURL:             mockOpenAI.wsURL(),
				Model:                   openai.DefaultModel,
				CredentialLookup:        openai.StaticCredentialLookup("offline-openai-key"),
				AllowInsecureLoopbackWS: true,
			},
		}
	}
	oaHandler := NewHandler(hub, oaCfg)
	oaSrv := httptest.NewServer(oaHandler)
	defer oaSrv.Close()

	oaConn, oaReady := dialVoiceWS(t, oaSrv.URL, aliceID)
	defer func() { _ = oaConn.Close() }()

	// Discarded turn -> 0 planning calls, 0 dispatches.
	sendPCMUtterance(t, oaConn, oaReady.Epoch, "u_oa_disc", 1, pcmDiscard, voiceproto.InputDispositionDiscard)
	time.Sleep(50 * time.Millisecond)
	oaPlans, _, _ := mockOpenAI.counts()
	assert.Equal(t, 0, oaPlans, "discarded turn must produce 0 OpenAI planning calls")
	hub.mu.Lock()
	assert.Empty(t, hub.dispatched)
	hub.mu.Unlock()

	// Display-name + project-hint turn -> resolves to reporter-beta in beta.
	sendPCMUtterance(t, oaConn, oaReady.Epoch, "u_oa_beta", 2, pcmBeta, voiceproto.InputDispositionCommit)
	pbEndOA, msgsOA, framesOA := readUntilGeneratedPlaybackEnd(t, oaConn, 3*time.Second)
	assert.Equal(t, voiceproto.PlaybackEndGenerated, pbEndOA.Reason)
	assert.Greater(t, framesOA, 0)
	var trOA voiceproto.ToolResultMessage
	var capOA string
	for _, m := range msgsOA {
		if tr, ok := m.(voiceproto.ToolResultMessage); ok {
			trOA = tr
		}
		if cu, ok := m.(voiceproto.CaptionUpdateMessage); ok && cu.Text != "" {
			capOA = cu.Text
		}
	}
	assert.Equal(t, voiceproto.ToolOutcomeAccepted, trOA.Outcome)
	assert.Equal(t, "reporter-beta", trOA.Recipient)
	assert.Equal(t, "beta", trOA.Project)
	assert.NotEmpty(t, trOA.MessageID)
	assert.Equal(t, "Okay, I sent that to Reporter in Beta.", capOA)

	// Ambiguous same-name "Reporter" without project -> ToolOutcomeAmbiguous, 0 dispatches.
	hub.mu.Lock()
	dispatchedAfterOA := len(hub.dispatched)
	hub.mu.Unlock()
	require.Equal(t, 1, dispatchedAfterOA)

	sendPCMUtterance(t, oaConn, oaReady.Epoch, "u_oa_ambig", 3, pcmAmbig, voiceproto.InputDispositionCommit)
	_, msgsOAAmbig, _ := readUntilGeneratedPlaybackEnd(t, oaConn, 3*time.Second)
	var trOAAmbig voiceproto.ToolResultMessage
	for _, m := range msgsOAAmbig {
		if tr, ok := m.(voiceproto.ToolResultMessage); ok {
			trOAAmbig = tr
		}
	}
	assert.Equal(t, voiceproto.ToolOutcomeAmbiguous, trOAAmbig.Outcome)
	assert.Len(t, trOAAmbig.Candidates, 2)

	// Denied target -> ToolOutcomeDenied, 0 dispatches.
	sendPCMUtterance(t, oaConn, oaReady.Epoch, "u_oa_denied", 4, pcmDenied, voiceproto.InputDispositionCommit)
	pbEndDenied, msgsOADenied, _ := readUntilGeneratedPlaybackEnd(t, oaConn, 3*time.Second)
	var trOADenied voiceproto.ToolResultMessage
	var pbStartDenied voiceproto.PlaybackStartMessage
	for _, m := range msgsOADenied {
		if tr, ok := m.(voiceproto.ToolResultMessage); ok {
			trOADenied = tr
		}
		if ps, ok := m.(voiceproto.PlaybackStartMessage); ok {
			pbStartDenied = ps
		}
	}
	assert.Equal(t, voiceproto.ToolOutcomeDenied, trOADenied.Outcome)
	assert.Empty(t, trOADenied.MessageID)

	// Acknowledge prior receipt playback so Session clears activePlayback before the delayed reply arrives.
	if pbStartDenied.PlaybackID != "" {
		ackRaw, ackErr := voiceproto.MarshalMessage(voiceproto.PlaybackAckMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck,
			Epoch: oaReady.Epoch, PlaybackID: pbStartDenied.PlaybackID, Generation: pbStartDenied.Generation,
			Seq: pbEndDenied.LastSentSeq, Status: voiceproto.PlaybackAckCompleted,
		})
		require.NoError(t, ackErr)
		require.NoError(t, oaConn.WriteMessage(websocket.TextMessage, ackRaw))
	}

	hub.mu.Lock()
	assert.Equal(t, dispatchedAfterOA, len(hub.dispatched), "ambiguous and denied turns must produce zero dispatches")
	hub.mu.Unlock()

	// Delayed reply on OpenAI session uses isolated tool-free WS (0 tools declared).
	convID := uuid.NewString()
	replyMsg := &store.Message{
		ID:             uuid.NewString(),
		ProjectID:      projBeta.ID,
		ConversationID: convID,
		Sender:         "agent:" + agRepBeta.Slug,
		SenderID:       agRepBeta.ID,
		Recipient:      "delegate:" + delAlice.ID,
		RecipientID:    delAlice.ID,
		Msg:            "The beta report is ready.",
		Type:           messages.TypeInstruction,
		DispatchState:  store.MessageDispatchDelivered,
	}
	_, err = hub.delegateH.DeliverReply(ctx, hubdelegate.DeliverReplyInput{
		DelegateID:     delAlice.ID,
		ConversationID: convID,
		Message:        replyMsg,
		SenderAgent:    agRepBeta,
	})
	require.NoError(t, err)

	var sawOACard bool
	var oaReplyFrames int
	var oaReplyStart voiceproto.PlaybackStartMessage
	var oaReplyEnd voiceproto.PlaybackEndMessage
	deadline := time.Now().Add(3 * time.Second)
	for {
		_ = oaConn.SetReadDeadline(deadline)
		mt, data, rErr := oaConn.ReadMessage()
		require.NoError(t, rErr)
		if mt == websocket.BinaryMessage {
			oaReplyFrames++
			continue
		}
		m, uErr := voiceproto.UnmarshalMessage(data)
		require.NoError(t, uErr)
		if c, ok := m.(voiceproto.ReplyCardMessage); ok && c.MessageID == replyMsg.ID {
			sawOACard = true
		}
		if ps, ok := m.(voiceproto.PlaybackStartMessage); ok && ps.Kind == voiceproto.PlaybackKindReply {
			oaReplyStart = ps
		}
		if pe, ok := m.(voiceproto.PlaybackEndMessage); ok && oaReplyStart.PlaybackID != "" && pe.PlaybackID == oaReplyStart.PlaybackID {
			assert.Equal(t, voiceproto.PlaybackEndGenerated, pe.Reason)
			oaReplyEnd = pe
			break
		}
	}
	assert.True(t, sawOACard, "expected reply.card for OpenAI delayed reply")
	assert.Greater(t, oaReplyFrames, 0)
	mockOpenAI.mu.Lock()
	require.NotEmpty(t, mockOpenAI.synthesisToolsSeen)
	for _, n := range mockOpenAI.synthesisToolsSeen {
		assert.Equal(t, 0, n, "isolated OpenAI delayed-reply synthesis must declare zero tools")
	}
	mockOpenAI.mu.Unlock()

	// Complete the reply playback and wait until the Hub no longer lists the
	// reply as pending. Otherwise the reply (same delegate) is replayed to the
	// Gemini session below, where its card and playback can interleave with the
	// receipt turn and end the receipt read early.
	oaReplyAck, ackErr := voiceproto.MarshalMessage(voiceproto.PlaybackAckMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck,
		Epoch: oaReady.Epoch, PlaybackID: oaReplyStart.PlaybackID, Generation: oaReplyStart.Generation,
		Seq: oaReplyEnd.LastSentSeq, Status: voiceproto.PlaybackAckCompleted,
	})
	require.NoError(t, ackErr)
	require.NoError(t, oaConn.WriteMessage(websocket.TextMessage, oaReplyAck))
	require.Eventually(t, func() bool {
		pending, pErr := hub.st.ListDelegatePendingReplies(ctx, delAlice.ID, 50)
		return pErr == nil && len(pending) == 0
	}, 3*time.Second, 5*time.Millisecond, "OpenAI reply must be acked before the Gemini session starts")
	_ = oaConn.Close()

	// 2. Gemini session via Handler.buildSession + ProviderConfig resolves the exact same target.
	gemCfg := DefaultConfig()
	gemCfg.EnforcePreSendGround = false // exercises cross-provider routing & delayed reply transport
	gemCfg.MaxProviderTurnsPerMinute = 120
	gemCfg.MaxProviderTurnsBurst = 30
	gemCfg.ProviderConfig = func() ProviderSelectionConfig {
		return ProviderSelectionConfig{
			Mode: ProviderModeGemini,
			Gemini: GeminiProviderConfig{
				EndpointURL:             mockGemini.wsURL(),
				CredentialLookup:        gemini.StaticCredentialLookup("offline-gemini-key"),
				AllowInsecureLoopbackWS: true,
			},
		}
	}
	gemHandler := NewHandler(hub, gemCfg)
	gemSrv := httptest.NewServer(gemHandler)
	defer gemSrv.Close()

	gemConn, gemReady := dialVoiceWS(t, gemSrv.URL, aliceID)
	defer func() { _ = gemConn.Close() }()

	sendPCMUtterance(t, gemConn, gemReady.Epoch, "u_gem_beta", 1, pcmBeta, voiceproto.InputDispositionCommit)
	pbEndGem, msgsGem, framesGem := readUntilGeneratedPlaybackEnd(t, gemConn, 3*time.Second)
	assert.Equal(t, voiceproto.PlaybackEndGenerated, pbEndGem.Reason)
	assert.Greater(t, framesGem, 0)
	var trGem voiceproto.ToolResultMessage
	for _, m := range msgsGem {
		if tr, ok := m.(voiceproto.ToolResultMessage); ok {
			trGem = tr
		}
	}
	assert.Equal(t, voiceproto.ToolOutcomeAccepted, trGem.Outcome)
	assert.Equal(t, trOA.Recipient, trGem.Recipient, "Gemini and OpenAI must resolve to the exact same recipient")
	assert.Equal(t, trOA.Project, trGem.Project, "Gemini and OpenAI must resolve to the exact same project")
	_ = projAlpha
}

// TestIntegration_OperatorSelection_BrowserProtocolParityAndProviderSwitchEviction
// proves that a single Hub Handler wired to live operator VoiceSettings drives
// BOTH "gemini" and "openai" selections through the exact same browser protocol,
// evicts active WebSocket sessions on provider switch, and fails closed when
// OpenAI's isolated credential is missing (never falling back to Gemini).
func TestIntegration_OperatorSelection_BrowserProtocolParityAndProviderSwitchEviction(t *testing.T) {
	t.Setenv("SCION_HUB_VOICE_PROVIDER", "")
	t.Setenv(gemini.DefaultCredentialEnvVar, "")
	t.Setenv(openai.DefaultCredentialEnvVar, "")

	mockGemini := newMockGeminiServer(t)
	mockOpenAI := newMockOpenAIServer(t)
	hub := newIntegratedHubDeps(t)

	aliceID := uuid.NewString()
	_, _, agBuild := seedIntEntity(t, hub.st, aliceID, "alpha", "build-alpha")
	hub.setAllowed(aliceID, agBuild.ID, true)

	pcmTurn := []byte{0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x09, 0x0a}
	mockGemini.registerPCMRoute(pcmTurn, mockRoute{targetHint: agBuild.Slug, projectHint: "alpha", body: "status check"})
	mockOpenAI.registerPCMRoute(pcmTurn, mockOpenAIRoute{targetHint: agBuild.Slug, projectHint: "alpha", body: "status check"})

	var cfgMu sync.Mutex
	adminDeps := &fakeAdminDeps{
		hasOps: true,
		rev:    1,
		stored: opsettings.VoiceSettings{
			Provider:          opsettings.VoiceProviderGemini,
			GeminiModel:       "gemini-4-live",
			CredentialVersion: 1,
		},
		systemSecrets: map[string]string{
			opsettings.VoiceProviderGemini: "AIzaSyParityGeminiKey_0001",
			opsettings.VoiceProviderOpenAI: "sk-proj-ParityOpenAIKey_0001",
		},
	}

	var handler *Handler
	// Wrap OnConfigChanged so AdminSettingsHandler evicts live WS sessions on the shared Handler.
	hDeps := &evictingAdminDeps{
		fakeAdminDeps: adminDeps,
		mu:            &cfgMu,
		onEvict: func(wsCode int, errCode, errMsg string) {
			if handler != nil {
				handler.CloseAndEvictAll(wsCode, errCode, errMsg)
			}
		},
	}
	adminHandler := NewAdminSettingsHandler(hDeps)

	cfg := DefaultConfig()
	cfg.EnforcePreSendGround = false // exercises operator provider switching & eviction transport
	cfg.MaxProviderTurnsPerMinute = 120
	cfg.MaxProviderTurnsBurst = 30
	cfg.ProviderConfig = func() ProviderSelectionConfig {
		cfgMu.Lock()
		stored := adminDeps.stored
		gemKey := adminDeps.systemSecrets[opsettings.VoiceProviderGemini]
		oaKey := adminDeps.systemSecrets[opsettings.VoiceProviderOpenAI]
		cfgMu.Unlock()

		snap := ResolveEffectiveVoiceSnapshot(
			context.Background(),
			stored,
			func(_ context.Context, p string) bool {
				switch p {
				case opsettings.VoiceProviderGemini:
					return gemKey != ""
				case opsettings.VoiceProviderOpenAI:
					return oaKey != ""
				default:
					return false
				}
			},
			nil,
		)
		switch snap.EffectiveProvider {
		case ProviderModeGemini:
			gcfg := GeminiProviderConfig{
				EndpointURL:             mockGemini.wsURL(),
				Model:                   snap.EffectiveGeminiModel,
				VoiceName:               snap.EffectiveGeminiVoice,
				AllowInsecureLoopbackWS: true,
			}
			if snap.GeminiCredentialSource == "system_secret" {
				gcfg.CredentialLookup = gemini.StaticCredentialLookup(gemKey)
			}
			return ProviderSelectionConfig{Mode: ProviderModeGemini, Gemini: gcfg}
		case ProviderModeOpenAI:
			ocfg := OpenAIProviderConfig{
				EndpointURL:             mockOpenAI.wsURL(),
				Model:                   snap.EffectiveOpenAIModel,
				VoiceName:               snap.EffectiveOpenAIVoice,
				AllowInsecureLoopbackWS: true,
			}
			if snap.OpenAICredentialSource == "system_secret" {
				ocfg.CredentialLookup = openai.StaticCredentialLookup(oaKey)
			}
			return ProviderSelectionConfig{Mode: ProviderModeOpenAI, OpenAI: ocfg}
		default:
			return ProviderSelectionConfig{Mode: ProviderModeUnconfigured}
		}
	}

	handler = NewHandler(hub, cfg)
	wsSrv := httptest.NewServer(handler)
	defer wsSrv.Close()

	// 1. Operator selected "gemini": browser WS completes a full turn through Gemini.
	gemConn, gemReady := dialVoiceWS(t, wsSrv.URL, aliceID)
	defer func() { _ = gemConn.Close() }()
	sendPCMUtterance(t, gemConn, gemReady.Epoch, "u_parity_gem", 1, pcmTurn, voiceproto.InputDispositionCommit)
	pbEndGem, msgsGem, framesGem := readUntilGeneratedPlaybackEnd(t, gemConn, 3*time.Second)
	assert.Equal(t, voiceproto.PlaybackEndGenerated, pbEndGem.Reason)
	assert.Greater(t, framesGem, 0)
	var trGem voiceproto.ToolResultMessage
	for _, m := range msgsGem {
		if tr, ok := m.(voiceproto.ToolResultMessage); ok {
			trGem = tr
		}
	}
	assert.Equal(t, voiceproto.ToolOutcomeAccepted, trGem.Outcome)
	assert.Equal(t, agBuild.Slug, trGem.Recipient)

	// 2. Operator switches to "openai" via PUT /api/v1/admin/voice -> active Gemini WS is evicted.
	putReq := httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"provider":"openai","openai_model":"gpt-realtime-2.1","expected_revision":1}`))
	putRec := httptest.NewRecorder()
	adminHandler.ServeHTTP(putRec, putReq)
	require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())

	_ = gemConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	sawEvictErr := false
	for {
		mt, raw, err := gemConn.ReadMessage()
		if err != nil {
			break
		}
		if mt == websocket.TextMessage {
			if m, uerr := voiceproto.UnmarshalMessage(raw); uerr == nil {
				if se, ok := m.(voiceproto.SessionErrorMessage); ok && se.Code == voiceproto.ErrCodeConfigChanged {
					sawEvictErr = true
				}
			}
		}
	}
	assert.True(t, sawEvictErr, "active Gemini session must receive voice_config_changed error on provider switch to OpenAI")

	// 3. Same Hub Handler + same browser protocol now drives OpenAI with identical user-visible result.
	oaConn, oaReady := dialVoiceWS(t, wsSrv.URL, aliceID)
	defer func() { _ = oaConn.Close() }()
	sendPCMUtterance(t, oaConn, oaReady.Epoch, "u_parity_oa", 1, pcmTurn, voiceproto.InputDispositionCommit)
	pbEndOA, msgsOA, framesOA := readUntilGeneratedPlaybackEnd(t, oaConn, 3*time.Second)
	assert.Equal(t, voiceproto.PlaybackEndGenerated, pbEndOA.Reason)
	assert.Greater(t, framesOA, 0)
	var trOA voiceproto.ToolResultMessage
	for _, m := range msgsOA {
		if tr, ok := m.(voiceproto.ToolResultMessage); ok {
			trOA = tr
		}
	}
	assert.Equal(t, voiceproto.ToolOutcomeAccepted, trOA.Outcome)
	assert.Equal(t, trGem.Recipient, trOA.Recipient)
	assert.Equal(t, trGem.Project, trOA.Project)

	// 4. Clearing OpenAI's isolated key (while Gemini key remains set) evicts OpenAI session and fails closed.
	clearReq := httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"clear_openai_api_key":true,"confirm_secret_change":true,"expected_revision":2}`))
	clearRec := httptest.NewRecorder()
	adminHandler.ServeHTTP(clearRec, clearReq)
	require.Equal(t, http.StatusOK, clearRec.Code, clearRec.Body.String())

	// Next browser WS must fail closed with provider_error (never falling back to Gemini).
	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http") + "/api/v1/voice/ws"
	hdr := http.Header{
		"Authorization": {"Bearer " + aliceID},
	}
	dialer := websocket.Dialer{Subprotocols: []string{SubprotocolV1}}
	failConn, _, err := dialer.Dial(wsURL, hdr)
	require.NoError(t, err)
	defer func() { _ = failConn.Close() }()
	helloBytes, err := voiceproto.MarshalMessage(voiceproto.SessionHelloMessage{
		V:          voiceproto.ProtocolVersion,
		Type:       voiceproto.TypeSessionHello,
		ClientKind: voiceproto.ClientKindWeb,
		Audio:      voiceproto.DefaultAudioFormat(),
	})
	require.NoError(t, err)
	require.NoError(t, failConn.WriteMessage(websocket.TextMessage, helloBytes))
	_ = failConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, raw, err := failConn.ReadMessage()
	require.NoError(t, err)
	decoded, err := voiceproto.UnmarshalMessage(raw)
	require.NoError(t, err)
	se, ok := decoded.(voiceproto.SessionErrorMessage)
	require.True(t, ok, "expected SessionErrorMessage when OpenAI key is missing, got %T", decoded)
	assert.Equal(t, voiceproto.ErrCodeProviderError, se.Code)
}

type evictingAdminDeps struct {
	*fakeAdminDeps
	mu      *sync.Mutex
	onEvict func(wsCode int, errCode, errMsg string)
}

func (e *evictingAdminDeps) ReadStoredSettings() (opsettings.VoiceSettings, int64, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.fakeAdminDeps.ReadStoredSettings()
}

func (e *evictingAdminDeps) UpdateStoredSettings(ctx context.Context, settings opsettings.VoiceSettings, expectedRev int64) (int64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.fakeAdminDeps.UpdateStoredSettings(ctx, settings, expectedRev)
}

func (e *evictingAdminDeps) HasVoiceSystemSecret(ctx context.Context, provider string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.fakeAdminDeps.HasVoiceSystemSecret(ctx, provider)
}

func (e *evictingAdminDeps) SetVoiceSystemSecret(ctx context.Context, provider, value string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.fakeAdminDeps.SetVoiceSystemSecret(ctx, provider, value)
}

func (e *evictingAdminDeps) DeleteVoiceSystemSecret(ctx context.Context, provider string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.fakeAdminDeps.DeleteVoiceSystemSecret(ctx, provider)
}

func (e *evictingAdminDeps) OnConfigChanged(wsCode int, errCode, errMsg string) {
	e.fakeAdminDeps.OnConfigChanged(wsCode, errCode, errMsg)
	if e.onEvict != nil {
		e.onEvict(wsCode, errCode, errMsg)
	}
}
