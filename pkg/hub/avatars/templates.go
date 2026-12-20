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

package avatars

import (
	"context"
	"fmt"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TemplateAvatarPreview describes how a template's declared avatar resolves
// against the Hub's installed catalog and current Appearance setting.
type TemplateAvatarPreview struct {
	Mode     string                     `json:"mode"`               // "portrait" | "pack_ref"
	Resolved *store.ResolvedAgentAvatar `json:"resolved,omitempty"` // non-nil when resolvable
	Manifest *api.AvatarPackManifest    `json:"manifest,omitempty"` // bundled portrait or resolved pack manifest
	Warnings []string                   `json:"warnings,omitempty"` // missing pack/version or validation issues
	HubOff   bool                       `json:"hubOff,omitempty"`   // true when Hub agent_avatars == "off"
}

// PreviewTemplateAvatar evaluates cfg against the Hub's installed avatar
// catalog without mutating storage. Missing optional references or invalid
// bundled portraits produce clear warnings rather than hard errors.
func (s *Service) PreviewTemplateAvatar(ctx context.Context, cfg *api.TemplateAvatarConfig, hubAvatarsSetting string) *TemplateAvatarPreview {
	if cfg == nil {
		return nil
	}
	hubOff := hubAvatarsSetting == "" || hubAvatarsSetting == config.AgentAvatarsOff

	if cfg.Portrait != nil {
		issues := ValidateManifest(cfg.Portrait, ValidateManifestOptions{
			RequireKindPortrait: true,
		})
		if len(issues) > 0 {
			warnings := make([]string, 0, len(issues))
			for _, iss := range issues {
				warnings = append(warnings, fmt.Sprintf("bundled portrait %s: %s", iss.Path, iss.Message))
			}
			return &TemplateAvatarPreview{
				Mode:     "portrait",
				Warnings: warnings,
				HubOff:   hubOff,
			}
		}
		body := cfg.Portrait.Bodies[0]
		paletteID := cfg.Portrait.Palettes[0].ID
		return &TemplateAvatarPreview{
			Mode: "portrait",
			Resolved: &store.ResolvedAgentAvatar{
				Family:  cfg.Portrait.PackID,
				Version: cfg.Portrait.ContentVersion,
				Body:    body.ID,
				Palette: paletteID,
			},
			Manifest: cfg.Portrait,
			HubOff:   hubOff,
		}
	}

	family := strings.TrimSpace(cfg.Family)
	version := strings.TrimSpace(cfg.Version)
	body := strings.TrimSpace(cfg.Body)
	palette := strings.TrimSpace(cfg.Palette)
	if family == "" {
		return nil
	}

	cat := s.liveCatalog(ctx)
	entry, ok := cat.GetPack(family, version)
	if !ok {
		refLabel := family
		if version != "" {
			refLabel = fmt.Sprintf("%s@%s", family, version)
		}
		return &TemplateAvatarPreview{
			Mode: "pack_ref",
			Warnings: []string{
				fmt.Sprintf("Referenced avatar pack %q is not installed; agents created from this template will fall back to Hub avatar selection.", refLabel),
			},
			HubOff: hubOff,
		}
	}

	// Default body/palette to the pack's first body / body default palette when omitted.
	if body == "" && len(entry.Bodies) > 0 {
		body = entry.Bodies[0]
	}
	if palette == "" {
		if entry.Manifest != nil {
			for _, b := range entry.Manifest.Bodies {
				if b.ID == body {
					palette = b.DefaultPalette
					break
				}
			}
		}
		if palette == "" && len(entry.Palettes) > 0 {
			palette = entry.Palettes[0]
		}
	}

	resolved, err := cat.ValidateSelectionWithVersion(entry.PackID, entry.ContentVersion, body, palette)
	if err != nil {
		return &TemplateAvatarPreview{
			Mode: "pack_ref",
			Warnings: []string{
				fmt.Sprintf("Referenced template avatar %q could not be resolved (%v); agents created from this template will fall back to Hub avatar selection.", family, err),
			},
			HubOff: hubOff,
		}
	}

	return &TemplateAvatarPreview{
		Mode:     "pack_ref",
		Resolved: resolved,
		Manifest: entry.Manifest,
		HubOff:   hubOff,
	}
}

// ApplyTemplateAvatar resolves a template's optional avatar at agent creation
// and persists it on agentID with source="template" (allowing deliberately
// fixed template portraits to repeat across agents via next-free slot_rank).
//
// Returns (resolved, applied, err):
//   - applied == true when the template avatar was resolved and persisted.
//   - applied == false, err == nil when the template reference is missing or
//     invalid so the caller falls back cleanly to Hub automatic assignment.
func (s *Service) ApplyTemplateAvatar(ctx context.Context, projectID, agentID, actorID string, cfg *api.TemplateAvatarConfig) (*store.ResolvedAgentAvatar, bool, error) {
	if s == nil || cfg == nil || projectID == "" || agentID == "" {
		return nil, false, nil
	}

	// Case 1: Bundled single portrait manifest.
	if cfg.Portrait != nil {
		issues := ValidateManifest(cfg.Portrait, ValidateManifestOptions{
			RequireKindPortrait: true,
		})
		if len(issues) > 0 {
			return nil, false, nil
		}
		canonical, hash, err := CanonicalizeManifest(cfg.Portrait)
		if err != nil {
			return nil, false, nil
		}
		if s.packStore != nil {
			if _, err := s.installValidatedManifest(ctx, cfg.Portrait, canonical, hash, actorID); err != nil {
				// Conflicting portrait version hash: do not fail agent creation,
				// fall back cleanly to Hub selection.
				return nil, false, nil
			}
		}
		resolved := &store.ResolvedAgentAvatar{
			Family:  cfg.Portrait.PackID,
			Version: cfg.Portrait.ContentVersion,
			Body:    cfg.Portrait.Bodies[0].ID,
			Palette: cfg.Portrait.Palettes[0].ID,
		}
		persisted, err := s.persistFixedAssignment(ctx, projectID, agentID, resolved, store.AgentAvatarSourceTemplate)
		if err != nil {
			return nil, false, err
		}
		return persisted, true, nil
	}

	// Case 2: Pinned installed pack entry.
	preview := s.PreviewTemplateAvatar(ctx, cfg, config.AgentAvatarsMix)
	if preview == nil || preview.Resolved == nil {
		return nil, false, nil
	}
	persisted, err := s.persistFixedAssignment(ctx, projectID, agentID, preview.Resolved, store.AgentAvatarSourceTemplate)
	if err != nil {
		return nil, false, err
	}
	return persisted, true, nil
}
