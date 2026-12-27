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
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/rolebinding"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/user"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/userpresencelease"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/userpresencestate"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	defaultPresenceMaxLeases     = 16
	defaultPresenceSweepBatchMax = 500

	// Presence trigger hysteresis windows (ptone/scion#12774 §3.7, POL-6).
	presenceAwayOfflineHysteresis = 10 * time.Minute
	presenceOfflineHysteresis     = 2 * time.Minute
)

// PresenceStore implements store.PresenceStore using Ent ORM.
// Exposed via (*CompositeStore).Presence() rather than embedded in store.Store.
type PresenceStore struct {
	client *ent.Client
	roles  *RoleStore
	inTx   bool
}

// NewPresenceStore constructs a PresenceStore bound to client.
func NewPresenceStore(client *ent.Client, roles *RoleStore) *PresenceStore {
	if roles == nil {
		roles = NewRoleStore(client)
	}
	return &PresenceStore{client: client, roles: roles}
}

func truncatePresenceTime(t time.Time) time.Time {
	return t.UTC().Truncate(time.Microsecond)
}

func presenceStateRank(st store.PresenceState) int {
	switch st {
	case store.PresenceStateActive:
		return 2
	case store.PresenceStateAway:
		return 1
	default:
		return 0
	}
}

func lockPresenceUser(ctx context.Context, client *ent.Client, userID string) error {
	if client.Driver().Dialect() != dialect.Postgres {
		return nil
	}
	var res entsql.Rows
	if err := client.Driver().Query(
		ctx,
		"SELECT pg_advisory_xact_lock($1, $2)",
		[]any{int32(store.LockUserPresenceUser), store.StableProjectHash(userID)},
		&res,
	); err != nil {
		return mapError(err)
	}
	return res.Close()
}

