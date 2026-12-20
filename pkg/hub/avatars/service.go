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
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const maxAssignRetries = 64

// AgentRef identifies an agent for batched avatar resolution and deterministic
// backfill ordering.
type AgentRef struct {
	ID        string
	ProjectID string
	CreatedAt time.Time
}

// ExplicitRequest carries an optional explicit avatar selection supplied on
// agent create or edit/update.
type ExplicitRequest struct {
	Family  string `json:"family"`
	Version string `json:"version,omitempty"`
	Body    string `json:"body"`
	Palette string `json:"palette"`
}

// Service owns stable, atomic project-wide agent avatar assignment, portable
// family pack staging/install/export, and template avatar resolution.
type Service struct {
	store     store.AgentAvatarStore
	packStore store.AvatarPackStore

	mu            sync.RWMutex
	catalog       *Catalog
	staticCatalog bool
	catalogLoaded bool
	staged        map[string]*stagedPack
}

// NewService constructs an avatar assignment Service. When catalog is nil,
// DefaultCatalog() (built-in Pocket Bots plus any installed packs from
// AvatarPackStore) is used. If st also implements store.AvatarPackStore, it is
// automatically wired for persistent pack management.
func NewService(st store.AgentAvatarStore, catalog *Catalog) *Service {
	var ps store.AvatarPackStore
	if p, ok := st.(store.AvatarPackStore); ok {
		ps = p
	}
	static := catalog != nil
	if catalog == nil {
		catalog = DefaultCatalog()
	}
	return &Service{
		store:         st,
		packStore:     ps,
		catalog:       catalog,
		staticCatalog: static,
		staged:        make(map[string]*stagedPack),
	}
}

// SetPackStore explicitly attaches an AvatarPackStore (useful when tests pass
// separate AgentAvatarStore and AvatarPackStore instances).
func (s *Service) SetPackStore(ps store.AvatarPackStore) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.packStore = ps
	s.catalogLoaded = false
	s.mu.Unlock()
}

// Catalog returns the service's current in-memory installed avatar catalog.
func (s *Service) Catalog() *Catalog {
	if s == nil {
		return DefaultCatalog()
	}
	s.mu.RLock()
	cat := s.catalog
	s.mu.RUnlock()
	if cat == nil {
		return DefaultCatalog()
	}
	return cat
}

// liveCatalog ensures installed DB packs have been loaded at least once before
// returning the active Catalog.
func (s *Service) liveCatalog(ctx context.Context) *Catalog {
	if s == nil {
		return DefaultCatalog()
	}
	s.mu.RLock()
	loaded := s.catalogLoaded || s.staticCatalog || s.packStore == nil
	cat := s.catalog
	s.mu.RUnlock()
	if loaded && cat != nil {
		return cat
	}
	if err := s.RefreshCatalog(ctx); err != nil {
		slog.WarnContext(ctx, "avatars: failed to load installed avatar packs; using current catalog", "error", err)
	}
	return s.Catalog()
}

// RefreshCatalog reloads all installed custom packs from AvatarPackStore and
// rebuilds the unified immutable Catalog (built-in Pocket Bots + installed packs).
func (s *Service) RefreshCatalog(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	ps := s.packStore
	static := s.staticCatalog
	s.mu.RUnlock()
	if static || ps == nil {
		return nil
	}

	rows, err := ps.ListAvatarPacks(ctx)
	if err != nil {
		return err
	}
	entries := make([]PackEntry, 0, 1+len(rows))
	entries = append(entries, BuiltinPocketBotsEntry())
	for _, row := range rows {
		m, canonical, hash, issues := ParseAndValidateManifest([]byte(row.ManifestJSON), ValidateManifestOptions{})
		if len(issues) > 0 || m == nil {
			slog.WarnContext(ctx, "avatars: skipping stored avatar pack with invalid manifest",
				"pack_id", row.PackID, "version", row.ContentVersion, "issues", len(issues))
			continue
		}
		entries = append(entries, PackEntryFromManifest(m, canonical, hash, false))
	}
	next := NewCatalogFromPacks(entries...)

	s.mu.Lock()
	s.catalog = next
	s.catalogLoaded = true
	s.mu.Unlock()
	return nil
}

