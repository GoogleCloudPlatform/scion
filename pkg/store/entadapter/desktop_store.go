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
	"fmt"
	"sort"
	"time"

	"entgo.io/ent/dialect"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/desktopcreateintent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/desktopparticipant"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// DesktopStore implements store.DesktopStore using Ent.
type DesktopStore struct {
	client *ent.Client
	inTx   bool
}

// NewDesktopStore constructs a new DesktopStore.
func NewDesktopStore(client *ent.Client) *DesktopStore {
	return &DesktopStore{client: client}
}

func entDesktopToStore(e *ent.Desktop) *store.Desktop {
	return &store.Desktop{
		ID:                  e.ID,
		ProjectID:           e.ProjectID,
		Name:                e.Name,
		Status:              e.Status,
		BrokerID:            e.BrokerID,
		TargetID:            e.TargetID,
		AllocationID:        e.AllocationID,
		SessionGeneration:   e.SessionGeneration,
		ControlGeneration:   e.ControlGeneration,
		ActiveOperatorID:    e.ActiveOperatorID,
		ActiveOperatorKind:  e.ActiveOperatorKind,
		PendingOperatorID:   e.PendingOperatorID,
		PendingOperatorKind: e.PendingOperatorKind,
		ControlPaused:       e.ControlPaused,
		CapacityReleased:    e.CapacityReleased,
		CreatedByID:         e.CreatedByID,
		Incarnation:         e.Incarnation,
		OperationID:         e.OperationID,
		Revision:            e.Revision,
		DispatchState:       e.DispatchState,
		Quarantined:         e.Quarantined,
		QuarantineReason:    e.QuarantineReason,
		CreatedAt:           e.CreatedAt,
		UpdatedAt:           e.UpdatedAt,
		DeletedAt:           e.DeletedAt,
	}
}

func entDesktopParticipantToStore(e *ent.DesktopParticipant) *store.DesktopParticipant {
	return &store.DesktopParticipant{
		ID:            e.ID,
		DesktopID:     e.DesktopID,
		PrincipalID:   e.PrincipalID,
		PrincipalKind: e.PrincipalKind,
		Role:          e.Role,
		GrantSource:   e.GrantSource,
		CreatedAt:     e.CreatedAt,
		UpdatedAt:     e.UpdatedAt,
	}
}

