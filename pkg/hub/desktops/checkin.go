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
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Owning-relay check-in (ptone/scion#13142).
//
// A guest session whose connection epoch was superseded on another relay gets
// no signal on its own relay. The owning relay therefore requires the guest to
// check in (an in-band AuthRefresh that passes every live check) before a
// deadline, and closes the session when it does not. Only a positive check
// moves the deadline: keepalives, Pings and other frames never do.

// Default check-in budgets. They match the guest's 2s initial and 15s periodic
// check-in with room for one evaluation.
const (
	DefaultInitialCheckinDeadline = 35 * time.Second
	DefaultRenewedCheckinDeadline = 35 * time.Second
	DefaultCheckinEvalTimeout     = 5 * time.Second
	DefaultGuestReleaseTimeout    = 5 * time.Second
)

// CheckinConfig configures a CheckinTracker. A zero (or negative) duration
// selects the default; a nil Clock selects the real clock.
type CheckinConfig struct {
	InitialCheckinDeadline time.Duration
	RenewedCheckinDeadline time.Duration
	EvalTimeout            time.Duration
	ReleaseTimeout         time.Duration
	Clock                  clock.Clock
}

func (c CheckinConfig) withDefaults() CheckinConfig {
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&c.InitialCheckinDeadline, DefaultInitialCheckinDeadline)
	def(&c.RenewedCheckinDeadline, DefaultRenewedCheckinDeadline)
	def(&c.EvalTimeout, DefaultCheckinEvalTimeout)
	def(&c.ReleaseTimeout, DefaultGuestReleaseTimeout)
	if c.Clock == nil {
		c.Clock = clock.Real()
	}
	return c
}

// CheckinHandle is a tracked guest session: it can be closed, and Done
// returns one channel that is closed when the session has ended.
// conduit.LocalSession satisfies it.
type CheckinHandle interface {
	CloseWithCode(code uint32, reason string) error
	Done() <-chan struct{}
}

// CheckinIdentity is the immutable identity of one armed guest connection.
type CheckinIdentity struct {
	SessionID           string
	BindingID           string
	AllocationID        string
	ProjectID           string
	ExecScope           string // the desktop id
	Incarnation         string // canonical decimal
	EndpointIncarnation string
	BoundEpoch          int64
	RelayInstanceID     string
	RelayGeneration     int64
}

// NewCheckinIdentity joins the admitted principal p, the launch binding b,
// the owning relay's record rec of the session and the epoch bound to it. It
// fails unless all four name the same connection.
func NewCheckinIdentity(p relay.Principal, b *store.DesktopGuestBinding, rec registry.SessionRecord, boundEpoch int64) (CheckinIdentity, error) {
	if p.Kind != registry.PrincipalDesktop || b == nil || p.SessionID == "" || boundEpoch <= 0 ||
		b.ID == "" || b.AllocationID != p.ID || b.ProjectID != p.ProjectID || b.DesktopID != p.ExecScope ||
		strconv.FormatInt(b.Incarnation, 10) != p.Incarnation ||
		rec.SessionID != p.SessionID || rec.PrincipalKind != registry.PrincipalDesktop || rec.PrincipalID != p.ID ||
		rec.ProjectID != p.ProjectID || rec.ExecScope != p.ExecScope || rec.EndpointIncarnation != p.Incarnation ||
		rec.ConnectionEpoch != boundEpoch || rec.RelayInstanceID == "" || rec.RelayGeneration <= 0 {
		return CheckinIdentity{}, errors.New("desktop guest check-in: connection identity mismatch")
	}
	return CheckinIdentity{
		SessionID: p.SessionID, BindingID: b.ID, AllocationID: p.ID, ProjectID: p.ProjectID,
		ExecScope: p.ExecScope, Incarnation: p.Incarnation, EndpointIncarnation: rec.EndpointIncarnation,
		BoundEpoch: boundEpoch, RelayInstanceID: rec.RelayInstanceID, RelayGeneration: rec.RelayGeneration,
	}, nil
}

type checkinState int

const (
	checkinPending checkinState = iota
	checkinArmed
	checkinTerminal
	checkinDisarmed
)

// CheckinRecord is the lifecycle record of one served guest connection. Its
// pointer is its identity; every field is guarded by the tracker's mutex.
type CheckinRecord struct {
	sessionID  string
	state      checkinState
	id         CheckinIdentity
	handle     CheckinHandle
	armVersion uint64
	deadline   time.Time
	timer      clock.Timer
}

// ErrCheckinNotPending refuses a reservation or arm.
var ErrCheckinNotPending = errors.New("desktop guest check-in: no pending reservation")

