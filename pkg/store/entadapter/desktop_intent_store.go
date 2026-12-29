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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/desktopcreateintent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/predicate"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// guardPredicates converts a write guard into row predicates. A nil guard
// adds none. A guard with no permitted statuses matches nothing, so a caller
// can never build an unconditional write by forgetting the source states.
func guardPredicates(g *store.DesktopWriteGuard) []predicate.Desktop {
	if g == nil {
		return nil
	}
	preds := []predicate.Desktop{
		desktop.DeletedAtIsNil(),
		desktop.AllocationIDEQ(g.AllocationID),
		desktop.IncarnationEQ(g.Incarnation),
		desktop.OperationIDEQ(g.OperationID),
		desktop.StatusIn(g.PermittedStatuses...),
	}
	if len(g.PermittedStatuses) == 0 {
		preds = append(preds, desktop.StatusEQ("\x00none"))
	}
	if g.ExpectedRevision != 0 {
		preds = append(preds, desktop.RevisionEQ(g.ExpectedRevision))
	}
	if !g.AllowQuarantined {
		preds = append(preds, desktop.QuarantinedEQ(false))
	}
	return preds
}

func entIntentToStore(e *ent.DesktopCreateIntent) *store.DesktopCreateIntent {
	return &store.DesktopCreateIntent{
		ID:             e.ID,
		ProjectID:      e.ProjectID,
		CallerKind:     e.CallerKind,
		CallerID:       e.CallerID,
		RequestID:      e.RequestID,
		ParamsHash:     e.ParamsHash,
		ParamsJSON:     e.ParamsJSON,
		DesktopID:      e.DesktopID,
		AllocationID:   e.AllocationID,
		Incarnation:    e.Incarnation,
		BrokerID:       e.BrokerID,
		TargetID:       e.TargetID,
		DesiredState:   e.DesiredState,
		CapacityIntent: e.CapacityIntent,
		FailureCode:    e.FailureCode,
		FailureStatus:  e.FailureStatus,
		CreatedAt:      e.CreatedAt,
		UpdatedAt:      e.UpdatedAt,
	}
}

// GetDesktopCreateIntent looks an intent up by its unique request key.
func (s *DesktopStore) GetDesktopCreateIntent(ctx context.Context, projectID, callerKind, callerID, requestID string) (*store.DesktopCreateIntent, error) {
	row, err := s.client.DesktopCreateIntent.Query().
		Where(
			desktopcreateintent.ProjectIDEQ(projectID),
			desktopcreateintent.CallerKindEQ(callerKind),
			desktopcreateintent.CallerIDEQ(callerID),
			desktopcreateintent.RequestIDEQ(requestID),
		).Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entIntentToStore(row), nil
}

// GetDesktopCreateIntentByDesktop looks an intent up by desktop ID.
func (s *DesktopStore) GetDesktopCreateIntentByDesktop(ctx context.Context, desktopID string) (*store.DesktopCreateIntent, error) {
	row, err := s.client.DesktopCreateIntent.Query().
		Where(desktopcreateintent.DesktopIDEQ(desktopID)).Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entIntentToStore(row), nil
}