// CreateDesktop inserts a new Desktop record.
func (s *DesktopStore) CreateDesktop(ctx context.Context, d *store.Desktop) error {
	if d == nil || d.ProjectID == "" || d.Name == "" {
		return fmt.Errorf("%w: project_id and name are required", store.ErrInvalidInput)
	}
	if d.ID == "" {
		d.ID = uuid.NewString()
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if d.CreatedAt.IsZero() {
		d.CreatedAt = now
	} else {
		d.CreatedAt = d.CreatedAt.UTC().Truncate(time.Microsecond)
	}
	d.UpdatedAt = now
	if d.Status == "" {
		d.Status = store.DesktopStatusProvisioning
	}
	if d.SessionGeneration <= 0 {
		d.SessionGeneration = 1
	}
	if d.ControlGeneration <= 0 {
		d.ControlGeneration = 1
	}
	if d.Incarnation <= 0 {
		d.Incarnation = 1
	}
	if d.Revision <= 0 {
		d.Revision = 1
	}
	if d.DispatchState == "" {
		d.DispatchState = store.DesktopDispatchNone
	}

	b := s.client.Desktop.Create().
		SetID(d.ID).
		SetProjectID(d.ProjectID).
		SetName(d.Name).
		SetStatus(d.Status).
		SetBrokerID(d.BrokerID).
		SetTargetID(d.TargetID).
		SetAllocationID(d.AllocationID).
		SetSessionGeneration(d.SessionGeneration).
		SetControlGeneration(d.ControlGeneration).
		SetActiveOperatorID(d.ActiveOperatorID).
		SetActiveOperatorKind(d.ActiveOperatorKind).
		SetPendingOperatorID(d.PendingOperatorID).
		SetPendingOperatorKind(d.PendingOperatorKind).
		SetControlPaused(d.ControlPaused).
		SetCapacityReleased(d.CapacityReleased).
		SetCreatedByID(d.CreatedByID).
		SetIncarnation(d.Incarnation).
		SetOperationID(d.OperationID).
		SetRevision(d.Revision).
		SetDispatchState(d.DispatchState).
		SetQuarantined(d.Quarantined).
		SetQuarantineReason(d.QuarantineReason).
		SetCreatedAt(d.CreatedAt).
		SetUpdatedAt(d.UpdatedAt)
	if d.DeletedAt != nil {
		t := d.DeletedAt.UTC().Truncate(time.Microsecond)
		b = b.SetDeletedAt(t)
	}
	row, err := b.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	*d = *entDesktopToStore(row)
	return nil
}

// GetDesktop retrieves a Desktop by ID (including soft-deleted rows so callers
// can inspect deletion state or enforce idempotent deletes).
func (s *DesktopStore) GetDesktop(ctx context.Context, id string) (*store.Desktop, error) {
	if id == "" {
		return nil, store.ErrNotFound
	}
	row, err := s.client.Desktop.Get(ctx, id)
	if err != nil {
		return nil, mapError(err)
	}
	return entDesktopToStore(row), nil
}

// ListDesktopsByProject lists non-deleted Desktops in projectID ordered by
// creation time ascending.
func (s *DesktopStore) ListDesktopsByProject(ctx context.Context, projectID string) ([]*store.Desktop, error) {
	if projectID == "" {
		return nil, fmt.Errorf("%w: project_id is required", store.ErrInvalidInput)
	}
	rows, err := s.client.Desktop.Query().
		Where(
			desktop.ProjectIDEQ(projectID),
			desktop.DeletedAtIsNil(),
		).
		Order(ent.Asc(desktop.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.Desktop, 0, len(rows))
	for _, r := range rows {
		out = append(out, entDesktopToStore(r))
	}
	return out, nil
}

// ListDesktopsByBroker returns the desktops pinned to brokerID whose
// capacity_released is false, deleted or not, oldest first.
func (s *DesktopStore) ListDesktopsByBroker(ctx context.Context, brokerID string) ([]*store.Desktop, error) {
	if brokerID == "" {
		return nil, fmt.Errorf("%w: broker_id is required", store.ErrInvalidInput)
	}
	rows, err := s.client.Desktop.Query().
		Where(
			desktop.BrokerIDEQ(brokerID),
			desktop.CapacityReleased(false),
			// A create the Hub recorded but has not yet admitted (provisioning,
			// nothing dispatched) holds no broker capacity: reconciliation must
			// not charge it on its own, or it would slip past the admission
			// check that decides whether it may charge at all.
			desktop.Not(desktop.And(
				desktop.StatusEQ(store.DesktopStatusProvisioning),
				desktop.DispatchStateEQ(store.DesktopDispatchNone),
				desktop.OperationIDNEQ(""),
			)),
		).
		Order(ent.Asc(desktop.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.Desktop, 0, len(rows))
	for _, r := range rows {
		out = append(out, entDesktopToStore(r))
	}
	return out, nil
}

// CommitDesktopControl atomically commits active/pending operator and pause
// state ONLY when control_generation == expectedGen, pending_operator_id ==
// expectedPending, and deleted_at IS NULL. It never touches deleted_at or
// control_generation.
func (s *DesktopStore) CommitDesktopControl(ctx context.Context, id string, expectedGen int64, expectedPending string, update store.DesktopControlUpdate) (*store.Desktop, error) {
	if id == "" {
		return nil, store.ErrNotFound
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	q := s.client.Desktop.Update().
		Where(
			desktop.IDEQ(id),
			desktop.DeletedAtIsNil(),
			desktop.ControlGenerationEQ(expectedGen),
			desktop.PendingOperatorIDEQ(expectedPending),
			desktop.ControlPausedEQ(true),
			desktop.ActiveOperatorIDEQ(""),
		).
		Where(guardPredicates(update.Guard)...).
		SetActiveOperatorID(update.ActiveOperatorID).
		SetActiveOperatorKind(update.ActiveOperatorKind).
		SetPendingOperatorID(update.PendingOperatorID).
		SetPendingOperatorKind(update.PendingOperatorKind).
		SetControlPaused(update.ControlPaused).
		SetUpdatedAt(now)
	if update.Status != "" {
		q = q.SetStatus(update.Status)
	}
	affected, err := q.Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if affected == 0 {
		cur, getErr := s.client.Desktop.Get(ctx, id)
		if getErr != nil {
			return nil, mapError(getErr)
		}
		if cur.DeletedAt != nil {
			return nil, store.ErrNotFound
		}
		return nil, fmt.Errorf("%w: desktop control generation moved before commit (expected %d, current %d)",
			store.ErrVersionConflict, expectedGen, cur.ControlGeneration)
	}
	row, err := s.client.Desktop.Get(ctx, id)
	if err != nil {
		return nil, mapError(err)
	}
	return entDesktopToStore(row), nil
}

// SyncDesktopControlGeneration atomically advances control_generation from
// expectedGen directly to targetGen (requiring targetGen > expectedGen and
// deleted_at IS NULL) and applies update.
func (s *DesktopStore) SyncDesktopControlGeneration(ctx context.Context, id string, expectedGen, targetGen int64, update store.DesktopControlUpdate) (*store.Desktop, error) {
	if id == "" {
		return nil, store.ErrNotFound
	}
	if targetGen <= expectedGen {
		return nil, fmt.Errorf("%w: target control generation %d must exceed expected %d",
			store.ErrInvalidInput, targetGen, expectedGen)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	q := s.client.Desktop.Update().
		Where(
			desktop.IDEQ(id),
			desktop.DeletedAtIsNil(),
			desktop.ControlGenerationEQ(expectedGen),
			desktop.ControlGenerationLT(targetGen),
		).
		Where(guardPredicates(update.Guard)...).
		SetControlGeneration(targetGen).
		SetActiveOperatorID(update.ActiveOperatorID).
		SetActiveOperatorKind(update.ActiveOperatorKind).
		SetPendingOperatorID(update.PendingOperatorID).
		SetPendingOperatorKind(update.PendingOperatorKind).
		SetControlPaused(update.ControlPaused).
		SetUpdatedAt(now)
	if update.Status != "" {
		q = q.SetStatus(update.Status)
	}
	affected, err := q.Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if affected == 0 {
		cur, getErr := s.client.Desktop.Get(ctx, id)
		if getErr != nil {
			return nil, mapError(getErr)
		}
		if cur.DeletedAt != nil {
			return nil, store.ErrNotFound
		}
		return nil, fmt.Errorf("%w: desktop control generation moved (expected %d, current %d)",
			store.ErrVersionConflict, expectedGen, cur.ControlGeneration)
	}
	row, err := s.client.Desktop.Get(ctx, id)
	if err != nil {
		return nil, mapError(err)
	}
	return entDesktopToStore(row), nil
}

// AdvanceDesktopControl performs an atomic conditional compare-and-swap on
// control_generation == expectedGen, incrementing control_generation by 1.
// Competing concurrent take/pass/pause requests against the same expectedGen
// cannot both win: the loser receives store.ErrVersionConflict.
func (s *DesktopStore) AdvanceDesktopControl(ctx context.Context, id string, expectedGen int64, update store.DesktopControlUpdate) (*store.Desktop, error) {
	if id == "" {
		return nil, store.ErrNotFound
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	q := s.client.Desktop.Update().
		Where(
			desktop.IDEQ(id),
			desktop.DeletedAtIsNil(),
			desktop.ControlGenerationEQ(expectedGen),
		).
		Where(guardPredicates(update.Guard)...)
	if update.RequireUnoccupied {
		q = q.Where(
			desktop.ControlPausedEQ(true),
			desktop.ActiveOperatorIDEQ(""),
			desktop.PendingOperatorIDEQ(""),
		)
	}
	if update.RequireActiveOperatorID != "" {
		q = q.Where(
			desktop.ControlPausedEQ(false),
			desktop.ActiveOperatorIDEQ(update.RequireActiveOperatorID),
			desktop.PendingOperatorIDEQ(""),
		)
	}
	q = q.
		SetControlGeneration(expectedGen + 1).
		SetActiveOperatorID(update.ActiveOperatorID).
		SetActiveOperatorKind(update.ActiveOperatorKind).
		SetPendingOperatorID(update.PendingOperatorID).
		SetPendingOperatorKind(update.PendingOperatorKind).
		SetControlPaused(update.ControlPaused).
		SetUpdatedAt(now)
	if update.Status != "" {
		q = q.SetStatus(update.Status)
	}
	affected, err := q.Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if affected == 0 {
		// Distinguish not-found/deleted from concurrent version conflict.
		cur, getErr := s.client.Desktop.Get(ctx, id)
		if getErr != nil {
			return nil, mapError(getErr)
		}
		if cur.DeletedAt != nil {
			return nil, store.ErrNotFound
		}
		return nil, fmt.Errorf("%w: desktop control generation moved (expected %d, current %d)",
			store.ErrVersionConflict, expectedGen, cur.ControlGeneration)
	}
	row, err := s.client.Desktop.Get(ctx, id)
	if err != nil {
		return nil, mapError(err)
	}
	return entDesktopToStore(row), nil
}

// MarkDesktopDeleting atomically transitions a desktop into deleting state
// (setting deleted_at when unset, clearing operators, pausing control) without
// prematurely setting capacity_released=true so broker teardown can be retried
// if the broker was temporarily unreachable.
func (s *DesktopStore) MarkDesktopDeleting(ctx context.Context, id string, deletedAt time.Time) (*store.Desktop, error) {
	if id == "" {
		return nil, store.ErrNotFound
	}
	now := deletedAt.UTC().Truncate(time.Microsecond)
	if now.IsZero() {
		now = time.Now().UTC().Truncate(time.Microsecond)
	}
	var out *store.Desktop
	err := s.withDesktopTx(ctx, func(c *ent.Client) error {
		// First transition from active (deleted_at IS NULL) to deleting.
		// Deletion wins over every other writer: the intent's desired state
		// moves to deleted in the same transaction and never returns.
		affected, err := c.Desktop.Update().
			Where(
				desktop.IDEQ(id),
				desktop.DeletedAtIsNil(),
			).
			SetStatus(store.DesktopStatusDeleting).
			SetDeletedAt(now).
			SetControlPaused(true).
			SetActiveOperatorID("").
			SetActiveOperatorKind("").
			SetPendingOperatorID("").
			SetPendingOperatorKind("").
			AddRevision(1).
			SetUpdatedAt(now).
			Save(ctx)
		if err != nil {
			return mapError(err)
		}
		if affected > 0 {
			// Pending and active guest authority ends with the decision.
			if _, err := revokeGuestBindingsTx(ctx, c, id, "", "desktop deleting", now); err != nil {
				return err
			}
			// A desktop that may hold a physical resource is quarantined
			// until its teardown is confirmed (MarkDesktopCapacityReleased
			// clears it); only rows that provably never dispatched are not.
			if _, err := c.Desktop.Update().
				Where(
					desktop.IDEQ(id),
					desktop.Or(
						desktop.OperationIDEQ(""),
						desktop.DispatchStateIn(store.DesktopDispatchAttempted, store.DesktopDispatchConfirmed),
					),
				).
				SetQuarantined(true).
				SetQuarantineReason("teardown not yet confirmed").
				Save(ctx); err != nil {
				return mapError(err)
			}
			if _, err := c.DesktopCreateIntent.Update().
				Where(desktopcreateintent.DesktopIDEQ(id)).
				SetDesiredState(store.DesktopIntentDesiredDeleted).
				SetUpdatedAt(now).
				Save(ctx); err != nil {
				return mapError(err)
			}
		}
		row, err := c.Desktop.Get(ctx, id)
		if err != nil {
			return mapError(err)
		}
		out = entDesktopToStore(row)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// MarkDesktopCapacityReleased atomically marks status=deleted and
// capacity_released=true after broker teardown is confirmed.
func (s *DesktopStore) MarkDesktopCapacityReleased(ctx context.Context, id string) (*store.Desktop, bool, error) {
	if id == "" {
		return nil, false, store.ErrNotFound
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	affected, err := s.client.Desktop.Update().
		Where(
			desktop.IDEQ(id),
			desktop.DeletedAtNotNil(),
			desktop.CapacityReleasedEQ(false),
		).
		SetStatus(store.DesktopStatusDeleted).
		SetControlPaused(true).
		SetActiveOperatorID("").
		SetActiveOperatorKind("").
		SetPendingOperatorID("").
		SetPendingOperatorKind("").
		SetCapacityReleased(true).
		SetQuarantined(false).
		SetQuarantineReason("").
		AddRevision(1).
		SetUpdatedAt(now).
		Save(ctx)
	if err != nil {
		return nil, false, mapError(err)
	}
	row, err := s.client.Desktop.Get(ctx, id)
	if err != nil {
		return nil, false, mapError(err)
	}
	return entDesktopToStore(row), affected == 1, nil
}

func (s *DesktopStore) withDesktopTx(ctx context.Context, fn func(c *ent.Client) error) error {
	if s.inTx {
		return fn(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return mapError(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx.Client()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return mapError(err)
	}
	return nil
}

// lockDesktopRowTx acquires an exclusive row-level serialization lock on
// desktopID within c: SELECT ... FOR UPDATE on Postgres, and an immediate
// write-first touch on SQLite so concurrent participant mutations serialize
// cleanly without deferred-read upgrade conflicts.
func (s *DesktopStore) lockDesktopRowTx(ctx context.Context, c *ent.Client, desktopID string, now time.Time) (*ent.Desktop, error) {
	if s.client.Driver().Dialect() == dialect.Postgres {
		row, err := c.Desktop.Query().
			Where(desktop.IDEQ(desktopID)).
			ForUpdate().
			Only(ctx)
		if err != nil {
			return nil, mapError(err)
		}
		return row, nil
	}
	affected, err := c.Desktop.Update().
		Where(desktop.IDEQ(desktopID)).
		SetUpdatedAt(now).
		Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if affected == 0 {
		return nil, store.ErrNotFound
	}
	row, err := c.Desktop.Get(ctx, desktopID)
	if err != nil {
		return nil, mapError(err)
	}
	return row, nil
}

// hasOtherEligibleOwnerTx reports whether desktopID has at least one Owner
// participant other than excludePrincipalID that satisfies isEligibleOwner
// (or any other stored Owner row when isEligibleOwner is nil). Callers must
// hold the desktop row lock in c.
func (s *DesktopStore) hasOtherEligibleOwnerTx(
	ctx context.Context,
	c *ent.Client,
	desktopID, excludePrincipalID string,
	isEligibleOwner store.DesktopOwnerEligibilityFunc,
) (bool, error) {
	if isEligibleOwner == nil {
		count, err := c.DesktopParticipant.Query().
			Where(
				desktopparticipant.DesktopIDEQ(desktopID),
				desktopparticipant.RoleEQ(store.DesktopRoleOwner),
				desktopparticipant.PrincipalIDNEQ(excludePrincipalID),
			).
			Count(ctx)
		if err != nil {
			return false, mapError(err)
		}
		return count > 0, nil
	}
	others, err := c.DesktopParticipant.Query().
		Where(
			desktopparticipant.DesktopIDEQ(desktopID),
			desktopparticipant.RoleEQ(store.DesktopRoleOwner),
			desktopparticipant.PrincipalIDNEQ(excludePrincipalID),
		).
		All(ctx)
	if err != nil {
		return false, mapError(err)
	}
	for _, row := range others {
		eligible, checkErr := isEligibleOwner(ctx, entDesktopParticipantToStore(row))
		if checkErr != nil {
			return false, checkErr
		}
		if eligible {
			return true, nil
		}
	}
	return false, nil
}

// UpsertDesktopParticipant creates or updates a participant's role on a Desktop.
// Serializes on the desktop row and rejects demoting the last remaining Owner
// with store.ErrLastDesktopOwner before mutating state.
func (s *DesktopStore) UpsertDesktopParticipant(ctx context.Context, p *store.DesktopParticipant) error {
	return s.UpsertDesktopParticipantWithOwnerCheck(ctx, p, nil)
}

// UpsertDesktopParticipantWithOwnerCheck creates or updates a participant's
// role on a Desktop while serializing on the desktop row. When demoting an
// existing Owner, it verifies inside the locked transaction that at least one
// other Owner participant satisfies isEligibleOwner (or exists when nil),
// returning store.ErrLastDesktopOwner without mutating state otherwise.
func (s *DesktopStore) UpsertDesktopParticipantWithOwnerCheck(
	ctx context.Context,
	p *store.DesktopParticipant,
	isEligibleOwner store.DesktopOwnerEligibilityFunc,
) error {
	if p == nil || p.DesktopID == "" || p.PrincipalID == "" {
		return fmt.Errorf("%w: desktop_id and principal_id are required", store.ErrInvalidInput)
	}
	if !store.IsValidDesktopRole(p.Role) {
		return fmt.Errorf("%w: invalid desktop role %q", store.ErrInvalidInput, p.Role)
	}
	if !store.IsValidDesktopPrincipalKind(p.PrincipalKind) {
		return fmt.Errorf("%w: invalid principal_kind %q", store.ErrInvalidInput, p.PrincipalKind)
	}
	if p.GrantSource == "" {
		p.GrantSource = "direct"
	}
	now := store.NextMonotonicTimestamp()

	var saved *ent.DesktopParticipant
	err := s.withDesktopTx(ctx, func(c *ent.Client) error {
		if _, err := s.lockDesktopRowTx(ctx, c, p.DesktopID, now); err != nil {
			return err
		}

		existing, err := c.DesktopParticipant.Query().
			Where(
				desktopparticipant.DesktopIDEQ(p.DesktopID),
				desktopparticipant.PrincipalIDEQ(p.PrincipalID),
			).
			Only(ctx)
		if err == nil {
			if existing.Role == store.DesktopRoleOwner && p.Role != store.DesktopRoleOwner {
				hasOther, checkErr := s.hasOtherEligibleOwnerTx(ctx, c, p.DesktopID, existing.PrincipalID, isEligibleOwner)
				if checkErr != nil {
					return checkErr
				}
				if !hasOther {
					return store.ErrLastDesktopOwner
				}
			}
			row, updErr := c.DesktopParticipant.UpdateOneID(existing.ID).
				SetPrincipalKind(p.PrincipalKind).
				SetRole(p.Role).
				SetGrantSource(p.GrantSource).
				SetUpdatedAt(now).
				Save(ctx)
			if updErr != nil {
				return mapError(updErr)
			}
			saved = row
			return nil
		}
		if !ent.IsNotFound(err) {
			return mapError(err)
		}

		if p.ID == "" {
			p.ID = uuid.NewString()
		}
		row, err := c.DesktopParticipant.Create().
			SetID(p.ID).
			SetDesktopID(p.DesktopID).
			SetPrincipalID(p.PrincipalID).
			SetPrincipalKind(p.PrincipalKind).
			SetRole(p.Role).
			SetGrantSource(p.GrantSource).
			SetCreatedAt(now).
			SetUpdatedAt(now).
			Save(ctx)
		if err != nil {
			return mapError(err)
		}
		saved = row
		return nil
	})
	if err != nil {
		return err
	}
	*p = *entDesktopParticipantToStore(saved)
	return nil
}

// GetDesktopParticipant retrieves one participant on desktopID.
func (s *DesktopStore) GetDesktopParticipant(ctx context.Context, desktopID, principalID string) (*store.DesktopParticipant, error) {
	if desktopID == "" || principalID == "" {
		return nil, store.ErrNotFound
	}
	row, err := s.client.DesktopParticipant.Query().
		Where(
			desktopparticipant.DesktopIDEQ(desktopID),
			desktopparticipant.PrincipalIDEQ(principalID),
		).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entDesktopParticipantToStore(row), nil
}

// ListDesktopParticipants lists all participants on desktopID ordered by
// creation time ascending.
func (s *DesktopStore) ListDesktopParticipants(ctx context.Context, desktopID string) ([]*store.DesktopParticipant, error) {
	if desktopID == "" {
		return nil, fmt.Errorf("%w: desktop_id is required", store.ErrInvalidInput)
	}
	rows, err := s.client.DesktopParticipant.Query().
		Where(desktopparticipant.DesktopIDEQ(desktopID)).
		Order(ent.Asc(desktopparticipant.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.DesktopParticipant, 0, len(rows))
	for _, r := range rows {
		out = append(out, entDesktopParticipantToStore(r))
	}
	return out, nil
}

// DeleteDesktopParticipantGuarded atomically removes a participant from
// desktopID, serializing on the desktop row and rejecting removal of the final
// remaining Owner with store.ErrLastDesktopOwner before mutating state.
func (s *DesktopStore) DeleteDesktopParticipantGuarded(ctx context.Context, desktopID, principalID string) error {
	return s.DeleteDesktopParticipantGuardedWithOwnerCheck(ctx, desktopID, principalID, nil)
}

// DeleteDesktopParticipantGuardedWithOwnerCheck atomically removes a
// participant from desktopID while serializing on the desktop row. When
// removing an Owner, it verifies inside the locked transaction that at least
// one other Owner participant satisfies isEligibleOwner (or exists when nil),
// returning store.ErrLastDesktopOwner without mutating state otherwise.
func (s *DesktopStore) DeleteDesktopParticipantGuardedWithOwnerCheck(
	ctx context.Context,
	desktopID, principalID string,
	isEligibleOwner store.DesktopOwnerEligibilityFunc,
) error {
	if desktopID == "" || principalID == "" {
		return store.ErrNotFound
	}
	now := store.NextMonotonicTimestamp()

	return s.withDesktopTx(ctx, func(c *ent.Client) error {
		if _, err := s.lockDesktopRowTx(ctx, c, desktopID, now); err != nil {
			return err
		}

		target, err := c.DesktopParticipant.Query().
			Where(
				desktopparticipant.DesktopIDEQ(desktopID),
				desktopparticipant.PrincipalIDEQ(principalID),
			).
			Only(ctx)
		if err != nil {
			return mapError(err)
		}
		if target.Role == store.DesktopRoleOwner {
			hasOther, checkErr := s.hasOtherEligibleOwnerTx(ctx, c, desktopID, target.PrincipalID, isEligibleOwner)
			if checkErr != nil {
				return checkErr
			}
			if !hasOther {
				return store.ErrLastDesktopOwner
			}
		}

		if err := c.DesktopParticipant.DeleteOneID(target.ID).Exec(ctx); err != nil {
			return mapError(err)
		}
		return nil
	})
}

// DeleteDesktopParticipant unconditionally removes a participant from
// desktopID, serializing on the desktop row without the last-owner guard
// (used for project access loss and principal deletion).
func (s *DesktopStore) DeleteDesktopParticipant(ctx context.Context, desktopID, principalID string) error {
	return s.DeleteDesktopParticipantBefore(ctx, desktopID, principalID, time.Time{})
}

// DeleteDesktopParticipantBefore removes a participant from desktopID only
// when its CreatedAt <= cutoff (or unconditionally when cutoff is zero),
// serializing on the desktop row without the last-owner guard.
func (s *DesktopStore) DeleteDesktopParticipantBefore(ctx context.Context, desktopID, principalID string, cutoff time.Time) error {
	if desktopID == "" || principalID == "" {
		return store.ErrNotFound
	}
	now := store.NextMonotonicTimestamp()

	return s.withDesktopTx(ctx, func(c *ent.Client) error {
		if _, err := s.lockDesktopRowTx(ctx, c, desktopID, now); err != nil {
			return err
		}

		del := c.DesktopParticipant.Delete().
			Where(
				desktopparticipant.DesktopIDEQ(desktopID),
				desktopparticipant.PrincipalIDEQ(principalID),
			)
		if !cutoff.IsZero() {
			del = del.Where(desktopparticipant.CreatedAtLTE(cutoff.UTC()))
		}
		affected, err := del.Exec(ctx)
		if err != nil {
			return mapError(err)
		}
		if affected == 0 {
			return store.ErrNotFound
		}
		return nil
	})
}

// ListDesktopParticipantProjects returns the sorted, deduplicated project IDs
// of live desktops on which principalID currently holds a participant row.
func (s *DesktopStore) ListDesktopParticipantProjects(ctx context.Context, principalID string) ([]string, error) {
	if principalID == "" {
		return nil, nil
	}
	parts, err := s.client.DesktopParticipant.Query().
		Where(desktopparticipant.PrincipalIDEQ(principalID)).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if len(parts) == 0 {
		return nil, nil
	}
	desktopIDSet := make(map[string]struct{}, len(parts))
	desktopIDs := make([]string, 0, len(parts))
	for _, p := range parts {
		if _, seen := desktopIDSet[p.DesktopID]; !seen {
			desktopIDSet[p.DesktopID] = struct{}{}
			desktopIDs = append(desktopIDs, p.DesktopID)
		}
	}
	desks, err := s.client.Desktop.Query().
		Where(
			desktop.IDIn(desktopIDs...),
			desktop.DeletedAtIsNil(),
		).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	projSet := make(map[string]struct{}, len(desks))
	projects := make([]string, 0, len(desks))
	for _, d := range desks {
		if d.ProjectID == "" {
			continue
		}
		if _, seen := projSet[d.ProjectID]; !seen {
			projSet[d.ProjectID] = struct{}{}
			projects = append(projects, d.ProjectID)
		}
	}
	sort.Strings(projects)
	return projects, nil
}

// DeleteDesktopParticipantsForPrincipal deletes participant rows for
// principalID across live desktops in projectID (or all projects when
// projectID is empty), bounded to CreatedAt <= cutoff when cutoff is non-zero.
func (s *DesktopStore) DeleteDesktopParticipantsForPrincipal(ctx context.Context, projectID, principalID string, cutoff time.Time) (int, []string, error) {
	if principalID == "" {
		return 0, nil, nil
	}
	now := store.NextMonotonicTimestamp()
	var totalDeleted int
	projSet := make(map[string]struct{})

	err := s.withDesktopTx(ctx, func(c *ent.Client) error {
		var desks []*ent.Desktop
		if projectID != "" {
			rows, qErr := c.Desktop.Query().
				Where(
					desktop.ProjectIDEQ(projectID),
					desktop.DeletedAtIsNil(),
				).
				Order(ent.Asc(desktop.FieldID)).
				All(ctx)
			if qErr != nil {
				return mapError(qErr)
			}
			desks = rows
		} else {
			parts, pErr := c.DesktopParticipant.Query().
				Where(desktopparticipant.PrincipalIDEQ(principalID)).
				All(ctx)
			if pErr != nil {
				return mapError(pErr)
			}
			if len(parts) == 0 {
				return nil
			}
			seen := make(map[string]struct{}, len(parts))
			ids := make([]string, 0, len(parts))
			for _, p := range parts {
				if _, ok := seen[p.DesktopID]; !ok {
					seen[p.DesktopID] = struct{}{}
					ids = append(ids, p.DesktopID)
				}
			}
			rows, qErr := c.Desktop.Query().
				Where(
					desktop.IDIn(ids...),
					desktop.DeletedAtIsNil(),
				).
				Order(ent.Asc(desktop.FieldID)).
				All(ctx)
			if qErr != nil {
				return mapError(qErr)
			}
			desks = rows
		}

		for _, d := range desks {
			if _, lErr := s.lockDesktopRowTx(ctx, c, d.ID, now); lErr != nil {
				if lErr == store.ErrNotFound {
					continue
				}
				return lErr
			}
			del := c.DesktopParticipant.Delete().
				Where(
					desktopparticipant.DesktopIDEQ(d.ID),
					desktopparticipant.PrincipalIDEQ(principalID),
				)
			if !cutoff.IsZero() {
				del = del.Where(desktopparticipant.CreatedAtLTE(cutoff.UTC()))
			}
			affected, dErr := del.Exec(ctx)
			if dErr != nil {
				return mapError(dErr)
			}
			if affected > 0 {
				totalDeleted += affected
				if d.ProjectID != "" {
					projSet[d.ProjectID] = struct{}{}
				}
			}
		}
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	projects := make([]string, 0, len(projSet))
	for pid := range projSet {
		projects = append(projects, pid)
	}
	sort.Strings(projects)
	return totalDeleted, projects, nil
}
