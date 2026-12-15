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

package resources_test

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/chat"
	systemonespec "github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/GoogleCloudPlatform/scion/resources"
)

func validateTriggerSystemOneEnvelope(t *testing.T, label string, raw []byte) {
	t.Helper()
	validateTriggerSystemOneEnvelopeInEnv(t, label, raw, trigger.SystemOneContentEnv())
}

func validateTriggerSystemOneEnvelopeInEnv(t *testing.T, label string, raw []byte, s1Env systemonespec.ContentEnvironment) {
	t.Helper()
	env, err := systemonespec.ParseEnvelope(raw)
	if err != nil {
		t.Fatalf("%s: ParseEnvelope failed: %v", label, err)
	}
	if err := systemonespec.ValidateInputs(env.Inputs, s1Env); err != nil {
		t.Fatalf("%s: ValidateInputs failed: %v", label, err)
	}
	if _, err := systemonespec.Compile(raw, systemonespec.CompileOptions{
		Kind:        systemonespec.KindFilter,
		Environment: &s1Env,
	}); err != nil {
		t.Fatalf("%s: Compile(KindFilter) failed: %v", label, err)
	}
}

func extractFencedBlocks(md, lang string) []string {
	var blocks []string
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	inBlock := false
	var cur []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inBlock {
			if trimmed == "```"+lang {
				inBlock = true
				cur = cur[:0]
			}
			continue
		}
		if trimmed == "```" {
			blocks = append(blocks, strings.Join(cur, "\n"))
			inBlock = false
			continue
		}
		cur = append(cur, line)
	}
	return blocks
}

// TestScionTriggersSkill_ExamplesValidateAgainstHubValidators extracts every
// system_one JSON envelope, --where CEL predicate, and chat preset example from
// the embedded scion-triggers/SKILL.md and validates each against the real Hub
// validators so documentation cannot silently drift from the schema.
func TestScionTriggersSkill_ExamplesValidateAgainstHubValidators(t *testing.T) {
	rawBytes, err := fs.ReadFile(resources.PlatformSkillsFS(), "scion-triggers/SKILL.md")
	if err != nil {
		t.Fatalf("reading embedded scion-triggers/SKILL.md: %v", err)
	}
	content := string(rawBytes)

	// 1. Validate every fenced ```json block as a System One trigger envelope.
	jsonBlocks := extractFencedBlocks(content, "json")
	if len(jsonBlocks) == 0 {
		t.Fatal("expected at least one fenced ```json System One example in scion-triggers/SKILL.md")
	}
	for i, blk := range jsonBlocks {
		validateTriggerSystemOneEnvelope(t, "SKILL.md json block #"+string(rune('1'+i)), []byte(blk))
	}

	// 2. Validate every --where '...' example in SKILL.md (both CEL and system_one).
	whereRe := regexp.MustCompile(`--where '([^']+)'`)
	whereIndices := whereRe.FindAllStringSubmatchIndex(content, -1)
	if len(whereIndices) < 2 {
		t.Fatalf("expected at least 2 --where examples (CEL + system_one) in scion-triggers/SKILL.md, found %d", len(whereIndices))
	}
	rules, err := triggerrule.NewDefault()
	if err != nil {
		t.Fatalf("triggerrule.NewDefault: %v", err)
	}
	ctx := context.Background()
	celCount, s1Count := 0, 0
	for i, loc := range whereIndices {
		arg := content[loc[2]:loc[3]]
		cmdStart := strings.LastIndex(content[:loc[0]], "scion trigger ")
		if cmdStart < 0 {
			cmdStart = strings.LastIndex(content[:loc[0]], "```")
			if cmdStart < 0 {
				cmdStart = 0
			}
		}
		cmdPrefix := content[cmdStart:loc[0]]
		isLifecycleCmd := strings.Contains(cmdPrefix, "--lifecycle")

		if strings.HasPrefix(arg, "system_one:") {
			s1Count++
			// Select the chat or agent_lifecycle content environment when the enclosing bash command uses --chat or --lifecycle.
			s1Env := trigger.SystemOneContentEnv()
			if strings.Contains(cmdPrefix, "--chat ") {
				s1Env = trigger.SystemOneChatContentEnv()
			} else if isLifecycleCmd {
				s1Env = trigger.SystemOneAgentContentEnv()
			}
			validateTriggerSystemOneEnvelopeInEnv(t, "SKILL.md --where system_one #"+string(rune('1'+i)), []byte(strings.TrimPrefix(arg, "system_one:")), s1Env)
			continue
		}
		celCount++
		expr := strings.TrimPrefix(arg, "cel:")
		var compileOpts []triggerrule.CompileOption
		if isLifecycleCmd {
			compileOpts = append(compileOpts, triggerrule.WithCompileSourceKind(triggerrule.SourceKindAgentLifecycle))
		}
		if err := rules.CompileMatch(ctx, triggerrule.Rule{Dialect: "cel", Expr: expr}, compileOpts...); err != nil {
			t.Fatalf("SKILL.md --where CEL #%d (%q) failed to compile (lifecycle=%v): %v", i+1, expr, isLifecycleCmd, err)
		}
	}
	if celCount < 1 || s1Count < 1 {
		t.Fatalf("expected both CEL (%d) and system_one (%d) --where examples in scion-triggers/SKILL.md", celCount, s1Count)
	}

	// 3. Validate the chat.content_router preset example shown in SKILL.md by
	// extracting its --field pattern='...' directly from SKILL.md.
	routerPatternRe := regexp.MustCompile(`chat\.content_router[\s\S]*?--field pattern='([^']+)'`)
	routerMatch := routerPatternRe.FindStringSubmatch(content)
	if len(routerMatch) < 2 {
		t.Fatal("could not find chat.content_router --field pattern='...' example in scion-triggers/SKILL.md")
	}
	compiledPreset, err := chat.CompilePreset(chat.CompilePresetRequest{
		Preset: chat.PresetContentRouter,
		Fields: map[string]any{
			"pattern":         routerMatch[1],
			"conversation_id": "11111111-1111-4111-8111-111111111111",
		},
	})
	if err != nil {
		t.Fatalf("chat.CompilePreset(chat.content_router) failed: %v", err)
	}
	for i, r := range compiledPreset.Match.Rules {
		if err := rules.CompileMatch(ctx, triggerrule.Rule{Dialect: r.Dialect, Expr: r.Expr}); err != nil {
			t.Fatalf("compiled chat.content_router rule #%d (%q) failed to compile: %v", i+1, r.Expr, err)
		}
	}

	// 4. Verify documented System One field names match both trigger.SystemOneContentEnv()
	// and trigger.SystemOneChatContentEnv() verbatim.
	for _, s1Env := range []systemonespec.ContentEnvironment{
		trigger.SystemOneContentEnv(),
		trigger.SystemOneChatContentEnv(),
	} {
		for _, f := range s1Env.Fields {
			if !strings.Contains(content, "`"+f.Name+"`") {
				t.Errorf("scion-triggers/SKILL.md does not document System One content env %q field %q", s1Env.Name, f.Name)
			}
		}
	}

	// 5. Verify key documented chat CEL fields compile against triggerrule.Env().
	for _, expr := range []string{
		`event.message.body.contains("hi")`,
		`event.message.kind == "text"`,
		`event.message.origin == "user"`,
		`event.message.id != ""`,
		`event.message.type == "message"`,
		`!event.message.urgent`,
		`event.message.bytes > 0`,
		`event.message.context.conversation.id != ""`,
		`event.message.context.conversation.kind == "group"`,
		`event.message.context.conversation.thread_id == ""`,
		`event.message.context.conversation.surface == "native"`,
		`event.message.context.conversation.ref != ""`,
		`event.message.context.conversation.agent_count >= 0`,
		`event.message.context.conversation.user_count >= 0`,
		`size(event.message.context.mentions.agent_ids) >= 0`,
		`size(event.message.context.mentions.user_ids) >= 0`,
		`event.message.context.mentions.agent_count >= 0`,
		`event.message.context.mentions.user_count >= 0`,
		`!event.message.context.delivery.copy`,
		`!event.message.context.delivery.cross_project`,
		`!event.message.context.delivery.delegated`,
		`event.message.context.delivery.surface != ""`,
		`event.message.context.delivery.via != ""`,
		`event.message.reaction.emoji == ""`,
		`event.message.reaction.emoji_name == ""`,
		`event.message.reaction.target_message_id == ""`,
		`event.message.reaction.type == ""`,
		`event.actor.kind == "user" && event.actor.id != "" && event.actor.slug != "" && event.actor.project_id != ""`,
		`event.target.kind == "agent" && event.target.id != "" && event.target.slug != "" && event.target.project_id != ""`,
	} {
		if err := rules.CompileMatch(ctx, triggerrule.Rule{Dialect: "cel", Expr: expr}); err != nil {
			t.Fatalf("documented chat CEL field check %q failed to compile: %v", expr, err)
		}
	}
}

