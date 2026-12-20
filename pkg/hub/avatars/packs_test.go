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
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
)

func floatPtr(v float64) *float64 { return &v }

// sampleFieldNotesManifest returns a valid second-family manifest ("field-notes")
// exercising a non-visor face (panel: "none", pigment: "rim"), an omitted
// gesture (gesture: nil), a custom 2-stop gradient, and a hero_layers entry.
func sampleFieldNotesManifest(version string, includeFern bool) *api.AvatarPackManifest {
	bodies := []api.AvatarBody{
		{
			ID:             "moss-critter",
			Name:           "Moss Critter",
			DefaultPalette: "moss",
			Description:    "Non-visor forest critter with omitted gesture",
			Expression:     "round",
			Pale:           false,
			Face: api.AvatarFaceGeometry{
				X:       28,
				Y:       42,
				Width:   44,
				Height:  24,
				RX:      8,
				Panel:   "none",
				Pigment: "rim",
			},
			Shell: []api.AvatarPrimitive{
				{
					Kind: "circle",
					CX:   floatPtr(50),
					CY:   floatPtr(54),
					R:    floatPtr(30),
					Fill: "@case",
				},
			},
			HeroLayers: []api.AvatarPrimitive{
				{
					Kind:     "circle",
					CX:       floatPtr(38),
					CY:       floatPtr(38),
					R:        floatPtr(6),
					Fill:     "highlight",
					Opacity:  floatPtr(0.25),
					HeroOnly: true,
				},
			},
			// Omitted gesture: still uses shared active bounce/slide cadence.
			Gesture: nil,
		},
	}
	if includeFern {
		bodies = append(bodies, api.AvatarBody{
			ID:             "fern",
			Name:           "Fern",
			DefaultPalette: "ochre",
			Description:    "Leafy sprout with flat-rail gesture part",
			Expression:     "smile",
			Pale:           true,
			Face: api.AvatarFaceGeometry{
				X:       30,
				Y:       44,
				Width:   40,
				Height:  24,
				RX:      8,
				Panel:   "none",
				Pigment: "rim",
			},
			BackAccessories: []api.AvatarPrimitive{
				{
					Kind:        "line-path",
					D:           "M50 28Q54 16 50 10",
					Stroke:      "shadow",
					StrokeWidth: floatPtr(4),
					Part:        "sprout",
				},
			},
			Shell: []api.AvatarPrimitive{
				{
					Kind:   "rect",
					X:      floatPtr(24),
					Y:      floatPtr(32),
					Width:  floatPtr(52),
					Height: floatPtr(48),
					RX:     floatPtr(18),
					Fill:   "@case",
				},
			},
			Gesture: &api.AvatarGestureBinding{
				Part:    "sprout",
				Preset:  "antenna-flex",
				Origin:  "50px 28px",
				Summary: "Sprout sways on landing",
			},
		})
	}
	return &api.AvatarPackManifest{
		FormatVersion:  api.AvatarPackFormatVersion,
		PackID:         "field-notes",
		ContentVersion: version,
		Kind:           api.AvatarPackKindFamily,
		DisplayName:    "Field Notes",
		Description:    "Botanical critters with panel-less faces",
		Author:         "Scion Studio",
		License:        "Apache-2.0",
		Credits:        "Phase 4 validation sample",
		Palettes: []api.AvatarPalette{
			{
				ID:     "moss",
				Label:  "Moss",
				Light:  "#b7e4c7",
				Enamel: "#52b788",
				Shadow: "#2d6a4f",
				Rim:    "#1b4332",
				Eyes:   "#d8f3dc",
				Gradients: map[string][]api.AvatarGradientStop{
					"case": {
						{Offset: 0, Color: "#b7e4c7", Opacity: floatPtr(1)},
						{Offset: 1, Color: "#2d6a4f", Opacity: floatPtr(1)},
					},
				},
			},
			{
				ID:     "ochre",
				Label:  "Ochre",
				Light:  "#ffe8a3",
				Enamel: "#e9b44c",
				Shadow: "#b57d1f",
				Rim:    "#5c3d0a",
				Eyes:   "#fff8e1",
			},
		},
		Bodies: bodies,
	}
}

