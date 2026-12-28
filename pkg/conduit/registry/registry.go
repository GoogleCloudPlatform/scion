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

package registry

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"time"
)

// Clock is the registry's time source. Inject a fake in tests.
type Clock interface {
	Now() time.Time
}

// ClockFunc adapts a function to Clock.
type ClockFunc func() time.Time

// Now implements Clock.
func (f ClockFunc) Now() time.Time { return f() }

// Config configures a Registry. Zero values select the defaults.
type Config struct {
	// RelayStaleAfter is how old a relay's last_seen may be before the relay
	// (and therefore all its sessions) is considered dead. Default 60s.
	RelayStaleAfter time.Duration
	// SessionStaleAfter is how old a session's last_seen may be before the
	// session is no longer live. Default 90s.
	SessionStaleAfter time.Duration
	// SessionReapAfter is how old a session's last_seen must be before
	// ReapStaleSessions deletes the row regardless of its relay's state.
	// It must exceed SessionStaleAfter by a wide margin. Default 10m. New
	// normalises a value <= SessionStaleAfter (after defaults are applied)
	// to max(DefaultSessionReapAfter, 2*SessionStaleAfter), so the
	// default-horizon ReapStaleSessions call never errors.
	SessionReapAfter time.Duration
	// Clock supplies timestamps for writes and admission checks. Default:
	// the wall clock.
	Clock Clock
}

// Registry implements the Conduit registry logic on top of a Store.
type Registry struct {
	store Store
	cfg   Config
}

// New returns a Registry over store.
func New(store Store, cfg Config) *Registry {
	if cfg.RelayStaleAfter <= 0 {
		cfg.RelayStaleAfter = DefaultRelayStaleAfter
	}
	if cfg.SessionStaleAfter <= 0 {
		cfg.SessionStaleAfter = DefaultSessionStaleAfter
	}
	if cfg.SessionReapAfter <= 0 {
		cfg.SessionReapAfter = DefaultSessionReapAfter
	}
	if cfg.SessionReapAfter <= cfg.SessionStaleAfter {
		cfg.SessionReapAfter = max(DefaultSessionReapAfter, 2*cfg.SessionStaleAfter)
	}
	if cfg.Clock == nil {
		cfg.Clock = ClockFunc(time.Now)
	}
	return &Registry{store: store, cfg: cfg}
}

func (r *Registry) now() time.Time { return r.cfg.Clock.Now().UTC() }

// Now is the registry clock: the time last_seen is written and judged by.
func (r *Registry) Now() time.Time { return r.now() }

// RegisterRelay registers (or re-registers) a relay instance and returns its
// new generation, which is strictly greater than any generation previously
// returned for the same instance_id. In hosted-HA mode the caller must run
// SelfCheck first and refuse to start if it fails (design §3.4, §3.9).
// Zero StartedAt/LastSeen are filled from the clock.
//
// Generation assignment: re-registering an existing row yields stored+1
// (database-derived, immune to the clock). A NEW row (first registration,
// or one previously removed by PruneRelayInstances) is seeded with the
// clock's Unix milliseconds rather than 1, so generations stay monotonic
// across a prune even for stable instance ids: a pruned id has been idle
// for at least the prune horizon (default 7 days), so a fresh millisecond
// seed exceeds any generation it held before. Residual assumption: node
// clocks are roughly correct (not wrong by days), the same NTP assumption
// as the liveness checks. ri.Generation on input is ignored.
func (r *Registry) RegisterRelay(ctx context.Context, ri RelayInstance) (int64, error) {
	if ri.InstanceID == "" {
		return 0, fmt.Errorf("%w: empty instance_id", ErrInvalidInput)
	}
	now := r.now()
	if ri.StartedAt.IsZero() {
		ri.StartedAt = now
	}
	if ri.LastSeen.IsZero() {
		ri.LastSeen = now
	}
	ri.Generation = now.UnixMilli()
	if ri.Generation <= 0 {
		ri.Generation = 1
	}
	return r.store.RegisterRelay(ctx, ri)
}

