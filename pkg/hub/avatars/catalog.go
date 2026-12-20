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

// Package avatars implements Hub-side agent avatar catalog metadata, portable
// declarative family pack management, template avatar resolution, and stable
// atomic project-wide avatar assignment.
package avatars

import (
	"fmt"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// PocketBotsFamilyID is the built-in Pocket Bots avatar family identifier.
	PocketBotsFamilyID = config.AgentAvatarsPocketBots
	// PocketBotsVersion is the built-in Pocket Bots content version.
	PocketBotsVersion = "1"
)

// PocketBotBodies enumerates the 20 built-in Pocket Bots silhouettes aligned with
// the Phase 1 web renderer contract.
var PocketBotBodies = []string{
	"pip",
	"mox",
	"dot",
	"bit",
	"rover",
	"bell",
	"fin",
	"relay",
	"skiff",
	"bolt",
	"otto",
	"tug",
	"luma",
	"scout",
	"atlas",
	"rotor",
	"comet",
	"echo",
	"blink",
	"crab",
}

// PocketBotPalettes enumerates the 5 built-in Pocket Bots palettes aligned with
// the Phase 1 web renderer contract.
var PocketBotPalettes = []string{
	"jade",
	"copper",
	"sky",
	"iris",
	"honey",
}

// Family describes an installed avatar family's metadata and valid identifiers.
type Family struct {
	ID       string
	Version  string
	Name     string
	Bodies   []string
	Palettes []string
}

// PackEntry describes one installed version of an avatar pack (built-in family,
// imported family, or template-bundled portrait) in the unified catalog.
type PackEntry struct {
	PackID         string                  `json:"packId"`
	ContentVersion string                  `json:"contentVersion"`
	FormatVersion  int                     `json:"formatVersion"`
	Kind           string                  `json:"kind"`
	DisplayName    string                  `json:"displayName"`
	Description    string                  `json:"description,omitempty"`
	Author         string                  `json:"author,omitempty"`
	License        string                  `json:"license,omitempty"`
	ContentHash    string                  `json:"contentHash"`
	Builtin        bool                    `json:"builtin"`
	Bodies         []string                `json:"bodies"`
	Palettes       []string                `json:"palettes"`
	Manifest       *api.AvatarPackManifest `json:"manifest,omitempty"`
	CanonicalJSON  []byte                  `json:"-"`
}

// ValidationError is returned when an explicit avatar request names an unknown
// or invalid family, body, or palette.
type ValidationError struct {
	Field   string
	Message string
}

func (e *ValidationError) Error() string {
	if e.Field == "" {
		return e.Message
	}
	return fmt.Sprintf("avatar.%s: %s", e.Field, e.Message)
}

type packVersionKey struct {
	packID  string
	version string
}

// Catalog holds the Hub's installed avatar packs (built-in and imported,
// including multiple preserved content versions per pack_id).
type Catalog struct {
	families       []Family
	byID           map[string]Family
	bodySet        map[string]map[string]bool
	paletteSet     map[string]map[string]bool
	packs          []PackEntry
	byPackVersion  map[packVersionKey]PackEntry
	latestByPackID map[string]PackEntry
	versionBodies  map[packVersionKey]map[string]bool
	versionPals    map[packVersionKey]map[string]bool
}

// NewCatalog builds an immutable Catalog from the provided families (used by
// tests and static catalog fixtures).
func NewCatalog(families ...Family) *Catalog {
	entries := make([]PackEntry, 0, len(families))
	for _, f := range families {
		if f.ID == "" || len(f.Bodies) == 0 || len(f.Palettes) == 0 {
			continue
		}
		ver := f.Version
		if ver == "" {
			ver = "1"
		}
		entries = append(entries, PackEntry{
			PackID:         f.ID,
			ContentVersion: ver,
			FormatVersion:  api.AvatarPackFormatVersion,
			Kind:           api.AvatarPackKindFamily,
			DisplayName:    f.Name,
			Builtin:        f.ID == PocketBotsFamilyID,
			Bodies:         append([]string(nil), f.Bodies...),
			Palettes:       append([]string(nil), f.Palettes...),
		})
	}
	return NewCatalogFromPacks(entries...)
}