func sampleTemplatePortraitManifest() *api.AvatarPackManifest {
	return &api.AvatarPackManifest{
		FormatVersion:  api.AvatarPackFormatVersion,
		PackID:         "review-owl-portrait",
		ContentVersion: "1.0.0",
		Kind:           api.AvatarPackKindPortrait,
		DisplayName:    "Review Owl",
		Description:    "Single bundled portrait for code-review template",
		Author:         "Scion Studio",
		License:        "Apache-2.0",
		Palettes: []api.AvatarPalette{
			{
				ID:     "slate",
				Label:  "Slate",
				Light:  "#cbd5e1",
				Enamel: "#64748b",
				Shadow: "#334155",
				Rim:    "#0f172a",
				Eyes:   "#f8fafc",
			},
		},
		Bodies: []api.AvatarBody{
			{
				ID:             "owl",
				Name:           "Owl",
				DefaultPalette: "slate",
				Expression:     "lens",
				Pale:           false,
				Face: api.AvatarFaceGeometry{
					X:      26,
					Y:      36,
					Width:  48,
					Height: 28,
					RX:     10,
					Panel:  "visor",
				},
				Shell: []api.AvatarPrimitive{
					{
						Kind:   "rect",
						X:      floatPtr(20),
						Y:      floatPtr(24),
						Width:  floatPtr(60),
						Height: floatPtr(56),
						RX:     floatPtr(20),
						Fill:   "@case",
					},
				},
			},
		},
	}
}

func newTestServiceWithDB(t *testing.T) *Service {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), uuid.NewString()+".db")
	client, err := entc.OpenSQLite(dbPath, entc.PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, entc.AutoMigrate(context.Background(), client))
	svc := NewService(entadapter.NewAgentAvatarStore(client), nil)
	svc.SetPackStore(entadapter.NewAvatarPackStore(client))
	return svc
}

func TestBuiltinPocketBotsManifest_ValidAndParity(t *testing.T) {
	m := BuiltinPocketBotsManifest()
	require.NotNil(t, m)
	assert.Equal(t, api.AvatarPackFormatVersion, m.FormatVersion)
	assert.Equal(t, PocketBotsFamilyID, m.PackID)
	assert.Equal(t, PocketBotsVersion, m.ContentVersion)
	assert.Len(t, m.Bodies, 20)
	assert.Len(t, m.Palettes, 5)

	issues := ValidateManifest(m, ValidateManifestOptions{AllowBuiltinPackID: true})
	assert.Empty(t, issues)
}

