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

package messages

import (
	"strings"
	"testing"
)

func TestMarkdownConverters_AgentMarkdown(t *testing.T) {
	input := strings.Join([]string{
		"## Release Summary",
		"",
		"Deploy **service_api** with *zero* downtime and _minimal_ risk.",
		"Use `input-needed` or ~~legacy_mode~~ and see [docs](https://example.com/a_b_c).",
		"Escaped: ship\\_now and input\\-needed and \\*literal\\*.",
		"Intraword: snake_case_identifier stays intact.",
		"```go",
		"fmt.Println(\"**not bold**\", a_b)",
		"```",
	}, "\n")

	t.Run("plain", func(t *testing.T) {
		got := MarkdownToPlain(input)
		want := strings.Join([]string{
			"Release Summary",
			"",
			"Deploy service_api with zero downtime and minimal risk.",
			"Use input-needed or legacy_mode and see docs (https://example.com/a_b_c).",
			"Escaped: ship_now and input-needed and *literal*.",
			"Intraword: snake_case_identifier stays intact.",
			"fmt.Println(\"**not bold**\", a_b)",
		}, "\n")
		if got != want {
			t.Errorf("MarkdownToPlain mismatch:\ngot:\n%s\n\nwant:\n%s", got, want)
		}
	})

	t.Run("slack", func(t *testing.T) {
		got := MarkdownToSlackMrkdwn(input)
		want := strings.Join([]string{
			"*Release Summary*",
			"",
			"Deploy *service_api* with _zero_ downtime and _minimal_ risk.",
			"Use `input-needed` or ~legacy_mode~ and see <https://example.com/a_b_c|docs>.",
			"Escaped: ship_now and input-needed and *literal*.",
			"Intraword: snake_case_identifier stays intact.",
			"```",
			"fmt.Println(\"**not bold**\", a_b)",
			"```",
		}, "\n")
		if got != want {
			t.Errorf("MarkdownToSlackMrkdwn mismatch:\ngot:\n%s\n\nwant:\n%s", got, want)
		}
	})

	t.Run("gchat", func(t *testing.T) {
		got := MarkdownToGChatHTML(input)
		want := strings.Join([]string{
			"<b>Release Summary</b>",
			"",
			"Deploy <b>service_api</b> with <i>zero</i> downtime and <i>minimal</i> risk.",
			`Use input-needed or <s>legacy_mode</s> and see <a href="https://example.com/a_b_c">docs</a>.`,
			"Escaped: ship_now and input-needed and *literal*.",
			"Intraword: snake_case_identifier stays intact.",
			"fmt.Println(\"**not bold**\", a_b)",
		}, "\n")
		if got != want {
			t.Errorf("MarkdownToGChatHTML mismatch:\ngot:\n%s\n\nwant:\n%s", got, want)
		}
	})

	t.Run("teams", func(t *testing.T) {
		got := MarkdownToTeamsCard(input)
		want := strings.Join([]string{
			"**Release Summary**",
			"",
			"Deploy **service_api** with _zero_ downtime and _minimal_ risk.",
			"Use input-needed or legacy_mode and see [docs](https://example.com/a_b_c).",
			"Escaped: ship_now and input-needed and *literal*.",
			"Intraword: snake_case_identifier stays intact.",
			"fmt.Println(\"**not bold**\", a_b)",
		}, "\n")
		if got != want {
			t.Errorf("MarkdownToTeamsCard mismatch:\ngot:\n%s\n\nwant:\n%s", got, want)
		}
	})
}

