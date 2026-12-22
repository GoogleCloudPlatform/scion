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

package gemini

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
)

// activityRecord is one client activity window observed by the fake upstream.
type activityRecord struct {
	starts, ends int
	audio        bytes.Buffer
	closed       bool
}

// activityServer is an offline fake Gemini Live upstream. It routes each
// committed audio utterance by the turn tag in the audio it received and
// records the realtimeInput activity lifecycle per utterance.
type activityServer struct {
	mu             sync.Mutex
	windows        []*activityRecord
	cur            *activityRecord
	malformed      []string
	toolCalls      int
	evidenceScript *providertest.EvidenceScript
	promptCapture  *providertest.PromptCapture
}

func (s *activityServer) setEvidence(script providertest.EvidenceScript) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := script
	s.evidenceScript = &cp
}

func (s *activityServer) fail(msg string) {
	s.malformed = append(s.malformed, msg)
}

func startActivityServer(t *testing.T) (*activityServer, string) {
	t.Helper()
	as := &activityServer{promptCapture: &providertest.PromptCapture{}}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			var raw map[string]json.RawMessage
			if err := conn.ReadJSON(&raw); err != nil {
				return
			}
			if setupRaw, ok := raw["setup"]; ok {
				var sp setupPayload
				if err := json.Unmarshal(setupRaw, &sp); err == nil && sp.SystemInstruction != nil {
					for _, p := range sp.SystemInstruction.Parts {
						if p.Text != "" {
							as.promptCapture.RecordSystemInstruction(p.Text)
						}
					}
				}
				_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
				continue
			}
			if _, ok := raw["toolResponse"]; ok {
				_ = conn.WriteJSON(audioChunkMsg(makeDeterministicPCM(0xCAFE0001, voiceproto.DefaultAudioFormat(), 2), "Sent.", true))
				continue
			}
			rtRaw, ok := raw["realtimeInput"]
			if !ok {
				continue
			}
			var rt realtimeInputPayload
			if err := json.Unmarshal(rtRaw, &rt); err != nil {
				return
			}
			as.mu.Lock()
			switch {
			case rt.ActivityStart != nil:
				if as.cur != nil {
					as.fail("activityStart inside an open activity window")
				}
				as.cur = &activityRecord{starts: 1}
				as.windows = append(as.windows, as.cur)
			case rt.Audio != nil:
				if as.cur == nil {
					as.fail("audio outside an activity window")
				} else {
					dec, _ := base64.StdEncoding.DecodeString(rt.Audio.Data)
					as.cur.audio.Write(dec)
				}
			case rt.ActivityEnd != nil:
				if as.cur == nil {
					as.fail("activityEnd without activityStart")
					as.mu.Unlock()
					continue
				}
				as.cur.ends++
				as.cur.closed = true
				got := as.cur.audio.Bytes()
				as.cur = nil
				tag, _ := providertest.TagOf(got)
				target, project, known := providertest.Target(tag)
				if !known {
					as.fail("activity window audio carried no known turn tag")
					target = "unknown"
				}
				as.toolCalls++
				id := as.toolCalls
				evScript := as.evidenceScript
				as.mu.Unlock()
				if evScript != nil && evScript.Mode == providertest.EvidenceBeforeTool {
					_ = conn.WriteJSON(map[string]any{
						"serverContent": map[string]any{
							"inputTranscription": map[string]any{"text": evScript.Text, "finished": true},
						},
					})
				}
				_ = conn.WriteJSON(map[string]any{
					"toolCall": map[string]any{
						"functionCalls": []map[string]any{{
							"id":   "fc_" + target + "_" + string(rune('0'+id)),
							"name": sendAgentMessageToolName,
							"args": map[string]any{"target_hint": target, "project_hint": project, "body": "routed from audio"},
						}},
					},
				})
				continue
			}
			as.mu.Unlock()
		}
	}))
	t.Cleanup(srv.Close)
	return as, "ws" + strings.TrimPrefix(srv.URL, "http")
}

// verify asserts one complete, isolated activity window per committed
// utterance: no nested or dangling windows, no duplicate start/end, and each
// window's audio is exactly one turn's utterance.
func (s *activityServer) verify(t *testing.T, wantWindows int) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.malformed {
		t.Errorf("upstream protocol violation: %s", m)
	}
	if len(s.windows) != wantWindows {
		t.Fatalf("activity windows = %d, want %d (one per committed utterance)", len(s.windows), wantWindows)
	}
	for i, w := range s.windows {
		if w.starts != 1 || w.ends != 1 || !w.closed {
			t.Errorf("window %d: starts=%d ends=%d closed=%v, want one complete activityStart/activityEnd", i, w.starts, w.ends, w.closed)
		}
		tag, _ := providertest.TagOf(w.audio.Bytes())
		if want := providertest.UtteranceAudio(tag, w.audio.Len()/voiceproto.DefaultAudioFormat().BytesPerFrame()); !bytes.Equal(w.audio.Bytes(), want) {
			t.Errorf("window %d audio is not exactly one turn's utterance (mixed or truncated)", i)
		}
	}
	if len(s.windows) >= 2 {
		t1, _ := providertest.TagOf(s.windows[0].audio.Bytes())
		t2, _ := providertest.TagOf(s.windows[1].audio.Bytes())
		if t1 == t2 {
			t.Errorf("first two windows carry the same turn tag %#x", t1)
		}
	}
}

// TestProviderConformance_Gemini runs the shared provider suite against the
// real adapter over a fake WebSocket (no network, no credentials).
func TestProviderConformance_Gemini(t *testing.T) {
	providertest.ProviderConformance(t, func(t *testing.T) providertest.Subject {
		as, wsURL := startActivityServer(t)
		adapter, err := NewAdapter(Config{
			EndpointURL:      wsURL,
			CredentialLookup: StaticCredentialLookup("test-key"),
			Directory:        providertest.Directory(),
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		t.Cleanup(func() { _ = adapter.Close() })
		return providertest.Subject{
			Provider:          adapter,
			VerifyTurns:       as.verify,
			ConfigureEvidence: as.setEvidence,
			PromptCapture:     as.promptCapture,
		}
	})
}
