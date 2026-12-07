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

package hub

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

func TestReplaceMention(t *testing.T) {
	tests := []struct {
		name    string
		content string
		old     string
		new     string
		want    string
	}{
		{
			name:    "simple replacement",
			content: "Hey @john-smith please review",
			old:     "john-smith",
			new:     "john@example.com",
			want:    "Hey @john@example.com please review",
		},
		{
			name:    "at start of string",
			content: "@john-smith please review",
			old:     "john-smith",
			new:     "john@example.com",
			want:    "@john@example.com please review",
		},
		{
			name:    "at end of string",
			content: "Hey @john-smith",
			old:     "john-smith",
			new:     "john@example.com",
			want:    "Hey @john@example.com",
		},
		{
			name:    "followed by punctuation",
			content: "Hey @john-smith, how are you?",
			old:     "john-smith",
			new:     "john@example.com",
			want:    "Hey @john@example.com, how are you?",
		},
		{
			name:    "no partial match on longer slug",
			content: "Hey @john-smith-jones please review",
			old:     "john-smith",
			new:     "john@example.com",
			want:    "Hey @john-smith-jones please review",
		},
		{
			name:    "case insensitive match",
			content: "Hey @John-Smith please review",
			old:     "john-smith",
			new:     "john@example.com",
			want:    "Hey @john@example.com please review",
		},
		{
			name:    "multiple occurrences",
			content: "@john-smith and @john-smith again",
			old:     "john-smith",
			new:     "john@example.com",
			want:    "@john@example.com and @john@example.com again",
		},
		{
			name:    "no match",
			content: "Hey @alice-bob please review",
			old:     "john-smith",
			new:     "john@example.com",
			want:    "Hey @alice-bob please review",
		},
		{
			name:    "email to slug (inbound)",
			content: "Hey @john@example.com your PR is ready",
			old:     "john@example.com",
			new:     "john-smith",
			want:    "Hey @john-smith your PR is ready",
		},
		{
			name:    "email at end of string (inbound)",
			content: "PR ready @john@example.com",
			old:     "john@example.com",
			new:     "john-smith",
			want:    "PR ready @john-smith",
		},
		{
			name:    "no partial match on email prefix",
			content: "Hey @john please review",
			old:     "john@example.com",
			new:     "john-smith",
			want:    "Hey @john please review",
		},
		{
			name:    "followed by newline",
			content: "Hey @john-smith\nplease review",
			old:     "john-smith",
			new:     "john@example.com",
			want:    "Hey @john@example.com\nplease review",
		},
		{
			name:    "only mention",
			content: "@john-smith",
			old:     "john-smith",
			new:     "john@example.com",
			want:    "@john@example.com",
		},
		{
			name:    "empty content",
			content: "",
			old:     "john-smith",
			new:     "john@example.com",
			want:    "",
		},
		{
			name:    "mention in parentheses",
			content: "Hey (@john-smith) please review",
			old:     "john-smith",
			new:     "john@example.com",
			want:    "Hey (@john@example.com) please review",
		},
		{
			name:    "mention in double quotes",
			content: `She said "@john-smith is great"`,
			old:     "john-smith",
			new:     "john@example.com",
			want:    `She said "@john@example.com is great"`,
		},
		{
			name:    "mention after square bracket",
			content: "[@john-smith] please review",
			old:     "john-smith",
			new:     "john@example.com",
			want:    "[@john@example.com] please review",
		},
		{
			name:    "no match without at sign",
			content: "Just a regular message",
			old:     "john-smith",
			new:     "john@example.com",
			want:    "Just a regular message",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := replaceMention(tt.content, tt.old, tt.new)
			if got != tt.want {
				t.Errorf("replaceMention(%q, %q, %q) = %q, want %q",
					tt.content, tt.old, tt.new, got, tt.want)
			}
		})
	}
}

