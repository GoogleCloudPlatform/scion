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
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/providertest"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

func inboxAdapter(t *testing.T, wsURL string, enabled bool, kinds []recall.Kind) *Adapter {
	t.Helper()
	a, err := NewAdapter(Config{
		EndpointURL: wsURL, CredentialLookup: StaticCredentialLookup("test-key"),
		Directory: providertest.Directory(), RecallEnabled: enabled, ReadKinds: kinds,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func planInbox(t *testing.T, a *Adapter) (voiceproto.ProviderPlan, error) {
	t.Helper()
	return a.PlanUtterance(t.Context(), voiceproto.UtteranceRequest{
		UtteranceID: "u1", RequestID: "r1",
		AudioPCM16:  providertest.UtteranceAudio(providertest.TagRecallInbox, 6),
		AudioFormat: voiceproto.DefaultAudioFormat(),
	})
}

func TestGeminiInboxKindDeclaredOnlyWhenListed(t *testing.T) {
	for name, tc := range map[string]struct {
		kinds     []recall.Kind
		inbox     bool
		legacy    bool
		hintProps bool
	}{
		"legacy default": {nil, false, true, true},
		"inbox only":     {[]recall.Kind{recall.KindInbox}, true, false, false},
		"legacy + inbox": {recall.CanonicalKinds(), true, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			rs, wsURL := startRecallServer(t, providertest.InboxScripts())
			a := inboxAdapter(t, wsURL, true, tc.kinds)
			if err := a.Connect(t.Context()); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(rs.setups[0])
			sys := string(raw)
			if tc.inbox != strings.Contains(sys, `"inbox"`) {
				t.Fatalf("inbox declared=%v want %v: %s", strings.Contains(sys, `"inbox"`), tc.inbox, sys)
			}
			if tc.legacy != strings.Contains(sys, `"replies"`) {
				t.Fatalf("legacy declared=%v want %v", strings.Contains(sys, `"replies"`), tc.legacy)
			}
			if tc.hintProps != strings.Contains(sys, `"limit"`) {
				t.Fatalf("hint properties declared=%v want %v", strings.Contains(sys, `"limit"`), tc.hintProps)
			}
			if tc.inbox != strings.Contains(sys, `kind \"inbox\"`) {
				t.Fatalf("instruction mentions inbox = %v want %v", strings.Contains(sys, `kind \"inbox\"`), tc.inbox)
			}
			if strings.Contains(sys, `"type":"object"`) {
				t.Fatalf("schema types must be upper-case: %s", sys)
			}
		})
	}
}

func TestGeminiInboxPlanAndDisabledReads(t *testing.T) {
	t.Run("allowed solo inbox plans a closed read", func(t *testing.T) {
		_, wsURL := startRecallServer(t, providertest.InboxScripts())
		a := inboxAdapter(t, wsURL, true, []recall.Kind{recall.KindInbox})
		plan, err := planInbox(t, a)
		if err != nil || plan.ReadCall == nil {
			t.Fatalf("plan = %+v err = %v", plan, err)
		}
		if f := plan.ReadCall.Args.Facts; len(f) != 1 || f[0] != (recall.FactRequest{Kind: recall.KindInbox}) {
			t.Fatalf("args = %+v", f)
		}
	})
	t.Run("kind not declared is read-disabled, not an invalid response", func(t *testing.T) {
		_, wsURL := startRecallServer(t, providertest.InboxScripts())
		a := inboxAdapter(t, wsURL, true, nil)
		_, err := planInbox(t, a)
		var rd *voiceproto.ReadDisabledError
		if !errors.Is(err, voiceproto.ErrReadDisabled) || errors.Is(err, voiceproto.ErrInvalidProviderResponse) || !errors.As(err, &rd) || rd.Kind != recall.KindInbox {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("recall not enabled at all is read-disabled", func(t *testing.T) {
		_, wsURL := startRecallServer(t, providertest.InboxScripts())
		a := inboxAdapter(t, wsURL, false, nil)
		if _, err := planInbox(t, a); !errors.Is(err, voiceproto.ErrReadDisabled) {
			t.Fatalf("err = %v", err)
		}
	})
}