func TestManifestValidation_RejectsMaliciousAndMalformedPayloads(t *testing.T) {
	ctx := context.Background()
	svc := newTestServiceWithDB(t)

	// Install one clean pack first so we can verify rejected imports never corrupt it.
	goodBytes, err := json.Marshal(sampleFieldNotesManifest("1.0.0", true))
	require.NoError(t, err)
	staged, err := svc.StagePack(ctx, goodBytes, "admin-1")
	require.NoError(t, err)
	require.True(t, staged.Valid)
	_, err = svc.InstallStagedPack(ctx, staged.StageID, "admin-1")
	require.NoError(t, err)

	cases := []struct {
		name string
		raw  []byte
	}{
		{
			name: "script_tag",
			raw:  []byte(`{"format_version":1,"pack_id":"bad-script","content_version":"1.0.0","display_name":"<script>alert(1)</script>","author":"x","license":"MIT","palettes":[],"bodies":[]}`),
		},
		{
			name: "event_handler_onload",
			raw:  []byte(`{"format_version":1,"pack_id":"bad-ev","content_version":"1.0.0","display_name":"Ok","description":"onload=alert(1)","author":"x","license":"MIT","palettes":[],"bodies":[]}`),
		},
		{
			name: "remote_https_url",
			raw:  []byte(`{"format_version":1,"pack_id":"bad-url","content_version":"1.0.0","display_name":"Ok","credits":"https://evil.example/x.svg","author":"x","license":"MIT","palettes":[],"bodies":[]}`),
		},
		{
			name: "data_uri",
			raw:  []byte(`{"format_version":1,"pack_id":"bad-data","content_version":"1.0.0","display_name":"Ok","credits":"data:image/svg+xml;base64,abc","author":"x","license":"MIT","palettes":[],"bodies":[]}`),
		},
		{
			name: "javascript_scheme",
			raw:  []byte(`{"format_version":1,"pack_id":"bad-js","content_version":"1.0.0","display_name":"Ok","credits":"javascript:alert(1)","author":"x","license":"MIT","palettes":[],"bodies":[]}`),
		},
		{
			name: "css_url_func",
			raw:  []byte(`{"format_version":1,"pack_id":"bad-css","content_version":"1.0.0","display_name":"Ok","credits":"url(#x)","author":"x","license":"MIT","palettes":[],"bodies":[]}`),
		},
		{
			name: "foreignObject",
			raw:  []byte(`{"format_version":1,"pack_id":"bad-fo","content_version":"1.0.0","display_name":"<foreignObject>","author":"x","license":"MIT","palettes":[],"bodies":[]}`),
		},
		{
			name: "unsupported_format_version",
			raw: func() []byte {
				m := sampleFieldNotesManifest("1.0.0", false)
				m.PackID = "bad-fmt"
				m.FormatVersion = 99
				b, _ := json.Marshal(m)
				return b
			}(),
		},
		{
			name: "one_stop_gradient",
			raw: func() []byte {
				m := sampleFieldNotesManifest("1.0.0", false)
				m.PackID = "bad-grad"
				m.Palettes[0].Gradients["case"] = []api.AvatarGradientStop{{Offset: 0, Color: "#ffffff"}}
				b, _ := json.Marshal(m)
				return b
			}(),
		},
		{
			name: "invalid_svg_path_grammar",
			raw: func() []byte {
				m := sampleFieldNotesManifest("1.0.0", false)
				m.PackID = "bad-path"
				m.Bodies[0].Shell = []api.AvatarPrimitive{{Kind: "path", D: "M0 0; alert(1)", Fill: "@case"}}
				b, _ := json.Marshal(m)
				return b
			}(),
		},
		{
			name: "hero_only_gesture_target",
			raw: func() []byte {
				m := sampleFieldNotesManifest("1.0.0", false)
				m.PackID = "bad-hero-gesture"
				m.Bodies[0].HeroLayers[0].Part = "gleam"
				m.Bodies[0].Gesture = &api.AvatarGestureBinding{Part: "gleam", Preset: "beacon-glow", Origin: "38px 38px"}
				b, _ := json.Marshal(m)
				return b
			}(),
		},
		{
			name: "oversized_payload",
			raw:  []byte(`{"format_version":1,"description":"` + strings.Repeat("a", MaxManifestBytes+10) + `"}`),
		},
		{
			name: "unknown_json_field",
			raw:  []byte(`{"format_version":1,"pack_id":"bad-extra","unknown_key":true}`),
		},
		{
			name: "reserved_builtin_pack_id",
			raw: func() []byte {
				m := sampleFieldNotesManifest("2.0.0", false)
				m.PackID = "pocket-bots"
				b, _ := json.Marshal(m)
				return b
			}(),
		},
		{
			name: "portrait_with_two_palettes",
			raw: func() []byte {
				m := sampleTemplatePortraitManifest()
				m.PackID = "bad-portrait-pals"
				m.Palettes = append(m.Palettes, api.AvatarPalette{
					ID: "extra", Label: "Extra", Light: "#ffffff", Enamel: "#cccccc", Shadow: "#666666", Rim: "#111111", Eyes: "#ffffff",
				})
				b, _ := json.Marshal(m)
				return b
			}(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := svc.StagePack(ctx, tc.raw, "admin-1")
			require.NoError(t, err)
			assert.False(t, res.Valid, "case %s should be rejected", tc.name)
			assert.Empty(t, res.StageID)
			assert.NotEmpty(t, res.Errors)
		})
	}

	// Conflicting content for an already-installed (pack_id, content_version) is rejected.
	conflictManifest := sampleFieldNotesManifest("1.0.0", false)
	conflictManifest.DisplayName = "Tampered Field Notes"
	conflictBytes, err := json.Marshal(conflictManifest)
	require.NoError(t, err)
	conflictRes, err := svc.StagePack(ctx, conflictBytes, "admin-1")
	require.NoError(t, err)
	assert.False(t, conflictRes.Valid)
	assert.True(t, conflictRes.Conflict)

	// Existing installed collection must remain intact and usable.
	require.NoError(t, svc.RefreshCatalog(ctx))
	assert.True(t, svc.Catalog().HasFamily("field-notes"))
	assert.True(t, svc.Catalog().HasComboVersion("field-notes", "1.0.0", "fern", "ochre"))
}

