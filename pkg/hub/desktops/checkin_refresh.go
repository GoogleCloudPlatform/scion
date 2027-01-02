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

package desktops

import (
	"context"
	"errors"
	"strconv"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// CheckinCause classifies a refused check-in. Every cause refuses; only
// CheckinSuperseded claims that a newer connection exists.
type CheckinCause string

// Refusal causes.
const (
	// CheckinBeforeBind is a check-in entered before the connection was armed.
	CheckinBeforeBind CheckinCause = "before_bind"
	// CheckinNotTracked is a check-in of a session with no live record.
	CheckinNotTracked CheckinCause = "not_tracked"
	// CheckinExpired is a check-in at or after the deadline or its evaluation
	// budget.
	CheckinExpired CheckinCause = "expired"
	// CheckinIdentityMismatch is a principal, session, binding or registry row
	// that does not name the armed connection.
	CheckinIdentityMismatch CheckinCause = "identity_mismatch"
	// CheckinCredentialDenied is a refused credential or launch.
	CheckinCredentialDenied CheckinCause = "credential_denied"
	// CheckinSessionRowMissing is a registry without the session's row.
	CheckinSessionRowMissing CheckinCause = "session_row_missing"
	// CheckinEpochUnknown is a principal without a durable epoch counter.
	CheckinEpochUnknown CheckinCause = "epoch_unknown"
	// CheckinSuperseded is a durable counter strictly higher than the bound
	// epoch.
	CheckinSuperseded CheckinCause = "superseded"
	// CheckinEvaluationFailed is a store or registry error or a timeout.
	CheckinEvaluationFailed CheckinCause = "evaluation_failed"
)

// CheckinRefusal is a refused check-in. Its message carries no credential.
type CheckinRefusal struct {
	Cause CheckinCause
	// Denial is the credential refusal behind CheckinCredentialDenied.
	Denial store.DesktopGuestRefusal
}

func (r *CheckinRefusal) Error() string {
	return "desktop guest check-in refused: " + string(r.Cause)
}

// CheckinCredentials verifies a guest token against its bound connection.
// *GuestCredentials implements it.
type CheckinCredentials interface {
	CheckSession(ctx context.Context, bindingID, sessionID, token string) (*store.DesktopGuestBinding, error)
}

// CheckinSessions reads a principal's registry rows and epoch counter.
// registry.Store implements it.
type CheckinSessions interface {
	ListPrincipalSessions(ctx context.Context, principalKind, principalID string) (registry.PrincipalSessions, error)
}

// Refresh evaluates one in-band check-in of sess for p. Success moves the
// deadline; any refusal (always a *CheckinRefusal) ends the record, and the
// caller closes the session by returning the error to it.
func (t *CheckinTracker) Refresh(ctx context.Context, p relay.Principal, sess relay.RefreshSession, token string,
	creds CheckinCredentials, sessions CheckinSessions) error {
	if t == nil {
		return &CheckinRefusal{Cause: CheckinNotTracked}
	}
	clk := t.cfg.Clock

	t.mu.Lock()
	r := t.records[sess.SessionID]
	if r == nil {
		t.mu.Unlock()
		return &CheckinRefusal{Cause: CheckinNotTracked}
	}
	refuseLocked := func(cause CheckinCause) error {
		t.claimTerminalLocked(r)
		t.mu.Unlock()
		return &CheckinRefusal{Cause: cause}
	}
	// Eligibility is decided at callback entry: a pending record gets no
	// credit, and ending it keeps a slow bind from arming it afterwards.
	if r.state == checkinPending {
		return refuseLocked(CheckinBeforeBind)
	}
	start := clk.Now()
	id := r.id
	switch {
	case r.state != checkinArmed:
		return refuseLocked(CheckinNotTracked)
	case p.Kind != registry.PrincipalDesktop || p.SessionID != sess.SessionID || p.ID != id.AllocationID ||
		p.ProjectID != id.ProjectID || p.ExecScope != id.ExecScope || p.Incarnation != id.Incarnation ||
		sess.EndpointIncarnation != id.EndpointIncarnation:
		return refuseLocked(CheckinIdentityMismatch)
	case !start.Before(r.deadline):
		return refuseLocked(CheckinExpired)
	}
	version, deadline := r.armVersion, r.deadline
	t.mu.Unlock()

	// The budget runs on the tracker's clock; ctx.Deadline is never set from
	// it, and an earlier cancellation of ctx still applies.
	evalCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	evalTimer := clk.AfterFunc(min(t.cfg.EvalTimeout, deadline.Sub(start)), cancel)
	defer evalTimer.Stop()

	refusal := evaluateCheckin(evalCtx, id, token, creds, sessions)

	t.mu.Lock()
	if refusal != nil {
		t.claimTerminalLocked(r)
		t.mu.Unlock()
		return refusal
	}
	now := clk.Now()
	if evalCtx.Err() != nil || t.records[r.sessionID] != r || r.state != checkinArmed || r.armVersion != version ||
		!now.Before(r.deadline) || !now.Before(start.Add(t.cfg.EvalTimeout)) {
		return refuseLocked(CheckinExpired)
	}
	t.armTimerLocked(r, now, t.cfg.RenewedCheckinDeadline)
	t.mu.Unlock()
	return nil
}

// evaluateCheckin runs the live credential, identity and epoch checks of the
// armed connection id. It never looks for a successor.
func evaluateCheckin(ctx context.Context, id CheckinIdentity, token string,
	creds CheckinCredentials, sessions CheckinSessions) *CheckinRefusal {
	refuse := func(c CheckinCause) *CheckinRefusal { return &CheckinRefusal{Cause: c} }

	b, err := creds.CheckSession(ctx, id.BindingID, id.SessionID, token)
	switch {
	case errors.Is(err, ErrGuestDenied):
		return &CheckinRefusal{Cause: CheckinCredentialDenied, Denial: GuestCause(err)}
	case err != nil:
		return refuse(CheckinEvaluationFailed)
	case b == nil || id.BoundEpoch <= 0 || b.ID != id.BindingID || b.AllocationID != id.AllocationID ||
		b.ProjectID != id.ProjectID || b.DesktopID != id.ExecScope ||
		strconv.FormatInt(b.Incarnation, 10) != id.Incarnation || b.SessionID != id.SessionID ||
		b.ConnectionEpoch != id.BoundEpoch:
		return refuse(CheckinIdentityMismatch)
	}

	ps, err := sessions.ListPrincipalSessions(ctx, registry.PrincipalDesktop, id.AllocationID)
	if err != nil {
		return refuse(CheckinEvaluationFailed)
	}
	for _, v := range ps.Sessions {
		s := v.Session
		if s.SessionID != id.SessionID {
			continue
		}
		switch {
		case s.PrincipalKind != registry.PrincipalDesktop || s.PrincipalID != id.AllocationID ||
			s.ProjectID != id.ProjectID || s.ExecScope != id.ExecScope ||
			s.EndpointIncarnation != id.EndpointIncarnation || s.RelayInstanceID != id.RelayInstanceID ||
			id.RelayGeneration <= 0 || s.RelayGeneration != id.RelayGeneration ||
			s.ConnectionEpoch != id.BoundEpoch:
			return refuse(CheckinIdentityMismatch)
		case ps.CurrentEpoch <= 0:
			return refuse(CheckinEpochUnknown)
		case ps.CurrentEpoch > id.BoundEpoch:
			return refuse(CheckinSuperseded)
		case !registry.EpochCurrent(ps, s):
			return refuse(CheckinIdentityMismatch)
		}
		return nil
	}
	return refuse(CheckinSessionRowMissing)
}
