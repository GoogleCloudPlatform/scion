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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// welcomeLedgerSection is the hub_settings section that records the welcome
// project's one-time lifecycle (ptone/scion#7534). Like
// builtin_resources_seeded it has no opsettings definition, so it is never
// surfaced as an operational setting, and it is written by CAS.
const welcomeLedgerSection = "welcome_project"

// welcomeLedgerSchemaVersion is the schema_version written to the row.
const welcomeLedgerSchemaVersion = 1

// welcomeLedgerUpdatedBy is the updated_by value the welcome flow writes.
const welcomeLedgerUpdatedBy = "welcome"

// welcomeMaxTakeovers bounds welcomeLedgerDoc.Takeovers so the persisted
// welcome_project hub_settings JSON document cannot grow without limit. At
// welcomeClaimIdleExpiry (30m), 32 entries cover at least 16 hours of
// continuous back-to-back stale takeovers while keeping the JSON array under
// ~4 KiB. When more than welcomeMaxTakeovers takeovers occur, the oldest
// entries are dropped so the most recent entries (including the latest
// takeover) and the current claim holder (OwnerUserID) are always preserved.
const welcomeMaxTakeovers = 32

// Welcome project states.
const (
	welcomeStateClaimed            = "claimed"
	welcomeStatePreviewed          = "previewed"
	welcomeStateCreated            = "created"
	welcomeStatePendingCredentials = "pending_credentials"
	welcomeStatePendingBroker      = "pending_broker"
	welcomeStateStarted            = "started"
	welcomeStateSkipped            = "skipped"
	welcomeStateFailed             = "failed"
)

// welcomeSkillPin records one vendored skill: its canonical repository, the
// ref its URI named ("" for none) and the commit it resolved to.
type welcomeSkillPin struct {
	Repo string `json:"repo"`
	Ref  string `json:"ref"`
	SHA  string `json:"sha"`
}

// welcomeManifest is what the install pinned: the agent-team commit, every
// vendored skill's pin, the installed template names and the aggregate
// sha256 over every staged file (welcomeFilesDigest).
type welcomeManifest struct {
	AgentTeamRepo string            `json:"agent_team_repo"`
	AgentTeamSHA  string            `json:"agent_team_sha"`
	Skills        []welcomeSkillPin `json:"skills"`
	Templates     []string          `json:"templates"`
	FilesSHA256   string            `json:"files_sha256"`
	// SkippedEntries counts link, device and other special archive entries
	// outside the selected subtrees, which were skipped (never extracted).
	SkippedEntries int `json:"skipped_entries"`
}

// welcomeTakeover records one takeover of a stale welcome claim: who held the
// claim before, who took it over, and when the takeover occurred.
type welcomeTakeover struct {
	FromUserID string    `json:"from_user_id"`
	ToUserID   string    `json:"to_user_id"`
	At         time.Time `json:"at"`
}

// welcomeLedgerDoc is the JSON value stored in the hub_settings row.
type welcomeLedgerDoc struct {
	SchemaVersion int    `json:"schema_version"`
	State         string `json:"state"`
	Reason        string `json:"reason,omitempty"`
	OwnerUserID   string `json:"owner_user_id,omitempty"`
	ProjectID     string `json:"project_id,omitempty"`
	// ProjectSlug is the slug the project was actually created with (the
	// next free one when "welcome" is taken).
	ProjectSlug string            `json:"project_slug,omitempty"`
	AgentID     string            `json:"agent_id,omitempty"`
	Manifest    *welcomeManifest  `json:"manifest,omitempty"`
	Takeovers   []welcomeTakeover `json:"takeovers,omitempty"`
	UpdatedAt   time.Time         `json:"updated_at"`
}

// welcomeLedger is a loaded ledger row: its document and the revision the
// next CAS write must name (0 when no row exists).
type welcomeLedger struct {
	doc welcomeLedgerDoc
	rev int64
}

// exists reports whether a row was loaded.
func (l *welcomeLedger) exists() bool { return l != nil && l.rev > 0 }

// welcomeStateFinal reports whether state ends the flow for good: once the
// project exists, or the flow was skipped or failed, nothing is created
// again, whatever happens to the project afterwards.
func welcomeStateFinal(state string) bool {
	switch state {
	case welcomeStateCreated, welcomeStatePendingCredentials, welcomeStatePendingBroker,
		welcomeStateStarted, welcomeStateSkipped, welcomeStateFailed:
		return true
	}
	return false
}

// boundWelcomeTakeovers retains at most the most recent welcomeMaxTakeovers
// entries in chronological order so the persisted ledger document stays
// bounded while always preserving the latest takeover.
func boundWelcomeTakeovers(takeovers []welcomeTakeover) []welcomeTakeover {
	if len(takeovers) <= welcomeMaxTakeovers {
		return takeovers
	}
	return slices.Clone(takeovers[len(takeovers)-welcomeMaxTakeovers:])
}