func TestService_TwoHubRoundTrip_FamilyAndTemplatePortrait(t *testing.T) {
	ctx := context.Background()
	hubA := newTestServiceWithDB(t)
	hubB := newTestServiceWithDB(t)

	// 1. Install custom family pack (field-notes) and template portrait on Hub A.
	famBytes, err := json.Marshal(sampleFieldNotesManifest("1.0.0", true))
	require.NoError(t, err)
	stageFamA, err := hubA.StagePack(ctx, famBytes, "admin-a")
	require.NoError(t, err)
	require.True(t, stageFamA.Valid)
	_, err = hubA.InstallStagedPack(ctx, stageFamA.StageID, "admin-a")
	require.NoError(t, err)

	portraitManifest := sampleTemplatePortraitManifest()
	portBytes, err := json.Marshal(portraitManifest)
	require.NoError(t, err)
	stagePortA, err := hubA.StagePack(ctx, portBytes, "admin-a")
	require.NoError(t, err)
	require.True(t, stagePortA.Valid)
	_, err = hubA.InstallStagedPack(ctx, stagePortA.StageID, "admin-a")
	require.NoError(t, err)

	// 2. Export both from Hub A.
	expFam, err := hubA.ExportPack(ctx, "field-notes", "1.0.0")
	require.NoError(t, err)
	expPort, err := hubA.ExportPack(ctx, "review-owl-portrait", "1.0.0")
	require.NoError(t, err)

	// 3. Stage → preview → install both onto Hub B.
	stageFamB, err := hubB.StagePack(ctx, expFam.CanonicalJSON, "admin-b")
	require.NoError(t, err)
	require.True(t, stageFamB.Valid)
	assert.Equal(t, expFam.ContentHash, stageFamB.ContentHash)
	instFamB, err := hubB.InstallStagedPack(ctx, stageFamB.StageID, "admin-b")
	require.NoError(t, err)
	assert.False(t, instFamB.Idempotent)

	stagePortB, err := hubB.StagePack(ctx, expPort.CanonicalJSON, "admin-b")
	require.NoError(t, err)
	require.True(t, stagePortB.Valid)
	assert.Equal(t, expPort.ContentHash, stagePortB.ContentHash)
	instPortB, err := hubB.InstallStagedPack(ctx, stagePortB.StageID, "admin-b")
	require.NoError(t, err)
	assert.False(t, instPortB.Idempotent)

	// Verify portrait pack is NOT included in Mix/Families, while family pack IS.
	assert.True(t, hubB.Catalog().HasFamily("field-notes"))
	assert.False(t, hubB.Catalog().HasFamily("review-owl-portrait"))

	// 4. Create agents on Hub B from both:
	//    - Two agents using the same bundled template portrait (must repeat cleanly!)
	//    - One agent using Hub automatic selection in field-notes
	projectID := uuid.NewString()
	agent1 := uuid.NewString()
	agent2 := uuid.NewString()
	agent3 := uuid.NewString()

	tplCfg := &api.TemplateAvatarConfig{Portrait: portraitManifest}
	av1, applied1, err := hubB.ApplyTemplateAvatar(ctx, projectID, agent1, "user-b", tplCfg)
	require.NoError(t, err)
	require.True(t, applied1)
	assert.Equal(t, "review-owl-portrait", av1.Family)
	assert.Equal(t, "owl", av1.Body)
	assert.Equal(t, "slate", av1.Palette)

	av2, applied2, err := hubB.ApplyTemplateAvatar(ctx, projectID, agent2, "user-b", tplCfg)
	require.NoError(t, err)
	require.True(t, applied2)
	assert.Equal(t, av1, av2, "deliberately fixed template portrait must repeat cleanly")

	now := time.Now().UTC()
	refs := []AgentRef{
		{ID: agent1, ProjectID: projectID, CreatedAt: now},
		{ID: agent2, ProjectID: projectID, CreatedAt: now.Add(time.Second)},
		{ID: agent3, ProjectID: projectID, CreatedAt: now.Add(2 * time.Second)},
	}

	// Enabled (field-notes): template agents keep portrait; agent3 gets field-notes.
	resOn, err := hubB.ResolveForAgents(ctx, "field-notes", refs)
	require.NoError(t, err)
	require.Equal(t, "review-owl-portrait", resOn[agent1].Family)
	require.Equal(t, "review-owl-portrait", resOn[agent2].Family)
	require.Equal(t, "field-notes", resOn[agent3].Family)

	// Off wins globally: suppresses all rendered avatars while retaining references.
	resOff, err := hubB.ResolveForAgents(ctx, config.AgentAvatarsOff, refs)
	require.NoError(t, err)
	assert.Nil(t, resOff)

	// Turning back on restores identical identities.
	resBackOn, err := hubB.ResolveForAgents(ctx, "field-notes", refs)
	require.NoError(t, err)
	assert.Equal(t, resOn[agent1], resBackOn[agent1])
	assert.Equal(t, resOn[agent2], resBackOn[agent2])
	assert.Equal(t, resOn[agent3], resBackOn[agent3])
}