// NewCatalogFromPacks builds an immutable Catalog from versioned PackEntry records.
func NewCatalogFromPacks(entries ...PackEntry) *Catalog {
	c := &Catalog{
		byID:           make(map[string]Family),
		bodySet:        make(map[string]map[string]bool),
		paletteSet:     make(map[string]map[string]bool),
		byPackVersion:  make(map[packVersionKey]PackEntry, len(entries)),
		latestByPackID: make(map[string]PackEntry),
		versionBodies:  make(map[packVersionKey]map[string]bool, len(entries)),
		versionPals:    make(map[packVersionKey]map[string]bool, len(entries)),
	}

	for _, e := range entries {
		if e.PackID == "" || len(e.Bodies) == 0 || len(e.Palettes) == 0 {
			continue
		}
		cp := e
		if cp.ContentVersion == "" {
			cp.ContentVersion = "1"
		}
		if cp.Kind == "" {
			cp.Kind = api.AvatarPackKindFamily
		}
		if cp.FormatVersion == 0 {
			cp.FormatVersion = api.AvatarPackFormatVersion
		}
		cp.Bodies = append([]string(nil), e.Bodies...)
		cp.Palettes = append([]string(nil), e.Palettes...)
		if len(e.CanonicalJSON) > 0 {
			cp.CanonicalJSON = append([]byte(nil), e.CanonicalJSON...)
		}

		vk := packVersionKey{packID: cp.PackID, version: cp.ContentVersion}
		if _, dup := c.byPackVersion[vk]; dup {
			continue
		}
		c.byPackVersion[vk] = cp
		c.packs = append(c.packs, cp)

		bs := make(map[string]bool, len(cp.Bodies))
		for _, b := range cp.Bodies {
			bs[b] = true
		}
		c.versionBodies[vk] = bs

		ps := make(map[string]bool, len(cp.Palettes))
		for _, p := range cp.Palettes {
			ps[p] = true
		}
		c.versionPals[vk] = ps

		prev, exists := c.latestByPackID[cp.PackID]
		if !exists || CompareContentVersions(cp.ContentVersion, prev.ContentVersion) > 0 {
			c.latestByPackID[cp.PackID] = cp
		}
	}

	// Deterministic pack ordering: built-in pocket-bots first, then by (packID, contentVersion).
	sort.Slice(c.packs, func(i, j int) bool {
		if c.packs[i].Builtin != c.packs[j].Builtin {
			return c.packs[i].Builtin
		}
		if c.packs[i].PackID != c.packs[j].PackID {
			return c.packs[i].PackID < c.packs[j].PackID
		}
		return CompareContentVersions(c.packs[i].ContentVersion, c.packs[j].ContentVersion) < 0
	})

	// Build family index from the latest installed version of each kind=="family" pack.
	familyIDs := make([]string, 0, len(c.latestByPackID))
	for id, latest := range c.latestByPackID {
		if latest.Kind == api.AvatarPackKindFamily {
			familyIDs = append(familyIDs, id)
		}
	}
	sort.Slice(familyIDs, func(i, j int) bool {
		if familyIDs[i] == PocketBotsFamilyID {
			return true
		}
		if familyIDs[j] == PocketBotsFamilyID {
			return false
		}
		return familyIDs[i] < familyIDs[j]
	})

	c.families = make([]Family, 0, len(familyIDs))
	for _, id := range familyIDs {
		latest := c.latestByPackID[id]
		fam := Family{
			ID:       latest.PackID,
			Version:  latest.ContentVersion,
			Name:     latest.DisplayName,
			Bodies:   append([]string(nil), latest.Bodies...),
			Palettes: append([]string(nil), latest.Palettes...),
		}
		c.families = append(c.families, fam)
		c.byID[id] = fam
		vk := packVersionKey{packID: latest.PackID, version: latest.ContentVersion}
		c.bodySet[id] = c.versionBodies[vk]
		c.paletteSet[id] = c.versionPals[vk]
	}

	return c
}

// BuiltinPocketBotsEntry returns the PackEntry for the embedded built-in Pocket Bots pack.
func BuiltinPocketBotsEntry() PackEntry {
	m := BuiltinPocketBotsManifest()
	canonical, hash := BuiltinPocketBotsCanonicalJSON()
	bodies := make([]string, len(m.Bodies))
	for i, b := range m.Bodies {
		bodies[i] = b.ID
	}
	palettes := make([]string, len(m.Palettes))
	for i, p := range m.Palettes {
		palettes[i] = p.ID
	}
	return PackEntry{
		PackID:         m.PackID,
		ContentVersion: m.ContentVersion,
		FormatVersion:  m.FormatVersion,
		Kind:           api.AvatarPackKindFamily,
		DisplayName:    m.DisplayName,
		Description:    m.Description,
		Author:         m.Author,
		License:        m.License,
		ContentHash:    hash,
		Builtin:        true,
		Bodies:         bodies,
		Palettes:       palettes,
		Manifest:       m,
		CanonicalJSON:  canonical,
	}
}

// PackEntryFromManifest builds a PackEntry from a validated manifest.
func PackEntryFromManifest(m *api.AvatarPackManifest, canonical []byte, hash string, builtin bool) PackEntry {
	bodies := make([]string, len(m.Bodies))
	for i, b := range m.Bodies {
		bodies[i] = b.ID
	}
	palettes := make([]string, len(m.Palettes))
	for i, p := range m.Palettes {
		palettes[i] = p.ID
	}
	kind := m.Kind
	if kind == "" {
		kind = api.AvatarPackKindFamily
	}
	return PackEntry{
		PackID:         m.PackID,
		ContentVersion: m.ContentVersion,
		FormatVersion:  m.FormatVersion,
		Kind:           kind,
		DisplayName:    m.DisplayName,
		Description:    m.Description,
		Author:         m.Author,
		License:        m.License,
		ContentHash:    hash,
		Builtin:        builtin,
		Bodies:         bodies,
		Palettes:       palettes,
		Manifest:       m,
		CanonicalJSON:  canonical,
	}
}

