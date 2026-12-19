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

package entadapter

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/execrunoutput"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/predicate"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/schedule"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/scheduledevent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/scheduledexecpollcursor"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/scheduledexecrun"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// ScheduleStore implements store.ScheduleStore and store.ScheduledEventStore
// using the Ent ORM. A single type serves both sub-interfaces, mirroring the
// SQLite backend where schedules and scheduled events share one store.
type ScheduleStore struct {
	client *ent.Client
	inTx   bool
}

// NewScheduleStore creates a new Ent-backed ScheduleStore.
func NewScheduleStore(client *ent.Client) *ScheduleStore {
	return &ScheduleStore{client: client}
}

// defaultListLimit / maxListLimit mirror the pagination bounds used by the
// SQLite backend so the two backends paginate identically.
const (
	defaultListLimit = 50
	maxListLimit     = 200
)

func clampLimit(limit int) int {
	if limit <= 0 {
		return defaultListLimit
	}
	if limit > maxListLimit {
		return maxListLimit
	}
	return limit
}

// ============================================================================
// Schedule <-> store conversion
// ============================================================================

func entScheduleToStore(e *ent.Schedule) *store.Schedule {
	sc := &store.Schedule{
		ID:                        e.ID.String(),
		ProjectID:                 e.ProjectID.String(),
		Name:                      e.Name,
		CronExpr:                  e.CronExpr,
		TimeZone:                  e.TimeZone,
		EventType:                 e.EventType,
		Payload:                   e.Payload,
		Status:                    e.Status,
		StatusReason:              e.StatusReason,
		NextRunAt:                 e.NextRunAt,
		LastRunAt:                 e.LastRunAt,
		LastRunStatus:             e.LastRunStatus,
		LastRunError:              e.LastRunError,
		RunCount:                  e.RunCount,
		ErrorCount:                e.ErrorCount,
		LastWakeFailureNotifiedAt: e.LastWakeFailureNotifiedAt,
		CreatedAt:                 e.Created,
		CreatedBy:                 e.CreatedBy,
		UpdatedAt:                 e.Updated,
		Fixture:                   fixtureProvenanceFromColumns(e.FixtureRootID, e.FixtureIssuerID),
	}
	sc.InitiatorAttribution = initiatorAttributionFromColumns(
		e.InitiatorPrincipalKind, e.InitiatorPrincipalID,
		e.InitiatorCredentialKind, e.InitiatorCredentialID, e.InitiatorCredentialSnapshot,
		e.AttributionVersion, e.AuthorizationRevision,
	)
	sc.AuthorityCeiling = authorityCeilingFromColumns(
		e.AuthorityCeilingKind, e.AuthorityCeilingVersion, e.AuthorityCeilingPermissionIds,
		e.AuthorityCeilingBoundaryKind, e.AuthorityCeilingBoundaryProjectID, e.AuthorityCeilingSourceExpiresAt,
	)
	return sc
}

// authorityCeilingFromColumns collapses the authority_ceiling_* columns
// (identical on Schedule and ScheduledEvent, via one ent mixin) into a
// store.EffectCeiling. Only a bounded ceiling carries permission IDs: a
// stored list on any other kind is ignored, and a bounded ceiling with a
// NULL or malformed list reads back as an empty list, which allows nothing.
// A row written before these columns existed reads back as unrecorded.
func authorityCeilingFromColumns(
	kind string, version int32, permissionIDs *string,
	boundaryKind, boundaryProjectID string, sourceExpiresAt *time.Time,
) store.EffectCeiling {
	c := store.EffectCeiling{
		Kind:              store.EffectCeilingKind(kind),
		Version:           permissions.CeilingVersion(version),
		BoundaryKind:      boundaryKind,
		BoundaryProjectID: boundaryProjectID,
		SourceExpiresAt:   sourceExpiresAt,
	}
	if c.Kind == store.EffectCeilingBounded {
		ids := unmarshalCeilingPermissionIDs(permissionIDs)
		if ids == nil {
			ids = []string{}
		}
		c.PermissionIDs = ids
	}
	return c
}

// authorityCeilingPermissionIDsColumn returns the authority_ceiling_permission_ids
// value for c: a JSON array (possibly empty) for a bounded ceiling, and nil
// (SQL NULL) for every other kind.
func authorityCeilingPermissionIDsColumn(c store.EffectCeiling) *string {
	if c.Kind != store.EffectCeilingBounded {
		return nil
	}
	ids := c.PermissionIDs
	if ids == nil {
		ids = []string{}
	}
	return marshalCeilingPermissionIDs(ids)
}

// initiatorAttributionFromColumns collapses E.2b's nullable attribution
// columns (identical on Schedule and ScheduledEvent, via one ent mixin) into
// a store.InitiatorAttribution.
//
// A NULL/zero attribution_version means the row predates E.2b (or was
// written by a caller that never set attribution). Such a row must read
// InitiatorCredentialKind as the explicit
// store.InitiatorCredentialKindLegacyUnknown, never "" — every other
// identity field is cleared too, so a legacy row never surfaces
// partial/stale column data (design check (c); the same rule
// pkg/hub's scheduledInitiator applies on top of this). AuthorizationRevision
// is preserved regardless: the conditional write in UpdateSchedule needs the
// real counter value (including 0/absent) even for a legacy row being
// re-attributed for the first time.
func initiatorAttributionFromColumns(
	principalKind, principalID, credentialKind, credentialID, credentialSnapshot *string,
	attributionVersion, authorizationRevision *int,
) store.InitiatorAttribution {
	var attr store.InitiatorAttribution
	if authorizationRevision != nil {
		attr.AuthorizationRevision = *authorizationRevision
	}

	if attributionVersion == nil || *attributionVersion == 0 {
		attr.InitiatorCredentialKind = store.InitiatorCredentialKindLegacyUnknown
		return attr
	}

	attr.AttributionVersion = *attributionVersion
	if principalKind != nil {
		attr.InitiatorPrincipalKind = *principalKind
	}
	if principalID != nil {
		attr.InitiatorPrincipalID = *principalID
	}
	if credentialKind != nil {
		attr.InitiatorCredentialKind = *credentialKind
	}
	if credentialID != nil {
		attr.InitiatorCredentialID = *credentialID
	}
	if credentialSnapshot != nil {
		attr.InitiatorCredentialSnapshot = *credentialSnapshot
	}
	return attr
}

// ============================================================================
// Schedule Operations (Recurring Schedules)
// ============================================================================

// CreateSchedule creates a new recurring schedule.
func (s *ScheduleStore) CreateSchedule(ctx context.Context, sc *store.Schedule) error {
	if sc.ID == "" || sc.ProjectID == "" || sc.Name == "" || sc.CronExpr == "" {
		return store.ErrInvalidInput
	}
	uid, err := parseUUID(sc.ID)
	if err != nil {
		return err
	}
	pid, err := parseUUID(sc.ProjectID)
	if err != nil {
		return err
	}
	if sc.Status == "" {
		sc.Status = store.ScheduleStatusActive
	}
	if err := validateEdgeCeiling(sc.AuthorityCeiling); err != nil {
		return err
	}
	fixtureRoot, fixtureIssuer, err := fixtureStampColumns(sc.Fixture)
	if err != nil {
		return err
	}

	create := s.client.Schedule.Create().
		SetID(uid).
		SetNillableFixtureRootID(fixtureRoot).
		SetNillableFixtureIssuerID(fixtureIssuer).
		SetProjectID(pid).
		SetName(sc.Name).
		SetCronExpr(sc.CronExpr).
		SetTimeZone(sc.TimeZone).
		SetEventType(sc.EventType).
		SetStatus(sc.Status).
		SetRunCount(sc.RunCount).
		SetErrorCount(sc.ErrorCount)

	if sc.Payload != "" {
		create.SetPayload(sc.Payload)
	}
	if sc.NextRunAt != nil {
		create.SetNextRunAt(*sc.NextRunAt)
	}
	if sc.LastRunAt != nil {
		create.SetLastRunAt(*sc.LastRunAt)
	}
	if sc.LastRunStatus != "" {
		create.SetLastRunStatus(sc.LastRunStatus)
	}
	if sc.StatusReason != "" {
		create.SetStatusReason(sc.StatusReason)
	}
	if sc.LastRunError != "" {
		create.SetLastRunError(sc.LastRunError)
	}
	if sc.CreatedBy != "" {
		create.SetCreatedBy(sc.CreatedBy)
	}
	if !sc.CreatedAt.IsZero() {
		create.SetCreated(sc.CreatedAt)
	}
	if !sc.UpdatedAt.IsZero() {
		create.SetUpdated(sc.UpdatedAt)
	}
	setScheduleInitiatorAttribution(create, sc.InitiatorAttribution)
	c := sc.AuthorityCeiling
	create.SetAuthorityCeilingKind(string(c.Kind)).
		SetAuthorityCeilingVersion(int32(c.Version)).
		SetNillableAuthorityCeilingPermissionIds(authorityCeilingPermissionIDsColumn(c)).
		SetAuthorityCeilingBoundaryKind(c.BoundaryKind).
		SetAuthorityCeilingBoundaryProjectID(c.BoundaryProjectID).
		SetNillableAuthorityCeilingSourceExpiresAt(c.SourceExpiresAt)

	created, err := create.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	sc.CreatedAt = created.Created
	sc.UpdatedAt = created.Updated
	sc.Status = created.Status
	return nil
}