// SweepOwnOlderGenerations deletes the session rows a previous incarnation
// of instanceID left behind (relay_generation < currentGen). Call it right
// after RegisterRelay.
func (r *Registry) SweepOwnOlderGenerations(ctx context.Context, instanceID string, currentGen int64) (int, error) {
	if instanceID == "" || currentGen <= 0 {
		return 0, fmt.Errorf("%w: sweep needs instance_id and a positive generation", ErrInvalidInput)
	}
	return r.store.DeleteSessionsOfOlderGenerations(ctx, instanceID, currentGen)
}

// HeartbeatRelay refreshes the relay's last_seen. ErrRelaySuperseded means a
// newer generation of this instance registered (or the row is gone): the
// caller must stop acting as this relay.
func (r *Registry) HeartbeatRelay(ctx context.Context, instanceID string, gen int64) error {
	return r.store.HeartbeatRelay(ctx, instanceID, gen, r.now())
}

// SetRelayDraining marks the relay draining (or not). Generation-fenced.
func (r *Registry) SetRelayDraining(ctx context.Context, instanceID string, gen int64, draining bool) error {
	return r.store.SetRelayDraining(ctx, instanceID, gen, draining)
}

// InsertSessionWithNextEpoch validates rec, allocates the principal's next
// connection_epoch and inserts the session row in one transaction. The
// input ConnectionEpoch is ignored; zero ConnectedAt/LastSeen are filled
// from the clock. relay-peer principals are rejected: they never have
// session rows (§3.4).
func (r *Registry) InsertSessionWithNextEpoch(ctx context.Context, rec SessionRecord) (int64, error) {
	if err := validateSession(rec); err != nil {
		return 0, err
	}
	now := r.now()
	if rec.ConnectedAt.IsZero() {
		rec.ConnectedAt = now
	}
	if rec.LastSeen.IsZero() {
		rec.LastSeen = now
	}
	rec.ConnectionEpoch = 0
	return r.store.InsertSessionWithNextEpoch(ctx, rec)
}

func validateSession(rec SessionRecord) error {
	switch rec.PrincipalKind {
	case PrincipalAgent, PrincipalBroker, PrincipalUser, PrincipalDesktop:
	case PrincipalRelayPeer:
		return fmt.Errorf("%w: relay-peer principals never have conduit_sessions rows", ErrInvalidInput)
	default:
		return fmt.Errorf("%w: unknown principal kind %q", ErrInvalidInput, rec.PrincipalKind)
	}
	switch rec.Transport {
	case TransportWS, TransportGRPC, TransportH1Pair:
	default:
		return fmt.Errorf("%w: unknown transport %q", ErrInvalidInput, rec.Transport)
	}
	switch {
	case rec.SessionID == "":
		return fmt.Errorf("%w: empty session_id", ErrInvalidInput)
	case rec.PrincipalID == "":
		return fmt.Errorf("%w: empty principal_id", ErrInvalidInput)
	case rec.RelayInstanceID == "":
		return fmt.Errorf("%w: empty relay_instance_id", ErrInvalidInput)
	case rec.RelayGeneration <= 0:
		return fmt.Errorf("%w: relay_generation must be positive", ErrInvalidInput)
	case rec.PrincipalKind != PrincipalUser && rec.EndpointIncarnation == "":
		return fmt.Errorf("%w: %s sessions need an endpoint_incarnation", ErrInvalidInput, rec.PrincipalKind)
	// Mirror the Want rules so a row that could never be routed is refused
	// at handshake instead of silently consuming an epoch: agent lookups
	// always carry a project, broker lookups never do.
	case rec.PrincipalKind == PrincipalAgent && rec.ProjectID == "":
		return fmt.Errorf("%w: agent sessions need a project_id", ErrInvalidInput)
	case rec.PrincipalKind == PrincipalBroker && rec.ProjectID != "":
		return fmt.Errorf("%w: broker sessions must not carry a project_id", ErrInvalidInput)
	case rec.PrincipalKind == PrincipalDesktop && rec.ProjectID == "":
		return fmt.Errorf("%w: desktop sessions need a project_id", ErrInvalidInput)
	case rec.PrincipalKind == PrincipalDesktop && rec.ExecScope == "":
		return fmt.Errorf("%w: desktop sessions need the desktop id as exec_scope", ErrInvalidInput)
	}
	return nil
}

