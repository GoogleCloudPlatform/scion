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
	"encoding/json"
	"fmt"
	"io/fs"
	"testing"

	systemonespec "github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/GoogleCloudPlatform/scion/resources"
)

func compileSystemOneSkillSpecBlock(raw []byte) (isEnvelope bool, kind systemonespec.Kind, err error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return false, "", fmt.Errorf("json.Unmarshal: %w", err)
	}
	evalEnv := systemonespec.EvaluateContentEnv()

	_, hasSpec := top["spec"]
	_, hasDialect := top["dialect"]
	if hasSpec || hasDialect {
		env, err := systemonespec.ParseEnvelope(raw)
		if err != nil {
			return true, "", fmt.Errorf("ParseEnvelope: %w", err)
		}
		if err := systemonespec.ValidateInputs(env.Inputs, evalEnv); err != nil {
			return true, "", fmt.Errorf("ValidateInputs: %w", err)
		}
		kind = inferEvaluateProjectionKind(&env.Spec)
		if _, err := systemonespec.Compile(raw, systemonespec.CompileOptions{
			Kind:        kind,
			Environment: &evalEnv,
		}); err != nil {
			return true, kind, fmt.Errorf("Compile(%s): %w", kind, err)
		}
		return true, kind, nil
	}

	sp, err := systemonespec.ParseSpec(raw)
	if err != nil {
		return false, "", fmt.Errorf("ParseSpec: %w", err)
	}
	kind = inferEvaluateProjectionKind(sp)
	if _, err := systemonespec.Compile(raw, systemonespec.CompileOptions{
		Kind:        kind,
		Environment: &evalEnv,
		Inputs:      []string{systemonespec.EvaluateFieldText},
	}); err != nil {
		return false, kind, fmt.Errorf("Compile(%s): %w", kind, err)
	}
	return false, kind, nil
}

func inferEvaluateProjectionKind(sp *systemonespec.Spec) systemonespec.Kind {
	if sp == nil || sp.Output == nil {
		return systemonespec.KindJudgments
	}
	q, ok := sp.QuestionByID(sp.Output.Question)
	if !ok {
		return systemonespec.KindFilter
	}
	switch q.Type {
	case systemonespec.PrimitiveBinary:
		return systemonespec.KindJudgmentBool
	case systemonespec.PrimitiveChoice:
		if len(sp.Output.Match) > 0 {
			return systemonespec.KindFilter
		}
		return systemonespec.KindJudgmentChoice
	default:
		return systemonespec.KindJudgments
	}
}

// TestScionSystemOneSkill_SpecExamplesCompile extracts every spec and rule
// envelope JSON block from the embedded scion-system-one/SKILL.md and compiles
// each against pkg/systemone/spec using the standalone evaluate content
// environment so documented examples cannot silently drift from the schema.
func TestScionSystemOneSkill_SpecExamplesCompile(t *testing.T) {
	rawBytes, err := fs.ReadFile(resources.PlatformSkillsFS(), "scion-system-one/SKILL.md")
	if err != nil {
		t.Fatalf("reading embedded scion-system-one/SKILL.md: %v", err)
	}

	jsonBlocks := extractFencedBlocks(string(rawBytes), "json")
	if len(jsonBlocks) == 0 {
		t.Fatal("expected fenced ```json blocks in scion-system-one/SKILL.md")
	}

	var envelopeCount, binarySpecCount, choiceSpecCount int
	for i, blk := range jsonBlocks {
		var top map[string]json.RawMessage
		if err := json.Unmarshal([]byte(blk), &top); err != nil {
			t.Fatalf("SKILL.md json block #%d is not a JSON object: %v", i+1, err)
		}
		_, hasSpec := top["spec"]
		_, hasDialect := top["dialect"]
		_, hasVersion := top["version"]
		_, hasQuestions := top["questions"]
		if !hasSpec && !hasDialect && !hasVersion && !hasQuestions {
			// Captured response or error JSON block.
			continue
		}

		isEnv, kind, err := compileSystemOneSkillSpecBlock([]byte(blk))
		if err != nil {
			t.Fatalf("SKILL.md json block #%d failed spec compilation: %v\n%s", i+1, err, blk)
		}
		if isEnv {
			envelopeCount++
		} else {
			switch kind {
			case systemonespec.KindJudgmentBool:
				binarySpecCount++
			case systemonespec.KindJudgmentChoice:
				choiceSpecCount++
			}
		}
	}

	if envelopeCount < 1 || binarySpecCount < 1 || choiceSpecCount < 1 {
		t.Fatalf("expected at least 1 envelope (%d), 1 bare binary spec (%d), and 1 bare choice spec (%d) in scion-system-one/SKILL.md",
			envelopeCount, binarySpecCount, choiceSpecCount)
	}

	t.Run("rejects_broken_specs", func(t *testing.T) {
		broken := []struct {
			name string
			raw  string
		}{
			{
				name: "bad_spec_version",
				raw:  `{"version":2,"questions":[{"id":"q","type":"binary","instructions":"yes?"}],"output":{"question":"q"}}`,
			},
			{
				name: "unknown_uncertainty_field",
				raw:  `{"version":1,"uncertainty":0.5,"questions":[{"id":"q","type":"binary","instructions":"yes?"}],"output":{"question":"q"}}`,
			},
			{
				name: "choice_with_criteria",
				raw:  `{"version":1,"questions":[{"id":"q","type":"choice","instructions":"pick","criteria":{"true":"a","false":"b"},"options":[{"id":"a","description":"A"},{"id":"b","description":"B"}]}],"output":{"question":"q"}}`,
			},
			{
				name: "envelope_with_unknown_input",
				raw:  `{"dialect":"system_one","inputs":["event.payload"],"spec":{"version":1,"questions":[{"id":"q","type":"binary","instructions":"yes?"}],"output":{"question":"q"}}}`,
			},
		}
		for _, tc := range broken {
			t.Run(tc.name, func(t *testing.T) {
				if _, _, err := compileSystemOneSkillSpecBlock([]byte(tc.raw)); err == nil {
					t.Fatalf("expected broken spec %q to fail compilation, but it succeeded", tc.name)
				}
			})
		}
	})
}