// ValidateExplicit validates req against the installed catalog without writing
// to the store.
func (s *Service) ValidateExplicit(req ExplicitRequest) (*store.ResolvedAgentAvatar, error) {
	return s.liveCatalog(context.Background()).ValidateSelectionWithVersion(req.Family, req.Version, req.Body, req.Palette)
}

// SetExplicit validates and persists an explicit avatar assignment for agentID
// in projectID. Deliberately fixed portraits may repeat an already-used combo
// by claiming the next available slot_rank atomically.
func (s *Service) SetExplicit(ctx context.Context, projectID, agentID string, req ExplicitRequest) (*store.ResolvedAgentAvatar, error) {
	cat := s.liveCatalog(ctx)
	resolved, err := cat.ValidateSelectionWithVersion(req.Family, req.Version, req.Body, req.Palette)
	if err != nil {
		return nil, err
	}
	return s.persistFixedAssignment(ctx, projectID, agentID, resolved, store.AgentAvatarSourceExplicit, "")
}

func (s *Service) persistFixedAssignment(ctx context.Context, projectID, agentID string, resolved *store.ResolvedAgentAvatar, source, inlineManifest string) (*store.ResolvedAgentAvatar, error) {
	if s == nil || s.store == nil || projectID == "" || agentID == "" || resolved == nil {
		return resolved, nil
	}

	for attempt := 0; attempt < maxAssignRetries; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		// Idempotency check: if agent already holds this exact combo & source, no write needed.
		existingRows, err := s.store.ListAgentAvatarsByAgentIDs(ctx, []string{agentID})
		if err != nil {
			return nil, err
		}
		for _, row := range existingRows {
			if row.Family == resolved.Family &&
				row.Body == resolved.Body &&
				row.Palette == resolved.Palette &&
				row.Version == resolved.Version &&
				row.Source == source &&
				row.InlineManifest == inlineManifest {
				return resolved, nil
			}
		}

		projectRows, err := s.store.ListAgentAvatarsByProject(ctx, projectID, resolved.Family)
		if err != nil {
			return nil, err
		}
		usedSlots := make(map[int]bool)
		for _, row := range projectRows {
			if row.AgentID == agentID {
				continue
			}
			if row.Body == resolved.Body && row.Palette == resolved.Palette {
				usedSlots[row.SlotRank] = true
			}
		}
		slotRank := firstFreeSlot(usedSlots)

		record := &store.AgentAvatar{
			AgentID:        agentID,
			ProjectID:      projectID,
			Family:         resolved.Family,
			Version:        resolved.Version,
			Body:           resolved.Body,
			Palette:        resolved.Palette,
			Source:         source,
			SlotRank:       slotRank,
			InlineManifest: inlineManifest,
		}
		err = s.store.UpsertAgentAvatar(ctx, record)
		if err == nil {
			return resolved, nil
		}
		if errors.Is(err, store.ErrAlreadyExists) {
			continue
		}
		return nil, err
	}
	return nil, fmt.Errorf("avatar fixed assignment conflict after %d retries", maxAssignRetries)
}

// ResolveForAgent resolves (or atomically assigns) the active avatar for one
// agent under selection ("off" | "mix" | <familyID>). Returns nil when
// selection is "off" or when the referenced pack is missing/inaccessible.
func (s *Service) ResolveForAgent(ctx context.Context, selection string, ref AgentRef) (*store.ResolvedAgentAvatar, error) {
	m, err := s.ResolveForAgents(ctx, selection, []AgentRef{ref})
	if err != nil {
		return nil, err
	}
	return m[ref.ID], nil
}