// TouchSession bumps the session's last_seen (on pong). ErrSessionNotFound
// means the row was reaped or replaced; the relay should close the session.
func (r *Registry) TouchSession(ctx context.Context, sessionID string) error {
	return r.store.TouchSession(ctx, sessionID, r.now())
}

// SetSessionDraining marks a session draining: it stops being eligible and
// admissible for new work.
func (r *Registry) SetSessionDraining(ctx context.Context, sessionID string) error {
	return r.store.SetSessionDraining(ctx, sessionID)
}

// SetRelaySessionsDraining marks every session of this relay generation
// draining in one write (planned relay drain). Generation-fenced: a stale
// generation updates nothing and returns ErrRelaySuperseded.
func (r *Registry) SetRelaySessionsDraining(ctx context.Context, instanceID string, gen int64) (int, error) {
	if instanceID == "" || gen <= 0 {
		return 0, fmt.Errorf("%w: relay session drain needs instance_id and a positive generation", ErrInvalidInput)
	}
	return r.store.SetRelaySessionsDraining(ctx, instanceID, gen)
}

// DeleteSessionCAS deletes a session row only if it was created by
// relayInstanceID in generation relayGen. A stale generation (e.g. an old
// disconnect arriving after replacement) deletes nothing.
//
// The owning relay (1d) should retry a delete that fails with an error
// (e.g. a transient database failure); it is idempotent. ReapStaleSessions
// is the backstop for rows whose delete never succeeds.
func (r *Registry) DeleteSessionCAS(ctx context.Context, sessionID, relayInstanceID string, relayGen int64) (bool, error) {
	return r.store.DeleteSessionCAS(ctx, sessionID, relayInstanceID, relayGen)
}

// ForgetPrincipalEpoch deletes an agent's or desktop allocation's epoch
// counter row when it is deleted (agent uuids and allocation ids are never
// reused). Broker and user rows are kept forever because those IDs are
// reused; asking to forget them is an error.
func (r *Registry) ForgetPrincipalEpoch(ctx context.Context, principalKind, principalID string) error {
	if principalKind != PrincipalAgent && principalKind != PrincipalDesktop {
		return fmt.Errorf("%w: only agent and desktop epoch rows may be deleted (got %q)", ErrInvalidInput, principalKind)
	}
	if principalID == "" {
		return fmt.Errorf("%w: empty principal_id", ErrInvalidInput)
	}
	return r.store.DeletePrincipalEpoch(ctx, principalKind, principalID)
}

// ReapStaleRelays is the singleton reaper body: it deletes every session
// whose relay has not been seen for longer than staleAfter (<=0 ⇒
// Config.RelayStaleAfter, default 60s), cascading the relay's death to its
// sessions. Relay rows are kept so re-registration stays stored+1 and never
// depends on the clock. An explicit staleAfter below Config.RelayStaleAfter
// returns ErrInvalidInput, so a misconfigured caller cannot reap the
// sessions of relays that are heartbeating normally. The caller (1d) runs it under leader election. A relay that
// comes back after being reaped finds TouchSession returning
// ErrSessionNotFound for its old sessions and must close them.
func (r *Registry) ReapStaleRelays(ctx context.Context, staleAfter time.Duration, now time.Time) (int, error) {
	if staleAfter <= 0 {
		staleAfter = r.cfg.RelayStaleAfter
	}
	if staleAfter < r.cfg.RelayStaleAfter {
		return 0, fmt.Errorf("%w: relay reap horizon %s is below RelayStaleAfter %s",
			ErrInvalidInput, staleAfter, r.cfg.RelayStaleAfter)
	}
	return r.store.DeleteSessionsOfStaleRelays(ctx, now.UTC().Add(-staleAfter))
}