// DefaultCatalog returns the built-in avatar catalog containing Pocket Bots.
func DefaultCatalog() *Catalog {
	return NewCatalogFromPacks(BuiltinPocketBotsEntry())
}

// Families returns a copy of all installed family-kind packs (latest version
// per pack_id) in deterministic order. Portrait packs are excluded from Mix
// and family auto-assignment.
func (c *Catalog) Families() []Family {
	if c == nil || len(c.families) == 0 {
		return nil
	}
	out := make([]Family, len(c.families))
	copy(out, c.families)
	return out
}

// AllPacks returns a copy of all installed pack versions (built-in and custom,
// both family and portrait kinds) in deterministic order.
func (c *Catalog) AllPacks() []PackEntry {
	if c == nil || len(c.packs) == 0 {
		return nil
	}
	out := make([]PackEntry, len(c.packs))
	copy(out, c.packs)
	return out
}

// GetPack returns the installed pack for (packID, version). When version is
// empty, returns the latest installed version of packID.
func (c *Catalog) GetPack(packID, version string) (PackEntry, bool) {
	if c == nil || packID == "" {
		return PackEntry{}, false
	}
	if version == "" {
		e, ok := c.latestByPackID[packID]
		return e, ok
	}
	e, ok := c.byPackVersion[packVersionKey{packID: packID, version: version}]
	return e, ok
}

// Family returns the latest installed family-kind pack with the given ID.
func (c *Catalog) Family(id string) (Family, bool) {
	if c == nil {
		return Family{}, false
	}
	f, ok := c.byID[id]
	return f, ok
}

// HasFamily reports whether id is an installed family-kind pack in the catalog.
func (c *Catalog) HasFamily(id string) bool {
	if c == nil {
		return false
	}
	_, ok := c.byID[id]
	return ok
}

// HasCombo reports whether (family, body, palette) exists in the latest
// installed version of family.
func (c *Catalog) HasCombo(family, body, palette string) bool {
	if c == nil {
		return false
	}
	return c.bodySet[family][body] && c.paletteSet[family][palette]
}

// HasComboVersion reports whether (packID, version, body, palette) exists in
// the installed catalog (including pinned older versions and portrait packs).
// When version is empty, checks the latest installed version of packID.
func (c *Catalog) HasComboVersion(packID, version, body, palette string) bool {
	if c == nil || packID == "" {
		return false
	}
	if version == "" {
		latest, ok := c.latestByPackID[packID]
		if !ok {
			return false
		}
		version = latest.ContentVersion
	}
	vk := packVersionKey{packID: packID, version: version}
	return c.versionBodies[vk][body] && c.versionPals[vk][palette]
}

// ValidateSelection validates an explicit (family, body, palette) request
// against the installed catalog and returns the canonical ResolvedAgentAvatar.
func (c *Catalog) ValidateSelection(family, body, palette string) (*store.ResolvedAgentAvatar, error) {
	return c.ValidateSelectionWithVersion(family, "", body, palette)
}

// ValidateSelectionWithVersion validates an explicit (family, optional version,
// body, palette) request against the installed catalog.
func (c *Catalog) ValidateSelectionWithVersion(family, version, body, palette string) (*store.ResolvedAgentAvatar, error) {
	family = strings.TrimSpace(family)
	version = strings.TrimSpace(version)
	body = strings.TrimSpace(body)
	palette = strings.TrimSpace(palette)

	if family == "" {
		return nil, &ValidationError{Field: "family", Message: "family is required"}
	}
	entry, ok := c.GetPack(family, version)
	if !ok {
		if version != "" {
			return nil, &ValidationError{
				Field:   "version",
				Message: fmt.Sprintf("unknown or uninstalled avatar pack %q version %q", family, version),
			}
		}
		return nil, &ValidationError{
			Field:   "family",
			Message: fmt.Sprintf("unknown or uninstalled avatar family %q", family),
		}
	}
	vk := packVersionKey{packID: entry.PackID, version: entry.ContentVersion}
	if body == "" {
		return nil, &ValidationError{Field: "body", Message: "body is required"}
	}
	if !c.versionBodies[vk][body] {
		return nil, &ValidationError{
			Field:   "body",
			Message: fmt.Sprintf("unknown body %q for family %q (version %s)", body, entry.PackID, entry.ContentVersion),
		}
	}
	if palette == "" {
		return nil, &ValidationError{Field: "palette", Message: "palette is required"}
	}
	if !c.versionPals[vk][palette] {
		return nil, &ValidationError{
			Field:   "palette",
			Message: fmt.Sprintf("unknown palette %q for family %q (version %s)", palette, entry.PackID, entry.ContentVersion),
		}
	}
	return &store.ResolvedAgentAvatar{
		Family:  entry.PackID,
		Version: entry.ContentVersion,
		Body:    body,
		Palette: palette,
	}, nil
}
