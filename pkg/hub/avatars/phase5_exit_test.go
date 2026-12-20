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

//go:build !no_sqlite

package avatars

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/resources"
)

func TestPhase5_StandardAgentDisplaysAvatarsWithoutAuthoringSkill(t *testing.T) {
	// 1. Confirm the opt-in avatar-family authoring skill is NOT in the default
	// embedded platform skills bundle received by standard agents.
	skillsFS := resources.PlatformSkillsFS()
	_, err := fs.Stat(skillsFS, "avatar-family")
	require.Error(t, err, "avatar-family must not be embedded in default platform_skills")

	// 2. Confirm a standard agent still receives and displays avatars normally
	// without the authoring skill installed.
	ctx := context.Background()
	svc := newTestServiceWithDB(t)
	resolved, err := svc.ResolveForAgent(ctx, PocketBotsFamilyID, AgentRef{
		ID:        uuid.NewString(),
		ProjectID: uuid.NewString(),
		CreatedAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	require.NotNil(t, resolved)
	assert.Equal(t, PocketBotsFamilyID, resolved.Family)
	assert.Equal(t, PocketBotsVersion, resolved.Version)
	assert.NotEmpty(t, resolved.Body)
	assert.NotEmpty(t, resolved.Palette)
}

func TestPhase5_ExternalFamilyImportTemplateAndMixedAssignment(t *testing.T) {
	ctx := context.Background()
	svc := newTestServiceWithDB(t)

	// 1. Stage and install an external format_version: 1 family pack.
	externalPack := &api.AvatarPackManifest{
		FormatVersion:  api.AvatarPackFormatVersion,
		PackID:         "window-garden",
		ContentVersion: "1.0.0",
		Kind:           api.AvatarPackKindFamily,
		DisplayName:    "Window Garden",
		Description:    "Potted botanical companions for Phase 5 exit check",
		Author:         "Scion Studio",
		License:        "Apache-2.0",
		Credits:        "Original declarative vector geometry.",
		Palettes: []api.AvatarPalette{
			{
				ID:     "sage",
				Label:  "Sage",
				Light:  "#d8f3dc",
				Enamel: "#52b788",
				Shadow: "#2d6a4f",
				Rim:    "#1b4332",
				Eyes:   "#e9f5db",
			},
			{
				ID:     "terracotta",
				Label:  "Terracotta",
				Light:  "#ffd8be",
				Enamel: "#e07a5f",
				Shadow: "#9e4733",
				Rim:    "#5c2419",
				Eyes:   "#fff1e6",
			},
		},
		Bodies: []api.AvatarBody{
			{
				ID:             "sprout-pot",
				Name:           "Sprout Pot",
				DefaultPalette: "sage",
				Expression:     "smile",
				Face: api.AvatarFaceGeometry{
					X:       28,
					Y:       44,
					Width:   44,
					Height:  26,
					RX:      10,
					Panel:   "none",
					Pigment: "rim",
				},
				BackAccessories: []api.AvatarPrimitive{
					{
						Kind:        "line-path",
						Part:        "sprout",
						D:           "M50 30Q52 16 50 10",
						Stroke:      "shadow",
						StrokeWidth: floatPtr(4),
					},
				},
				Shell: []api.AvatarPrimitive{
					{
						Kind:   "rect",
						X:      floatPtr(22),
						Y:      floatPtr(30),
						Width:  floatPtr(56),
						Height: floatPtr(52),
						RX:     floatPtr(16),
						Fill:   "@case",
					},
				},
				Gesture: &api.AvatarGestureBinding{
					Part:    "sprout",
					Preset:  "antenna-flex",
					Origin:  "50px 30px",
					Summary: "Sprout sways on landing",
				},
			},
			{
				ID:             "fern-jar",
				Name:           "Fern Jar",
				DefaultPalette: "terracotta",
				Expression:     "round",
				Face: api.AvatarFaceGeometry{
					X:      26,
					Y:      36,
					Width:  48,
					Height: 30,
					RX:     12,
					Panel:  "visor",
				},
				Shell: []api.AvatarPrimitive{
					{
						Kind: "circle",
						CX:   floatPtr(50),
						CY:   floatPtr(52),
						R:    floatPtr(30),
						Fill: "@case",
					},
				},
			},
		},
	}

	raw, err := json.Marshal(externalPack)
	require.NoError(t, err)

	staged, err := svc.StagePack(ctx, raw, "admin-1")
	require.NoError(t, err)
	require.True(t, staged.Valid, "expected external family pack to stage cleanly: %+v", staged.Errors)
	require.NotEmpty(t, staged.StageID)

	installed, err := svc.InstallStagedPack(ctx, staged.StageID, "admin-1")
	require.NoError(t, err)
	assert.False(t, installed.Idempotent)
	assert.Equal(t, "window-garden", installed.Pack.PackID)
	assert.Equal(t, "1.0.0", installed.Pack.ContentVersion)

	// 2. Pin an entry from the imported pack in a template and apply it at creation.
	tmplCfg := &api.TemplateAvatarConfig{
		Family:  "window-garden",
		Version: "1.0.0",
		Body:    "sprout-pot",
		Palette: "sage",
	}
	preview := svc.PreviewTemplateAvatar(ctx, tmplCfg, config.AgentAvatarsMix)
	require.NotNil(t, preview)
	assert.Empty(t, preview.Warnings)
	require.NotNil(t, preview.Resolved)
	assert.Equal(t, "window-garden", preview.Resolved.Family)
	assert.Equal(t, "sprout-pot", preview.Resolved.Body)
	assert.Equal(t, "sage", preview.Resolved.Palette)

	projectID := uuid.NewString()
	tmplAgentID := uuid.NewString()
	pinned, applied, err := svc.ApplyTemplateAvatar(ctx, projectID, tmplAgentID, "user-1", tmplCfg)
	require.NoError(t, err)
	require.True(t, applied)
	require.NotNil(t, pinned)
	assert.Equal(t, "window-garden", pinned.Family)
	assert.Equal(t, "sprout-pot", pinned.Body)
	assert.Equal(t, "sage", pinned.Palette)

	// Confirm the template-pinned agent keeps its pinned entry under mix mode.
	baseTime := time.Now().UTC()
	tmplResolved, err := svc.ResolveForAgent(ctx, config.AgentAvatarsMix, AgentRef{
		ID:        tmplAgentID,
		ProjectID: projectID,
		CreatedAt: baseTime,
	})
	require.NoError(t, err)
	require.NotNil(t, tmplResolved)
	assert.Equal(t, "window-garden", tmplResolved.Family)
	assert.Equal(t, "sprout-pot", tmplResolved.Body)
	assert.Equal(t, "sage", tmplResolved.Palette)

	// 3. Verify mixed-family assignment draws from both pocket-bots and window-garden
	// and remains stable across repeated reads.
	agents := make([]AgentRef, 0, 24)
	for i := 0; i < 24; i++ {
		agents = append(agents, AgentRef{
			ID:        uuid.NewString(),
			ProjectID: projectID,
			CreatedAt: baseTime.Add(time.Duration(i+1) * time.Second),
		})
	}
	firstPass, err := svc.ResolveForAgents(ctx, config.AgentAvatarsMix, agents)
	require.NoError(t, err)
	require.Len(t, firstPass, len(agents))

	familiesSeen := make(map[string]int)
	for _, av := range firstPass {
		require.NotNil(t, av)
		familiesSeen[av.Family]++
	}
	assert.Greater(t, familiesSeen[PocketBotsFamilyID], 0, "mix mode should assign pocket-bots entries")
	assert.Greater(t, familiesSeen["window-garden"], 0, "mix mode should assign imported window-garden entries")

	// Stability check: resolving again must return identical assignments.
	secondPass, err := svc.ResolveForAgents(ctx, config.AgentAvatarsMix, agents)
	require.NoError(t, err)
	for _, a := range agents {
		assert.Equal(t, firstPass[a.ID].Family, secondPass[a.ID].Family)
		assert.Equal(t, firstPass[a.ID].Body, secondPass[a.ID].Body)
		assert.Equal(t, firstPass[a.ID].Palette, secondPass[a.ID].Palette)
	}
}

func TestPhase5_ValidatorDifferentialParity(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	require.NoError(t, err, "node executable is required to run validator differential parity test")

	scriptPath := filepath.Join("..", "..", "..", "extra-skills", "avatar-family", "scripts", "validate-pack.mjs")
	_, err = os.Stat(scriptPath)
	require.NoError(t, err, "expected validate-pack.mjs at %s", scriptPath)

	validManifest := sampleFieldNotesManifest("1.0.0", true)
	validBytes, err := json.Marshal(validManifest)
	require.NoError(t, err)

	validPortrait := sampleTemplatePortraitManifest()
	validPortraitBytes, err := json.Marshal(validPortrait)
	require.NoError(t, err)

	pocketBotsBytes, err := os.ReadFile("pocket_bots_manifest.json")
	require.NoError(t, err)

	mutateJSON := func(base []byte, fn func(map[string]any)) []byte {
		var m map[string]any
		require.NoError(t, json.Unmarshal(base, &m))
		fn(m)
		out, mErr := json.Marshal(m)
		require.NoError(t, mErr)
		return out
	}

	cases := []struct {
		name         string
		raw          []byte
		allowBuiltin bool
		portrait     bool
	}{
		{
			name: "valid_family",
			raw:  validBytes,
		},
		{
			name:     "valid_portrait",
			raw:      validPortraitBytes,
			portrait: true,
		},
		{
			name:         "builtin_pocket_bots_with_allow_builtin",
			raw:          pocketBotsBytes,
			allowBuiltin: true,
		},
		{
			name:         "builtin_pocket_bots_rejected_for_external_import",
			raw:          pocketBotsBytes,
			allowBuiltin: false,
		},
		{
			name: "utf8_bom_prefix",
			raw:  append([]byte{0xEF, 0xBB, 0xBF}, validBytes...),
		},
		{
			name: "format_version_float_1_0",
			raw:  []byte(strings.Replace(string(validBytes), `"format_version":1`, `"format_version":1.0`, 1)),
		},
		{
			name: "format_version_scientific_1e0",
			raw:  []byte(strings.Replace(string(validBytes), `"format_version":1`, `"format_version":1e0`, 1)),
		},
		{
			name: "wrong_typed_ignored_x_on_path",
			raw: mutateJSON(validBytes, func(m map[string]any) {
				bodies := m["bodies"].([]any)
				body0 := bodies[0].(map[string]any)
				body0["shell"] = []any{
					map[string]any{
						"kind": "path",
						"d":    "M20 20H80V80H20Z",
						"fill": "@case",
						"x":    "abc",
					},
				}
			}),
		},
		{
			name: "wrong_typed_ignored_primitives_on_path",
			raw: mutateJSON(validBytes, func(m map[string]any) {
				bodies := m["bodies"].([]any)
				body0 := bodies[0].(map[string]any)
				body0["shell"] = []any{
					map[string]any{
						"kind":       "path",
						"d":          "M20 20H80V80H20Z",
						"fill":       "@case",
						"primitives": "zzz",
					},
				}
			}),
		},
		{
			name: "unknown_top_level_field",
			raw: mutateJSON(validBytes, func(m map[string]any) {
				m["unexpected_key"] = true
			}),
		},
		{
			name: "unsafe_script_token",
			raw: mutateJSON(validBytes, func(m map[string]any) {
				m["description"] = "<script>alert(1)</script>"
			}),
		},
		{
			name: "unsafe_remote_url",
			raw: mutateJSON(validBytes, func(m map[string]any) {
				m["credits"] = "https://example.invalid/avatar.svg"
			}),
		},
		{
			name: "insufficient_gradient_stops",
			raw: mutateJSON(validBytes, func(m map[string]any) {
				palettes := m["palettes"].([]any)
				pal0 := palettes[0].(map[string]any)
				pal0["gradients"] = map[string]any{
					"case": []any{
						map[string]any{"offset": 0, "color": "#ffffff"},
					},
				}
			}),
		},
		{
			name: "gesture_referencing_hero_only_part",
			raw: mutateJSON(validBytes, func(m map[string]any) {
				bodies := m["bodies"].([]any)
				body1 := bodies[1].(map[string]any)
				body1["back_accessories"] = []any{
					map[string]any{
						"kind":         "line-path",
						"part":         "sprout",
						"hero_only":    true,
						"d":            "M50 28Q54 16 50 10",
						"stroke":       "shadow",
						"stroke_width": 4,
					},
				}
			}),
		},
	}

	tmpDir := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, goIssues := ParseAndValidateManifest(tc.raw, ValidateManifestOptions{
				AllowBuiltinPackID:  tc.allowBuiltin,
				RequireKindPortrait: tc.portrait,
			})
			goValid := len(goIssues) == 0

			manifestFile := filepath.Join(tmpDir, tc.name+".json")
			require.NoError(t, os.WriteFile(manifestFile, tc.raw, 0o600))

			args := []string{scriptPath, manifestFile}
			if tc.allowBuiltin {
				args = append(args, "--allow-builtin")
			}
			if tc.portrait {
				args = append(args, "--portrait")
			}
			cmd := exec.Command(nodePath, args...)
			out, runErr := cmd.CombinedOutput()
			jsValid := runErr == nil

			assert.Equal(t, goValid, jsValid,
				"Go vs JS validator parity mismatch for %s (goValid=%v goIssues=%+v, jsValid=%v jsOutput=%s)",
				tc.name, goValid, goIssues, jsValid, string(out))
		})
	}
}