func TestTranslateMentionsOutbound(t *testing.T) {
	members := []chatMemberEntry{
		{Kind: "user", DisplayName: "John Smith", Email: "john@example.com"},
		{Kind: "user", DisplayName: "Alice Bob", Email: "alice@example.com"},
		{Kind: "agent", DisplayName: "Code Reviewer", Slug: "code-reviewer"},
	}

	tests := []struct {
		name    string
		content string
		want    string
	}{
		{
			name:    "single human mention",
			content: "Hey @john-smith please review",
			want:    "Hey @john@example.com please review",
		},
		{
			name:    "multiple human mentions",
			content: "@john-smith and @alice-bob please review",
			want:    "@john@example.com and @alice@example.com please review",
		},
		{
			name:    "agent mention not translated",
			content: "Hey @code-reviewer please review",
			want:    "Hey @code-reviewer please review",
		},
		{
			name:    "mixed mentions",
			content: "@john-smith asked @code-reviewer to review",
			want:    "@john@example.com asked @code-reviewer to review",
		},
		{
			name:    "blockquote mention still translated for agents",
			content: "> @john-smith said hi",
			want:    "> @john@example.com said hi",
		},
		{
			name:    "markdown bold wrapped mention unchanged on outbound",
			content: "Ping **@john-smith** please",
			want:    "Ping **@john-smith** please",
		},
		{
			name:    "punctuation and non-ASCII boundaries preserved on outbound",
			content: "x.@john-smith and café@alice-bob",
			want:    "x.@john@example.com and café@alice@example.com",
		},
		{
			name:    "no mentions",
			content: "Just a regular message",
			want:    "Just a regular message",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := translateMentionsOutbound(tt.content, members)
			if got != tt.want {
				t.Errorf("translateMentionsOutbound(%q) = %q, want %q",
					tt.content, got, tt.want)
			}
		})
	}
}

func TestTranslateMentionsInbound(t *testing.T) {
	members := []chatMemberEntry{
		{Kind: "user", DisplayName: "John Smith", Email: "john@example.com"},
		{Kind: "user", DisplayName: "Alice Bob", Email: "alice@example.com"},
	}

	tests := []struct {
		name    string
		content string
		want    string
	}{
		{
			name:    "single email mention",
			content: "Hey @john@example.com your PR is ready",
			want:    "Hey @john-smith your PR is ready",
		},
		{
			name:    "multiple email mentions",
			content: "@john@example.com and @alice@example.com check this",
			want:    "@john-smith and @alice-bob check this",
		},
		{
			name:    "unknown email not translated",
			content: "Hey @unknown@example.com check this",
			want:    "Hey @unknown@example.com check this",
		},
		{
			name:    "plain email in prose not translated",
			content: "Mail john@example.com or user@example.com directly",
			want:    "Mail john@example.com or user@example.com directly",
		},
		{
			name:    "markdown wrapped known email translated while code, fences and blockquotes left alone",
			content: "> @john@example.com said hi\nPing **@john@example.com** or _@alice@example.com_, keep `@john@example.com`:\n```\n@alice@example.com\n```",
			want:    "> @john@example.com said hi\nPing **@john-smith** or _@alice-bob_, keep `@john@example.com`:\n```\n@alice@example.com\n```",
		},
		{
			name:    "longer email domain suffix not partially matched",
			content: "Hey @john@example.com.au and @john@example.com.",
			want:    "Hey @john@example.com.au and @john-smith.",
		},
		{
			name:    "no mentions",
			content: "Just a regular message",
			want:    "Just a regular message",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := translateMentionsInbound(tt.content, members)
			if got != tt.want {
				t.Errorf("translateMentionsInbound(%q) = %q, want %q",
					tt.content, got, tt.want)
			}
		})
	}
}

func TestTranslateMentionsSkipsMissingFields(t *testing.T) {
	members := []chatMemberEntry{
		{Kind: "user", DisplayName: "John Smith", Email: ""},        // no email
		{Kind: "user", DisplayName: "", Email: "alice@example.com"}, // no display name
		{Kind: "user", DisplayName: "Valid User", Email: "valid@example.com"},
	}

	content := "@john-smith and @alice and @valid-user"
	got := translateMentionsOutbound(content, members)
	want := "@john-smith and @alice and @valid@example.com"
	if got != want {
		t.Errorf("translateMentionsOutbound with missing fields = %q, want %q", got, want)
	}
}

func TestTranslateMentionsInboundWithOptions_CodeSpanMentions(t *testing.T) {
	members := []chatMemberEntry{
		{Kind: "user", DisplayName: "John Smith", Email: "john@example.com"},
	}

	content := "Ask `@john@example.com` and `` `@john@example.com` ``"
	if got := translateMentionsInboundWithOptions(content, members, messages.MentionOptions{CodeSpanMentions: false}); got != content {
		t.Errorf("CodeSpanMentions=false: got %q, want unchanged %q", got, content)
	}
	wantOn := "Ask `@john-smith` and `` `@john@example.com` ``"
	if got := translateMentionsInboundWithOptions(content, members, messages.MentionOptions{CodeSpanMentions: true}); got != wantOn {
		t.Errorf("CodeSpanMentions=true: got %q, want %q", got, wantOn)
	}
}