func TestMarkdownConverters_DecisionFallbackAndNeutralizedMentions(t *testing.T) {
	ds := []Decision{
		{
			Key:             "ship_now",
			Question:        "Ship @everyone and <!channel>?",
			DefaultChoiceID: "1",
			Choices: []Choice{
				{ID: "1", Label: "Extend input-needed", Description: "Reuse `input-needed`"},
				{ID: "2", Label: "a_b_c"},
			},
			Other: &OtherOption{Label: "Custom", Description: "Explain in words"},
		},
	}
	fallback, _ := RenderDecisionFallback("Ready to ship.", ds, "https://scion.example/d/1")

	t.Run("plain strips all markdown and escapes while keeping mentions neutralized", func(t *testing.T) {
		got := MarkdownToPlain(fallback)
		for _, forbidden := range []string{"**", `\_`, `\-`, "_(recommended)_", "*your own answer", "_Answer in Scion:"} {
			if strings.Contains(got, forbidden) {
				t.Errorf("MarkdownToPlain still contains %q:\n%s", forbidden, got)
			}
		}
		for _, required := range []string{
			"1 decision needed",
			"ship_now. Ship @\u200beveryone and <\u200b!channel>?",
			"  1) Extend input-needed: Reuse input-needed (recommended)",
			"  2) a_b_c",
			"  - Custom: Explain in words — your own answer, in words",
			"Answer in Scion: https://scion.example/d/1, or reply here and the agent will record your answer.",
		} {
			if !strings.Contains(got, required) {
				t.Errorf("MarkdownToPlain missing %q:\n%s", required, got)
			}
		}
		for _, liveMention := range []string{"@everyone", "<!channel>"} {
			if strings.Contains(got, liveMention) {
				t.Errorf("MarkdownToPlain leaked live mention %q:\n%s", liveMention, got)
			}
		}
	})

	t.Run("slack uses mrkdwn bold/italic and unescapes backslash escapes", func(t *testing.T) {
		got := MarkdownToSlackMrkdwn(fallback)
		for _, forbidden := range []string{"**", `\_`, `\-`, "*your own answer"} {
			if strings.Contains(got, forbidden) {
				t.Errorf("MarkdownToSlackMrkdwn still contains %q:\n%s", forbidden, got)
			}
		}
		for _, required := range []string{
			"*1 decision needed*",
			"*ship_now.* Ship @\u200beveryone and &lt;\u200b!channel&gt;?",
			"  1) Extend input-needed: Reuse `input-needed` _(recommended)_",
			"  2) a_b_c",
			"  - Custom: Explain in words — _your own answer, in words_",
			"_Answer in Scion: https://scion.example/d/1, or reply here and the agent will record your answer._",
		} {
			if !strings.Contains(got, required) {
				t.Errorf("MarkdownToSlackMrkdwn missing %q:\n%s", required, got)
			}
		}
	})

	t.Run("gchat uses HTML bold/italic and unescapes backslash escapes", func(t *testing.T) {
		got := MarkdownToGChatHTML(fallback)
		for _, forbidden := range []string{"**", `\_`, `\-`, "_(recommended)_", "*your own answer"} {
			if strings.Contains(got, forbidden) {
				t.Errorf("MarkdownToGChatHTML still contains %q:\n%s", forbidden, got)
			}
		}
		for _, required := range []string{
			"<b>1 decision needed</b>",
			"<b>ship_now.</b> Ship @\u200beveryone and &lt;\u200b!channel&gt;?",
			"  1) Extend input-needed: Reuse input-needed <i>(recommended)</i>",
			"  2) a_b_c",
			"  - Custom: Explain in words — <i>your own answer, in words</i>",
			"<i>Answer in Scion: https://scion.example/d/1, or reply here and the agent will record your answer.</i>",
		} {
			if !strings.Contains(got, required) {
				t.Errorf("MarkdownToGChatHTML missing %q:\n%s", required, got)
			}
		}
	})
}

func TestMarkdownConverters_PlatformTokensPreserved(t *testing.T) {
	t.Run("slack preserves user/channel/link tokens and escapes raw html", func(t *testing.T) {
		in := "Ping <@U12345> in <#C999|ops> & see <https://scion.dev|Scion> when a < b > c"
		got := MarkdownToSlackMrkdwn(in)
		want := "Ping <@U12345> in <#C999|ops> &amp; see <https://scion.dev|Scion> when a &lt; b &gt; c"
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("gchat preserves user mention pills and escapes raw html", func(t *testing.T) {
		in := "Hi <users/12345>, check **a & b** <script>alert(1)</script>"
		got := MarkdownToGChatHTML(in)
		want := "Hi <users/12345>, check <b>a &amp; b</b> &lt;script&gt;alert(1)&lt;/script&gt;"
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
}

func TestMarkdownConverters_BlockquoteAndEdgeCases(t *testing.T) {
	if got := MarkdownToPlain(""); got != "" {
		t.Errorf("empty string -> %q", got)
	}
	if got := MarkdownToSlackMrkdwn("> **Quoted** _line_"); got != "> *Quoted* _line_" {
		t.Errorf("blockquote slack -> %q", got)
	}
	if got := MarkdownToSlackMrkdwn("```go\nunclosed **code**"); got != "```\nunclosed **code**\n```" {
		t.Errorf("unclosed fence slack -> %q", got)
	}
	if got := MarkdownToPlain("Use ***both*** and __double__."); got != "Use both and double." {
		t.Errorf("bold-italic plain -> %q", got)
	}
	if got := MarkdownToGChatHTML("Use ***both*** and __double__."); got != "Use <b><i>both</i></b> and <b>double</b>." {
		t.Errorf("bold-italic gchat -> %q", got)
	}
	if got := MarkdownToSlackMrkdwn("Use ***both*** and __double__."); got != "Use *_both_* and *double*." {
		t.Errorf("bold-italic slack -> %q", got)
	}
}
