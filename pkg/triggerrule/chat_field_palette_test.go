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

package triggerrule_test

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var updateChatPalette = flag.Bool(
	"update-chat-palette",
	false,
	"regenerate web/src/components/triggers/chat/field-palette.json from rulefacts.Declarations(ScopeTriggerChat, NamingTrigger) and triggerrule.Env()",
)

const chatPaletteRegenCmd = "go test -buildvcs=false ./pkg/triggerrule -run TestChatFieldPaletteGolden -update-chat-palette"

type chatPaletteFieldDescriptor struct {
	Path        string `json:"path"`
	Description string `json:"description,omitempty"`
}

type chatFieldPaletteDoc struct {
	EventTypes []string                     `json:"eventTypes"`
	Facts      []chatPaletteFieldDescriptor `json:"facts"`
}

// expectedChatEventTypes returns the closed chat.message.<kind> event-type set
// emitted by pkg/hub/chat_trigger_emit.go ("chat.message." + string(facts.Message.Kind)).
func expectedChatEventTypes() []string {
	kinds := []rulefacts.MessageKind{
		rulefacts.KindText,
		rulefacts.KindEvent,
		rulefacts.KindReaction,
	}
	out := make([]string, 0, len(kinds))
	for _, k := range kinds {
		out = append(out, "chat.message."+string(k))
	}
	slices.Sort(out)
	return out
}

// buildChatFieldPalette derives the complete set of declared leaf CEL paths
// under event.{actor,target,message} from rulefacts.Declarations(ScopeTriggerChat,
// NamingTrigger) and triggerrule.Env() (which embeds rulefacts.TypeSet(ScopeTriggerChat)).
func buildChatFieldPalette(t *testing.T) chatFieldPaletteDoc {
	t.Helper()

	decls := rulefacts.Declarations(rulefacts.ScopeTriggerChat, rulefacts.NamingTrigger)
	require.Len(t, decls, 1)
	require.Equal(t, "event", decls[0].Name)

	env := triggerrule.Env()
	typeByName := make(map[string]celengine.ObjectTypeDecl, len(env.Types))
	for _, td := range env.Types {
		typeByName[td.Name] = td
	}
	rootDecl, ok := typeByName[triggerrule.EventObjectTypeName]
	require.True(t, ok, "triggerrule.Env() missing %s", triggerrule.EventObjectTypeName)

	var leaves []chatPaletteFieldDescriptor
	var walk func(prefix string, ft celengine.Type)
	walk = func(prefix string, ft celengine.Type) {
		typeStr := ft.String()
		if objName, isObjType := strings.CutPrefix(typeStr, "object("); isObjType && strings.HasSuffix(objName, ")") {
			objName = strings.TrimSuffix(objName, ")")
			if nested, ok := typeByName[objName]; ok {
				names := make([]string, 0, len(nested.Fields))
				for name := range nested.Fields {
					names = append(names, name)
				}
				slices.Sort(names)
				for _, name := range names {
					walk(prefix+"."+name, nested.Fields[name])
				}
				return
			}
		}
		desc := typeStr
		if canon := triggerPathToCanonical(prefix); canon != "" {
			if f, ok := rulefacts.Schema.Lookup(canon); ok {
				desc = fmt.Sprintf("%s (%s)", typeStr, f.Grade)
			}
		}
		leaves = append(leaves, chatPaletteFieldDescriptor{
			Path:        prefix,
			Description: desc,
		})
	}

	// Deterministic root order matching trigger_chat facts: actor, target, message.
	for _, rootField := range []string{"actor", "target", "message"} {
		ft, exists := rootDecl.Fields[rootField]
		require.True(t, exists, "trigger.Event missing %q", rootField)
		walk("event."+rootField, ft)
	}

	return chatFieldPaletteDoc{
		EventTypes: expectedChatEventTypes(),
		Facts:      leaves,
	}
}