// setScheduleInitiatorAttribution applies a store.InitiatorAttribution's
// non-empty fields to a ScheduleCreate builder. Empty fields are left unset
// (NULL), which is what marks a row legacy_unknown.
func setScheduleInitiatorAttribution(create *ent.ScheduleCreate, attr store.InitiatorAttribution) {
	if attr.InitiatorPrincipalKind != "" {
		create.SetInitiatorPrincipalKind(attr.InitiatorPrincipalKind)
	}
	if attr.InitiatorPrincipalID != "" {
		create.SetInitiatorPrincipalID(attr.InitiatorPrincipalID)
	}
	if attr.InitiatorCredentialKind != "" {
		create.SetInitiatorCredentialKind(attr.InitiatorCredentialKind)
	}
	if attr.InitiatorCredentialID != "" {
		create.SetInitiatorCredentialID(attr.InitiatorCredentialID)
	}
	if attr.InitiatorCredentialSnapshot != "" {
		create.SetInitiatorCredentialSnapshot(attr.InitiatorCredentialSnapshot)
	}
	if attr.AttributionVersion != 0 {
		create.SetAttributionVersion(attr.AttributionVersion)
	}
	if attr.AuthorizationRevision != 0 {
		create.SetAuthorizationRevision(attr.AuthorizationRevision)
	}
}

// GetSchedule retrieves a schedule by ID.
func (s *ScheduleStore) GetSchedule(ctx context.Context, id string) (*store.Schedule, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}
	e, err := s.client.Schedule.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entScheduleToStore(e), nil
}

// scheduleRecordedAuthorityIs keeps the schedules whose recorded authority
// is the principal kind/id: the current initiator principal, with a
// recorded attribution (version 1 or later, a credential kind neither empty
// nor legacy_unknown). It is the store side of the hub's scheduledInitiator
// reading, so every row it keeps is one the hub reads as that principal.
func scheduleRecordedAuthorityIs(kind, id string) predicate.Schedule {
	return schedule.And(
		schedule.InitiatorPrincipalKindEQ(kind),
		schedule.InitiatorPrincipalIDEQ(id),
		schedule.AttributionVersionGTE(1),
		schedule.InitiatorCredentialKindNotIn("", store.InitiatorCredentialKindLegacyUnknown),
	)
}

// ListSchedules returns schedules matching the filter criteria.
func (s *ScheduleStore) ListSchedules(ctx context.Context, filter store.ScheduleFilter, opts store.ListOptions) (*store.ListResult[store.Schedule], error) {
	query := s.client.Schedule.Query()

	if filter.ProjectID != "" {
		pid, err := parseUUID(filter.ProjectID)
		if err != nil {
			return nil, err
		}
		query.Where(schedule.ProjectIDEQ(pid))
	}
	if filter.Status != "" {
		query.Where(schedule.StatusEQ(filter.Status))
	} else {
		// By default, exclude deleted schedules.
		query.Where(schedule.StatusNEQ(store.ScheduleStatusDeleted))
	}
	if filter.EventType != "" {
		query.Where(schedule.EventTypeEQ(filter.EventType))
	}
	if filter.Name != "" {
		query.Where(schedule.NameEQ(filter.Name))
	}
	if filter.LastRunStatus != "" {
		query.Where(schedule.LastRunStatusEQ(filter.LastRunStatus))
	}
	if filter.CreatedBy != "" {
		query.Where(schedule.CreatedByEQ(filter.CreatedBy))
	}
	if filter.InitiatorAgentID != "" {
		query.Where(scheduleRecordedAuthorityIs(store.DelegationPrincipalAgent, filter.InitiatorAgentID))
	}
	if p := filter.AuthorityPrincipal; !p.IsZero() {
		if p.Kind == "" || p.ID == "" {
			return nil, fmt.Errorf("%w: schedule authority principal needs both a kind and an ID", store.ErrInvalidInput)
		}
		query.Where(scheduleRecordedAuthorityIs(p.Kind, p.ID))
	}
	if filter.SystemPausedOnly {
		query.Where(schedule.StatusEQ(store.ScheduleStatusPaused))
		query.Where(schedule.StatusReasonNotNil(), schedule.StatusReasonNEQ(store.ScheduleStatusReasonNone))
	}

	// TotalCount covers the whole filtered set, not the rows after the
	// cursor, so it is taken before the keyset predicate is added.
	totalCount, err := query.Clone().Count(ctx)
	if err != nil {
		return nil, err
	}

	// Keyset pagination on (created DESC, id DESC). The cursor is the opaque
	// token produced by encodeCursor from the previous page's last row, so
	// no lookup of that row is needed: paging is unaffected if the row was
	// deleted or no longer matches the filter (for example it was paused
	// while listing active schedules).
	var (
		cursorCreated time.Time
		cursorID      uuid.UUID
	)
	if opts.Cursor != "" {
		var err error
		cursorCreated, cursorID, err = decodeCursor(opts.Cursor)
		if err != nil {
			return nil, fmt.Errorf("invalid cursor: %w", err)
		}
		cursorCreated = cursorCreated.UTC()
		query.Where(schedule.Or(
			schedule.CreatedLT(cursorCreated),
			schedule.And(
				schedule.CreatedEQ(cursorCreated),
				schedule.IDLT(cursorID),
			),
		))
	}

	limit := clampLimit(opts.Limit)
	entities, err := query.
		Order(schedule.ByCreated(entsql.OrderDesc())).
		Order(schedule.ByID(entsql.OrderDesc())).
		Limit(limit + 1).
		All(ctx)
	if err != nil {
		return nil, err
	}

	schedules := make([]store.Schedule, 0, len(entities))
	for _, e := range entities {
		schedules = append(schedules, *entScheduleToStore(e))
	}

	result := &store.ListResult[store.Schedule]{TotalCount: totalCount}
	if len(schedules) > limit {
		result.Items = schedules[:limit]
		last := schedules[limit-1]
		// No-progress guard: a next cursor is returned only if it is
		// strictly after the input cursor in (created DESC, id DESC)
		// order. That always holds for canonical timestamps. On SQLite,
		// created is compared as stored text, so rows written in a
		// non-UTC zone before timestamps were normalized can break the
		// keyset until the utc-timestamp-normalize maintenance operation
		// has run. Ending the listing here means no client can page
		// forever.
		if opts.Cursor == "" || cursorAdvances(last, cursorCreated, cursorID) {
			result.NextCursor = encodeCursor(last.CreatedAt.UTC(), last.ID)
		}
	} else {
		result.Items = schedules
	}
	return result, nil
}

// cursorAdvances reports whether row sorts strictly after the cursor position
// (created, id) in the (created DESC, id DESC) listing order.
func cursorAdvances(row store.Schedule, created time.Time, id uuid.UUID) bool {
	rc := row.CreatedAt.UTC()
	if !rc.Equal(created) {
		return rc.Before(created)
	}
	return row.ID < id.String()
}