// ReapStaleSessions deletes session rows whose own last_seen is older than
// olderThan (<=0 ⇒ Config.SessionReapAfter, default 10m), whatever their
// relay's state. It is the backstop for rows a live relay failed to delete
// (see DeleteSessionCAS). Such rows are already neither eligible nor
// admissible (session_stale); this only stops them accumulating. It is one
// write-first DELETE and never touches the epoch table. olderThan must
// exceed Config.SessionStaleAfter, so a live session that missed a
// heartbeat or two is never touched; otherwise it returns ErrInvalidInput.
// Run it from the same singleton as ReapStaleRelays.
func (r *Registry) ReapStaleSessions(ctx context.Context, olderThan time.Duration, now time.Time) (int, error) {
	if olderThan <= 0 {
		olderThan = r.cfg.SessionReapAfter
	}
	if olderThan <= r.cfg.SessionStaleAfter {
		return 0, fmt.Errorf("%w: session reap horizon %s must exceed SessionStaleAfter %s",
			ErrInvalidInput, olderThan, r.cfg.SessionStaleAfter)
	}
	return r.store.DeleteStaleSessions(ctx, now.UTC().Add(-olderThan))
}

// PruneRelayInstances deletes relay_instances rows that have no sessions and
// whose last_seen is older than olderThan (DefaultRelayPruneAfter when <= 0).
// It bounds the growth of the table when instance ids are unique per process
// start. It is safe because a pruned relay that comes back finds
// HeartbeatRelay/SetRelayDraining/InsertSessionWithNextEpoch fenced with
// ErrRelaySuperseded and must re-register; the horizon is far beyond the
// reaper's, so any session such a relay could still insert would be reaped
// anyway. A pruned id that later re-registers is seeded with a clock-based
// generation (see RegisterRelay), so it never reuses a generation an old
// process might still hold, provided clocks are not wrong by more than
// the prune horizon. An explicit olderThan below MinRelayPruneAfter (1h),
// or below Config.RelayStaleAfter if that is larger, returns
// ErrInvalidInput without touching the store, so live idle relays are
// never pruned; callers should keep it far larger than the expected clock
// skew (the default 7d).
//
// On Postgres a session inserted concurrently into a relay being pruned can
// be cascade-deleted (see entadapter DeleteIdleRelays). It fails closed: the
// session is already relay_stale, and the relay is superseded on its next
// heartbeat. The floor keeps this to relays idle for at least an hour.
// Run it from the same singleton as ReapStaleRelays.
func (r *Registry) PruneRelayInstances(ctx context.Context, olderThan time.Duration, now time.Time) (int, error) {
	if olderThan <= 0 {
		olderThan = DefaultRelayPruneAfter
	}
	if floor := max(MinRelayPruneAfter, r.cfg.RelayStaleAfter); olderThan < floor {
		return 0, fmt.Errorf("%w: relay prune horizon %s is below the minimum %s",
			ErrInvalidInput, olderThan, floor)
	}
	return r.store.DeleteIdleRelays(ctx, now.UTC().Add(-olderThan))
}