// appendWelcomeTakeover returns a copy of existing with entry appended,
// bounded to the most recent welcomeMaxTakeovers entries.
func appendWelcomeTakeover(existing []welcomeTakeover, entry welcomeTakeover) []welcomeTakeover {
	return boundWelcomeTakeovers(append(slices.Clone(existing), entry))
}

// welcomeClaimStale reports whether doc holds a non-final welcome claim that
// has been idle for at least welcomeClaimIdleExpiry as of now. A zero now or
// zero UpdatedAt fails closed (returns false).
func welcomeClaimStale(doc welcomeLedgerDoc, now time.Time) bool {
	if now.IsZero() || doc.UpdatedAt.IsZero() {
		return false
	}
	if doc.State != welcomeStateClaimed && doc.State != welcomeStatePreviewed {
		return false
	}
	return !now.Before(doc.UpdatedAt.Add(welcomeClaimIdleExpiry))
}

// errWelcomeLedgerConflict reports that another writer changed the ledger
// between our read and our CAS write.
var errWelcomeLedgerConflict = errors.New("the welcome project ledger changed concurrently")

// loadWelcomeLedger reads the ledger row. A missing row yields an empty
// ledger with rev 0.
func (s *Server) loadWelcomeLedger(ctx context.Context) (*welcomeLedger, error) {
	row, err := s.store.GetHubSetting(ctx, welcomeLedgerSection)
	if errors.Is(err, store.ErrNotFound) {
		return &welcomeLedger{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", welcomeLedgerSection, err)
	}
	l := &welcomeLedger{rev: row.Revision}
	if len(row.Value) > 0 {
		if err := json.Unmarshal(row.Value, &l.doc); err != nil {
			return nil, fmt.Errorf("decode %s: %w", welcomeLedgerSection, err)
		}
	}
	return l, nil
}

// saveWelcomeLedger writes doc over l by CAS: create-only when l has no row,
// otherwise only if the row is still at l's revision. A lost race returns
// errWelcomeLedgerConflict and writes nothing; the caller reloads and
// re-decides (a state change is never blindly re-applied). On success l
// holds the written document and its new revision.
func (s *Server) saveWelcomeLedger(ctx context.Context, l *welcomeLedger, doc welcomeLedgerDoc) error {
	now, err := s.welcomeClock(ctx)
	if err != nil {
		return fmt.Errorf("clock %s: %w", welcomeLedgerSection, err)
	}
	return s.saveWelcomeLedgerAt(ctx, l, doc, now)
}

func (s *Server) saveWelcomeLedgerAt(ctx context.Context, l *welcomeLedger, doc welcomeLedgerDoc, now time.Time) error {
	if l == nil {
		l = &welcomeLedger{}
	}
	doc.SchemaVersion = welcomeLedgerSchemaVersion
	doc.UpdatedAt = now.UTC()
	if len(doc.Takeovers) == 0 && len(l.doc.Takeovers) > 0 {
		doc.Takeovers = slices.Clone(l.doc.Takeovers)
	}
	doc.Takeovers = boundWelcomeTakeovers(doc.Takeovers)
	value, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("encode %s: %w", welcomeLedgerSection, err)
	}
	row, err := s.store.UpsertHubSetting(ctx, welcomeLedgerSection, value, welcomeLedgerUpdatedBy, l.rev, "seeded")
	if errors.Is(err, store.ErrRevisionConflict) {
		return errWelcomeLedgerConflict
	}
	if err != nil {
		return fmt.Errorf("save %s: %w", welcomeLedgerSection, err)
	}
	l.doc = doc
	l.rev = row.Revision
	return nil
}

// transitionWelcomeLedger moves l from one of the states in from ("" meaning
// no row) to doc's state using l's observed revision for CAS. It does not
// reload l, so a concurrent change since the caller's load (such as a fresh
// preview, skip or takeover) fails with errWelcomeLedgerConflict on the
// locked row in UpsertHubSetting.
func (s *Server) transitionWelcomeLedger(ctx context.Context, l *welcomeLedger, doc welcomeLedgerDoc, from ...string) (*welcomeLedger, error) {
	if l == nil {
		l = &welcomeLedger{}
	}
	current := ""
	if l.exists() {
		current = l.doc.State
	}
	allowed := false
	for _, f := range from {
		if f == current {
			allowed = true
			break
		}
	}
	if !allowed {
		return l, errWelcomeLedgerConflict
	}
	if err := s.saveWelcomeLedger(ctx, l, doc); err != nil {
		return l, err
	}
	return l, nil
}
