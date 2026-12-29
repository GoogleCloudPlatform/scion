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
	"crypto/subtle"
	"fmt"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/desktopcreateintent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/desktopguestbinding"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func guestRefused(c store.DesktopGuestRefusal) error {
	return &store.DesktopGuestRefusalError{Cause: c}
}

func entGuestToStore(e *ent.DesktopGuestBinding) *store.DesktopGuestBinding {
	return &store.DesktopGuestBinding{
		ID: e.ID, ProjectID: e.ProjectID, DesktopID: e.DesktopID, AllocationID: e.AllocationID,
		Incarnation: e.Incarnation, OperationID: e.OperationID, BrokerID: e.BrokerID, Scope: e.Scope,
		State: e.State, BootstrapHash: e.BootstrapHash, BootstrapExpiresAt: e.BootstrapExpiresAt,
		TokenHash: e.TokenHash, TokenExpiresAt: e.TokenExpiresAt,
		SessionID: e.SessionID, ConnectionEpoch: e.ConnectionEpoch,
		RedeemedAt: e.RedeemedAt, RevokedAt: e.RevokedAt, RevokeReason: e.RevokeReason,
		Revision: e.Revision, CreatedAt: e.CreatedAt, UpdatedAt: e.UpdatedAt,
	}
}

// guestHashEqual compares two credential hashes in constant time. An empty
// stored hash never matches.
func guestHashEqual(stored, presented string) bool {
	if stored == "" || presented == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(stored), []byte(presented)) == 1
}

// Values the lifecycle writer stores on the desktop row to record a stopped
// run and a pending Start or Restart (ptone/scion#13140). They are only
// matched here, never written.
const (
	guestStatusStopped          = "stopped"
	guestQuarantineStartPending = "start outcome unresolved"
)

// guestLaunchTx verifies, with the desktop row locked in c, that l names the
// authoritative live launch of its desktop. The locked row is the authority
// for the exact run (project, allocation, incarnation, operation, broker);
// the durable create intent contributes lineage (stable identifiers, no
// older run) and cancellation (it must still want the desktop running). A
// stopped, deleting or otherwise non-launching row is refused. It returns the
// desktop row.
//
// A structurally complete DesktopGuestLaunch is shape only; this is the
// check that gives it meaning.
func (s *DesktopStore) guestLaunchTx(ctx context.Context, c *ent.Client, l store.DesktopGuestLaunch, now time.Time) (*ent.Desktop, error) {
	if l.ProjectID == "" || l.DesktopID == "" || l.AllocationID == "" || l.Incarnation <= 0 ||
		l.OperationID == "" || l.BrokerID == "" || l.Scope != store.DesktopGuestScopeConduit {
		return nil, guestRefused(store.DesktopGuestBindingMismatch)
	}
	row, err := s.lockDesktopRowTx(ctx, c, l.DesktopID, now)
	if err != nil {
		if err == store.ErrNotFound {
			return nil, guestRefused(store.DesktopGuestNoLaunch)
		}
		return nil, err
	}
	if row.DeletedAt != nil {
		return nil, guestRefused(store.DesktopGuestNoLaunch)
	}
	if row.ProjectID != l.ProjectID || row.AllocationID != l.AllocationID || row.Incarnation != l.Incarnation ||
		row.OperationID != l.OperationID || row.BrokerID != l.BrokerID {
		return nil, guestRefused(store.DesktopGuestBindingMismatch)
	}
	in, err := c.DesktopCreateIntent.Query().Where(desktopcreateintent.DesktopIDEQ(l.DesktopID)).Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, guestRefused(store.DesktopGuestNoLaunch)
		}
		return nil, mapError(err)
	}
	// The create intent is lineage and cancellation evidence, never the run's
	// identity: Start and Restart rotate the desktop row's incarnation and
	// leave the original intent untouched. Only its stable identifiers must
	// still match, and the run may never be older than the intent's.
	if in.ID != l.OperationID || in.ProjectID != l.ProjectID || in.AllocationID != l.AllocationID ||
		in.BrokerID != l.BrokerID || row.Incarnation < in.Incarnation {
		return nil, guestRefused(store.DesktopGuestBindingMismatch)
	}
	if in.DesiredState != store.DesktopIntentDesiredRunning {
		return nil, guestRefused(store.DesktopGuestCancelled)
	}
	rotated := row.Incarnation > in.Incarnation
	startPending := row.Quarantined && row.QuarantineReason == guestQuarantineStartPending
	switch row.Status {
	case store.DesktopStatusProvisioning:
		// The initial pending Create: never rotated.
		if rotated {
			return nil, guestRefused(store.DesktopGuestNoLaunch)
		}
	case store.DesktopStatusRunning, store.DesktopStatusPaused:
		// Steady, or an explicit Restart whose advanced run is durably
		// pending. Any other quarantine (a pending Stop, an unrelated hold)
		// is not a launch.
		if row.Quarantined && (!startPending || !rotated) {
			return nil, guestRefused(store.DesktopGuestNoLaunch)
		}
	case guestStatusStopped:
		// A stopped row is a launch only during the exact durable pending
		// Start: the advanced run identity plus the pending-start marker.
		if !startPending || !rotated {
			return nil, guestRefused(store.DesktopGuestNoLaunch)
		}
	default:
		return nil, guestRefused(store.DesktopGuestNoLaunch)
	}
	return row, nil
}