// CheckinTracker holds the check-in records of one conduit runtime.
type CheckinTracker struct {
	cfg CheckinConfig

	mu      sync.Mutex
	records map[string]*CheckinRecord
}

// NewCheckinTracker returns an empty tracker.
func NewCheckinTracker(cfg CheckinConfig) *CheckinTracker {
	return &CheckinTracker{cfg: cfg.withDefaults(), records: map[string]*CheckinRecord{}}
}

// ReleaseTimeout bounds the release of a guest connection.
func (t *CheckinTracker) ReleaseTimeout() time.Duration {
	if t == nil {
		return DefaultGuestReleaseTimeout
	}
	return t.cfg.ReleaseTimeout
}

// Reserve creates the pending record of sessionID, before it is served. A
// second reservation of a present session id is refused.
func (t *CheckinTracker) Reserve(sessionID string) (*CheckinRecord, error) {
	if t == nil || sessionID == "" {
		return nil, ErrCheckinNotPending
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.records[sessionID] != nil {
		return nil, ErrCheckinNotPending
	}
	r := &CheckinRecord{sessionID: sessionID}
	t.records[sessionID] = r
	return r, nil
}

// Pending returns the record of sessionID if it is still pending.
func (t *CheckinTracker) Pending(sessionID string) (*CheckinRecord, bool) {
	if t == nil {
		return nil, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	r := t.records[sessionID]
	if r == nil || r.state != checkinPending {
		return nil, false
	}
	return r, true
}

// Arm moves the pending record r to armed and starts its initial deadline. It
// fails, and can never revive r, once r was refused, disarmed or replaced, ctx
// ended, or the session of handle has already ended. In the last case r stays
// reserved, unarmable, until its Disarm. A session ending after Arm is left to
// Disarm.
func (t *CheckinTracker) Arm(ctx context.Context, r *CheckinRecord, id CheckinIdentity, handle CheckinHandle) error {
	if t == nil || r == nil || handle == nil {
		return ErrCheckinNotPending
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if ctx.Err() != nil || t.records[r.sessionID] != r || r.state != checkinPending || id.SessionID != r.sessionID {
		return ErrCheckinNotPending
	}
	done := handle.Done()
	if done == nil || isClosed(done) {
		// Not dropLocked: the reservation still fences its session id while
		// the connection unwinds.
		r.state = checkinTerminal
		return ErrCheckinNotPending
	}
	r.state, r.id, r.handle = checkinArmed, id, handle
	t.armTimerLocked(r, t.cfg.Clock.Now(), t.cfg.InitialCheckinDeadline)
	return nil
}

// Disarm drops r when its connection is gone. Only r itself is removed, so a
// late disarm never affects a newer record.
func (t *CheckinTracker) Disarm(r *CheckinRecord) {
	if t == nil || r == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if r.state == checkinPending || r.state == checkinArmed {
		r.state = checkinDisarmed
	}
	t.dropLocked(r)
}

// isClosed reports, without waiting, whether done is closed.
func isClosed(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// armTimerLocked replaces r's deadline and timer.
func (t *CheckinTracker) armTimerLocked(r *CheckinRecord, now time.Time, d time.Duration) {
	if r.timer != nil {
		r.timer.Stop()
	}
	r.armVersion++
	r.deadline = now.Add(d)
	version := r.armVersion
	r.timer = t.cfg.Clock.AfterFunc(d, func() { t.expire(r, version) })
}

func (t *CheckinTracker) dropLocked(r *CheckinRecord) {
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	if t.records[r.sessionID] == r {
		delete(t.records, r.sessionID)
	}
}

// claimTerminalLocked ends a live record. It succeeds at most once per record.
func (t *CheckinTracker) claimTerminalLocked(r *CheckinRecord) bool {
	if r.state != checkinPending && r.state != checkinArmed {
		return false
	}
	r.state = checkinTerminal
	t.dropLocked(r)
	return true
}

// expire is the timer of arm version: it closes the session unless the record
// has been renewed or ended since. It depends on no inbound frame and on no
// evaluation in progress.
func (t *CheckinTracker) expire(r *CheckinRecord, version uint64) {
	t.mu.Lock()
	if t.records[r.sessionID] != r || r.state != checkinArmed || r.armVersion != version ||
		t.cfg.Clock.Now().Before(r.deadline) || !t.claimTerminalLocked(r) {
		t.mu.Unlock()
		return
	}
	handle, allocationID := r.handle, r.id.AllocationID
	t.mu.Unlock()
	slog.Warn("Conduit desktop guest check-in expired", "allocation_id", allocationID, "session_id", r.sessionID)
	_ = handle.CloseWithCode(conduit.CloseUnauthenticated, relay.ReasonUnauthenticated+": desktop guest check-in expired")
}