// BeginDesktopCreate persists the intent, its provisioning Desktop row and the
// creator Owner participant in one transaction. A concurrent or repeated
// submission under the same request key loses on the unique index and
// receives the winner's intent with created=false.
func (s *DesktopStore) BeginDesktopCreate(ctx context.Context, in *store.DesktopCreateIntent, d *store.Desktop, owner *store.DesktopParticipant) (*store.DesktopCreateIntent, bool, error) {
	if in == nil || d == nil || owner == nil {
		return nil, false, fmt.Errorf("%w: intent, desktop and owner are required", store.ErrInvalidInput)
	}
	if in.ID == "" || in.ProjectID == "" || in.CallerKind == "" || in.CallerID == "" || in.RequestID == "" ||
		in.ParamsHash == "" || in.DesktopID == "" || in.AllocationID == "" || in.BrokerID == "" {
		return nil, false, fmt.Errorf("%w: incomplete create intent", store.ErrInvalidInput)
	}
	if d.ID != in.DesktopID || d.AllocationID != in.AllocationID || d.OperationID != in.ID ||
		d.ProjectID != in.ProjectID || d.Status != store.DesktopStatusProvisioning {
		return nil, false, fmt.Errorf("%w: desktop row does not match its create intent", store.ErrInvalidInput)
	}
	if in.Incarnation <= 0 {
		in.Incarnation = 1
	}
	d.Incarnation = in.Incarnation
	if in.DesiredState == "" {
		in.DesiredState = store.DesktopIntentDesiredRunning
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	in.CreatedAt, in.UpdatedAt = now, now

	err := s.withDesktopTx(ctx, func(c *ent.Client) error {
		tx := &DesktopStore{client: c, inTx: true}
		if _, err := c.DesktopCreateIntent.Create().
			SetID(in.ID).
			SetProjectID(in.ProjectID).
			SetCallerKind(in.CallerKind).
			SetCallerID(in.CallerID).
			SetRequestID(in.RequestID).
			SetParamsHash(in.ParamsHash).
			SetParamsJSON(in.ParamsJSON).
			SetDesktopID(in.DesktopID).
			SetAllocationID(in.AllocationID).
			SetIncarnation(in.Incarnation).
			SetBrokerID(in.BrokerID).
			SetTargetID(in.TargetID).
			SetDesiredState(in.DesiredState).
			SetCapacityIntent(in.CapacityIntent).
			SetCreatedAt(now).
			SetUpdatedAt(now).
			Save(ctx); err != nil {
			return mapError(err)
		}
		if err := tx.CreateDesktop(ctx, d); err != nil {
			return err
		}
		owner.DesktopID = d.ID
		return tx.UpsertDesktopParticipant(ctx, owner)
	})
	if err == nil {
		return in, true, nil
	}
	if !errors.Is(err, store.ErrAlreadyExists) {
		return nil, false, err
	}
	// Lost the race (or a retry): the winner's intent is authoritative. The
	// transaction rolled back, so none of this attempt's rows exist.
	winner, getErr := s.GetDesktopCreateIntent(ctx, in.ProjectID, in.CallerKind, in.CallerID, in.RequestID)
	if getErr != nil {
		return nil, false, err
	}
	return winner, false, nil
}

// TransitionDesktop applies a guarded lifecycle transition (see
// store.DesktopWriteGuard). Deletion precedence: a deleting or deleted row is
// never changed by a guarded writer.
func (s *DesktopStore) TransitionDesktop(ctx context.Context, id string, guard store.DesktopWriteGuard, t store.DesktopTransition) (*store.Desktop, error) {
	if id == "" {
		return nil, store.ErrNotFound
	}
	if guard.AllocationID == "" || guard.Incarnation <= 0 || len(guard.PermittedStatuses) == 0 {
		return nil, fmt.Errorf("%w: guard requires allocation, incarnation and permitted source states", store.ErrInvalidInput)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	var out *store.Desktop
	err := s.withDesktopTx(ctx, func(c *ent.Client) error {
		q := c.Desktop.Update().
			Where(desktop.IDEQ(id)).
			Where(guardPredicates(&guard)...).
			AddRevision(1).
			SetUpdatedAt(now)
		if t.Status != "" {
			q = q.SetStatus(t.Status)
		}
		if t.DispatchState != "" {
			q = q.SetDispatchState(t.DispatchState)
		}
		if t.NewIncarnation != 0 {
			if t.NewIncarnation <= guard.Incarnation {
				return fmt.Errorf("%w: incarnation must advance", store.ErrInvalidInput)
			}
			q = q.SetIncarnation(t.NewIncarnation)
		}
		if t.NewSessionGeneration != 0 {
			q = q.Where(desktop.SessionGenerationLT(t.NewSessionGeneration)).SetSessionGeneration(t.NewSessionGeneration)
		}
		if t.Quarantine != nil {
			q = q.SetQuarantined(*t.Quarantine)
			if *t.Quarantine {
				q = q.SetQuarantineReason(t.QuarantineReason)
			} else {
				q = q.SetQuarantineReason("")
			}
		}
		affected, err := q.Save(ctx)
		if err != nil {
			return mapError(err)
		}
		if affected == 0 {
			cur, getErr := c.Desktop.Get(ctx, id)
			if getErr != nil {
				return mapError(getErr)
			}
			if cur.DeletedAt != nil {
				return store.ErrNotFound
			}
			return fmt.Errorf("%w: desktop %s guard not satisfied (status=%s revision=%d)",
				store.ErrVersionConflict, id, cur.Status, cur.Revision)
		}
		if t.Status == store.DesktopStatusError || t.Status == store.DesktopStatusDeleting || t.Status == store.DesktopStatusDeleted {
			if _, err := revokeGuestBindingsTx(ctx, c, id, "", "launch ended: "+t.Status, now); err != nil {
				return err
			}
		}
		if t.FailureCode != "" {
			if _, err := c.DesktopCreateIntent.Update().
				Where(desktopcreateintent.DesktopIDEQ(id)).
				SetFailureCode(t.FailureCode).
				SetFailureStatus(t.FailureStatus).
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

// AdvanceDesktopSessionGenerationGuarded raises session_generation to newGen
// only when guard holds and newGen is strictly greater; it does not bump the
// lifecycle revision (a heartbeat is not a lifecycle transition).
func (s *DesktopStore) AdvanceDesktopSessionGenerationGuarded(ctx context.Context, id string, guard store.DesktopWriteGuard, newGen int64) (*store.Desktop, bool, error) {
	if id == "" {
		return nil, false, store.ErrNotFound
	}
	if guard.AllocationID == "" || newGen <= 0 {
		return nil, false, fmt.Errorf("%w: allocation id and positive session generation required", store.ErrInvalidInput)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	affected, err := s.client.Desktop.Update().
		Where(desktop.IDEQ(id), desktop.SessionGenerationLT(newGen)).
		Where(guardPredicates(&guard)...).
		SetSessionGeneration(newGen).
		SetUpdatedAt(now).
		Save(ctx)
	if err != nil {
		return nil, false, mapError(err)
	}
	row, err := s.client.Desktop.Get(ctx, id)
	if err != nil {
		return nil, false, mapError(err)
	}
	if row.DeletedAt != nil {
		return nil, false, store.ErrNotFound
	}
	return entDesktopToStore(row), affected > 0, nil
}