func TestPhase5_ExternalPackFileExitCheck(t *testing.T) {
	packFile := strings.TrimSpace(os.Getenv("AVATAR_EXIT_CHECK_PACK_FILE"))
	if packFile == "" {
		t.Skip("set AVATAR_EXIT_CHECK_PACK_FILE to run external generated pack round-trip exit check")
	}

	raw, err := os.ReadFile(packFile)
	require.NoError(t, err)

	manifest, _, _, issues := ParseAndValidateManifest(raw, ValidateManifestOptions{})
	require.Empty(t, issues, "ParseAndValidateManifest rejected %s: %+v", packFile, issues)
	require.NotNil(t, manifest)
	require.NotEmpty(t, manifest.Bodies)
	require.NotEmpty(t, manifest.Palettes)

	ctx := context.Background()
	svc := newTestServiceWithDB(t)

	staged, err := svc.StagePack(ctx, raw, "exit-check-admin")
	require.NoError(t, err)
	require.True(t, staged.Valid, "StagePack failed: %+v", staged.Errors)

	installed, err := svc.InstallStagedPack(ctx, staged.StageID, "exit-check-admin")
	require.NoError(t, err)
	assert.Equal(t, manifest.PackID, installed.Pack.PackID)
	assert.Equal(t, manifest.ContentVersion, installed.Pack.ContentVersion)

	firstBody := manifest.Bodies[0]
	tmplCfg := &api.TemplateAvatarConfig{
		Family:  manifest.PackID,
		Version: manifest.ContentVersion,
		Body:    firstBody.ID,
		Palette: firstBody.DefaultPalette,
	}
	preview := svc.PreviewTemplateAvatar(ctx, tmplCfg, config.AgentAvatarsMix)
	require.NotNil(t, preview)
	assert.Empty(t, preview.Warnings)
	require.NotNil(t, preview.Resolved)

	projectID := uuid.NewString()
	tmplAgentID := uuid.NewString()
	pinned, applied, err := svc.ApplyTemplateAvatar(ctx, projectID, tmplAgentID, "exit-check-user", tmplCfg)
	require.NoError(t, err)
	require.True(t, applied)
	assert.Equal(t, manifest.PackID, pinned.Family)
	assert.Equal(t, firstBody.ID, pinned.Body)
	assert.Equal(t, firstBody.DefaultPalette, pinned.Palette)

	baseTime := time.Now().UTC()
	agents := make([]AgentRef, 0, 32)
	for i := 0; i < 32; i++ {
		agents = append(agents, AgentRef{
			ID:        uuid.NewString(),
			ProjectID: projectID,
			CreatedAt: baseTime.Add(time.Duration(i+1) * time.Second),
		})
	}
	assigned, err := svc.ResolveForAgents(ctx, config.AgentAvatarsMix, agents)
	require.NoError(t, err)
	require.Len(t, assigned, len(agents))

	familiesSeen := make(map[string]int)
	for _, av := range assigned {
		require.NotNil(t, av)
		familiesSeen[av.Family]++
	}
	assert.Greater(t, familiesSeen[PocketBotsFamilyID], 0, "mix mode should assign pocket-bots entries")
	assert.Greater(t, familiesSeen[manifest.PackID], 0, "mix mode should assign imported %s entries", manifest.PackID)
}