// ListActiveZonePrefixedSchedules returns up to limit active schedules whose
// cron expression starts with CRON_TZ= or TZ=, ordered by ID, skipping
// excludeIDs. ent's HasPrefix compiles to LIKE, which SQLite matches
// case-insensitively for ASCII, so callers re-check the prefix exactly.
func (s *ScheduleStore) ListActiveZonePrefixedSchedules(ctx context.Context, limit int, excludeIDs []string) ([]store.Schedule, error) {
	query := s.client.Schedule.Query().Where(
		schedule.StatusEQ(store.ScheduleStatusActive),
		schedule.Or(
			schedule.CronExprHasPrefix("CRON_TZ="),
			schedule.CronExprHasPrefix("TZ="),
		),
	)
	if len(excludeIDs) > 0 {
		ids := make([]uuid.UUID, 0, len(excludeIDs))
		for _, raw := range excludeIDs {
			id, err := parseUUID(raw)
			if err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		query.Where(schedule.IDNotIn(ids...))
	}
	entities, err := query.
		Order(schedule.ByID()).
		Limit(clampLimit(limit)).
		All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]store.Schedule, 0, len(entities))
	for _, e := range entities {
		out = append(out, *entScheduleToStore(e))
	}
	return out, nil
}

// UpdateSchedule writes the schedule's mutable fields named by `fields` from
// `sc`; a field not named in `fields` is not referenced at all — no Set, no
// Clear — so a struct built from a possibly-stale read can never revert a
// column this call did not intend to touch, whether or not that column
// happens to differ from what's currently stored.
//
// The write is ALWAYS conditioned on the schedule's current
// authorization_revision matching prevRevision (or being NULL, when
// prevRevisionKnown is false) — this is the revision the caller read just
// before building this write, regardless of whether attribution is also
// being replaced. A write built from a stale read can therefore never land
// once a newer, revision-bumping write has landed first, for any field.
//
// When attribution is non-nil, the same conditional write also replaces the
// row's InitiatorAttribution (old and new authority are never unioned; a
// re-attribution is atomic with the revision bump) and its AuthorityCeiling,
// taken from sc.AuthorityCeiling. When attribution is nil, the ceiling
// columns are not written. A caller that re-attributes without setting
// sc.AuthorityCeiling therefore writes the unrecorded zero value, never a
// stale ceiling.
//
// Returns store.ErrRevisionConflict when the schedule exists but its
// revision no longer matches, and store.ErrNotFound if the schedule itself
// does not exist — both produce zero affected rows, so a follow-up read
// distinguishes them.
func (s *ScheduleStore) UpdateSchedule(
	ctx context.Context, sc *store.Schedule, fields store.ScheduleFieldMask,
	prevRevision int, prevRevisionKnown bool, attribution *store.InitiatorAttribution,
) error {
	uid, err := parseUUID(sc.ID)
	if err != nil {
		return err
	}
	if attribution != nil {
		if err := validateEdgeCeiling(sc.AuthorityCeiling); err != nil {
			return err
		}
	}

	update := s.client.Schedule.Update().Where(schedule.IDEQ(uid))
	if prevRevisionKnown {
		update = update.Where(schedule.AuthorizationRevisionEQ(prevRevision))
	} else {
		update = update.Where(schedule.AuthorizationRevisionIsNil())
	}

	if fields.Name {
		update = update.SetName(sc.Name)
	}
	if fields.CronExpr {
		update = update.SetCronExpr(sc.CronExpr)
	}
	if fields.TimeZone {
		update = update.SetTimeZone(sc.TimeZone)
	}
	if fields.EventType {
		update = update.SetEventType(sc.EventType)
	}
	if fields.Payload {
		update = update.SetPayload(sc.Payload)
	}
	if fields.Status {
		update = update.SetStatus(sc.Status)
		if sc.StatusReason != "" {
			update = update.SetStatusReason(sc.StatusReason)
		} else {
			update = update.ClearStatusReason()
		}
	}
	if fields.NextRunAt {
		if sc.NextRunAt != nil {
			update = update.SetNextRunAt(*sc.NextRunAt)
		} else {
			update = update.ClearNextRunAt()
		}
	}
	if attribution != nil {
		update = setScheduleAttributionUpdate(update, *attribution)
		update = setScheduleAuthorityCeilingUpdate(update, sc.AuthorityCeiling)
	}

	affected, err := update.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if affected == 0 {
		if _, getErr := s.client.Schedule.Get(ctx, uid); ent.IsNotFound(getErr) {
			return store.ErrNotFound
		}
		return store.ErrRevisionConflict
	}

	if attribution != nil {
		sc.InitiatorAttribution = *attribution
	}
	// The bulk Update() form above returns only an affected-row count, not
	// the updated entity, so re-fetch the row to report an accurate
	// UpdatedAt/Status back to the caller.
	updated, err := s.client.Schedule.Get(ctx, uid)
	if err != nil {
		return mapError(err)
	}
	sc.UpdatedAt = updated.Updated
	sc.Status = updated.Status
	sc.StatusReason = updated.StatusReason
	return nil
}

// setScheduleAttributionUpdate applies a store.InitiatorAttribution's fields
// to a bulk ScheduleUpdate builder (used by UpdateSchedule's conditional
// re-attribution write). Unlike the create-side setter, this always sets or
// explicitly clears every field, since it replaces a prior attribution
// rather than filling in blanks on a brand-new row.
func setScheduleAttributionUpdate(u *ent.ScheduleUpdate, attr store.InitiatorAttribution) *ent.ScheduleUpdate {
	if attr.InitiatorPrincipalKind != "" {
		u = u.SetInitiatorPrincipalKind(attr.InitiatorPrincipalKind)
	} else {
		u = u.ClearInitiatorPrincipalKind()
	}
	if attr.InitiatorPrincipalID != "" {
		u = u.SetInitiatorPrincipalID(attr.InitiatorPrincipalID)
	} else {
		u = u.ClearInitiatorPrincipalID()
	}
	if attr.InitiatorCredentialKind != "" {
		u = u.SetInitiatorCredentialKind(attr.InitiatorCredentialKind)
	} else {
		u = u.ClearInitiatorCredentialKind()
	}
	if attr.InitiatorCredentialID != "" {
		u = u.SetInitiatorCredentialID(attr.InitiatorCredentialID)
	} else {
		u = u.ClearInitiatorCredentialID()
	}
	if attr.InitiatorCredentialSnapshot != "" {
		u = u.SetInitiatorCredentialSnapshot(attr.InitiatorCredentialSnapshot)
	} else {
		u = u.ClearInitiatorCredentialSnapshot()
	}
	if attr.AttributionVersion != 0 {
		u = u.SetAttributionVersion(attr.AttributionVersion)
	} else {
		u = u.ClearAttributionVersion()
	}
	if attr.AuthorizationRevision != 0 {
		u = u.SetAuthorizationRevision(attr.AuthorizationRevision)
	} else {
		u = u.ClearAuthorizationRevision()
	}
	return u
}

// setScheduleAuthorityCeilingUpdate sets every authority_ceiling_* column of
// a bulk ScheduleUpdate from c, clearing the nullable ones c leaves empty,
// so the previous revision's ceiling is replaced, never merged.
func setScheduleAuthorityCeilingUpdate(u *ent.ScheduleUpdate, c store.EffectCeiling) *ent.ScheduleUpdate {
	u = u.SetAuthorityCeilingKind(string(c.Kind)).
		SetAuthorityCeilingVersion(int32(c.Version)).
		SetAuthorityCeilingBoundaryKind(c.BoundaryKind).
		SetAuthorityCeilingBoundaryProjectID(c.BoundaryProjectID)
	if ids := authorityCeilingPermissionIDsColumn(c); ids != nil {
		u = u.SetAuthorityCeilingPermissionIds(*ids)
	} else {
		u = u.ClearAuthorityCeilingPermissionIds()
	}
	if c.SourceExpiresAt != nil {
		u = u.SetAuthorityCeilingSourceExpiresAt(*c.SourceExpiresAt)
	} else {
		u = u.ClearAuthorityCeilingSourceExpiresAt()
	}
	return u
}