type mentionSlugFixture struct {
	SlugCases []struct {
		Name       string `json:"name"`
		Input      string `json:"input"`
		Expected   string `json:"expected"`
		ExpectedGo string `json:"expectedGo"`
		ExpectedJs string `json:"expectedJs"`
	} `json:"slugCases"`
	MentionableCases []struct {
		Handle      string `json:"handle"`
		Mentionable bool   `json:"mentionable"`
	} `json:"mentionableCases"`
}

func TestHumanDisplaySlugAndMentionableParityFixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "mention_slug_cases.json"))
	if err != nil {
		t.Fatalf("read shared fixture: %v", err)
	}
	var fixture mentionSlugFixture
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("unmarshal shared fixture: %v", err)
	}
	if len(fixture.SlugCases) == 0 || len(fixture.MentionableCases) == 0 {
		t.Fatalf("fixture must contain both slugCases and mentionableCases")
	}

	for _, tc := range fixture.SlugCases {
		t.Run("slug/"+tc.Name, func(t *testing.T) {
			want := tc.Expected
			if tc.ExpectedGo != "" {
				want = tc.ExpectedGo
			}
			if got := humanDisplaySlug(tc.Input); got != want {
				t.Errorf("humanDisplaySlug(%q) = %q, want %q", tc.Input, got, want)
			}
		})
	}

	for _, tc := range fixture.MentionableCases {
		t.Run("mentionable/"+tc.Handle, func(t *testing.T) {
			if got := messages.IsMentionableHandle(tc.Handle); got != tc.Mentionable {
				t.Errorf("IsMentionableHandle(%q) = %v, want %v", tc.Handle, got, tc.Mentionable)
			}
		})
	}
}

func TestBuildHumanHandleIndex_CollisionsAndAgentPrecedence(t *testing.T) {
	members := []chatMemberEntry{
		{ID: "u1", Kind: "user", DisplayName: "Alex Kim", Email: "alex.kim1@example.com"},
		{ID: "u2", Kind: "user", DisplayName: "Alex  Kim", Email: "alex.kim2@example.com"},
		{ID: "u3", Kind: "user", DisplayName: "Alice", Email: "alice@a.example.com"},
		{ID: "u4", Kind: "user", DisplayName: "Alice Jones", Email: "alice@b.example.com"},
		{ID: "u5", Kind: "user", DisplayName: "Builder", Email: "builder.human@example.com"},
	}
	idx := buildHumanHandleIndex(members, []string{"builder"})

	// Two humans sharing "alex-kim" -> ambiguous.
	if !idx["alex-kim"].ambiguous {
		t.Errorf("expected alex-kim to be ambiguous, got %+v", idx["alex-kim"])
	}
	// Each full email remains unique.
	if idx["alex.kim1@example.com"].ambiguous || idx["alex.kim1@example.com"].userID != "u1" {
		t.Errorf("expected alex.kim1@example.com -> u1, got %+v", idx["alex.kim1@example.com"])
	}
	if idx["alex.kim2@example.com"].ambiguous || idx["alex.kim2@example.com"].userID != "u2" {
		t.Errorf("expected alex.kim2@example.com -> u2, got %+v", idx["alex.kim2@example.com"])
	}
	// Shared email local part "alice" across domains -> ambiguous, while u4's display slug is unique.
	if !idx["alice"].ambiguous {
		t.Errorf("expected alice (shared local part / name) to be ambiguous, got %+v", idx["alice"])
	}
	if idx["alice-jones"].ambiguous || idx["alice-jones"].userID != "u4" {
		t.Errorf("expected alice-jones -> u4, got %+v", idx["alice-jones"])
	}
	// Human slug colliding with agent slug "builder" -> ambiguous for human resolution;
	// human remains reachable via email and local part.
	if !idx["builder"].ambiguous {
		t.Errorf("expected builder (collides with agent slug) to be ambiguous, got %+v", idx["builder"])
	}
	if idx["builder.human@example.com"].ambiguous || idx["builder.human@example.com"].userID != "u5" {
		t.Errorf("expected builder.human@example.com -> u5, got %+v", idx["builder.human@example.com"])
	}
	if idx["builder.human"].ambiguous || idx["builder.human"].userID != "u5" {
		t.Errorf("expected builder.human -> u5, got %+v", idx["builder.human"])
	}
}

func TestBuildHumanHandleIndex_SelfOverlapNotAmbiguous(t *testing.T) {
	members := []chatMemberEntry{
		{ID: "u1", Kind: "user", DisplayName: "Alice", Email: "alice@example.com"},
	}
	idx := buildHumanHandleIndex(members, nil)
	if idx["alice"].ambiguous || idx["alice"].userID != "u1" {
		t.Errorf("single user whose name equals email local part should not self-collide, got %+v", idx["alice"])
	}
}