func triggerPathToCanonical(path string) string {
	switch {
	case strings.HasPrefix(path, "event.message.context.conversation."):
		return "conversation." + strings.TrimPrefix(path, "event.message.context.conversation.")
	case strings.HasPrefix(path, "event.message.context.mentions."):
		return "mentions." + strings.TrimPrefix(path, "event.message.context.mentions.")
	case strings.HasPrefix(path, "event.message.context.delivery."):
		return "delivery." + strings.TrimPrefix(path, "event.message.context.delivery.")
	case strings.HasPrefix(path, "event.message."):
		return "message." + strings.TrimPrefix(path, "event.message.")
	case strings.HasPrefix(path, "event.actor."):
		return "sender." + strings.TrimPrefix(path, "event.actor.")
	case strings.HasPrefix(path, "event.target."):
		return "recipient." + strings.TrimPrefix(path, "event.target.")
	default:
		return ""
	}
}

// TestChatFieldPaletteGolden is the bidirectional golden pin for
// web/src/components/triggers/chat/field-palette.json (R4-3, ptone/scion#10050):
//   - every declared leaf path in ScopeTriggerChat/NamingTrigger is in the palette;
//   - every palette path resolves in the declarations and compiles under v3;
//   - the event-type sets are equal to the closed chat.message.<kind> set.
func TestChatFieldPaletteGolden(t *testing.T) {
	palettePath := filepath.Join("..", "..", "web", "src", "components", "triggers", "chat", "field-palette.json")
	want := buildChatFieldPalette(t)

	if *updateChatPalette {
		out, err := json.MarshalIndent(want, "", "  ")
		require.NoError(t, err)
		out = append(out, '\n')
		require.NoError(t, os.MkdirAll(filepath.Dir(palettePath), 0o755))
		require.NoError(t, os.WriteFile(palettePath, out, 0o644))
		return
	}

	raw, err := os.ReadFile(palettePath)
	require.NoError(t, err, "read %s (regenerate with: %s)", palettePath, chatPaletteRegenCmd)

	var got chatFieldPaletteDoc
	require.NoError(t, json.Unmarshal(raw, &got), "decode %s (regenerate with: %s)", palettePath, chatPaletteRegenCmd)

	// 1. Closed event-type set equality.
	assert.Equal(t, want.EventTypes, got.EventTypes,
		"chat field-palette.json eventTypes drifted; regenerate with: %s", chatPaletteRegenCmd)

	// 2. Bidirectional leaf path parity.
	wantPaths := make(map[string]bool, len(want.Facts))
	for _, f := range want.Facts {
		wantPaths[f.Path] = true
	}
	gotPaths := make(map[string]bool, len(got.Facts))
	for _, f := range got.Facts {
		assert.False(t, gotPaths[f.Path], "duplicate path %q in %s", f.Path, palettePath)
		gotPaths[f.Path] = true
		assert.True(t, wantPaths[f.Path],
			"palette path %q does not resolve in ScopeTriggerChat/NamingTrigger declarations; regenerate with: %s",
			f.Path, chatPaletteRegenCmd)
	}
	for _, f := range want.Facts {
		assert.True(t, gotPaths[f.Path],
			"declared leaf path %q missing from chat field-palette.json; regenerate with: %s",
			f.Path, chatPaletteRegenCmd)
	}

	// 3. Every palette path compiles cleanly under trigger env v3.
	rules, err := triggerrule.NewDefault()
	require.NoError(t, err)
	for _, f := range got.Facts {
		cErr := rules.CompileMatch(context.Background(), triggerrule.Rule{
			Dialect: ruleengine.DialectCEL,
			Expr:    fmt.Sprintf("has(%s)", f.Path),
		})
		assert.NoError(t, cErr, "palette path %q failed v3 compile", f.Path)
	}

	// 4. Exact golden JSON parity.
	wantJSON, err := json.MarshalIndent(want, "", "  ")
	require.NoError(t, err)
	gotJSON, err := json.MarshalIndent(got, "", "  ")
	require.NoError(t, err)
	assert.Equal(t, string(wantJSON), string(gotJSON),
		"chat field-palette.json out of date; regenerate with: %s", chatPaletteRegenCmd)
}
