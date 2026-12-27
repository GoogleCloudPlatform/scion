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

package desktop

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
)

func TestSanitizeDisplayName_NeutralFallbackForPrivateOrIdentifierShapedNames(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		kind string
		want string
	}{
		{"plain human", "Maya Chen", "human", "Maya Chen"},
		{"plain agent", "qa-bot", "agent", "qa-bot"},
		{"blank human", "   ", "human", "Participant"},
		{"blank agent", "", "agent", "Agent"},
		{"email-shaped human", "maya.chen@example.com", "human", "Participant"},
		{"email-shaped with spaces", "  Maya.Chen@Example.COM  ", "human", "Participant"},
		{"email token inside name", "Maya maya@example.com", "human", "Participant"},
		{"email-shaped agent", "bot@agents.example.com", "agent", "Agent"},
		{"uuid-shaped human", "11111111-2222-4333-8444-555555555555", "human", "Participant"},
		{"uuid-shaped uppercase", "11111111-2222-4333-8444-555555555555", "agent", "Agent"},
		{"uuid token inside name", "user 11111111-2222-4333-8444-555555555555", "human", "Participant"},
		{"bidi and control chars stripped", "Ma\u202eya\u0007 Chen", "human", "Maya Chen"},
		{"whitespace collapsed", "Maya \t\n  Chen", "human", "Maya Chen"},
		{"at sign without domain survives", "Maya @ HQ", "human", "Maya @ HQ"},
		{"over long truncated to 64 runes", strings.Repeat("é", 80), "human", strings.Repeat("é", 64)},
		{"over long name ending in an email is neutral, never a cut address", "Jonathan Alexander Montgomery-Williamson the Third jonathan.montgomery@corp.example.com", "human", "Participant"},
		{"short email after a 50 rune prefix is neutral", strings.Repeat("A", 50) + " jm@corp.example.com", "human", "Participant"},
		{"over long name ending in a uuid is neutral", strings.Repeat("B", 70) + " 11111111-2222-4333-8444-555555555555", "human", "Participant"},
		{"truncation never leaves a trailing space", strings.Repeat("C", 63) + " DDD", "human", strings.Repeat("C", 63)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeDisplayName(tc.raw, tc.kind)
			assert.Equal(t, tc.want, got)
			assert.NotContains(t, got, "@example.com")
			assert.NotContains(t, got, "@corp")
			assert.NotContains(t, got, "jonathan.mont")
			assert.NotContains(t, got, "555555555555")
			assert.LessOrEqual(t, utf8.RuneCountInString(got), maxTabDisplayNameRunes)
		})
	}
}

func TestInputGate_TabLabels_EmailAndUUIDShapedDuplicatesDisambiguateNeutrally(t *testing.T) {
	gate := NewInputGate(1, 1, nil)
	gate.SetInstanceID("alloc-1")
	labels := []string{
		gate.RegisterViewerWithIdentity(ViewerIdentity{ViewerID: "c1", PrincipalID: "p1", PrincipalKind: "human", Role: "operator", DisplayName: "alice@example.com"}),
		gate.RegisterViewerWithIdentity(ViewerIdentity{ViewerID: "c2", PrincipalID: "p2", PrincipalKind: "human", Role: "operator", DisplayName: "bob@example.com"}),
		gate.RegisterViewerWithIdentity(ViewerIdentity{ViewerID: "c3", PrincipalID: "p3", PrincipalKind: "human", Role: "owner", DisplayName: "11111111-2222-4333-8444-555555555555"}),
		gate.RegisterViewerWithIdentity(ViewerIdentity{ViewerID: "c4", PrincipalID: "p1", PrincipalKind: "human", Role: "operator", DisplayName: "alice@example.com"}),
		gate.RegisterViewerWithIdentity(ViewerIdentity{ViewerID: "c5", PrincipalID: "a1", PrincipalKind: "agent", Role: "operator", DisplayName: "bot@agents.example.com"}),
	}
	assert.Equal(t, []string{
		"Participant · Tab 1",
		"Participant (2) · Tab 1",
		"Participant (3) · Tab 1",
		"Participant · Tab 2",
		"Agent · Tab 1",
	}, labels)
	for _, l := range labels {
		assert.NotContains(t, l, "@")
		assert.NotContains(t, l, "example.com")
		assert.NotContains(t, l, "5555")
	}
	live, err := gate.LiveViewers("alloc-1")
	assert.NoError(t, err)
	for _, v := range live {
		assert.NotContains(t, v.DisplayName, "@")
		assert.NotContains(t, v.DisplayName, "5555")
	}
}
