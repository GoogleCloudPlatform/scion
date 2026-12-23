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
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
)

type memoryConformanceServer struct {
	mu          sync.Mutex
	scripts     map[uint32]providertest.MemoryScript
	sysInsts    []string
	byCallID    map[string]uint32
	nextCall    int
	blockedCh   chan struct{}
	releaseCh   chan struct{}
	releaseOnce sync.Once
}

func startMemoryConformanceServer(t *testing.T, scripts map[uint32]providertest.MemoryScript) (*memoryConformanceServer, string) {
	t.Helper()
	ms := &memoryConformanceServer{
		scripts:   scripts,
		byCallID:  make(map[string]uint32),
		blockedCh: make(chan struct{}),
		releaseCh: make(chan struct{}),
	}
	var blockedOnce sync.Once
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
				var sp setupPayload
				_ = json.Unmarshal(setupRaw, &sp)
				var inst string
				if sp.SystemInstruction != nil && len(sp.SystemInstruction.Parts) > 0 {
					inst = sp.SystemInstruction.Parts[0].Text
				}
				ms.mu.Lock()
				ms.sysInsts = append(ms.sysInsts, inst)
				ms.mu.Unlock()
				_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
				continue
			}
			if tr, ok := raw["toolResponse"]; ok {
				var payload struct {
					FunctionResponses []struct {
						ID string `json:"id"`
					} `json:"functionResponses"`
				}
				_ = json.Unmarshal(tr, &payload)
				for _, fr := range payload.FunctionResponses {
					ms.mu.Lock()
					tag := ms.byCallID[fr.ID]
					sc := ms.scripts[tag]
					ms.mu.Unlock()
					ans := sc.Answer
					if ans == "" {
						ans = "Sent."
					}
					_ = conn.WriteJSON(audioChunkMsg(makeDeterministicPCM(0xCAFE0201, voiceproto.DefaultAudioFormat(), 3), ans, true))
				}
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
			switch {
			case rt.Audio != nil:
				dec, _ := base64.StdEncoding.DecodeString(rt.Audio.Data)
				audio.Write(dec)
			case rt.ActivityEnd != nil:
				tag, _ := providertest.TagOf(audio.Bytes())
				audio.Reset()
				ms.mu.Lock()
				ms.nextCall++
				callID := fmt.Sprintf("gmem_%d", ms.nextCall)
				ms.byCallID[callID] = tag
				sc, known := ms.scripts[tag]
				ms.mu.Unlock()
				if !known {
					target, project, _ := providertest.Target(tag)
					_ = conn.WriteJSON(map[string]any{"toolCall": map[string]any{"functionCalls": []map[string]any{{
						"id": callID, "name": sendAgentMessageToolName,
						"args": map[string]any{"target_hint": target, "project_hint": project, "body": "routed"},
					}}}})
					continue
				}
				if sc.Block {
					blockedOnce.Do(func() { close(ms.blockedCh) })
					<-ms.releaseCh
				}
				switch sc.Kind {
				case providertest.MemoryScriptPropose:
					_ = conn.WriteJSON(map[string]any{"toolCall": map[string]any{"functionCalls": []map[string]any{{
						"id": callID, "name": proposeMemoryToolName,
						"args": map[string]any{
							"kind":         sc.Propose.Kind,
							"key":          sc.Propose.Key,
							"value":        sc.Propose.Value,
							"display_text": sc.Propose.DisplayText,
							"scope_hint":   sc.Propose.ScopeHint,
						},
					}}}})
				case providertest.MemoryScriptListMemory:
					_ = conn.WriteJSON(map[string]any{"toolCall": map[string]any{"functionCalls": []map[string]any{{
						"id": callID, "name": listMemoryToolName,
						"args": map[string]any{},
					}}}})
				case providertest.MemoryScriptRead:
					facts := []any{}
					for _, f := range sc.Read.Facts {
						item := map[string]any{"kind": string(f.Kind)}
						if f.TargetHint != "" {
							item["target_hint"] = f.TargetHint
						}
						if f.Limit > 0 {
							item["limit"] = float64(f.Limit)
						}
						facts = append(facts, item)
					}
					_ = conn.WriteJSON(map[string]any{"toolCall": map[string]any{"functionCalls": []map[string]any{{
						"id": callID, "name": "read_context",
						"args": map[string]any{"facts": facts},
					}}}})
				}
			}
		}
	}))
	t.Cleanup(func() {
		ms.releaseOnce.Do(func() { close(ms.releaseCh) })
		srv.Close()
	})
	return ms, "ws" + strings.TrimPrefix(srv.URL, "http")
}

func TestMemoryConformance_Gemini(t *testing.T) {
	providertest.MemoryConformance(t, func(t *testing.T, initialSnap memory.Snapshot, scripts map[uint32]providertest.MemoryScript) providertest.MemorySubject {
		ms, wsURL := startMemoryConformanceServer(t, scripts)
		adapter, err := NewAdapter(Config{
			EndpointURL:      wsURL,
			CredentialLookup: StaticCredentialLookup("test-key"),
			Directory:        providertest.Directory(),
			RecallEnabled:    true,
			MemoryEnabled:    true,
			Memory:           initialSnap,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		t.Cleanup(func() { _ = adapter.Close() })
		return providertest.MemorySubject{
			Provider: adapter,
			SystemInstructions: func() []string {
				ms.mu.Lock()
				defer ms.mu.Unlock()
				return append([]string(nil), ms.sysInsts...)
			},
			WaitBlocked: func(ctx context.Context) error {
				select {
				case <-ms.blockedCh:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
			ReleaseBlocked: func() {
				ms.releaseOnce.Do(func() { close(ms.releaseCh) })
			},
		}
	})
}