// ResolveForAgents resolves (and backfills in deterministic (created_at, id)
// order) active avatars for a batch of agents under selection.
//
// When selection is "" or "off", it performs zero store queries and returns nil.
// When the selected or referenced pack is missing/inaccessible, it omits the
// resolved portrait for affected agents while preserving stored rows intact.
func (s *Service) ResolveForAgents(ctx context.Context, selection string, agents []AgentRef) (map[string]*store.ResolvedAgentAvatar, error) {
	if s == nil || s.store == nil || len(agents) == 0 {
		return nil, nil
	}
	if selection == "" || selection == config.AgentAvatarsOff {
		return nil, nil
	}
	cat := s.liveCatalog(ctx)
	if selection == config.AgentAvatarsMix {
		if len(cat.Families()) == 0 {
			return nil, nil
		}
	} else if !cat.HasFamily(selection) {
		// Selected family pack is missing or inaccessible: fall back cleanly
		// while preserving any stored references.
		return nil, nil
	}

	// Deduplicate agent refs by ID.
	seen := make(map[string]bool, len(agents))
	unique := make([]AgentRef, 0, len(agents))
	ids := make([]string, 0, len(agents))
	for _, a := range agents {
		if a.ID == "" || a.ProjectID == "" || seen[a.ID] {
			continue
		}
		seen[a.ID] = true
		unique = append(unique, a)
		ids = append(ids, a.ID)
	}
	if len(unique) == 0 {
		return nil, nil
	}

	stored, err := s.store.ListAgentAvatarsByAgentIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	byAgent := make(map[string][]*store.AgentAvatar, len(unique))
	for _, row := range stored {
		byAgent[row.AgentID] = append(byAgent[row.AgentID], row)
	}

	resolved := make(map[string]*store.ResolvedAgentAvatar, len(unique))
	var needAssign []AgentRef

	for _, ref := range unique {
		rows := byAgent[ref.ID]
		avatar, handled := resolveFromStored(cat, selection, rows)
		if handled {
			if avatar != nil {
				resolved[ref.ID] = avatar
			}
			continue
		}
		needAssign = append(needAssign, ref)
	}

	if len(needAssign) == 0 {
		return resolved, nil
	}

	// Deterministic backfill order: (CreatedAt ASC, ID ASC).
	sort.Slice(needAssign, func(i, j int) bool {
		if !needAssign[i].CreatedAt.Equal(needAssign[j].CreatedAt) {
			return needAssign[i].CreatedAt.Before(needAssign[j].CreatedAt)
		}
		return needAssign[i].ID < needAssign[j].ID
	})

	for _, ref := range needAssign {
		if ctx.Err() != nil {
			return resolved, ctx.Err()
		}
		av, err := s.assignAtomically(ctx, cat, selection, ref)
		if err != nil {
			return resolved, err
		}
		if av != nil {
			resolved[ref.ID] = av
		}
	}
	return resolved, nil
}