// TestDocsSiteTriggerExamples_ValidateAgainstHubValidators validates the
// System One JSON example in docs-site/src/content/docs/hosted/user/triggers.md
// and the CEL examples in docs-site/src/content/docs/hosted/user/chat-content-routing.md
// against the real Hub validators.
func TestDocsSiteTriggerExamples_ValidateAgainstHubValidators(t *testing.T) {
	triggersDocPath := filepath.Join("..", "docs-site", "src", "content", "docs", "hosted", "user", "triggers.md")
	triggersDoc, err := os.ReadFile(triggersDocPath)
	if err != nil {
		t.Fatalf("reading %s: %v", triggersDocPath, err)
	}
	// Extract the JSON block under "### System One elements".
	_, afterS1, ok := strings.Cut(string(triggersDoc), "### System One elements")
	if !ok {
		t.Fatalf("%s missing '### System One elements' heading", triggersDocPath)
	}
	s1Section, _, _ := strings.Cut(afterS1, "\n### ")
	s1JSONBlocks := extractFencedBlocks(s1Section, "json")
	if len(s1JSONBlocks) == 0 {
		t.Fatalf("%s: expected at least one fenced ```json System One example under '### System One elements'", triggersDocPath)
	}
	for i, blk := range s1JSONBlocks {
		validateTriggerSystemOneEnvelope(t, "triggers.md System One json block #"+string(rune('1'+i)), []byte(blk))
	}

	chatDocPath := filepath.Join("..", "docs-site", "src", "content", "docs", "hosted", "user", "chat-content-routing.md")
	chatDoc, err := os.ReadFile(chatDocPath)
	if err != nil {
		t.Fatalf("reading %s: %v", chatDocPath, err)
	}
	celBlocks := extractFencedBlocks(string(chatDoc), "cel")
	if len(celBlocks) == 0 {
		t.Fatalf("%s: expected at least one fenced ```cel example", chatDocPath)
	}
	rules, err := triggerrule.NewDefault()
	if err != nil {
		t.Fatalf("triggerrule.NewDefault: %v", err)
	}
	ctx := context.Background()
	for i, blk := range celBlocks {
		if err := rules.CompileMatch(ctx, triggerrule.Rule{Dialect: "cel", Expr: blk}); err != nil {
			t.Fatalf("%s cel block #%d failed to compile: %v", chatDocPath, i+1, err)
		}
	}
}