// guestBindingMatches reports whether b was issued for exactly l.
func guestBindingMatches(b *ent.DesktopGuestBinding, l store.DesktopGuestLaunch) bool {
	return b.ProjectID == l.ProjectID && b.DesktopID == l.DesktopID && b.AllocationID == l.AllocationID &&
		b.Incarnation == l.Incarnation && b.OperationID == l.OperationID && b.BrokerID == l.BrokerID && b.Scope == l.Scope
}

// guestBindingTx loads binding id and checks it names launch l and is not
// revoked.
func guestBindingTx(ctx context.Context, c *ent.Client, id string, l store.DesktopGuestLaunch) (*ent.DesktopGuestBinding, error) {
	if id == "" {
		return nil, guestRefused(store.DesktopGuestUnknown)
	}
	b, err := c.DesktopGuestBinding.Get(ctx, id)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, guestRefused(store.DesktopGuestUnknown)
		}
		return nil, mapError(err)
	}
	if !guestBindingMatches(b, l) {
		return nil, guestRefused(store.DesktopGuestBindingMismatch)
	}
	if b.State == store.DesktopGuestRevoked {
		return nil, guestRefused(store.DesktopGuestRevokedState)
	}
	return b, nil
}

// IssueDesktopGuestBootstrap implements store.DesktopGuestStore.
func (s *DesktopStore) IssueDesktopGuestBootstrap(ctx context.Context, in store.DesktopGuestIssue) (*store.DesktopGuestBinding, error) {
	if in.BindingID == "" || in.SecretHash == "" || !in.ExpiresAt.After(in.Now) {
		return nil, fmt.Errorf("%w: binding id, secret hash and a future expiry are required", store.ErrInvalidInput)
	}
	now := in.Now.UTC().Truncate(time.Microsecond)
	var out *store.DesktopGuestBinding
	err := s.withDesktopTx(ctx, func(c *ent.Client) error {
		if _, err := s.guestLaunchTx(ctx, c, in.Launch, now); err != nil {
			return err
		}
		l := in.Launch
		existing, err := c.DesktopGuestBinding.Query().
			Where(desktopguestbinding.AllocationIDEQ(l.AllocationID), desktopguestbinding.IncarnationEQ(l.Incarnation)).
			Only(ctx)
		switch {
		case err == nil:
			// Only an unredeemed, unrevoked binding with no guest connection
			// may be re-issued; the previous secret stops working.
			if existing.State != store.DesktopGuestPending || existing.SessionID != "" || !guestBindingMatches(existing, l) {
				return guestRefused(store.DesktopGuestAlreadyIssued)
			}
			n, err := c.DesktopGuestBinding.Update().
				Where(desktopguestbinding.IDEQ(existing.ID), desktopguestbinding.StateEQ(store.DesktopGuestPending),
					desktopguestbinding.RevisionEQ(existing.Revision)).
				SetBootstrapHash(in.SecretHash).SetBootstrapExpiresAt(in.ExpiresAt.UTC()).
				AddRevision(1).SetUpdatedAt(now).Save(ctx)
			if err != nil {
				return mapError(err)
			}
			if n == 0 {
				return guestRefused(store.DesktopGuestAlreadyIssued)
			}
		case ent.IsNotFound(err):
			if _, err := c.DesktopGuestBinding.Create().
				SetID(in.BindingID).SetProjectID(l.ProjectID).SetDesktopID(l.DesktopID).
				SetAllocationID(l.AllocationID).SetIncarnation(l.Incarnation).SetOperationID(l.OperationID).
				SetBrokerID(l.BrokerID).SetScope(l.Scope).SetState(store.DesktopGuestPending).
				SetBootstrapHash(in.SecretHash).SetBootstrapExpiresAt(in.ExpiresAt.UTC()).
				SetCreatedAt(now).SetUpdatedAt(now).Save(ctx); err != nil {
				return mapError(err)
			}
		default:
			return mapError(err)
		}
		id := in.BindingID
		if existing != nil {
			id = existing.ID
		}
		row, err := c.DesktopGuestBinding.Get(ctx, id)
		if err != nil {
			return mapError(err)
		}
		out = entGuestToStore(row)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// RedeemDesktopGuestBootstrap implements store.DesktopGuestStore. The
// consume is a single conditional UPDATE on (id, pending, hash, unexpired,
// revision), so at most one of any number of concurrent redeemers wins; the
// rest observe the row as redeemed.
func (s *DesktopStore) RedeemDesktopGuestBootstrap(ctx context.Context, in store.DesktopGuestRedeem) (*store.DesktopGuestBinding, error) {
	if in.TokenHash == "" || !in.TokenExpiresAt.After(in.Now) {
		return nil, fmt.Errorf("%w: token hash and a future expiry are required", store.ErrInvalidInput)
	}
	now := in.Now.UTC().Truncate(time.Microsecond)
	var out *store.DesktopGuestBinding
	err := s.withDesktopTx(ctx, func(c *ent.Client) error {
		if _, err := s.guestLaunchTx(ctx, c, in.Launch, now); err != nil {
			return err
		}
		b, err := guestBindingTx(ctx, c, in.BindingID, in.Launch)
		if err != nil {
			return err
		}
		if b.State != store.DesktopGuestPending {
			return guestRefused(store.DesktopGuestConsumed)
		}
		if !guestHashEqual(b.BootstrapHash, in.SecretHash) {
			return guestRefused(store.DesktopGuestUnknown)
		}
		if !now.Before(b.BootstrapExpiresAt) {
			return guestRefused(store.DesktopGuestExpired)
		}
		n, err := c.DesktopGuestBinding.Update().
			Where(desktopguestbinding.IDEQ(b.ID), desktopguestbinding.StateEQ(store.DesktopGuestPending),
				desktopguestbinding.BootstrapHashEQ(in.SecretHash), desktopguestbinding.RevisionEQ(b.Revision)).
			SetState(store.DesktopGuestRedeemed).SetBootstrapHash("").
			SetTokenHash(in.TokenHash).SetTokenExpiresAt(in.TokenExpiresAt.UTC()).
			SetRedeemedAt(now).AddRevision(1).SetUpdatedAt(now).Save(ctx)
		if err != nil {
			return mapError(err)
		}
		if n == 0 {
			return guestRefused(store.DesktopGuestConsumed)
		}
		row, err := c.DesktopGuestBinding.Get(ctx, b.ID)
		if err != nil {
			return mapError(err)
		}
		out = entGuestToStore(row)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// guestTokenTx checks a redeemed binding's workload token: state, hash and
// expiry.
func guestTokenTx(b *ent.DesktopGuestBinding, tokenHash string, now time.Time) error {
	if b.State != store.DesktopGuestRedeemed {
		return guestRefused(store.DesktopGuestNotRedeemed)
	}
	if !guestHashEqual(b.TokenHash, tokenHash) {
		return guestRefused(store.DesktopGuestUnknown)
	}
	if b.TokenExpiresAt == nil || !now.Before(*b.TokenExpiresAt) {
		return guestRefused(store.DesktopGuestExpired)
	}
	return nil
}

// AdmitDesktopGuestConnection implements store.DesktopGuestStore.
func (s *DesktopStore) AdmitDesktopGuestConnection(ctx context.Context, in store.DesktopGuestAdmit) (*store.DesktopGuestBinding, error) {
	if in.SessionID == "" {
		return nil, fmt.Errorf("%w: session id is required", store.ErrInvalidInput)
	}
	now := in.Now.UTC().Truncate(time.Microsecond)
	var out *store.DesktopGuestBinding
	err := s.withDesktopTx(ctx, func(c *ent.Client) error {
		if _, err := s.guestLaunchTx(ctx, c, in.Launch, now); err != nil {
			return err
		}
		b, err := guestBindingTx(ctx, c, in.BindingID, in.Launch)
		if err != nil {
			return err
		}
		if err := guestTokenTx(b, in.TokenHash, now); err != nil {
			return err
		}
		// The newest connection replaces the bound one; its epoch is
		// recorded once the relay assigns it.
		n, err := c.DesktopGuestBinding.Update().
			Where(desktopguestbinding.IDEQ(b.ID), desktopguestbinding.StateEQ(store.DesktopGuestRedeemed),
				desktopguestbinding.RevisionEQ(b.Revision)).
			SetSessionID(in.SessionID).SetConnectionEpoch(0).AddRevision(1).SetUpdatedAt(now).Save(ctx)
		if err != nil {
			return mapError(err)
		}
		if n == 0 {
			return guestRefused(store.DesktopGuestRevokedState)
		}
		row, err := c.DesktopGuestBinding.Get(ctx, b.ID)
		if err != nil {
			return mapError(err)
		}
		out = entGuestToStore(row)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// BindDesktopGuestEpoch implements store.DesktopGuestStore.
func (s *DesktopStore) BindDesktopGuestEpoch(ctx context.Context, bindingID, sessionID string, epoch int64, launch store.DesktopGuestLaunch) (*store.DesktopGuestBinding, error) {
	if sessionID == "" || epoch <= 0 {
		return nil, fmt.Errorf("%w: session id and a positive epoch are required", store.ErrInvalidInput)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	var out *store.DesktopGuestBinding
	err := s.withDesktopTx(ctx, func(c *ent.Client) error {
		if _, err := s.guestLaunchTx(ctx, c, launch, now); err != nil {
			return err
		}
		b, err := guestBindingTx(ctx, c, bindingID, launch)
		if err != nil {
			return err
		}
		if b.State != store.DesktopGuestRedeemed || b.SessionID != sessionID {
			return guestRefused(store.DesktopGuestStaleSession)
		}
		if b.ConnectionEpoch != 0 && b.ConnectionEpoch != epoch {
			return guestRefused(store.DesktopGuestStaleEpoch)
		}
		if _, err := c.DesktopGuestBinding.Update().
			Where(desktopguestbinding.IDEQ(b.ID), desktopguestbinding.SessionIDEQ(sessionID),
				desktopguestbinding.StateEQ(store.DesktopGuestRedeemed)).
			SetConnectionEpoch(epoch).AddRevision(1).SetUpdatedAt(now).Save(ctx); err != nil {
			return mapError(err)
		}
		row, err := c.DesktopGuestBinding.Get(ctx, b.ID)
		if err != nil {
			return mapError(err)
		}
		out = entGuestToStore(row)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// RefreshDesktopGuestToken implements store.DesktopGuestStore.
func (s *DesktopStore) RefreshDesktopGuestToken(ctx context.Context, in store.DesktopGuestRefresh) (*store.DesktopGuestBinding, error) {
	if in.NewTokenHash == "" || !in.NewTokenExpiresAt.After(in.Now) {
		return nil, fmt.Errorf("%w: new token hash and a future expiry are required", store.ErrInvalidInput)
	}
	now := in.Now.UTC().Truncate(time.Microsecond)
	var out *store.DesktopGuestBinding
	err := s.withDesktopTx(ctx, func(c *ent.Client) error {
		if _, err := s.guestLaunchTx(ctx, c, in.Launch, now); err != nil {
			return err
		}
		b, err := guestBindingTx(ctx, c, in.BindingID, in.Launch)
		if err != nil {
			return err
		}
		if err := guestTokenTx(b, in.TokenHash, now); err != nil {
			return err
		}
		n, err := c.DesktopGuestBinding.Update().
			Where(desktopguestbinding.IDEQ(b.ID), desktopguestbinding.StateEQ(store.DesktopGuestRedeemed),
				desktopguestbinding.TokenHashEQ(in.TokenHash), desktopguestbinding.RevisionEQ(b.Revision)).
			SetTokenHash(in.NewTokenHash).SetTokenExpiresAt(in.NewTokenExpiresAt.UTC()).
			AddRevision(1).SetUpdatedAt(now).Save(ctx)
		if err != nil {
			return mapError(err)
		}
		if n == 0 {
			return guestRefused(store.DesktopGuestUnknown)
		}
		row, err := c.DesktopGuestBinding.Get(ctx, b.ID)
		if err != nil {
			return mapError(err)
		}
		out = entGuestToStore(row)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ReleaseDesktopGuestConnection implements store.DesktopGuestStore. It
// touches only the connection fields, only for the session named, and never
// the launch's desired state or the binding's validity.
func (s *DesktopStore) ReleaseDesktopGuestConnection(ctx context.Context, bindingID, sessionID string) (bool, error) {
	if bindingID == "" || sessionID == "" {
		return false, nil
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	n, err := s.client.DesktopGuestBinding.Update().
		Where(desktopguestbinding.IDEQ(bindingID), desktopguestbinding.SessionIDEQ(sessionID)).
		SetSessionID("").SetConnectionEpoch(0).AddRevision(1).SetUpdatedAt(now).Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	return n > 0, nil
}

// revokeGuestBindingsTx revokes the live bindings of desktopID (of one
// allocation when allocationID is set) in c.
func revokeGuestBindingsTx(ctx context.Context, c *ent.Client, desktopID, allocationID, reason string, now time.Time) (int, error) {
	q := c.DesktopGuestBinding.Update().
		Where(desktopguestbinding.DesktopIDEQ(desktopID), desktopguestbinding.StateNEQ(store.DesktopGuestRevoked))
	if allocationID != "" {
		q = q.Where(desktopguestbinding.AllocationIDEQ(allocationID))
	}
	n, err := q.SetState(store.DesktopGuestRevoked).SetBootstrapHash("").SetTokenHash("").
		SetSessionID("").SetConnectionEpoch(0).SetRevokedAt(now).SetRevokeReason(reason).
		AddRevision(1).SetUpdatedAt(now).Save(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	return n, nil
}

// RevokeDesktopGuestBindings implements store.DesktopGuestStore.
func (s *DesktopStore) RevokeDesktopGuestBindings(ctx context.Context, desktopID, allocationID, reason string) (int, error) {
	if desktopID == "" {
		return 0, fmt.Errorf("%w: desktop id is required", store.ErrInvalidInput)
	}
	return revokeGuestBindingsTx(ctx, s.client, desktopID, allocationID, reason, time.Now().UTC().Truncate(time.Microsecond))
}

// GetDesktopGuestBinding implements store.DesktopGuestStore.
func (s *DesktopStore) GetDesktopGuestBinding(ctx context.Context, id string) (*store.DesktopGuestBinding, error) {
	row, err := s.client.DesktopGuestBinding.Get(ctx, id)
	if err != nil {
		return nil, mapError(err)
	}
	return entGuestToStore(row), nil
}

// EvaluateDesktopGuestMedia implements store.DesktopGuestStore. Provider
// confirmation (the launch writer's confirmed dispatch fact with no open
// quarantine) and the bound connection are joined here, in one transaction
// under the desktop row lock, in whichever order they arrived.
func (s *DesktopStore) EvaluateDesktopGuestMedia(ctx context.Context, bindingID, sessionID string, epoch int64, launch store.DesktopGuestLaunch, now time.Time) (store.DesktopGuestMedia, error) {
	now = now.UTC().Truncate(time.Microsecond)
	var out store.DesktopGuestMedia
	err := s.withDesktopTx(ctx, func(c *ent.Client) error {
		row, err := s.guestLaunchTx(ctx, c, launch, now)
		if err != nil {
			out.Reason = store.DesktopGuestRefusalOf(err)
			return err
		}
		out.ProviderConfirmed = row.DispatchState == store.DesktopDispatchConfirmed && !row.Quarantined &&
			row.Status == store.DesktopStatusRunning
		b, err := guestBindingTx(ctx, c, bindingID, launch)
		if err != nil {
			out.Reason = store.DesktopGuestRefusalOf(err)
			return err
		}
		switch {
		case b.State != store.DesktopGuestRedeemed:
			out.Reason = store.DesktopGuestNotRedeemed
		case sessionID == "" || b.SessionID != sessionID:
			out.Reason = store.DesktopGuestStaleSession
		case epoch <= 0 || b.ConnectionEpoch != epoch:
			out.Reason = store.DesktopGuestStaleEpoch
		case b.TokenExpiresAt == nil || !now.Before(*b.TokenExpiresAt):
			out.Reason = store.DesktopGuestExpired
		default:
			out.Connected = true
		}
		out.Eligible = out.Connected && out.ProviderConfirmed
		return nil
	})
	if err != nil {
		if store.DesktopGuestRefusalOf(err) != "" {
			return out, nil
		}
		return store.DesktopGuestMedia{}, err
	}
	return out, nil
}

// CheckDesktopGuestSession implements store.DesktopGuestStore.
func (s *DesktopStore) CheckDesktopGuestSession(ctx context.Context, bindingID, sessionID, tokenHash string, launch store.DesktopGuestLaunch, now time.Time) (*store.DesktopGuestBinding, error) {
	now = now.UTC().Truncate(time.Microsecond)
	var out *store.DesktopGuestBinding
	err := s.withDesktopTx(ctx, func(c *ent.Client) error {
		if _, err := s.guestLaunchTx(ctx, c, launch, now); err != nil {
			return err
		}
		b, err := guestBindingTx(ctx, c, bindingID, launch)
		if err != nil {
			return err
		}
		if err := guestTokenTx(b, tokenHash, now); err != nil {
			return err
		}
		if sessionID == "" || b.SessionID != sessionID {
			return guestRefused(store.DesktopGuestStaleSession)
		}
		out = entGuestToStore(b)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetDesktopGuestBindingByLaunch implements store.DesktopGuestStore.
func (s *DesktopStore) GetDesktopGuestBindingByLaunch(ctx context.Context, allocationID string, incarnation int64) (*store.DesktopGuestBinding, error) {
	row, err := s.client.DesktopGuestBinding.Query().
		Where(desktopguestbinding.AllocationIDEQ(allocationID), desktopguestbinding.IncarnationEQ(incarnation)).Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entGuestToStore(row), nil
}