// resolveFromStored resolves an agent's active avatar from its stored rows
// without mutating the store. handled==true means either a valid portrait was
// resolved (avatar!=nil) or a stored reference points to a missing/inaccessible
// pack and must fall back to nil while preserving the stored row.
func resolveFromStored(cat *Catalog, selection string, rows []*store.AgentAvatar) (avatar *store.ResolvedAgentAvatar, handled bool) {
	if len(rows) == 0 {
		return nil, false
	}

	// Check for an active template-origin assignment (takes priority over the
	// Hub's default family when avatars are on, unless superseded by a newer
	// explicit user selection).
	var latestTemplate *store.AgentAvatar
	var latestExplicit *store.AgentAvatar
	for _, row := range rows {
		switch row.Source {
		case store.AgentAvatarSourceTemplate:
			if latestTemplate == nil || row.UpdatedAt.After(latestTemplate.UpdatedAt) {
				latestTemplate = row
			}
		case store.AgentAvatarSourceExplicit:
			if latestExplicit == nil || row.UpdatedAt.After(latestExplicit.UpdatedAt) {
				latestExplicit = row
			}
		}
	}

	if selection != config.AgentAvatarsMix {
		// In named-family mode:
		// 1. If the agent has a template assignment (and no newer explicit edit
		//    in the selected family), honor the template portrait if installed.
		if latestTemplate != nil {
			superseded := latestExplicit != nil && latestExplicit.Family == selection && latestExplicit.UpdatedAt.After(latestTemplate.UpdatedAt)
			if !superseded {
				if latestTemplate.InlineManifest != "" {
					if av := resolveInlinePortraitRow(latestTemplate); av != nil {
						return av, true
					}
				} else if cat.HasComboVersion(latestTemplate.Family, latestTemplate.Version, latestTemplate.Body, latestTemplate.Palette) {
					return rowToResolved(latestTemplate), true
				}
			}
		}
		// 2. Existing row in the selected family.
		for _, row := range rows {
			if row.Family == selection {
				if cat.HasComboVersion(row.Family, row.Version, row.Body, row.Palette) {
					return rowToResolved(row), true
				}
				// Stored reference in this family points to missing pack/version/body/palette:
				// fall back cleanly while preserving the stored row.
				return nil, true
			}
		}
		return nil, false
	}

	// Mix mode priority:
	// 1. Most recently updated explicit assignment (unless a newer template row exists).
	if latestExplicit != nil && (latestTemplate == nil || !latestTemplate.UpdatedAt.After(latestExplicit.UpdatedAt)) {
		if cat.HasComboVersion(latestExplicit.Family, latestExplicit.Version, latestExplicit.Body, latestExplicit.Palette) {
			return rowToResolved(latestExplicit), true
		}
		return nil, true
	}

	// 2. Template portrait assignment.
	if latestTemplate != nil {
		if latestTemplate.InlineManifest != "" {
			if av := resolveInlinePortraitRow(latestTemplate); av != nil {
				return av, true
			}
			return nil, true
		}
		if cat.HasComboVersion(latestTemplate.Family, latestTemplate.Version, latestTemplate.Body, latestTemplate.Palette) {
			return rowToResolved(latestTemplate), true
		}
		return nil, true
	}

	// 3. Earliest mix-origin assignment (restores prior mix choice when switching back).
	for _, row := range rows {
		if row.Source == store.AgentAvatarSourceMix {
			if cat.HasComboVersion(row.Family, row.Version, row.Body, row.Palette) {
				return rowToResolved(row), true
			}
			return nil, true
		}
	}

	// 4. Earliest compatible installed-family assignment (preserves compatible
	//    assignments when switching from a named family to mix).
	for _, row := range rows {
		if cat.HasComboVersion(row.Family, row.Version, row.Body, row.Palette) {
			return rowToResolved(row), true
		}
	}

	// 5. All stored rows reference missing/inaccessible packs: fall back to nil
	//    while preserving stored rows for restoration.
	return nil, true
}

type comboKey struct {
	family  string
	body    string
	palette string
}

type bodyKey struct {
	family string
	body   string
}

type candidate struct {
	family  Family
	body    string
	palette string
}

func (s *Service) assignAtomically(ctx context.Context, cat *Catalog, selection string, ref AgentRef) (*store.ResolvedAgentAvatar, error) {
	var families []Family
	var queryFamily string
	source := store.AgentAvatarSourceAuto
	if selection == config.AgentAvatarsMix {
		families = cat.Families()
		queryFamily = ""
		source = store.AgentAvatarSourceMix
	} else {
		fam, ok := cat.Family(selection)
		if !ok {
			return nil, nil
		}
		families = []Family{fam}
		queryFamily = fam.ID
	}
	if len(families) == 0 {
		return nil, nil
	}

	for attempt := 0; attempt < maxAssignRetries; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		projectRows, err := s.store.ListAgentAvatarsByProject(ctx, ref.ProjectID, queryFamily)
		if err != nil {
			return nil, err
		}

		// Re-check idempotency: another concurrent request may have assigned this agent.
		var agentRows []*store.AgentAvatar
		for _, row := range projectRows {
			if row.AgentID == ref.ID {
				agentRows = append(agentRows, row)
			}
		}
		if av, handled := resolveFromStored(cat, selection, agentRows); handled {
			return av, nil
		}

		picked, slotRank, ok := pickBestCandidate(families, projectRows, ref.ProjectID, ref.ID, attempt)
		if !ok {
			return nil, nil
		}

		record := &store.AgentAvatar{
			AgentID:   ref.ID,
			ProjectID: ref.ProjectID,
			Family:    picked.family.ID,
			Version:   picked.family.Version,
			Body:      picked.body,
			Palette:   picked.palette,
			Source:    source,
			SlotRank:  slotRank,
		}
		err = s.store.CreateAgentAvatar(ctx, record)
		if err == nil {
			return rowToResolved(record), nil
		}
		if errors.Is(err, store.ErrAlreadyExists) {
			// Either another request assigned this agent, or another agent
			// claimed this (project, family, body, palette, slot_rank).
			// Re-check this agent's rows first before retrying with a new candidate.
			existing, qErr := s.store.ListAgentAvatarsByAgentIDs(ctx, []string{ref.ID})
			if qErr == nil {
				if av, handled := resolveFromStored(cat, selection, existing); handled {
					return av, nil
				}
			}
			continue
		}
		return nil, err
	}
	return nil, fmt.Errorf("avatar assignment conflict after %d retries for agent %s", maxAssignRetries, ref.ID)
}