func TestService_IdempotentDuplicateImportAndPinnedVersionPreservation(t *testing.T) {
	ctx := context.Background()
	svc := newTestServiceWithDB(t)

	// Install field-notes v1.0.0 (has moss-critter and fern).
	v1Bytes, err := json.Marshal(sampleFieldNotesManifest("1.0.0", true))
	require.NoError(t, err)
	st1, err := svc.StagePack(ctx, v1Bytes, "admin-1")
	require.NoError(t, err)
	require.True(t, st1.Valid)
	res1, err := svc.InstallStagedPack(ctx, st1.StageID, "admin-1")
	require.NoError(t, err)
	assert.False(t, res1.Idempotent)

	// Re-importing identical (field-notes, 1.0.0) succeeds idempotently.
	stDup, err := svc.StagePack(ctx, v1Bytes, "admin-1")
	require.NoError(t, err)
	require.True(t, stDup.Valid)
	assert.True(t, stDup.Duplicate)
	resDup, err := svc.InstallStagedPack(ctx, stDup.StageID, "admin-1")
	require.NoError(t, err)
	assert.True(t, resDup.Idempotent)

	// Pin an agent to v1.0.0 body "fern".
	projectID := uuid.NewString()
	pinnedAgent := uuid.NewString()
	_, err = svc.SetExplicit(ctx, projectID, pinnedAgent, ExplicitRequest{
		Family:  "field-notes",
		Version: "1.0.0",
		Body:    "fern",
		Palette: "ochre",
	})
	require.NoError(t, err)

	// Install field-notes v2.0.0 which omits "fern" (only moss-critter).
	v2Bytes, err := json.Marshal(sampleFieldNotesManifest("2.0.0", false))
	require.NoError(t, err)
	st2, err := svc.StagePack(ctx, v2Bytes, "admin-1")
	require.NoError(t, err)
	require.True(t, st2.Valid)
	_, err = svc.InstallStagedPack(ctx, st2.StageID, "admin-1")
	require.NoError(t, err)

	// Pinned agent still resolves v1.0.0 "fern" cleanly!
	resolvedPinned, err := svc.ResolveForAgent(ctx, "field-notes", AgentRef{
		ID:        pinnedAgent,
		ProjectID: projectID,
		CreatedAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	require.NotNil(t, resolvedPinned)
	assert.Equal(t, "1.0.0", resolvedPinned.Version)
	assert.Equal(t, "fern", resolvedPinned.Body)

	// New agent auto-assigned to field-notes receives latest v2.0.0!
	newAgent := uuid.NewString()
	resolvedNew, err := svc.ResolveForAgent(ctx, "field-notes", AgentRef{
		ID:        newAgent,
		ProjectID: projectID,
		CreatedAt: time.Now().UTC().Add(time.Second),
	})
	require.NoError(t, err)
	require.NotNil(t, resolvedNew)
	assert.Equal(t, "2.0.0", resolvedNew.Version)
	assert.Equal(t, "moss-critter", resolvedNew.Body)
}

func TestService_MissingOptionalTemplateReference_FallbackAndPreviewWarning(t *testing.T) {
	ctx := context.Background()
	svc := newTestServiceWithDB(t)

	missingCfg := &api.TemplateAvatarConfig{
		Family:  "uninstalled-pack",
		Version: "1.0.0",
		Body:    "ghost",
		Palette: "mist",
	}

	preview := svc.PreviewTemplateAvatar(ctx, missingCfg, config.AgentAvatarsPocketBots)
	require.NotNil(t, preview)
	assert.Equal(t, "pack_ref", preview.Mode)
	assert.Nil(t, preview.Resolved)
	require.NotEmpty(t, preview.Warnings)
	assert.Contains(t, preview.Warnings[0], "uninstalled-pack@1.0.0")

	// Agent create falls back cleanly (applied == false, err == nil).
	projectID := uuid.NewString()
	agentID := uuid.NewString()
	av, applied, err := svc.ApplyTemplateAvatar(ctx, projectID, agentID, "user-1", missingCfg)
	require.NoError(t, err)
	assert.False(t, applied)
	assert.Nil(t, av)

	// Subsequent Hub resolution assigns a normal Pocket Bot cleanly.
	fallback, err := svc.ResolveForAgent(ctx, config.AgentAvatarsPocketBots, AgentRef{
		ID:        agentID,
		ProjectID: projectID,
		CreatedAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	require.NotNil(t, fallback)
	assert.Equal(t, config.AgentAvatarsPocketBots, fallback.Family)
}

func TestService_BundledTemplatePortrait_InlineIsolationNoSquattingAndOffMode(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "inline-isolation.db")
	client, err := entc.OpenSQLite(dbPath, entc.PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, entc.AutoMigrate(ctx, client))

	packStore := entadapter.NewAvatarPackStore(client)
	svc := NewService(entadapter.NewAgentAvatarStore(client), nil)
	svc.SetPackStore(packStore)

	portrait := sampleTemplatePortraitManifest()
	portrait.PackID = "shared-slug"
	portrait.ContentVersion = "1.0.0"

	projectID := uuid.NewString()
	agent1 := uuid.NewString()
	agent2 := uuid.NewString()

	// 1. Applying a bundled portrait writes ZERO rows to avatar_packs.
	av1, applied1, err := svc.ApplyTemplateAvatar(ctx, projectID, agent1, "non-admin-user", &api.TemplateAvatarConfig{Portrait: portrait})
	require.NoError(t, err)
	require.True(t, applied1)
	require.NotNil(t, av1.Manifest)

	av2, applied2, err := svc.ApplyTemplateAvatar(ctx, projectID, agent2, "non-admin-user", &api.TemplateAvatarConfig{Portrait: portrait})
	require.NoError(t, err)
	require.True(t, applied2)
	require.NotNil(t, av2.Manifest)

	packs, err := packStore.ListAvatarPacks(ctx)
	require.NoError(t, err)
	assert.Empty(t, packs, "bundled template portraits must never write to global avatar_packs")
	_, inCatalog := svc.Catalog().GetPack("shared-slug", "1.0.0")
	assert.False(t, inCatalog, "bundled template portraits must not appear in global catalog")

	// Both agents resolve their inline portrait when avatars are enabled.
	now := time.Now().UTC()
	refs := []AgentRef{
		{ID: agent1, ProjectID: projectID, CreatedAt: now},
		{ID: agent2, ProjectID: projectID, CreatedAt: now.Add(time.Second)},
	}
	resOn, err := svc.ResolveForAgents(ctx, config.AgentAvatarsPocketBots, refs)
	require.NoError(t, err)
	require.NotNil(t, resOn[agent1])
	require.NotNil(t, resOn[agent1].Manifest)
	assert.Equal(t, "shared-slug", resOn[agent1].Family)
	assert.Equal(t, "owl", resOn[agent1].Body)
	require.NotNil(t, resOn[agent2])
	require.NotNil(t, resOn[agent2].Manifest)

	// 2. No squatting: an admin can install a legitimate pack with the same
	//    (pack_id, content_version) without a 409 conflict.
	adminPack := sampleFieldNotesManifest("1.0.0", false)
	adminPack.PackID = "shared-slug"
	adminBytes, err := json.Marshal(adminPack)
	require.NoError(t, err)
	staged, err := svc.StagePack(ctx, adminBytes, "admin-1")
	require.NoError(t, err)
	require.True(t, staged.Valid, "template portrait must not squat admin pack_id@version")
	assert.False(t, staged.Conflict)
	inst, err := svc.InstallStagedPack(ctx, staged.StageID, "admin-1")
	require.NoError(t, err)
	assert.False(t, inst.Idempotent)

	// Template-portrait agents keep their inline portrait, while new agents
	// use the admin-installed family pack.
	agent3 := uuid.NewString()
	resAfterAdmin, err := svc.ResolveForAgents(ctx, "shared-slug", append(refs, AgentRef{
		ID: agent3, ProjectID: projectID, CreatedAt: now.Add(2 * time.Second),
	}))
	require.NoError(t, err)
	assert.Equal(t, "owl", resAfterAdmin[agent1].Body)
	require.NotNil(t, resAfterAdmin[agent1].Manifest)
	assert.Equal(t, "moss-critter", resAfterAdmin[agent3].Body)
	assert.Nil(t, resAfterAdmin[agent3].Manifest)

	// 3. Off wins globally and leaves avatar_packs untouched.
	resOff, err := svc.ResolveForAgents(ctx, config.AgentAvatarsOff, refs)
	require.NoError(t, err)
	assert.Nil(t, resOff)
}
