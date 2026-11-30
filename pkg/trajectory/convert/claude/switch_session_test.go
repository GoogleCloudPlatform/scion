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

package claude

import (
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
)

// TestClaudeConverter_SwitchSessionNormalizesRawIDDirectly exercises
// (*fileState).switchSessionIfNeeded directly when hasSessionFromEvent is
// already true and nextSID is a raw unnormalized ID (invalid UTF-8) whose
// normalized form equals st.sessionID. Without normalizing nextSID before
// comparing, this flushes st.openTurns spuriously.
func TestClaudeConverter_SwitchSessionNormalizesRawIDDirectly(t *testing.T) {
	var emitted []convert.Record
	em, err := kit.NewEmitter(kit.Config{
		Harness:                    "claude",
		ParserVersion:              ParserVersion,
		AgentName:                  "claude-code",
		MaxSessionIDBytes:          528,
		MaxSessionsPerRun:          kit.UnlimitedSessions,
		AllowLegacySessionIDPrefix: true,
		OnUnensuredSession:         func(string, string) error { return nil },
	}, func(r convert.Record) error {
		emitted = append(emitted, r)
		return nil
	})
	if err != nil {
		t.Fatalf("NewEmitter: %v", err)
	}
	sessions := em.Sessions()
	rawID := "sess-\xff-raw"
	normID := sessions.NormalizeID(rawID)
	if normID == rawID {
		t.Fatalf("expected NormalizeID to transform raw invalid UTF-8 %q", rawID)
	}
	sess := sessions.Ensure(normID, ".claude/projects/-w/s.jsonl", false, "", "")
	turn := &turnState{
		msgID: "msg-in-flight",
	}
	st := &fileState{
		run: &runSharedState{
			sessions:   sessions,
			emitter:    em,
			curSession: sess,
		},
		relPath:             ".claude/projects/-w/s.jsonl",
		sessionID:           normID,
		curSession:          sess,
		hasSessionFromEvent: true,
		openTurns:           []*turnState{turn},
		turnByMsgID:         map[string]*turnState{"msg-in-flight": turn},
	}
	if err := st.switchSessionIfNeeded(rawID, "", ""); err != nil {
		t.Fatalf("switchSessionIfNeeded: %v", err)
	}
	if len(st.openTurns) != 1 {
		t.Fatalf("switchSessionIfNeeded flushed openTurns spuriously when raw nextSID %q normalized to current sessionID %q", rawID, normID)
	}
	if len(emitted) != 0 {
		t.Fatalf("expected 0 emitted records on non-switching call, got %d", len(emitted))
	}
}