// checkWant validates w for a lookup of principalKind. The returned reason
// is used by Admission when it refuses.
func checkWant(principalKind string, w Want) (Reason, error) {
	if w.AnyExecScope && w.ExecScope != "" {
		return ReasonExecScopeMismatch, fmt.Errorf("%w: want sets both ExecScope and AnyExecScope", ErrInvalidInput)
	}
	switch principalKind {
	case PrincipalAgent, PrincipalBroker, PrincipalDesktop:
	default:
		return ReasonOK, nil
	}
	if w.Incarnation == "" {
		return ReasonIncarnationMismatch, fmt.Errorf("%w: no authoritative incarnation", ErrIncompleteWant)
	}
	if principalKind == PrincipalAgent && w.ProjectID == "" {
		return ReasonProjectMismatch, fmt.Errorf("%w: agent lookup without project", ErrIncompleteWant)
	}
	if principalKind == PrincipalDesktop {
		if w.ProjectID == "" {
			return ReasonProjectMismatch, fmt.Errorf("%w: desktop lookup without project", ErrIncompleteWant)
		}
		if w.AnyExecScope || w.ExecScope == "" {
			return ReasonExecScopeMismatch, fmt.Errorf("%w: desktop lookup without desktop id", ErrIncompleteWant)
		}
	}
	return ReasonOK, nil
}

// Eligible returns the sessions of (principalKind, principalID) that may
// serve w, filtered BEFORE ranking (live ∧ ¬draining ∧ project ∧ exec_scope
// ∧ current incarnation ∧ capability ∧ current epoch) and then ranked
// freshest-first (sessions on non-draining relays first, then last_seen,
// then epoch, newest first). Only agent, broker and desktop principals are routable;
// other kinds return ErrNotRoutable.
//
// A session on a draining *relay* stays eligible (and admissible) and is
// only ranked after sessions on non-draining relays, so draining a relay
// never makes a principal unreachable before it has reconnected elsewhere.
// Exclusion during a drain happens at the session level: the relay marks
// a session draining (SetSessionDraining, or SetRelaySessionsDraining for
// every session of its generation on shutdown) before it sends GoAway,
// and draining sessions are filtered out.
func (r *Registry) Eligible(ctx context.Context, principalKind, principalID string, w Want, now time.Time) ([]SessionRecord, error) {
	recs, _, err := r.EligibleWithDraining(ctx, principalKind, principalID, w, now)
	return recs, err
}

// EligibleWithDraining is Eligible, plus — when no session is eligible —
// any live sessions excluded solely because they are draining
// (ReasonDraining, and would otherwise classify as ReasonOK for w),
// ranked newest-first (connection epoch, then last_seen, then session_id).
// When at least one session is eligible, draining is nil.
func (r *Registry) EligibleWithDraining(ctx context.Context, principalKind, principalID string, w Want, now time.Time) (eligible, draining []SessionRecord, err error) {
	switch principalKind {
	case PrincipalAgent, PrincipalBroker, PrincipalDesktop:
	default:
		return nil, nil, fmt.Errorf("%w: %q", ErrNotRoutable, principalKind)
	}
	if _, err := checkWant(principalKind, w); err != nil {
		return nil, nil, err
	}
	ps, err := r.store.ListPrincipalSessions(ctx, principalKind, principalID)
	if err != nil {
		return nil, nil, err
	}
	now = now.UTC()
	var out []SessionView
	var drainOut []SessionView
	for _, v := range ps.Sessions {
		switch r.classify(ps, v, w, now) {
		case ReasonOK:
			out = append(out, v)
		case ReasonDraining:
			nonDraining := v
			nonDraining.Session.Draining = false
			if r.classify(ps, nonDraining, w, now) == ReasonOK {
				drainOut = append(drainOut, v)
			}
		}
	}
	if len(out) > 0 {
		sort.SliceStable(out, func(i, j int) bool {
			a, b := out[i], out[j]
			if ad, bd := a.Relay.Draining, b.Relay.Draining; ad != bd {
				return !ad
			}
			if !a.Session.LastSeen.Equal(b.Session.LastSeen) {
				return a.Session.LastSeen.After(b.Session.LastSeen)
			}
			if a.Session.ConnectionEpoch != b.Session.ConnectionEpoch {
				return a.Session.ConnectionEpoch > b.Session.ConnectionEpoch
			}
			return a.Session.SessionID < b.Session.SessionID
		})
		recs := make([]SessionRecord, len(out))
		for i, v := range out {
			recs[i] = v.Session
		}
		return recs, nil, nil
	}
	if len(drainOut) == 0 {
		return nil, nil, nil
	}
	sort.SliceStable(drainOut, func(i, j int) bool {
		a, b := drainOut[i], drainOut[j]
		if a.Session.ConnectionEpoch != b.Session.ConnectionEpoch {
			return a.Session.ConnectionEpoch > b.Session.ConnectionEpoch
		}
		if !a.Session.LastSeen.Equal(b.Session.LastSeen) {
			return a.Session.LastSeen.After(b.Session.LastSeen)
		}
		return a.Session.SessionID < b.Session.SessionID
	})
	drecs := make([]SessionRecord, len(drainOut))
	for i, v := range drainOut {
		drecs[i] = v.Session
	}
	return nil, drecs, nil
}