func TestMentionedHumanIDs_CollisionDisambiguation(t *testing.T) {
	members := []chatMemberEntry{
		{ID: "u1", Kind: "user", DisplayName: "Alex Kim", Email: "alex.kim1@example.com"},
		{ID: "u2", Kind: "user", DisplayName: "Alex Kim", Email: "alex.kim2@example.com"},
		{ID: "u3", Kind: "user", DisplayName: "Builder", Email: "builder.human@example.com"},
		{ID: "u4", Kind: "user", DisplayName: "  Grace   Hopper ", Email: "grace@example.com"},
	}

	// AC 8: ambiguous @alex-kim notifies neither.
	if got := mentionedHumanIDsWithAgents(members, []string{"builder"}, []string{"alex-kim"}, ""); len(got) != 0 {
		t.Errorf("ambiguous alex-kim resolved to %v, want empty", got)
	}
	// AC 8: @email disambiguates cleanly.
	if got := mentionedHumanIDsWithAgents(members, []string{"builder"}, []string{"alex.kim2@example.com"}, ""); !reflect.DeepEqual(got, []string{"u2"}) {
		t.Errorf("email mention resolved to %v, want [u2]", got)
	}
	// AC 9: agent slug takes precedence; human reachable via email or local part.
	if got := mentionedHumanIDsWithAgents(members, []string{"builder"}, []string{"builder"}, ""); len(got) != 0 {
		t.Errorf("agent-colliding builder resolved to %v, want empty", got)
	}
	if got := mentionedHumanIDsWithAgents(members, []string{"builder"}, []string{"builder.human"}, ""); !reflect.DeepEqual(got, []string{"u3"}) {
		t.Errorf("builder.human resolved to %v, want [u3]", got)
	}
	// Normalized multi-space display name resolves via canonical slug.
	if got := mentionedHumanIDsWithAgents(members, []string{"builder"}, []string{"grace-hopper"}, ""); !reflect.DeepEqual(got, []string{"u4"}) {
		t.Errorf("grace-hopper resolved to %v, want [u4]", got)
	}
	// "Is a human" helpers still recognize ambiguous handles as human.
	if !mentionMatchesMember("alex-kim", members[0]) {
		t.Errorf("mentionMatchesMember should still match ambiguous human handle")
	}
	if !humanMentionNameSet(members)["alex-kim"] {
		t.Errorf("humanMentionNameSet should still include ambiguous human handle")
	}
}

func TestTranslateMentions_CollisionAndMentionability(t *testing.T) {
	members := []chatMemberEntry{
		{ID: "u1", Kind: "user", DisplayName: "Alex Kim", Email: "alex.kim1@example.com"},
		{ID: "u2", Kind: "user", DisplayName: "Alex Kim", Email: "alex.kim2@example.com"},
		{ID: "u3", Kind: "user", DisplayName: "Builder", Email: "builder.human@example.com"},
		{ID: "u4", Kind: "user", DisplayName: "José García", Email: "jose@example.com"},
		{ID: "u5", Kind: "user", DisplayName: "  Grace   Hopper ", Email: "grace@example.com"},
	}
	agents := []string{"builder"}

	// Outbound: ambiguous @alex-kim and agent-colliding @builder stay verbatim;
	// unambiguous @grace-hopper translates to email.
	out := translateMentionsOutboundWithAgents(
		"Ask @alex-kim, @builder, and @grace-hopper",
		members,
		agents,
	)
	wantOut := "Ask @alex-kim, @builder, and @grace@example.com"
	if out != wantOut {
		t.Errorf("translateMentionsOutboundWithAgents = %q, want %q", out, wantOut)
	}

	// Inbound: ambiguous @alex.kim1@example.com, agent-colliding @builder.human@example.com,
	// and non-mentionable @jose@example.com stay @email; unambiguous mentionable @grace@example.com rewrites to @grace-hopper.
	in := translateMentionsInboundWithAgents(
		"cc @alex.kim1@example.com @builder.human@example.com @jose@example.com @grace@example.com",
		members,
		agents,
		messages.MentionOptions{},
	)
	wantIn := "cc @alex.kim1@example.com @builder.human@example.com @jose@example.com @grace-hopper"
	if in != wantIn {
		t.Errorf("translateMentionsInboundWithAgents = %q, want %q", in, wantIn)
	}
}