// UpdateScheduleStatus updates only the status of a schedule and its status
// reason; an empty reason clears the column.
func (s *ScheduleStore) UpdateScheduleStatus(ctx context.Context, id string, status string, reason string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	update := s.client.Schedule.UpdateOneID(uid).SetStatus(status)
	if reason != "" {
		update = update.SetStatusReason(reason)
	} else {
		update = update.ClearStatusReason()
	}
	err = update.Exec(ctx)
	if err != nil {
		return mapError(err)
	}
	return nil
}

func normalizeScheduleRunStatus(status, errMsg string) string {
	if status != "" {
		return status
	}
	if errMsg != "" {
		return store.ScheduleRunError
	}
	return store.ScheduleRunSuccess
}

// UpdateScheduleAfterRun updates a schedule after a run completes. It performs a
// read-modify-write of the run/error counters atomically via Ent's Add* setters.
func (s *ScheduleStore) UpdateScheduleAfterRun(ctx context.Context, id string, ranAt time.Time, nextRunAt time.Time, status string, errMsg string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}

	runStatus := normalizeScheduleRunStatus(status, errMsg)
	update := s.client.Schedule.UpdateOneID(uid).
		SetLastRunAt(ranAt).
		SetNextRunAt(nextRunAt).
		SetLastRunStatus(runStatus).
		AddRunCount(1)

	if runStatus == store.ScheduleRunError {
		update.AddErrorCount(1)
	}
	if errMsg != "" && runStatus != store.ScheduleRunSuccess {
		update.SetLastRunError(errMsg)
	} else {
		update.ClearLastRunError()
	}

	if err := update.Exec(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// AdvanceScheduleNextRun sets only next_run_at on a schedule.
func (s *ScheduleStore) AdvanceScheduleNextRun(ctx context.Context, id string, nextRunAt time.Time) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	if err := s.client.Schedule.UpdateOneID(uid).SetNextRunAt(nextRunAt).Exec(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// RecordScheduleRun records a run's outcome without changing next_run_at.
// The counters always count the run (error_count only for ScheduleRunError);
// the last-run fields are written only for a run later than the stored last
// run. The two writes are separate: a reader can see the counters before the
// last-run fields, never a rewound outcome.
func (s *ScheduleStore) RecordScheduleRun(ctx context.Context, id string, ranAt time.Time, status string, errMsg string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	return recordScheduleRunStatusOnClient(ctx, s.client, uid, ranAt, normalizeScheduleRunStatus(status, errMsg), errMsg)
}

func recordScheduleRunStatusOnClient(ctx context.Context, client *ent.Client, uid uuid.UUID, ranAt time.Time, status string, errMsg string) error {
	counters := client.Schedule.UpdateOneID(uid).AddRunCount(1)
	if status == store.ScheduleRunError {
		counters.AddErrorCount(1)
	}
	if err := counters.Exec(ctx); err != nil {
		return mapError(err)
	}
	last := client.Schedule.Update().
		Where(schedule.ID(uid), schedule.Or(schedule.LastRunAtIsNil(), schedule.LastRunAtLT(ranAt))).
		SetLastRunAt(ranAt).
		SetLastRunStatus(status)
	if errMsg != "" && status != store.ScheduleRunSuccess {
		last.SetLastRunError(errMsg)
	} else {
		last.ClearLastRunError()
	}
	if _, err := last.Save(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// DeleteSchedule removes a schedule by ID (hard delete).
func (s *ScheduleStore) DeleteSchedule(ctx context.Context, id string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	if err := s.client.Schedule.DeleteOneID(uid).Exec(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// DeleteSchedulesByProject removes all schedules and their scheduled events for a project.
func (s *ScheduleStore) DeleteSchedulesByProject(ctx context.Context, projectID string) (int, error) {
	uid, err := parseUUID(projectID)
	if err != nil {
		return 0, err
	}
	// One transaction: the project's scheduled exec runs
	// (ptone/scion#7883), then its scheduled events (whose foreign key
	// would cascade to any run inserted meanwhile), then the schedules.
	var n int
	err = runInEntTx(ctx, s.client, s.inTx, func(c *ent.Client) error {
		if _, err := c.ExecRunOutput.Delete().
			Where(
				execrunoutput.OwnerKindEQ(execrunoutput.OwnerKindScheduledExec),
				execrunoutput.ProjectIDEQ(uid),
			).
			Exec(ctx); err != nil {
			return err
		}
		if _, err := c.ScheduledExecRun.Delete().
			Where(scheduledexecrun.ProjectIDEQ(uid)).
			Exec(ctx); err != nil {
			return err
		}
		if _, err := c.ScheduledEvent.Delete().
			Where(scheduledevent.ProjectIDEQ(uid)).
			Exec(ctx); err != nil {
			return err
		}
		deleted, err := c.Schedule.Delete().
			Where(schedule.ProjectIDEQ(uid)).
			Exec(ctx)
		n = deleted
		return err
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// ListDueSchedules returns active schedules whose next_run_at has passed.
//
// This is a JOB-CLAIM PATH (§2.A.3): multiple hub replicas poll it concurrently.
// The dialect-aware claim helper applies SELECT ... FOR UPDATE SKIP LOCKED on
// Postgres so two replicas never pick up the same schedule, and falls back to a
// plain SELECT on SQLite (single writer, no SKIP LOCKED support).
func (s *ScheduleStore) ListDueSchedules(ctx context.Context, now time.Time) ([]store.Schedule, error) {
	ids, err := s.skipLockedIDs(ctx, schedule.Table, func(sel *entsql.Selector) {
		sel.Where(entsql.And(
			entsql.EQ(schedule.FieldStatus, store.ScheduleStatusActive),
			entsql.NotNull(schedule.FieldNextRunAt),
			entsql.LTE(schedule.FieldNextRunAt, now),
		)).OrderBy(entsql.Asc(schedule.FieldNextRunAt))
	})
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}

	entities, err := s.client.Schedule.Query().
		Where(schedule.IDIn(ids...)).
		Order(schedule.ByNextRunAt()).
		All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]store.Schedule, 0, len(entities))
	for _, e := range entities {
		out = append(out, *entScheduleToStore(e))
	}
	return out, nil
}

// ============================================================================
// ScheduledEvent <-> store conversion
// ============================================================================

func entScheduledEventToStore(e *ent.ScheduledEvent) *store.ScheduledEvent {
	evt := &store.ScheduledEvent{
		ID:              e.ID.String(),
		ProjectID:       e.ProjectID.String(),
		Name:            e.Name,
		EventType:       e.EventType,
		FireAt:          e.FireAt,
		Payload:         e.Payload,
		Status:          e.Status,
		CreatedAt:       e.Created,
		CreatedBy:       e.CreatedBy,
		FiredAt:         e.FiredAt,
		Error:           e.Error,
		ScheduleID:      e.ScheduleID,
		Manual:          e.Manual,
		RetryCount:      e.RetryCount,
		NextRetryAt:     e.NextRetryAt,
		RetryDeadlineAt: e.RetryDeadlineAt,
		FailureReason:   e.FailureReason,
		WaitingBrokerID: e.WaitingBrokerID,
	}
	evt.InitiatorAttribution = initiatorAttributionFromColumns(
		e.InitiatorPrincipalKind, e.InitiatorPrincipalID,
		e.InitiatorCredentialKind, e.InitiatorCredentialID, e.InitiatorCredentialSnapshot,
		e.AttributionVersion, e.AuthorizationRevision,
	)
	evt.AuthorityCeiling = authorityCeilingFromColumns(
		e.AuthorityCeilingKind, e.AuthorityCeilingVersion, e.AuthorityCeilingPermissionIds,
		e.AuthorityCeilingBoundaryKind, e.AuthorityCeilingBoundaryProjectID, e.AuthorityCeilingSourceExpiresAt,
	)
	return evt
}

// ============================================================================
// Scheduled Event Operations
// ============================================================================

// CreateScheduledEvent creates a new scheduled event.
func (s *ScheduleStore) CreateScheduledEvent(ctx context.Context, event *store.ScheduledEvent) error {
	if event.ID == "" || event.ProjectID == "" || event.EventType == "" {
		return store.ErrInvalidInput
	}
	uid, err := parseUUID(event.ID)
	if err != nil {
		return err
	}
	pid, err := parseUUID(event.ProjectID)
	if err != nil {
		return err
	}
	if event.Status == "" {
		event.Status = store.ScheduledEventPending
	}
	if err := validateEdgeCeiling(event.AuthorityCeiling); err != nil {
		return err
	}

	create := s.client.ScheduledEvent.Create().
		SetID(uid).
		SetProjectID(pid).
		SetEventType(event.EventType).
		SetFireAt(event.FireAt).
		SetPayload(event.Payload).
		SetStatus(event.Status)

	if event.Name != "" {
		create.SetName(event.Name)
	}

	if event.CreatedBy != "" {
		create.SetCreatedBy(event.CreatedBy)
	}
	if event.FiredAt != nil {
		create.SetFiredAt(*event.FiredAt)
	}
	if event.Error != "" {
		create.SetError(event.Error)
	}
	if event.ScheduleID != "" {
		create.SetScheduleID(event.ScheduleID)
	}
	if event.Manual {
		create.SetManual(true)
	}
	if event.RetryCount != 0 {
		create.SetRetryCount(event.RetryCount)
	}
	if event.NextRetryAt != nil {
		create.SetNextRetryAt(event.NextRetryAt.UTC().Truncate(time.Microsecond))
	}
	if event.RetryDeadlineAt != nil {
		create.SetRetryDeadlineAt(event.RetryDeadlineAt.UTC().Truncate(time.Microsecond))
	}
	if event.FailureReason != "" {
		create.SetFailureReason(event.FailureReason)
	}
	if event.WaitingBrokerID != "" {
		create.SetWaitingBrokerID(event.WaitingBrokerID)
	}
	if !event.CreatedAt.IsZero() {
		create.SetCreated(event.CreatedAt)
	}
	setScheduledEventInitiatorAttribution(create, event.InitiatorAttribution)
	c := event.AuthorityCeiling
	create.SetAuthorityCeilingKind(string(c.Kind)).
		SetAuthorityCeilingVersion(int32(c.Version)).
		SetNillableAuthorityCeilingPermissionIds(authorityCeilingPermissionIDsColumn(c)).
		SetAuthorityCeilingBoundaryKind(c.BoundaryKind).
		SetAuthorityCeilingBoundaryProjectID(c.BoundaryProjectID).
		SetNillableAuthorityCeilingSourceExpiresAt(c.SourceExpiresAt)

	created, err := create.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	event.CreatedAt = created.Created
	event.Status = created.Status
	return nil
}

// setScheduledEventInitiatorAttribution applies a store.InitiatorAttribution's
// non-empty fields to a ScheduledEventCreate builder. Empty fields are left
// unset (NULL), which is what marks a row legacy_unknown.
func setScheduledEventInitiatorAttribution(create *ent.ScheduledEventCreate, attr store.InitiatorAttribution) {
	if attr.InitiatorPrincipalKind != "" {
		create.SetInitiatorPrincipalKind(attr.InitiatorPrincipalKind)
	}
	if attr.InitiatorPrincipalID != "" {
		create.SetInitiatorPrincipalID(attr.InitiatorPrincipalID)
	}
	if attr.InitiatorCredentialKind != "" {
		create.SetInitiatorCredentialKind(attr.InitiatorCredentialKind)
	}
	if attr.InitiatorCredentialID != "" {
		create.SetInitiatorCredentialID(attr.InitiatorCredentialID)
	}
	if attr.InitiatorCredentialSnapshot != "" {
		create.SetInitiatorCredentialSnapshot(attr.InitiatorCredentialSnapshot)
	}
	if attr.AttributionVersion != 0 {
		create.SetAttributionVersion(attr.AttributionVersion)
	}
	if attr.AuthorizationRevision != 0 {
		create.SetAuthorizationRevision(attr.AuthorizationRevision)
	}
}

// GetScheduledEvent retrieves a scheduled event by ID.
func (s *ScheduleStore) GetScheduledEvent(ctx context.Context, id string) (*store.ScheduledEvent, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}
	e, err := s.client.ScheduledEvent.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entScheduledEventToStore(e), nil
}

// ListPendingScheduledEvents returns all events with status "pending",
// ordered by fire_at ASC.
//
// Like ListDueSchedules this is a JOB-CLAIM PATH and uses the dialect-aware
// SKIP LOCKED helper for safe multi-replica polling.
func (s *ScheduleStore) ListPendingScheduledEvents(ctx context.Context) ([]store.ScheduledEvent, error) {
	ids, err := s.skipLockedIDs(ctx, scheduledevent.Table, func(sel *entsql.Selector) {
		sel.Where(entsql.EQ(scheduledevent.FieldStatus, store.ScheduledEventPending)).
			OrderBy(entsql.Asc(scheduledevent.FieldFireAt))
	})
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}

	entities, err := s.client.ScheduledEvent.Query().
		Where(scheduledevent.IDIn(ids...)).
		Order(scheduledevent.ByFireAt()).
		All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]store.ScheduledEvent, 0, len(entities))
	for _, e := range entities {
		out = append(out, *entScheduledEventToStore(e))
	}
	return out, nil
}

// UpdateScheduledEventStatus updates the status and optional error for an event.
// Mirroring the SQLite backend, a missing event is a no-op (not ErrNotFound).
func (s *ScheduleStore) UpdateScheduledEventStatus(ctx context.Context, id string, status string, firedAt *time.Time, errMsg string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}

	update := s.client.ScheduledEvent.Update().
		Where(scheduledevent.IDEQ(uid)).
		SetStatus(status)

	if firedAt != nil {
		update.SetFiredAt(*firedAt)
	} else {
		update.ClearFiredAt()
	}
	if errMsg != "" {
		update.SetError(errMsg)
	} else {
		update.ClearError()
	}

	_, err = update.Save(ctx)
	return err
}

// CompleteFiringScheduledEvent atomically transitions an event in status
// "firing" to status, setting fired_at and errMsg, and when scheduleID is
// non-empty also records the run on that schedule inside the same transaction.
// A deleted schedule is ignored so an orphaned firing event can still be
// finalized.
func (s *ScheduleStore) CompleteFiringScheduledEvent(
	ctx context.Context,
	id string,
	status string,
	firedAt time.Time,
	errMsg string,
	scheduleID string,
	ranAt time.Time,
) (bool, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return false, err
	}
	var schedUID uuid.UUID
	if scheduleID != "" {
		schedUID, err = parseUUID(scheduleID)
		if err != nil {
			return false, err
		}
	}
	var updated bool
	err = runInEntTx(ctx, s.client, s.inTx, func(c *ent.Client) error {
		upd := c.ScheduledEvent.Update().
			Where(
				scheduledevent.IDEQ(uid),
				scheduledevent.StatusEQ(store.ScheduledEventFiring),
			).
			SetStatus(status).
			SetFiredAt(firedAt)
		if errMsg != "" {
			upd.SetError(errMsg)
		} else {
			upd.ClearError()
		}
		n, err := upd.Save(ctx)
		if err != nil {
			return mapError(err)
		}
		if n == 0 {
			return nil
		}
		updated = true
		if scheduleID != "" {
			runStatus := store.ScheduleRunSuccess
			switch {
			case status == store.ScheduledEventSkipped:
				runStatus = store.ScheduleRunSkipped
			case status == store.ScheduledEventFailed || errMsg != "":
				runStatus = store.ScheduleRunError
			}
			if err := recordScheduleRunStatusOnClient(ctx, c, schedUID, ranAt, runStatus, errMsg); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return updated, nil
}

// DeferFiringScheduledEvent atomically transitions an event in status "firing"
// to "waiting" with retry metadata. When called inside Store.WithTx, it runs
// on the caller's transaction so durableQueue.Enqueue commits atomically with
// the state transition.
func (s *ScheduleStore) DeferFiringScheduledEvent(
	ctx context.Context,
	id string,
	nextRetryAt time.Time,
	retryDeadlineAt time.Time,
	failureReason string,
	waitingBrokerID string,
	errMsg string,
) (bool, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return false, err
	}
	nextRetryUTC := nextRetryAt.UTC().Truncate(time.Microsecond)
	deadlineUTC := retryDeadlineAt.UTC().Truncate(time.Microsecond)
	upd := s.client.ScheduledEvent.Update().
		Where(
			scheduledevent.IDEQ(uid),
			scheduledevent.StatusEQ(store.ScheduledEventFiring),
		).
		SetStatus(store.ScheduledEventWaiting).
		SetRetryCount(0).
		SetNextRetryAt(nextRetryUTC).
		SetRetryDeadlineAt(deadlineUTC).
		SetFailureReason(failureReason).
		SetWaitingBrokerID(waitingBrokerID)
	if errMsg != "" {
		upd.SetError(errMsg)
	} else {
		upd.ClearError()
	}
	n, err := upd.Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	return n == 1, nil
}

// UpdateWaitingScheduledEventRetry updates retry metadata for an event still
// in status "waiting". Returns false if the event was concurrently cancelled,
// superseded, or completed.
func (s *ScheduleStore) UpdateWaitingScheduledEventRetry(
	ctx context.Context,
	id string,
	retryCount int,
	nextRetryAt time.Time,
	waitingBrokerID string,
	errMsg string,
) (bool, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return false, err
	}
	nextRetryUTC := nextRetryAt.UTC().Truncate(time.Microsecond)
	upd := s.client.ScheduledEvent.Update().
		Where(
			scheduledevent.IDEQ(uid),
			scheduledevent.StatusEQ(store.ScheduledEventWaiting),
		).
		SetRetryCount(retryCount).
		SetNextRetryAt(nextRetryUTC).
		SetWaitingBrokerID(waitingBrokerID)
	if errMsg != "" {
		upd.SetError(errMsg)
	} else {
		upd.ClearError()
	}
	n, err := upd.Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	return n == 1, nil
}

// CompleteWaitingScheduledEvent atomically transitions an event in status
// "waiting" to a terminal status, clearing next_retry_at and waiting_broker_id,
// and optionally updating the parent schedule's run stats in the same
// transaction (skipped when status == cancelled or scheduleID == "").
func (s *ScheduleStore) CompleteWaitingScheduledEvent(
	ctx context.Context,
	id string,
	status string,
	firedAt time.Time,
	failureReason string,
	errMsg string,
	scheduleID string,
	ranAt time.Time,
) (bool, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return false, err
	}
	var schedUID uuid.UUID
	if scheduleID != "" {
		schedUID, err = parseUUID(scheduleID)
		if err != nil {
			return false, err
		}
	}
	firedAtUTC := firedAt.UTC().Truncate(time.Microsecond)
	var updated bool
	err = runInEntTx(ctx, s.client, s.inTx, func(c *ent.Client) error {
		upd := c.ScheduledEvent.Update().
			Where(
				scheduledevent.IDEQ(uid),
				scheduledevent.StatusEQ(store.ScheduledEventWaiting),
			).
			SetStatus(status).
			SetFiredAt(firedAtUTC).
			ClearNextRetryAt().
			SetWaitingBrokerID("")
		if failureReason != "" {
			upd.SetFailureReason(failureReason)
		} else {
			upd.SetFailureReason("")
		}
		if errMsg != "" {
			upd.SetError(errMsg)
		} else {
			upd.ClearError()
		}
		n, err := upd.Save(ctx)
		if err != nil {
			return mapError(err)
		}
		if n == 0 {
			return nil
		}
		updated = true
		if scheduleID != "" && status != store.ScheduledEventCancelled {
			runStatus := store.ScheduleRunSuccess
			switch {
			case status == store.ScheduledEventSkipped:
				runStatus = store.ScheduleRunSkipped
			case status == store.ScheduledEventFailed || status == store.ScheduledEventExpired || errMsg != "":
				runStatus = store.ScheduleRunError
			}
			if err := recordScheduleRunStatusOnClient(ctx, c, schedUID, ranAt, runStatus, errMsg); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return updated, nil
}

// SupersedeWaitingScheduledEvents atomically transitions all "waiting" events
// for scheduleID to "expired" with failure_reason="superseded", updates parent
// schedule error stats for each superseded row, and returns the superseded rows.
func (s *ScheduleStore) SupersedeWaitingScheduledEvents(
	ctx context.Context,
	scheduleID string,
	now time.Time,
	errMsg string,
) ([]store.ScheduledEvent, error) {
	if scheduleID == "" {
		return nil, nil
	}
	schedUID, err := parseUUID(scheduleID)
	if err != nil {
		return nil, err
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)
	var superseded []store.ScheduledEvent
	err = runInEntTx(ctx, s.client, s.inTx, func(c *ent.Client) error {
		entities, err := c.ScheduledEvent.Query().
			Where(
				scheduledevent.ScheduleIDEQ(scheduleID),
				scheduledevent.StatusEQ(store.ScheduledEventWaiting),
			).
			Order(scheduledevent.ByFireAt(), scheduledevent.ByID()).
			All(ctx)
		if err != nil {
			return mapError(err)
		}
		if len(entities) == 0 {
			return nil
		}
		for _, e := range entities {
			upd := c.ScheduledEvent.Update().
				Where(
					scheduledevent.IDEQ(e.ID),
					scheduledevent.StatusEQ(store.ScheduledEventWaiting),
				).
				SetStatus(store.ScheduledEventExpired).
				SetFiredAt(nowUTC).
				SetFailureReason(store.ScheduledEventFailureReasonSuperseded).
				ClearNextRetryAt().
				SetWaitingBrokerID("")
			if errMsg != "" {
				upd.SetError(errMsg)
			} else {
				upd.ClearError()
			}
			n, err := upd.Save(ctx)
			if err != nil {
				return mapError(err)
			}
			if n == 0 {
				continue
			}
			ranAt := e.FireAt
			if e.FiredAt != nil {
				ranAt = *e.FiredAt
			}
			if err := recordScheduleRunStatusOnClient(ctx, c, schedUID, ranAt, store.ScheduleRunError, errMsg); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			ev := *entScheduledEventToStore(e)
			ev.Status = store.ScheduledEventExpired
			ev.FiredAt = &nowUTC
			ev.FailureReason = store.ScheduledEventFailureReasonSuperseded
			ev.Error = errMsg
			ev.NextRetryAt = nil
			ev.WaitingBrokerID = ""
			superseded = append(superseded, ev)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return superseded, nil
}

// ListWaitingScheduledEventsByBroker returns up to limit IDs of events in
// status "waiting" for brokerID, ordered oldest fire_at first.
func (s *ScheduleStore) ListWaitingScheduledEventsByBroker(ctx context.Context, brokerID string, limit int) ([]string, error) {
	if brokerID == "" {
		return nil, nil
	}
	limit = clampLimit(limit)
	ids, err := s.client.ScheduledEvent.Query().
		Where(
			scheduledevent.StatusEQ(store.ScheduledEventWaiting),
			scheduledevent.WaitingBrokerIDEQ(brokerID),
		).
		Order(scheduledevent.ByFireAt(), scheduledevent.ByID()).
		Limit(limit).
		IDs(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, id.String())
	}
	return out, nil
}

// ClaimScheduleWakeFailureNotifyCooldown atomically claims the per-schedule
// wake-failure notification cooldown when last_wake_failure_notified_at is
// NULL or <= now-cooldown.
func (s *ScheduleStore) ClaimScheduleWakeFailureNotifyCooldown(
	ctx context.Context,
	scheduleID string,
	now time.Time,
	cooldown time.Duration,
) (bool, error) {
	uid, err := parseUUID(scheduleID)
	if err != nil {
		return false, err
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)
	cutoff := nowUTC.Add(-cooldown)
	n, err := s.client.Schedule.Update().
		Where(
			schedule.IDEQ(uid),
			schedule.Or(
				schedule.LastWakeFailureNotifiedAtIsNil(),
				schedule.LastWakeFailureNotifiedAtLTE(cutoff),
			),
		).
		SetLastWakeFailureNotifiedAt(nowUTC).
		Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	return n == 1, nil
}

// ListFiringScheduledEvents returns up to limit events in status "firing"
// whose fired_at (or fire_at when fired_at is nil) is at or before cutoff,
// ordered oldest-first.
func (s *ScheduleStore) ListFiringScheduledEvents(ctx context.Context, cutoff time.Time, limit int) ([]store.ScheduledEvent, error) {
	limit = clampLimit(limit)
	entities, err := s.client.ScheduledEvent.Query().
		Where(
			scheduledevent.StatusEQ(store.ScheduledEventFiring),
			scheduledevent.Or(
				scheduledevent.FiredAtLTE(cutoff),
				scheduledevent.And(
					scheduledevent.FiredAtIsNil(),
					scheduledevent.FireAtLTE(cutoff),
				),
			),
		).
		Order(scheduledevent.ByFiredAt(), scheduledevent.ByCreated()).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]store.ScheduledEvent, 0, len(entities))
	for _, e := range entities {
		out = append(out, *entScheduledEventToStore(e))
	}
	return out, nil
}

// ClaimScheduledEvent atomically transitions a scheduled event from "pending" to
// claimedStatus, returning whether this caller won the claim. It is the
// multi-replica dedup primitive (store.ScheduledEventClaimer): several hub
// replicas may each recover the same pending event from the database on startup
// and arm an in-memory timer for it, but the conditional
// UPDATE ... WHERE status = 'pending' is atomic, so exactly one replica observes
// affected == 1 and is allowed to execute the event's side effect. Losers
// observe affected == 0 and skip execution.
//
// The same atomicity holds on SQLite (a conditional UPDATE is atomic there too);
// it is simply never contended because there is a single writer.
func (s *ScheduleStore) ClaimScheduledEvent(ctx context.Context, id string, claimedStatus string) (bool, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return false, err
	}
	if claimedStatus == "" {
		claimedStatus = store.ScheduledEventFired
	}
	affected, err := s.client.ScheduledEvent.Update().
		Where(
			scheduledevent.IDEQ(uid),
			scheduledevent.StatusEQ(store.ScheduledEventPending),
		).
		SetStatus(claimedStatus).
		SetFiredAt(time.Now()).
		Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	return affected == 1, nil
}

// CancelScheduledEvent marks a pending event as cancelled. Returns ErrNotFound
// if the event doesn't exist or is not pending.
func (s *ScheduleStore) CancelScheduledEvent(ctx context.Context, id string) error {
	return s.CancelScheduledEventWithReason(ctx, id, "")
}

// CancelScheduledEventWithReason marks a pending or waiting event as cancelled
// and, when reason is not empty, records it as the event's error. The UPDATE
// is conditional on status IN ('pending', 'waiting'), so it cannot overwrite
// an event that was fired or claimed first. Returns ErrNotFound if the event
// doesn't exist or is not pending/waiting.
func (s *ScheduleStore) CancelScheduledEventWithReason(ctx context.Context, id string, reason string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	update := s.client.ScheduledEvent.Update().
		Where(
			scheduledevent.IDEQ(uid),
			scheduledevent.StatusIn(store.ScheduledEventPending, store.ScheduledEventWaiting),
		).
		SetStatus(store.ScheduledEventCancelled).
		ClearNextRetryAt().
		SetWaitingBrokerID("")
	if reason != "" {
		update.SetError(reason)
	}
	n, err := update.Save(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// ListScheduledEvents returns events matching the filter criteria.
func (s *ScheduleStore) ListScheduledEvents(ctx context.Context, filter store.ScheduledEventFilter, opts store.ListOptions) (*store.ListResult[store.ScheduledEvent], error) {
	sortMode := filter.Sort
	if sortMode == "" {
		sortMode = store.ScheduledEventSortCreatedDesc
	}
	switch sortMode {
	case store.ScheduledEventSortCreatedDesc,
		store.ScheduledEventSortFireAtAsc,
		store.ScheduledEventSortCompletedDesc:
	default:
		return nil, fmt.Errorf("%w: unsupported scheduled event sort %q", store.ErrInvalidInput, filter.Sort)
	}

	query := s.client.ScheduledEvent.Query()

	if filter.ProjectID != "" {
		pid, err := parseUUID(filter.ProjectID)
		if err != nil {
			return nil, err
		}
		query.Where(scheduledevent.ProjectIDEQ(pid))
	}
	if filter.EventType != "" {
		query.Where(scheduledevent.EventTypeEQ(filter.EventType))
	}
	if filter.Status != "" {
		query.Where(scheduledevent.StatusEQ(filter.Status))
	}
	if len(filter.Statuses) > 0 {
		query.Where(scheduledevent.StatusIn(filter.Statuses...))
	}
	if filter.ScheduleID != "" {
		query.Where(scheduledevent.ScheduleIDEQ(filter.ScheduleID))
	}
	if filter.InitiatorAgentID != "" {
		query.Where(
			scheduledevent.InitiatorPrincipalKindEQ(store.DelegationPrincipalAgent),
			scheduledevent.InitiatorPrincipalIDEQ(filter.InitiatorAgentID),
			scheduledevent.AttributionVersionGTE(1),
			scheduledevent.InitiatorCredentialKindNotIn("", store.InitiatorCredentialKindLegacyUnknown),
		)
	}

	totalCount, err := query.Clone().Count(ctx)
	if err != nil {
		return nil, err
	}

	// Keyset pagination bound to the sort/filter mode so cursors from
	// Pending (fire_at ASC), Past (COALESCE(fired_at, created) DESC), and
	// default (created DESC) cannot be mixed (ptone/scion#9082). Default
	// created_desc with no multi-status filter preserves the unbound
	// two-part cursor format for backwards compatibility.
	cursorBinding := scheduledEventCursorBinding(sortMode, filter, opts.CursorBinding)
	var (
		cursorTS time.Time
		cursorID uuid.UUID
	)
	if opts.Cursor != "" {
		var err error
		cursorTS, cursorID, err = decodeListCursor(opts.Cursor, cursorBinding)
		if err != nil {
			return nil, fmt.Errorf("invalid cursor: %w", err)
		}
		cursorTS = cursorTS.UTC()
		switch sortMode {
		case store.ScheduledEventSortCreatedDesc:
			query.Where(scheduledevent.Or(
				scheduledevent.CreatedLT(cursorTS),
				scheduledevent.And(
					scheduledevent.CreatedEQ(cursorTS),
					scheduledevent.IDLT(cursorID),
				),
			))
		case store.ScheduledEventSortFireAtAsc:
			query.Where(scheduledevent.Or(
				scheduledevent.FireAtGT(cursorTS),
				scheduledevent.And(
					scheduledevent.FireAtEQ(cursorTS),
					scheduledevent.IDGT(cursorID),
				),
			))
		case store.ScheduledEventSortCompletedDesc:
			query.Where(func(s *entsql.Selector) {
				key := scheduledEventCompletedAtExpr(s)
				idCol := s.C(scheduledevent.FieldID)
				tsArg := timeArg(s.Dialect(), cursorTS)
				s.Where(entsql.P(func(b *entsql.Builder) {
					b.WriteString("((").WriteString(key).WriteString(" < ").Arg(tsArg).
						WriteString(") OR (").WriteString(key).WriteString(" = ").Arg(tsArg).
						WriteString(" AND ").WriteString(idCol).WriteString(" < ").Arg(cursorID).WriteString("))")
				}))
			})
		}
	}

	switch sortMode {
	case store.ScheduledEventSortCreatedDesc:
		query.
			Order(scheduledevent.ByCreated(entsql.OrderDesc())).
			Order(scheduledevent.ByID(entsql.OrderDesc()))
	case store.ScheduledEventSortFireAtAsc:
		query.
			Order(scheduledevent.ByFireAt(entsql.OrderAsc())).
			Order(scheduledevent.ByID(entsql.OrderAsc()))
	case store.ScheduledEventSortCompletedDesc:
		query.Order(func(s *entsql.Selector) {
			s.OrderExpr(entsql.Raw(fmt.Sprintf("%s DESC, %s DESC",
				scheduledEventCompletedAtExpr(s),
				s.C(scheduledevent.FieldID),
			)))
		})
	}

	limit := clampLimit(opts.Limit)
	entities, err := query.
		Limit(limit + 1).
		All(ctx)
	if err != nil {
		return nil, err
	}

	events := make([]store.ScheduledEvent, 0, len(entities))
	for _, e := range entities {
		events = append(events, *entScheduledEventToStore(e))
	}

	result := &store.ListResult[store.ScheduledEvent]{TotalCount: totalCount}
	if len(events) > limit {
		result.Items = events[:limit]
		last := events[limit-1]
		// No-progress guard, as ListSchedules.
		if opts.Cursor == "" || eventCursorAdvances(sortMode, last, cursorTS, cursorID) {
			result.NextCursor = encodeListCursor(scheduledEventSortTime(sortMode, last), last.ID, cursorBinding)
		}
	} else {
		result.Items = events
	}
	return result, nil
}

// scheduledEventCompletedAtExpr returns the SQL expression for completion time:
// COALESCE(fired_at, created), normalized via timeColumnExpr so SQLite and
// Postgres both compare instants cleanly and propagate NULL fired_at.
func scheduledEventCompletedAtExpr(s *entsql.Selector) string {
	return fmt.Sprintf("COALESCE(%s, %s)",
		timeColumnExpr(s, scheduledevent.FieldFiredAt),
		timeColumnExpr(s, scheduledevent.FieldCreated),
	)
}

func scheduledEventSortTime(sortMode string, evt store.ScheduledEvent) time.Time {
	switch sortMode {
	case store.ScheduledEventSortFireAtAsc:
		return evt.FireAt.UTC()
	case store.ScheduledEventSortCompletedDesc:
		if evt.FiredAt != nil {
			return evt.FiredAt.UTC()
		}
		return evt.CreatedAt.UTC()
	default:
		return evt.CreatedAt.UTC()
	}
}

func scheduledEventCursorBinding(sortMode string, filter store.ScheduledEventFilter, explicit string) string {
	if sortMode == store.ScheduledEventSortCreatedDesc && len(filter.Statuses) == 0 {
		return explicit
	}
	statuses := append([]string(nil), filter.Statuses...)
	sort.Strings(statuses)
	binding := sortMode + ":" + strings.Join(statuses, "|")
	if explicit != "" {
		binding += ":" + explicit
	}
	return binding
}

// eventCursorAdvances reports whether row is strictly after the cursor
// (ts, id) in the active sortMode order.
func eventCursorAdvances(sortMode string, row store.ScheduledEvent, ts time.Time, id uuid.UUID) bool {
	rt := scheduledEventSortTime(sortMode, row)
	if sortMode == store.ScheduledEventSortFireAtAsc {
		if !rt.Equal(ts) {
			return rt.After(ts)
		}
		return row.ID > id.String()
	}
	if !rt.Equal(ts) {
		return rt.Before(ts)
	}
	return row.ID < id.String()
}

// PurgeOldScheduledEvents removes completed events (excluding pending and
// firing) that finished before cutoff. Completion is fired_at (set for fired,
// expired and failed events); an event with no fired_at (a cancelled one)
// falls back to created. So an event scheduled far ahead keeps its outcome for
// the full period after it fires (ptone/scion#4517).
//
// The scheduled exec run of each purged event (ptone/scion#7883) is deleted
// in the same transaction, before the events, by the same predicate; no
// cascade is relied on.
func (s *ScheduleStore) PurgeOldScheduledEvents(ctx context.Context, cutoff time.Time) (int, error) {
	purgeable := []predicate.ScheduledEvent{
		scheduledevent.StatusNotIn(store.ScheduledEventPending, store.ScheduledEventFiring, store.ScheduledEventWaiting),
		scheduledevent.Or(
			scheduledevent.FiredAtLT(cutoff),
			scheduledevent.And(
				scheduledevent.FiredAtIsNil(),
				scheduledevent.CreatedLT(cutoff),
			),
		),
	}
	var n int
	err := runInEntTx(ctx, s.client, s.inTx, func(c *ent.Client) error {
		ids, err := c.ScheduledEvent.Query().Where(purgeable...).IDs(ctx)
		if err != nil {
			return err
		}
		for start := 0; start < len(ids); start += scheduledExecRunsByEventChunk {
			end := min(start+scheduledExecRunsByEventChunk, len(ids))
			chunk := ids[start:end]
			if _, err := c.ExecRunOutput.Delete().
				Where(
					execrunoutput.OwnerKindEQ(execrunoutput.OwnerKindScheduledExec),
					execrunoutput.IDIn(chunk...),
				).
				Exec(ctx); err != nil {
				return err
			}
			if _, err := c.ScheduledExecRun.Delete().Where(scheduledexecrun.EventIDIn(chunk...)).Exec(ctx); err != nil {
				return err
			}
			deleted, err := c.ScheduledEvent.Delete().
				Where(append([]predicate.ScheduledEvent{scheduledevent.IDIn(chunk...)}, purgeable...)...).
				Exec(ctx)
			if err != nil {
				return err
			}
			n += deleted
		}
		if _, err := c.ScheduledExecPollCursor.Delete().
			Where(scheduledexecpollcursor.LastPolledAtLT(cutoff.UTC())).
			Exec(ctx); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// ============================================================================
// Dialect-aware claim helper
// ============================================================================

// skipLockedIDs runs the claim SELECT described by apply and returns the ids of
// the matching rows. On Postgres it issues `SELECT id ... FOR UPDATE SKIP
// LOCKED` inside a short transaction so concurrent replicas receive disjoint
// row sets; the caller then transitions the claimed rows to their next state.
// On SQLite (and any non-Postgres dialect) it degrades to a plain `SELECT id`,
// which is correct for the single-writer backend that has no SKIP LOCKED
// support.
func (s *ScheduleStore) skipLockedIDs(ctx context.Context, table string, apply func(*entsql.Selector)) ([]uuid.UUID, error) {
	drv := s.client.Driver()
	d := drv.Dialect()

	builder := entsql.Dialect(d)
	selector := builder.Select(genericIDColumn).From(builder.Table(table))
	apply(selector)
	if d == dialect.Postgres {
		selector.ForUpdate(entsql.WithLockAction(entsql.SkipLocked))
	}

	query, args := selector.Query()

	if d == dialect.Postgres {
		return s.queryIDsTx(ctx, drv, query, args)
	}
	return s.queryIDs(ctx, drv, query, args)
}

// genericIDColumn is the primary-key column shared by all ported tables.
const genericIDColumn = "id"

// queryIDs runs the claim SELECT directly (no surrounding transaction). Used for
// dialects that do not support row-level locking.
func (s *ScheduleStore) queryIDs(ctx context.Context, drv interface {
	Query(context.Context, string, any, any) error
}, query string, args []any) ([]uuid.UUID, error) {
	rows := &entsql.Rows{}
	if err := drv.Query(ctx, query, args, rows); err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanUUIDRows(rows)
}

// queryIDsTx runs the SKIP LOCKED claim SELECT within a transaction so the row
// locks are held while the disjoint id set is materialized.
func (s *ScheduleStore) queryIDsTx(ctx context.Context, drv interface {
	Tx(context.Context) (dialect.Tx, error)
}, query string, args []any) ([]uuid.UUID, error) {
	tx, err := drv.Tx(ctx)
	if err != nil {
		return nil, err
	}
	rows := &entsql.Rows{}
	if err := tx.Query(ctx, query, args, rows); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	ids, scanErr := scanUUIDRows(rows)
	_ = rows.Close()
	if scanErr != nil {
		_ = tx.Rollback()
		return nil, scanErr
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

// scanUUIDRows scans a single-column id result set into a slice of UUIDs.
func scanUUIDRows(rows *entsql.Rows) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, nil
}