// IsAdmissible is the admission fence for StreamOpen and RPC on sessionID.
// It fails closed: on a read error it returns (false, err) and the caller
// must refuse.
func (r *Registry) IsAdmissible(ctx context.Context, sessionID string, w Want) (bool, error) {
	d, err := r.Admission(ctx, sessionID, w)
	return d.Admissible, err
}

// Admission is IsAdmissible with the reason. For agent and broker sessions
// it requires: row present, relay live and of the session's generation,
// session live, not draining, project/exec_scope/incarnation equal to w,
// capability advertised (if w.Capability is set), and the epoch current for
// the principal's kind. For user sessions only presence, liveness and
// draining apply (w is ignored; epochs are audit-only for users).
func (r *Registry) Admission(ctx context.Context, sessionID string, w Want) (Decision, error) {
	ps, found, err := r.store.ListPrincipalSessionsBySession(ctx, sessionID)
	if err != nil {
		return Decision{Reason: ReasonReadError}, err
	}
	if !found {
		return Decision{Reason: ReasonNotFound}, nil
	}
	var v SessionView
	ok := false
	for _, s := range ps.Sessions {
		if s.Session.SessionID == sessionID {
			v, ok = s, true
			break
		}
	}
	if !ok {
		return Decision{Reason: ReasonNotFound}, nil
	}
	if reason, err := checkWant(v.Session.PrincipalKind, w); err != nil {
		return Decision{Reason: reason}, err
	}
	reason := r.classify(ps, v, w, r.now())
	return Decision{Admissible: reason == ReasonOK, Reason: reason}, nil
}

// classify applies the full filter to one session. It is the single policy
// function shared by Eligible and Admission.
func (r *Registry) classify(ps PrincipalSessions, v SessionView, w Want, now time.Time) Reason {
	s := v.Session
	switch s.PrincipalKind {
	case PrincipalAgent, PrincipalBroker, PrincipalUser, PrincipalDesktop:
	default:
		return ReasonNotRoutable
	}
	if reason := r.liveness(v, now); reason != ReasonOK {
		return reason
	}
	if s.Draining {
		return ReasonDraining
	}
	if s.PrincipalKind == PrincipalUser {
		// Users are never resolved by principal; the hub splices to the
		// exact session_id. No Want matching, no epoch currency.
		return ReasonOK
	}
	switch {
	case s.ProjectID != w.ProjectID:
		return ReasonProjectMismatch
	case !w.AnyExecScope && s.ExecScope != w.ExecScope:
		return ReasonExecScopeMismatch
	case w.Incarnation == "" || s.EndpointIncarnation != w.Incarnation:
		return ReasonIncarnationMismatch
	case w.Capability != "" && !s.Capabilities.Has(w.Capability):
		return ReasonCapabilityMissing
	case !EpochCurrent(ps, s):
		return ReasonEpochObsolete
	}
	return ReasonOK
}