func pickBestCandidate(families []Family, projectRows []*store.AgentAvatar, projectID, agentID string, attempt int) (candidate, int, bool) {
	comboCounts := make(map[comboKey]int)
	bodyCounts := make(map[bodyKey]int)
	usedSlots := make(map[comboKey]map[int]bool)

	for _, row := range projectRows {
		ck := comboKey{family: row.Family, body: row.Body, palette: row.Palette}
		comboCounts[ck]++
		bodyCounts[bodyKey{family: row.Family, body: row.Body}]++
		slots := usedSlots[ck]
		if slots == nil {
			slots = make(map[int]bool)
			usedSlots[ck] = slots
		}
		slots[row.SlotRank] = true
	}

	minCombo := -1
	for _, fam := range families {
		for _, body := range fam.Bodies {
			for _, pal := range fam.Palettes {
				c := comboCounts[comboKey{family: fam.ID, body: body, palette: pal}]
				if minCombo < 0 || c < minCombo {
					minCombo = c
				}
			}
		}
	}
	if minCombo < 0 {
		return candidate{}, 0, false
	}

	// Among least-used combos, prefer the least-used silhouettes (body) so
	// distinct silhouettes are exhausted before any silhouette repeats.
	minBody := -1
	var best []candidate
	for _, fam := range families {
		for _, body := range fam.Bodies {
			bc := bodyCounts[bodyKey{family: fam.ID, body: body}]
			for _, pal := range fam.Palettes {
				if comboCounts[comboKey{family: fam.ID, body: body, palette: pal}] != minCombo {
					continue
				}
				if minBody < 0 || bc < minBody {
					minBody = bc
					best = best[:0]
					best = append(best, candidate{family: fam, body: body, palette: pal})
				} else if bc == minBody {
					best = append(best, candidate{family: fam, body: body, palette: pal})
				}
			}
		}
	}
	if len(best) == 0 {
		return candidate{}, 0, false
	}

	idx := deterministicIndex(projectID, agentID, attempt, len(best))
	chosen := best[idx]
	ck := comboKey{family: chosen.family.ID, body: chosen.body, palette: chosen.palette}
	return chosen, firstFreeSlot(usedSlots[ck]), true
}

func deterministicIndex(projectID, agentID string, attempt, n int) int {
	if n <= 1 {
		return 0
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%s:%d", projectID, agentID, attempt)))
	val := binary.BigEndian.Uint64(sum[:8])
	return int(val % uint64(n))
}

func firstFreeSlot(used map[int]bool) int {
	for i := 0; ; i++ {
		if !used[i] {
			return i
		}
	}
}

func rowToResolved(row *store.AgentAvatar) *store.ResolvedAgentAvatar {
	if row == nil {
		return nil
	}
	return &store.ResolvedAgentAvatar{
		Family:  row.Family,
		Version: row.Version,
		Body:    row.Body,
		Palette: row.Palette,
	}
}

func resolveInlinePortraitRow(row *store.AgentAvatar) *store.ResolvedAgentAvatar {
	if row == nil || row.InlineManifest == "" {
		return nil
	}
	m, _, _, issues := ParseAndValidateManifest([]byte(row.InlineManifest), ValidateManifestOptions{
		RequireKindPortrait: true,
	})
	if len(issues) > 0 || m == nil {
		return nil
	}
	return &store.ResolvedAgentAvatar{
		Family:   row.Family,
		Version:  row.Version,
		Body:     row.Body,
		Palette:  row.Palette,
		Manifest: m,
	}
}
