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

package lifecycle

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestBuildEvent_StageAttributesListsAndDepthCap(t *testing.T) {
	now := time.Date(2026, 12, 13, 16, 0, 0, 0, time.UTC)

	t.Run("telemetry-only row skipped", func(t *testing.T) {
		_, emit, err := BuildEvent(BuildInput{EventID: "ev-1", AgentID: "ag-1", CreatedAt: now})
		if err != nil || emit {
			t.Fatalf("got emit=%v err=%v, want false/nil", emit, err)
		}
	})

	t.Run("depth 3 emitted, depth 4 skipped", func(t *testing.T) {
		ev, emit, err := BuildEvent(BuildInput{
			EventID:    "ev-3",
			AgentID:    "ag-1",
			CreatedAt:  now,
			TriggerExt: []byte(`{"v":1,"stage":"stopped","project_id":"proj-1","transition":"stopped","stop_kind":"stopped","cause":{"trigger_id":"t1","fire_id":"f1","depth":3}}`),
			Agent: &AgentProjection{
				Slug:          "worker-1",
				Template:      "developer",
				ParentAgentID: "parent-1",
				Labels:        map[string]string{"env": "prod", "area": "triggers"},
			},
		})
		if err != nil || !emit {
			t.Fatalf("depth 3: emit=%v err=%v", emit, err)
		}
		if ev.Type != "agent.stopped" || ev.Subject != "agent:ag-1" || ev.SourceKind != SourceKind || ev.SourceID != "proj-1" || ev.DedupKey != "ev-3" {
			t.Errorf("unexpected envelope: %+v", ev)
		}
		if ev.Attributes["cause_depth"] != "3" || ev.Attributes["cause_trigger_id"] != "t1" || ev.Attributes["agent_slug"] != "worker-1" || ev.Attributes["template"] != "developer" || ev.Attributes["parent_agent_id"] != "parent-1" {
			t.Errorf("unexpected attributes: %+v", ev.Attributes)
		}
		if got := ev.Lists["labels"]; len(got) != 2 || got[0] != "area=triggers" || got[1] != "env=prod" {
			t.Errorf("unexpected labels: %v", got)
		}

		_, emit4, err4 := BuildEvent(BuildInput{
			EventID:    "ev-4",
			AgentID:    "ag-1",
			CreatedAt:  now,
			TriggerExt: []byte(`{"v":1,"stage":"stopped","project_id":"proj-1","cause":{"trigger_id":"t1","fire_id":"f1","depth":4}}`),
		})
		if err4 != nil || emit4 {
			t.Fatalf("depth 4: emit=%v err=%v, want false/nil", emit4, err4)
		}
	})

	t.Run("A5 content-free canary", func(t *testing.T) {
		const (
			secretName   = "SENTINEL_DISPLAY_NAME_9941"
			secretMsg    = "SENTINEL_STATUS_MESSAGE_9941"
			secretEnv    = "SENTINEL_ENV_VALUE_9941"
			secretConfig = "SENTINEL_CONFIG_VALUE_9941"
		)
		payload := []byte(`{"project_id":"proj-1","event_ts":"2026-12-13T16:00:00Z","metadata":{"name":"` + secretName + `","message":"` + secretMsg + `","env":"` + secretEnv + `","config":"` + secretConfig + `"}}`)
		ev, emit, err := BuildEvent(BuildInput{
			EventID:    "ev-canary",
			AgentID:    "ag-1",
			CreatedAt:  now,
			Payload:    payload,
			TriggerExt: []byte(`{"v":1,"stage":"errored","project_id":"proj-1","transition":"stopped","stop_kind":"error"}`),
			Agent: &AgentProjection{
				Slug:     "worker-canary",
				Template: "developer",
			},
		})
		if err != nil || !emit {
			t.Fatalf("emit=%v err=%v", emit, err)
		}
		raw, err := json.Marshal(ev)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		s := string(raw)
		for _, sentinel := range []string{secretName, secretMsg, secretEnv, secretConfig} {
			if strings.Contains(s, sentinel) {
				t.Errorf("content-free canary violated: serialized event contains %q: %s", sentinel, s)
			}
		}
	})
}