func (r *Registry) liveness(v SessionView, now time.Time) Reason {
	switch {
	case v.Relay == nil:
		return ReasonRelayMissing
	case v.Relay.Generation != v.Session.RelayGeneration:
		return ReasonRelaySuperseded
	case r.relayStale(*v.Relay, now):
		return ReasonRelayStale
	case now.Sub(v.Session.LastSeen) > r.cfg.SessionStaleAfter:
		return ReasonSessionStale
	}
	return ReasonOK
}

// relayStale is the one relay staleness rule: a relay whose last_seen is
// older than Config.RelayStaleAfter is dead, and so is every session it
// holds. Session liveness and relay eligibility both use it.
func (r *Registry) relayStale(ri RelayInstance, now time.Time) bool {
	return now.Sub(ri.LastSeen) > r.cfg.RelayStaleAfter
}

// RelayTransports lists the transports a separate relay serves (design
// §3.9: ws only while grpc is frozen). Relay rows do not record their
// transports: every relay serves exactly these.
var RelayTransports = []string{TransportWS}

// EligibleRelays returns the relays a new session for transport may be
// placed on (design §3.9 "Relay selection"): live by relayStale, not
// draining, addressable (a non-empty internal_endpoint) and serving
// transport. It is the single eligibility filter: readiness reporting and
// relay selection both use it. It fails closed on a read error.
func (r *Registry) EligibleRelays(ctx context.Context, transport string, now time.Time) ([]RelayInstance, error) {
	if !slices.Contains(RelayTransports, transport) {
		return nil, nil
	}
	all, err := r.store.ListRelays(ctx)
	if err != nil {
		return nil, err
	}
	now = now.UTC()
	var out []RelayInstance
	for _, ri := range all {
		if r.relayStale(ri, now) || ri.Draining || ri.InternalEndpoint == "" {
			continue
		}
		out = append(out, ri)
	}
	return out, nil
}

// LiveRelays returns the relays live by relayStale with a non-empty
// internal_endpoint, draining ones included: the relays that may hold
// sessions, which a terminating hub ingress asks to drain the sessions it
// proxied (design §3.9 "Drain through the proxy").
func (r *Registry) LiveRelays(ctx context.Context, now time.Time) ([]RelayInstance, error) {
	all, err := r.store.ListRelays(ctx)
	if err != nil {
		return nil, err
	}
	now = now.UTC()
	var out []RelayInstance
	for _, ri := range all {
		if r.relayStale(ri, now) || ri.InternalEndpoint == "" {
			continue
		}
		out = append(out, ri)
	}
	return out, nil
}

// EpochCurrent reports whether s holds the current connection_epoch for its
// principal, per the kind-specific rule of design §3.4 ("Epoch currency by
// principal kind"):
//
//   - agent, desktop: s.ConnectionEpoch == the principal's durable counter,
//     so the newest connection fences every older one (a desktop principal
//     is one allocation, so a superseded allocation never beats a new one).
//   - broker: no other session of the same broker on the same relay
//     instance has a higher epoch (a reconnect to the same relay supersedes
//     its predecessor; sessions on other relays stay current).
//   - user: always true (audit-only epoch).
//   - relay-peer / unknown: false.
func EpochCurrent(ps PrincipalSessions, s SessionRecord) bool {
	switch s.PrincipalKind {
	case PrincipalAgent, PrincipalDesktop:
		return ps.CurrentEpoch > 0 && s.ConnectionEpoch == ps.CurrentEpoch
	case PrincipalBroker:
		for _, o := range ps.Sessions {
			if o.Session.RelayInstanceID == s.RelayInstanceID && o.Session.ConnectionEpoch > s.ConnectionEpoch {
				return false
			}
		}
		return true
	case PrincipalUser:
		return true
	default:
		return false
	}
}
