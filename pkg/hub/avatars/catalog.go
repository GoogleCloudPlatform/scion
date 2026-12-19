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

// Package avatars implements Hub-side agent avatar catalog metadata and stable,
// atomic project-wide avatar assignment.
package avatars

import (
	"fmt"
	"strings"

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

// Catalog holds the Hub's installed avatar families.
type Catalog struct {
	families   []Family
	byID       map[string]Family
	bodySet    map[string]map[string]bool
	paletteSet map[string]map[string]bool
}

// NewCatalog builds an immutable Catalog from the provided families.
func NewCatalog(families ...Family) *Catalog {
	c := &Catalog{
		families:   make([]Family, 0, len(families)),
		byID:       make(map[string]Family, len(families)),
		bodySet:    make(map[string]map[string]bool, len(families)),
		paletteSet: make(map[string]map[string]bool, len(families)),
	}
	for _, f := range families {
		if f.ID == "" || len(f.Bodies) == 0 || len(f.Palettes) == 0 {
			continue
		}
		if _, dup := c.byID[f.ID]; dup {
			continue
		}
		cp := Family{
			ID:       f.ID,
			Version:  f.Version,
			Name:     f.Name,
			Bodies:   append([]string(nil), f.Bodies...),
			Palettes: append([]string(nil), f.Palettes...),
		}
		if cp.Version == "" {
			cp.Version = "1"
		}
		c.families = append(c.families, cp)
		c.byID[cp.ID] = cp

		bs := make(map[string]bool, len(cp.Bodies))
		for _, b := range cp.Bodies {
			bs[b] = true
		}
		c.bodySet[cp.ID] = bs

		ps := make(map[string]bool, len(cp.Palettes))
		for _, p := range cp.Palettes {
			ps[p] = true
		}
		c.paletteSet[cp.ID] = ps
	}
	return c
}

// DefaultCatalog returns the built-in avatar catalog containing Pocket Bots.
func DefaultCatalog() *Catalog {
	return NewCatalog(Family{
		ID:       PocketBotsFamilyID,
		Version:  PocketBotsVersion,
		Name:     "Pocket Bots",
		Bodies:   PocketBotBodies,
		Palettes: PocketBotPalettes,
	})
}

// Families returns a copy of all installed families in deterministic order.
func (c *Catalog) Families() []Family {
	if c == nil || len(c.families) == 0 {
		return nil
	}
	out := make([]Family, len(c.families))
	copy(out, c.families)
	return out
}

// Family returns the installed family with the given ID, if present.
func (c *Catalog) Family(id string) (Family, bool) {
	if c == nil {
		return Family{}, false
	}
	f, ok := c.byID[id]
	return f, ok
}

// HasFamily reports whether id is an installed family in the catalog.
func (c *Catalog) HasFamily(id string) bool {
	if c == nil {
		return false
	}
	_, ok := c.byID[id]
	return ok
}

// HasCombo reports whether (family, body, palette) exists in the installed catalog.
func (c *Catalog) HasCombo(family, body, palette string) bool {
	if c == nil {
		return false
	}
	return c.bodySet[family][body] && c.paletteSet[family][palette]
}

// ValidateSelection validates an explicit (family, body, palette) request
// against the installed catalog and returns the canonical ResolvedAgentAvatar.
func (c *Catalog) ValidateSelection(family, body, palette string) (*store.ResolvedAgentAvatar, error) {
	family = strings.TrimSpace(family)
	body = strings.TrimSpace(body)
	palette = strings.TrimSpace(palette)

	if family == "" {
		return nil, &ValidationError{Field: "family", Message: "family is required"}
	}
	fam, ok := c.Family(family)
	if !ok {
		return nil, &ValidationError{
			Field:   "family",
			Message: fmt.Sprintf("unknown or uninstalled avatar family %q", family),
		}
	}
	if body == "" {
		return nil, &ValidationError{Field: "body", Message: "body is required"}
	}
	if !c.bodySet[fam.ID][body] {
		return nil, &ValidationError{
			Field:   "body",
			Message: fmt.Sprintf("unknown body %q for family %q", body, fam.ID),
		}
	}
	if palette == "" {
		return nil, &ValidationError{Field: "palette", Message: "palette is required"}
	}
	if !c.paletteSet[fam.ID][palette] {
		return nil, &ValidationError{
			Field:   "palette",
			Message: fmt.Sprintf("unknown palette %q for family %q", palette, fam.ID),
		}
	}
	return &store.ResolvedAgentAvatar{
		Family:  fam.ID,
		Version: fam.Version,
		Body:    body,
		Palette: palette,
	}, nil
}
