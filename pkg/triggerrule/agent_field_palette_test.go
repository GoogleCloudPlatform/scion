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

var updateAgentPalette = flag.Bool(
	"update-agent-palette",
	false,
	"regenerate facts in web/src/components/triggers/agent-lifecycle/field-palette.json from rulefacts.Declarations(ScopeTriggerAgent, NamingTrigger) and triggerrule.AgentEnv()",
)

const agentPaletteRegenCmd = "go test -buildvcs=false ./pkg/triggerrule -run TestAgentFieldPaletteGolden -update-agent-palette"

type agentPaletteFieldDescriptor struct {
	Path        string `json:"path"`
	Description string `json:"description,omitempty"`
}

type agentFieldPaletteDoc struct {
	EventTypes []string                      `json:"eventTypes"`
	Facts      []agentPaletteFieldDescriptor `json:"facts"`
	Attributes []agentPaletteFieldDescriptor `json:"attributes"`
	Lists      []agentPaletteFieldDescriptor `json:"lists"`
}

// buildAgentPaletteFacts derives the complete set of declared leaf CEL paths
// under event.{agent,cause} from rulefacts.Declarations(ScopeTriggerAgent,
// NamingTrigger) and triggerrule.AgentEnv().
func buildAgentPaletteFacts(t *testing.T) []agentPaletteFieldDescriptor {
	t.Helper()

	decls := rulefacts.Declarations(rulefacts.ScopeTriggerAgent, rulefacts.NamingTrigger)
	require.Len(t, decls, 1)
	require.Equal(t, "event", decls[0].Name)

	env := triggerrule.AgentEnv()
	typeByName := make(map[string]celengine.ObjectTypeDecl, len(env.Types))
	for _, td := range env.Types {
		typeByName[td.Name] = td
	}
	rootDecl, ok := typeByName[triggerrule.AgentEventObjectTypeName]
	require.True(t, ok, "triggerrule.AgentEnv() missing %s", triggerrule.AgentEventObjectTypeName)

	var leaves []agentPaletteFieldDescriptor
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
		if canon := agentTriggerPathToCanonical(prefix); canon != "" {
			if f, ok := rulefacts.Schema.Lookup(canon); ok {
				desc = fmt.Sprintf("%s (%s)", typeStr, f.Grade)
			}
		}
		leaves = append(leaves, agentPaletteFieldDescriptor{
			Path:        prefix,
			Description: desc,
		})
	}

	for _, rootField := range []string{"agent", "cause"} {
		ft, exists := rootDecl.Fields[rootField]
		require.True(t, exists, "trigger_agent.Event missing %q", rootField)
		walk("event."+rootField, ft)
	}
	return leaves
}

func agentTriggerPathToCanonical(path string) string {
	switch {
	case strings.HasPrefix(path, "event.agent."):
		return "agent." + strings.TrimPrefix(path, "event.agent.")
	case strings.HasPrefix(path, "event.cause."):
		return "cause." + strings.TrimPrefix(path, "event.cause.")
	default:
		return ""
	}
}

// TestAgentFieldPaletteGolden is the bidirectional golden pin for
// web/src/components/triggers/agent-lifecycle/field-palette.json (G9,
// ptone/scion#11882):
//   - every declared leaf path in ScopeTriggerAgent/NamingTrigger is in facts;
//   - every facts path compiles cleanly under SourceKindAgentLifecycle;
//   - existing eventTypes, attributes, and lists arrays are preserved byte-for-byte.
func TestAgentFieldPaletteGolden(t *testing.T) {
	palettePath := filepath.Join("..", "..", "web", "src", "components", "triggers", "agent-lifecycle", "field-palette.json")
	raw, err := os.ReadFile(palettePath)
	require.NoError(t, err, "read %s (regenerate with: %s)", palettePath, agentPaletteRegenCmd)

	var got agentFieldPaletteDoc
	require.NoError(t, json.Unmarshal(raw, &got), "decode %s", palettePath)

	wantFacts := buildAgentPaletteFacts(t)

	if *updateAgentPalette {
		// Preserve eventTypes, attributes, and lists verbatim while regenerating facts.
		updated := agentFieldPaletteDoc{
			EventTypes: got.EventTypes,
			Facts:      wantFacts,
			Attributes: got.Attributes,
			Lists:      got.Lists,
		}
		out, mErr := json.MarshalIndent(updated, "", "  ")
		require.NoError(t, mErr)
		out = append(out, '\n')
		require.NoError(t, os.WriteFile(palettePath, out, 0o644))
		return
	}

	// 1. Preserve existing eventTypes, attributes, and lists arrays.
	wantEventTypes := []string{
		"agent.created",
		"agent.started",
		"agent.stalled",
		"agent.suspended",
		"agent.resumed",
		"agent.stopped",
		"agent.errored",
		"agent.deleted",
	}
	assert.Equal(t, wantEventTypes, got.EventTypes, "agent-lifecycle field-palette.json eventTypes must remain preserved")
	assert.Len(t, got.Attributes, 14, "agent-lifecycle field-palette.json attributes must remain preserved")
	assert.Equal(t, []agentPaletteFieldDescriptor{
		{Path: "event.lists.labels", Description: "Sorted agent labels as key=value entries"},
	}, got.Lists, "agent-lifecycle field-palette.json lists must remain preserved")

	// 2. Bidirectional leaf path parity for facts.
	wantPaths := make(map[string]bool, len(wantFacts))
	for _, f := range wantFacts {
		wantPaths[f.Path] = true
	}
	gotPaths := make(map[string]bool, len(got.Facts))
	for _, f := range got.Facts {
		assert.False(t, gotPaths[f.Path], "duplicate path %q in %s", f.Path, palettePath)
		gotPaths[f.Path] = true
		assert.True(t, wantPaths[f.Path],
			"palette path %q does not resolve in ScopeTriggerAgent declarations; regenerate with: %s",
			f.Path, agentPaletteRegenCmd)
	}
	for _, f := range wantFacts {
		assert.True(t, gotPaths[f.Path],
			"declared leaf path %q missing from agent-lifecycle field-palette.json; regenerate with: %s",
			f.Path, agentPaletteRegenCmd)
	}

	// 3. Every palette facts path compiles cleanly under trigger_agent CEL env.
	rules, err := triggerrule.NewDefault()
	require.NoError(t, err)
	for _, f := range got.Facts {
		cErr := rules.CompileMatch(context.Background(), triggerrule.Rule{
			Dialect: ruleengine.DialectCEL,
			Expr:    fmt.Sprintf("has(%s)", f.Path),
		}, triggerrule.WithCompileSourceKind(triggerrule.SourceKindAgentLifecycle))
		assert.NoError(t, cErr, "palette path %q failed trigger_agent compile", f.Path)
	}

	// 4. Exact golden JSON parity for the full document.
	wantDoc := agentFieldPaletteDoc{
		EventTypes: got.EventTypes,
		Facts:      wantFacts,
		Attributes: got.Attributes,
		Lists:      got.Lists,
	}
	wantJSON, err := json.MarshalIndent(wantDoc, "", "  ")
	require.NoError(t, err)
	wantJSON = append(wantJSON, '\n')
	assert.Equal(t, string(wantJSON), string(raw),
		"agent-lifecycle field-palette.json out of date; regenerate with: %s", agentPaletteRegenCmd)
}