func tryLockPresenceSweep(ctx context.Context, client *ent.Client) (bool, error) {
	if client.Driver().Dialect() != dialect.Postgres {
		return true, nil
	}
	var rows entsql.Rows
	if err := client.Driver().Query(
		ctx,
		"SELECT pg_try_advisory_xact_lock($1)",
		[]any{int64(store.LockUserPresenceSweep)},
		&rows,
	); err != nil {
		return false, mapError(err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return false, rows.Err()
	}
	var acquired bool
	if err := rows.Scan(&acquired); err != nil {
		return false, err
	}
	return acquired, nil
}

func (s *PresenceStore) withTx(ctx context.Context, fn func(client *ent.Client) error) error {
	if s.inTx {
		return fn(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return markTransient(mapError(err))
	}
	defer func() {
		_ = tx.Rollback()
	}()
	if err := fn(tx.Client()); err != nil {
		return markTransient(err)
	}
	if err := tx.Commit(); err != nil {
		return markTransient(mapError(err))
	}
	return nil
}

func recomputePresenceStateTx(
	ctx context.Context,
	client *ent.Client,
	uid uuid.UUID,
	now time.Time,
	triggerEligible bool,
	onlineCooldown time.Duration,
) (store.PresenceTransition, error) {
	leases, err := client.UserPresenceLease.Query().
		Where(
			userpresencelease.UserIDEQ(uid),
			userpresencelease.ExpiresAtGT(now),
		).
		All(ctx)
	if err != nil {
		return store.PresenceTransition{}, mapError(err)
	}

	effective := store.PresenceStateOffline
	for _, l := range leases {
		st := store.PresenceState(l.State)
		if presenceStateRank(st) > presenceStateRank(effective) {
			effective = st
		}
	}

	existing, err := client.UserPresenceState.Get(ctx, uid)
	if err != nil && !ent.IsNotFound(err) {
		return store.PresenceTransition{}, mapError(err)
	}

	if existing == nil {
		// No materialized row yet. Only create one if the user is becoming
		// active/away (avoids writing an offline row for a never-seen user).
		if effective == store.PresenceStateOffline {
			return store.PresenceTransition{
				UserID:        uid.String(),
				PreviousState: store.PresenceStateOffline,
				CurrentState:  store.PresenceStateOffline,
				Changed:       false,
			}, nil
		}
		create := client.UserPresenceState.Create().
			SetID(uid).
			SetState(userpresencestate.State(effective)).
			SetStateChangedAt(now).
			SetUpdatedAt(now)
		var edge *store.PresenceTriggerEdge
		if triggerEligible && effective == store.PresenceStateActive {
			// Return pending online edge without committing debounced_online or
			// edge_seq yet; caller commits via CommitPresenceOnlineEdge after
			// durable enqueue succeeds.
			edge = &store.PresenceTriggerEdge{
				UserID:     uid.String(),
				Edge:       "online",
				EdgeSeq:    1,
				OccurredAt: now,
			}
		}
		if err := create.Exec(ctx); err != nil {
			return store.PresenceTransition{}, mapError(err)
		}
		return store.PresenceTransition{
			UserID:        uid.String(),
			PreviousState: store.PresenceStateOffline,
			CurrentState:  effective,
			Changed:       true,
			TriggerEdge:   edge,
		}, nil
	}

	prev := store.PresenceState(existing.State)
	stateChanged := prev != effective

	// Evaluate asymmetric trigger hysteresis on the materialized row.
	var (
		edge            *store.PresenceTriggerEdge
		hysteresisDirty bool
		setPendingAt    *time.Time
		clearPendingAt  bool
	)

	switch effective {
	case store.PresenceStateActive:
		if existing.DebouncedOnline {
			// Returning to active before pending_offline_at cancels the pending
			// offline edge with zero emitted edges.
			if existing.PendingOfflineAt != nil {
				clearPendingAt = true
				hysteresisDirty = true
			}
		} else if triggerEligible {
			cooldownSatisfied := existing.EdgeSeq == 0 || onlineCooldown <= 0 || now.Sub(existing.StateChangedAt) >= onlineCooldown
			if cooldownSatisfied {
				// Return pending online edge without committing debounced_online
				// or edge_seq yet; caller commits via CommitPresenceOnlineEdge
				// after durable enqueue succeeds. Keep state_changed_at until
				// commit so retries after a transient enqueue error are not
				// blocked by the online cooldown.
				edge = &store.PresenceTriggerEdge{
					UserID:     uid.String(),
					Edge:       "online",
					EdgeSeq:    existing.EdgeSeq + 1,
					OccurredAt: now,
				}
			}
		}
	case store.PresenceStateAway:
		if existing.DebouncedOnline && (existing.PendingOfflineAt == nil || prev == store.PresenceStateOffline) {
			deadline := truncatePresenceTime(now.Add(presenceAwayOfflineHysteresis))
			setPendingAt = &deadline
			hysteresisDirty = true
		}
	case store.PresenceStateOffline:
		if existing.DebouncedOnline {
			candidate := truncatePresenceTime(now.Add(presenceOfflineHysteresis))
			if existing.PendingOfflineAt == nil || candidate.Before(*existing.PendingOfflineAt) {
				setPendingAt = &candidate
				hysteresisDirty = true
			}
		}
	}

	if !stateChanged && !hysteresisDirty {
		// Steady-state heartbeat: skip writing user_presence_states.
		return store.PresenceTransition{
			UserID:        uid.String(),
			PreviousState: prev,
			CurrentState:  effective,
			Changed:       false,
			TriggerEdge:   edge,
		}, nil
	}

	upd := client.UserPresenceState.UpdateOneID(uid).SetUpdatedAt(now)
	if stateChanged {
		upd = upd.SetState(userpresencestate.State(effective))
		if edge == nil {
			upd = upd.SetStateChangedAt(now)
		}
	}
	if clearPendingAt {
		upd = upd.ClearPendingOfflineAt()
	} else if setPendingAt != nil {
		upd = upd.SetPendingOfflineAt(*setPendingAt)
	}
	if err := upd.Exec(ctx); err != nil {
		return store.PresenceTransition{}, mapError(err)
	}
	return store.PresenceTransition{
		UserID:        uid.String(),
		PreviousState: prev,
		CurrentState:  effective,
		Changed:       stateChanged,
		TriggerEdge:   edge,
	}, nil
}

// UpsertPresenceLease atomically upserts (userID, clientID), enforces the
// per-user maxLeases cap (evicting oldest updated_at on overflow), and
// recomputes effective state across non-expired leases.
func (s *PresenceStore) UpsertPresenceLease(
	ctx context.Context,
	userID, clientID string,
	state store.PresenceState,
	sessionGen int64,
	now, expiresAt time.Time,
	maxLeases int,
) (store.PresenceTransition, error) {
	return s.UpsertPresenceLeaseWithHysteresis(ctx, userID, clientID, state, sessionGen, now, expiresAt, maxLeases, false, 0)
}

// UpsertPresenceLeaseWithHysteresis atomically upserts (userID, clientID),
// enforces the per-user maxLeases cap, recomputes effective state, and when
// triggerEligible is true evaluates the debounced online trigger edge.
func (s *PresenceStore) UpsertPresenceLeaseWithHysteresis(
	ctx context.Context,
	userID, clientID string,
	state store.PresenceState,
	sessionGen int64,
	now, expiresAt time.Time,
	maxLeases int,
	triggerEligible bool,
	onlineCooldown time.Duration,
) (store.PresenceTransition, error) {
	uid, err := parseUUID(userID)
	if err != nil {
		return store.PresenceTransition{}, err
	}
	if clientID == "" || len(clientID) > 64 {
		return store.PresenceTransition{}, fmt.Errorf("%w: invalid client_id", store.ErrInvalidInput)
	}
	if state != store.PresenceStateActive && state != store.PresenceStateAway {
		return store.PresenceTransition{}, fmt.Errorf("%w: invalid lease state %q", store.ErrInvalidInput, state)
	}
	if maxLeases <= 0 {
		maxLeases = defaultPresenceMaxLeases
	}
	now = truncatePresenceTime(now)
	expiresAt = truncatePresenceTime(expiresAt)

	var tr store.PresenceTransition
	err = s.withTx(ctx, func(client *ent.Client) error {
		if err := lockPresenceUser(ctx, client, uid.String()); err != nil {
			return err
		}

		existing, err := client.UserPresenceLease.Query().
			Where(
				userpresencelease.UserIDEQ(uid),
				userpresencelease.ClientIDEQ(clientID),
			).
			Only(ctx)
		if err != nil && !ent.IsNotFound(err) {
			return mapError(err)
		}
		if existing != nil {
			if err := client.UserPresenceLease.UpdateOneID(existing.ID).
				SetState(userpresencelease.State(state)).
				SetSessionGeneration(sessionGen).
				SetUpdatedAt(now).
				SetExpiresAt(expiresAt).
				Exec(ctx); err != nil {
				return mapError(err)
			}
		} else {
			if err := client.UserPresenceLease.Create().
				SetUserID(uid).
				SetClientID(clientID).
				SetState(userpresencelease.State(state)).
				SetSessionGeneration(sessionGen).
				SetUpdatedAt(now).
				SetExpiresAt(expiresAt).
				Exec(ctx); err != nil {
				return mapError(err)
			}
		}

		// Enforce atomic <= maxLeases cap by evicting oldest updated_at rows.
		allLeases, err := client.UserPresenceLease.Query().
			Where(userpresencelease.UserIDEQ(uid)).
			Order(
				ent.Desc(userpresencelease.FieldUpdatedAt),
				ent.Desc(userpresencelease.FieldID),
			).
			All(ctx)
		if err != nil {
			return mapError(err)
		}
		if len(allLeases) > maxLeases {
			evictIDs := make([]uuid.UUID, 0, len(allLeases)-maxLeases)
			for _, l := range allLeases[maxLeases:] {
				evictIDs = append(evictIDs, l.ID)
			}
			if _, err := client.UserPresenceLease.Delete().
				Where(userpresencelease.IDIn(evictIDs...)).
				Exec(ctx); err != nil {
				return mapError(err)
			}
		}

		tr, err = recomputePresenceStateTx(ctx, client, uid, now, triggerEligible, onlineCooldown)
		return err
	})
	return tr, err
}

// DeletePresenceLease deletes a single (userID, clientID) lease and recomputes
// effective state from remaining non-expired leases.
func (s *PresenceStore) DeletePresenceLease(
	ctx context.Context,
	userID, clientID string,
	now time.Time,
) (store.PresenceTransition, error) {
	uid, err := parseUUID(userID)
	if err != nil {
		return store.PresenceTransition{}, err
	}
	if clientID == "" || len(clientID) > 64 {
		return store.PresenceTransition{}, fmt.Errorf("%w: invalid client_id", store.ErrInvalidInput)
	}
	now = truncatePresenceTime(now)

	var tr store.PresenceTransition
	err = s.withTx(ctx, func(client *ent.Client) error {
		if err := lockPresenceUser(ctx, client, uid.String()); err != nil {
			return err
		}
		if _, err := client.UserPresenceLease.Delete().
			Where(
				userpresencelease.UserIDEQ(uid),
				userpresencelease.ClientIDEQ(clientID),
			).
			Exec(ctx); err != nil {
			return mapError(err)
		}
		tr, err = recomputePresenceStateTx(ctx, client, uid, now, false, 0)
		return err
	})
	return tr, err
}

// ClearUserPresence deletes all leases for userID and transitions
// user_presence_states to offline.
func (s *PresenceStore) ClearUserPresence(
	ctx context.Context,
	userID string,
	now time.Time,
	resetHysteresis bool,
) (store.PresenceTransition, error) {
	uid, err := parseUUID(userID)
	if err != nil {
		return store.PresenceTransition{}, err
	}
	now = truncatePresenceTime(now)

	var tr store.PresenceTransition
	err = s.withTx(ctx, func(client *ent.Client) error {
		if err := lockPresenceUser(ctx, client, uid.String()); err != nil {
			return err
		}
		if _, err := client.UserPresenceLease.Delete().
			Where(userpresencelease.UserIDEQ(uid)).
			Exec(ctx); err != nil {
			return mapError(err)
		}

		existing, err := client.UserPresenceState.Get(ctx, uid)
		if err != nil && !ent.IsNotFound(err) {
			return mapError(err)
		}
		if existing == nil {
			tr = store.PresenceTransition{
				UserID:        uid.String(),
				PreviousState: store.PresenceStateOffline,
				CurrentState:  store.PresenceStateOffline,
				Changed:       false,
			}
			return nil
		}

		prev := store.PresenceState(existing.State)
		changed := prev != store.PresenceStateOffline
		var setPendingAt *time.Time
		if !resetHysteresis && existing.DebouncedOnline {
			candidate := truncatePresenceTime(now.Add(presenceOfflineHysteresis))
			if existing.PendingOfflineAt == nil || candidate.Before(*existing.PendingOfflineAt) {
				setPendingAt = &candidate
			}
		}
		needsUpdate := changed || setPendingAt != nil || (resetHysteresis && (existing.DebouncedOnline || existing.PendingOfflineAt != nil))
		if needsUpdate {
			upd := client.UserPresenceState.UpdateOneID(uid).
				SetState(userpresencestate.StateOffline).
				SetUpdatedAt(now)
			if changed {
				upd = upd.SetStateChangedAt(now)
			}
			if resetHysteresis {
				upd = upd.SetDebouncedOnline(false).ClearPendingOfflineAt()
			} else if setPendingAt != nil {
				upd = upd.SetPendingOfflineAt(*setPendingAt)
			}
			if err := upd.Exec(ctx); err != nil {
				return mapError(err)
			}
		}
		tr = store.PresenceTransition{
			UserID:        uid.String(),
			PreviousState: prev,
			CurrentState:  store.PresenceStateOffline,
			Changed:       changed,
		}
		return nil
	})
	return tr, err
}

// ResetUserPresenceHysteresis silently clears debounced_online and
// pending_offline_at for userID without touching leases or coarse state.
func (s *PresenceStore) ResetUserPresenceHysteresis(
	ctx context.Context,
	userID string,
	now time.Time,
) error {
	uid, err := parseUUID(userID)
	if err != nil {
		return err
	}
	now = truncatePresenceTime(now)

	return s.withTx(ctx, func(client *ent.Client) error {
		if err := lockPresenceUser(ctx, client, uid.String()); err != nil {
			return err
		}
		existing, err := client.UserPresenceState.Get(ctx, uid)
		if err != nil {
			if ent.IsNotFound(err) {
				return nil
			}
			return mapError(err)
		}
		if !existing.DebouncedOnline && existing.PendingOfflineAt == nil {
			return nil
		}
		return mapError(client.UserPresenceState.UpdateOneID(uid).
			SetDebouncedOnline(false).
			ClearPendingOfflineAt().
			SetUpdatedAt(now).
			Exec(ctx))
	})
}

// DeleteUserPresenceData hard-deletes all user_presence_leases and
// user_presence_states rows for userID.
func (s *PresenceStore) DeleteUserPresenceData(ctx context.Context, userID string) error {
	uid, err := parseUUID(userID)
	if err != nil {
		return err
	}
	return deleteUserPresenceDataTx(ctx, s.client, uid)
}

func deleteUserPresenceDataTx(ctx context.Context, client *ent.Client, uid uuid.UUID) error {
	if _, err := client.UserPresenceLease.Delete().
		Where(userpresencelease.UserIDEQ(uid)).
		Exec(ctx); err != nil {
		return mapError(err)
	}
	if _, err := client.UserPresenceState.Delete().
		Where(userpresencestate.IDEQ(uid)).
		Exec(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// SweepExpiredPresenceLeases deletes up to batchSize expired leases under a
// transaction-scoped Postgres advisory lock and recomputes effective state
// for each affected user.
func (s *PresenceStore) SweepExpiredPresenceLeases(
	ctx context.Context,
	now time.Time,
	batchSize int,
) ([]store.PresenceTransition, error) {
	if batchSize <= 0 {
		batchSize = defaultPresenceSweepBatchMax
	}
	now = truncatePresenceTime(now)

	var transitions []store.PresenceTransition
	err := s.withTx(ctx, func(client *ent.Client) error {
		acquired, err := tryLockPresenceSweep(ctx, client)
		if err != nil {
			return err
		}
		if !acquired {
			return nil
		}

		expired, err := client.UserPresenceLease.Query().
			Where(userpresencelease.ExpiresAtLTE(now)).
			Order(ent.Asc(userpresencelease.FieldExpiresAt)).
			Limit(batchSize).
			All(ctx)
		if err != nil {
			return mapError(err)
		}
		if len(expired) == 0 {
			return nil
		}

		leaseIDs := make([]uuid.UUID, 0, len(expired))
		seenUsers := make(map[uuid.UUID]struct{})
		userIDs := make([]uuid.UUID, 0)
		for _, l := range expired {
			leaseIDs = append(leaseIDs, l.ID)
			if _, ok := seenUsers[l.UserID]; !ok {
				seenUsers[l.UserID] = struct{}{}
				userIDs = append(userIDs, l.UserID)
			}
		}

		// Sort userIDs so per-user advisory locks are acquired in deterministic order.
		sort.Slice(userIDs, func(i, j int) bool {
			return userIDs[i].String() < userIDs[j].String()
		})
		for _, uid := range userIDs {
			if err := lockPresenceUser(ctx, client, uid.String()); err != nil {
				return err
			}
		}

		if _, err := client.UserPresenceLease.Delete().
			Where(
				userpresencelease.IDIn(leaseIDs...),
				userpresencelease.ExpiresAtLTE(now),
			).
			Exec(ctx); err != nil {
			return mapError(err)
		}

		for _, uid := range userIDs {
			tr, err := recomputePresenceStateTx(ctx, client, uid, now, false, 0)
			if err != nil {
				return err
			}
			if tr.Changed {
				transitions = append(transitions, tr)
			}
		}
		return nil
	})
	return transitions, err
}

// CommitPresenceOnlineEdge atomically commits debounced_online=true and
// edge_seq=edgeSeq for userID after the online trigger edge has been durably
// enqueued.
func (s *PresenceStore) CommitPresenceOnlineEdge(
	ctx context.Context,
	userID string,
	edgeSeq int64,
	now time.Time,
) error {
	uid, err := parseUUID(userID)
	if err != nil {
		return err
	}
	now = truncatePresenceTime(now)

	return s.withTx(ctx, func(client *ent.Client) error {
		if err := lockPresenceUser(ctx, client, uid.String()); err != nil {
			return err
		}
		existing, err := client.UserPresenceState.Get(ctx, uid)
		if err != nil {
			if ent.IsNotFound(err) {
				return nil
			}
			return mapError(err)
		}
		if existing.DebouncedOnline || existing.State != userpresencestate.StateActive || existing.EdgeSeq >= edgeSeq {
			return nil
		}
		return mapError(client.UserPresenceState.UpdateOneID(uid).
			SetDebouncedOnline(true).
			ClearPendingOfflineAt().
			SetEdgeSeq(edgeSeq).
			SetStateChangedAt(now).
			SetUpdatedAt(now).
			Exec(ctx))
	})
}

// ListDuePresenceOfflineEdges returns up to batchSize pending offline trigger
// edges whose debounced_online is true, state is non-active, and
// pending_offline_at <= now, without mutating hysteresis state. Callers must
// enqueue each edge first and then call CommitPresenceOfflineEdge.
func (s *PresenceStore) ListDuePresenceOfflineEdges(
	ctx context.Context,
	now time.Time,
	batchSize int,
) ([]store.PresenceTriggerEdge, error) {
	if batchSize <= 0 {
		batchSize = defaultPresenceSweepBatchMax
	}
	now = truncatePresenceTime(now)

	var edges []store.PresenceTriggerEdge
	err := s.withTx(ctx, func(client *ent.Client) error {
		acquired, err := tryLockPresenceSweep(ctx, client)
		if err != nil {
			return err
		}
		if !acquired {
			return nil
		}

		due, err := client.UserPresenceState.Query().
			Where(
				userpresencestate.DebouncedOnlineEQ(true),
				userpresencestate.PendingOfflineAtNotNil(),
				userpresencestate.PendingOfflineAtLTE(now),
			).
			Order(ent.Asc(userpresencestate.FieldPendingOfflineAt)).
			Limit(batchSize).
			All(ctx)
		if err != nil {
			return mapError(err)
		}
		for _, row := range due {
			if row.State == userpresencestate.StateActive {
				// Defensive cleanup: active user must not carry a pending offline deadline.
				_ = client.UserPresenceState.UpdateOneID(row.ID).
					ClearPendingOfflineAt().
					SetUpdatedAt(now).
					Exec(ctx)
				continue
			}
			edges = append(edges, store.PresenceTriggerEdge{
				UserID:     row.ID.String(),
				Edge:       "offline",
				EdgeSeq:    row.EdgeSeq + 1,
				OccurredAt: now,
			})
		}
		return nil
	})
	return edges, err
}

// CommitPresenceOfflineEdge atomically commits debounced_online=false, clears
// pending_offline_at, and advances edge_seq=edgeSeq for userID after the
// offline trigger edge has been durably enqueued.
func (s *PresenceStore) CommitPresenceOfflineEdge(
	ctx context.Context,
	userID string,
	edgeSeq int64,
	now time.Time,
) error {
	uid, err := parseUUID(userID)
	if err != nil {
		return err
	}
	now = truncatePresenceTime(now)

	return s.withTx(ctx, func(client *ent.Client) error {
		if err := lockPresenceUser(ctx, client, uid.String()); err != nil {
			return err
		}
		existing, err := client.UserPresenceState.Get(ctx, uid)
		if err != nil {
			if ent.IsNotFound(err) {
				return nil
			}
			return mapError(err)
		}
		if !existing.DebouncedOnline || existing.PendingOfflineAt == nil || existing.PendingOfflineAt.After(now) || existing.State == userpresencestate.StateActive || existing.EdgeSeq >= edgeSeq {
			return nil
		}
		return mapError(client.UserPresenceState.UpdateOneID(uid).
			SetDebouncedOnline(false).
			ClearPendingOfflineAt().
			SetEdgeSeq(edgeSeq).
			SetUpdatedAt(now).
			Exec(ctx))
	})
}

// GetUserPresenceState returns the current effective state for userID from
// non-expired leases (active > away > offline).
func (s *PresenceStore) GetUserPresenceState(
	ctx context.Context,
	userID string,
	now time.Time,
) (store.PresenceState, error) {
	uid, err := parseUUID(userID)
	if err != nil {
		return store.PresenceStateOffline, err
	}
	now = truncatePresenceTime(now)

	u, err := s.client.User.Get(ctx, uid)
	if err != nil {
		if ent.IsNotFound(err) {
			return store.PresenceStateOffline, nil
		}
		return store.PresenceStateOffline, mapError(err)
	}
	if u.Status != user.StatusActive {
		return store.PresenceStateOffline, nil
	}
	if store.EffectivePresenceVisibility(entPrefsToStore(u.Preferences)) == store.PresenceVisibilityHidden {
		return store.PresenceStateOffline, nil
	}

	leases, err := s.client.UserPresenceLease.Query().
		Where(
			userpresencelease.UserIDEQ(uid),
			userpresencelease.ExpiresAtGT(now),
		).
		All(ctx)
	if err != nil {
		return store.PresenceStateOffline, mapError(err)
	}
	effective := store.PresenceStateOffline
	for _, l := range leases {
		st := store.PresenceState(l.State)
		if presenceStateRank(st) > presenceStateRank(effective) {
			effective = st
		}
	}
	return effective, nil
}

// GetProjectPresenceStates returns active/away states for active members of
// projectID who have active user status and compatible visibility.
func (s *PresenceStore) GetProjectPresenceStates(
	ctx context.Context,
	projectID string,
	now time.Time,
	callerIsAgent bool,
) (map[string]store.PresenceState, error) {
	now = truncatePresenceTime(now)
	members, err := s.roles.ListProjectMembers(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if len(members) == 0 {
		return map[string]store.PresenceState{}, nil
	}

	memberUIDs := make([]uuid.UUID, 0, len(members))
	for _, m := range members {
		uid, err := parseUUID(m.UserID)
		if err != nil {
			continue
		}
		memberUIDs = append(memberUIDs, uid)
	}
	if len(memberUIDs) == 0 {
		return map[string]store.PresenceState{}, nil
	}

	users, err := s.client.User.Query().
		Where(
			user.IDIn(memberUIDs...),
			user.StatusEQ(user.StatusActive),
		).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	eligibleUIDs := make([]uuid.UUID, 0, len(users))
	for _, u := range users {
		vis := store.EffectivePresenceVisibility(entPrefsToStore(u.Preferences))
		switch vis {
		case store.PresenceVisibilityHidden:
			continue
		case store.PresenceVisibilityUsersOnly:
			if callerIsAgent {
				continue
			}
		case store.PresenceVisibilitySharedProjects:
			// visible to both humans and agents
		default:
			continue
		}
		eligibleUIDs = append(eligibleUIDs, u.ID)
	}
	if len(eligibleUIDs) == 0 {
		return map[string]store.PresenceState{}, nil
	}

	leases, err := s.client.UserPresenceLease.Query().
		Where(
			userpresencelease.UserIDIn(eligibleUIDs...),
			userpresencelease.ExpiresAtGT(now),
		).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	result := make(map[string]store.PresenceState)
	for _, l := range leases {
		uidStr := l.UserID.String()
		st := store.PresenceState(l.State)
		if presenceStateRank(st) > presenceStateRank(result[uidStr]) {
			result[uidStr] = st
		}
	}
	return result, nil
}

// ListUserActiveProjectIDs returns sorted distinct project IDs in which userID
// holds an active membership (RoleDefinition.ConfersProjectMembership).
func (s *PresenceStore) ListUserActiveProjectIDs(ctx context.Context, userID string) ([]string, error) {
	rbs, err := s.client.RoleBinding.Query().
		Where(
			rolebinding.PrincipalTypeEQ(rolebinding.PrincipalTypeUser),
			rolebinding.PrincipalIDEQ(userID),
			rolebinding.ScopeTypeEQ(rolebinding.ScopeTypeProject),
			confersMembership(),
		).
		WithRoleDefinition().
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	rbs = s.roles.activeRoleBindings(rbs)

	seen := make(map[string]struct{}, len(rbs))
	out := make([]string, 0, len(rbs))
	for _, rb := range rbs {
		if rb.ScopeID == "" {
			continue
		}
		if _, ok := seen[rb.ScopeID]; !ok {
			seen[rb.ScopeID] = struct{}{}
			out = append(out, rb.ScopeID)
		}
	}
	sort.Strings(out)
	return out, nil
}

// ListUserPresenceLeases returns all stored leases for userID.
func (s *PresenceStore) ListUserPresenceLeases(ctx context.Context, userID string) ([]*store.UserPresenceLease, error) {
	uid, err := parseUUID(userID)
	if err != nil {
		return nil, err
	}
	rows, err := s.client.UserPresenceLease.Query().
		Where(userpresencelease.UserIDEQ(uid)).
		Order(ent.Desc(userpresencelease.FieldUpdatedAt)).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.UserPresenceLease, 0, len(rows))
	for _, r := range rows {
		out = append(out, &store.UserPresenceLease{
			ID:                r.ID.String(),
			UserID:            r.UserID.String(),
			ClientID:          r.ClientID,
			State:             store.PresenceState(r.State),
			SessionGeneration: r.SessionGeneration,
			UpdatedAt:         r.UpdatedAt,
			ExpiresAt:         r.ExpiresAt,
		})
	}
	return out, nil
}
