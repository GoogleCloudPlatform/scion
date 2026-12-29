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
	"fmt"
	"strconv"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/grant"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

// Watch capture grants (ptone/scion#13142).
//
// A Watch grant is a short-lived, renewable, watch-only grant for one
// desktop-watch stream to the guest's pinned capture source, aimed at exactly
// one guest connection: project, desktop, allocation, incarnation, session
// and epoch. A structurally complete target is never authority by itself. At
// issuance and at every renewal the Hub rechecks, in this order:
//
//  1. the viewer's authorization for the live desktop row (Authorize);
//  2. the live launch: the binding of the desktop's current allocation and
//     incarnation, and its bound session and epoch;
//  3. the live connection: this Hub's relay holds the session with live
//     transport at its current relay generation, and the registry admits it
//     for the desktop (relay present, current and fresh, session fresh and
//     not draining, project, desktop, incarnation, desktop-watch capability
//     and the principal's current epoch);
//  4. durable eligibility (GuestCredentials.Media: provider confirmation,
//     redeemed binding, bound session and epoch, unexpired credential);
//  5. steps 2 and 3 again, so a disconnect or replacement that lands after
//     the durable read is caught, and nothing is minted for a connection
//     that is no longer the bound, live one. A decision is never retargeted
//     to a replacement connection: it needs its own fresh issuance.
//
// The grant's authorization deadline is the earlier of now plus the
// interval and the guest credential expiry. A credential refresh never
// extends an issued grant; only an accepted renewal does, and a renewal is
// refused once the stream's connection is no longer the bound, live one.
// The in-memory GuestBindings model plays no part in these decisions.

// DefaultWatchInterval is a Watch grant's authorization interval.
const DefaultWatchInterval = 2 * time.Minute

// watchGrantValidity bounds a minted grant's exp-nbf (grant.MaxValidity).
const watchGrantValidity = 30 * time.Second

// ErrWatchDenied is every refusal of a Watch grant. The cause is for logs
// and tests only.
var ErrWatchDenied = errors.New("desktop watch grant denied")

// WatchRefusal is the cause of an ErrWatchDenied.
type WatchRefusal string

// Watch refusal causes.
const (
	WatchUnauthorized    WatchRefusal = "unauthorized"       // the viewer may not watch this desktop
	WatchNoLaunch        WatchRefusal = "no_live_launch"     // desktop, allocation, incarnation or binding is not the live one
	WatchNotConnected    WatchRefusal = "not_connected"      // no bound connection or epoch
	WatchStaleConnection WatchRefusal = "stale_connection"   // the bound connection changed or lost its live transport
	WatchNotAdmissible   WatchRefusal = "not_admissible"     // the registry refuses the session (stale, superseded, obsolete epoch)
	WatchNotEligible     WatchRefusal = "not_eligible"       // durable eligibility refused
	WatchCredential      WatchRefusal = "credential_expired" // the guest credential expires too soon
	WatchMismatch        WatchRefusal = "grant_mismatch"     // a renewal names another target or stream
)

// WatchDenial carries the refusal cause.
type WatchDenial struct {
	Cause  WatchRefusal
	Detail string
}

func (d *WatchDenial) Error() string {
	if d.Detail == "" {
		return "desktop watch grant denied: " + string(d.Cause)
	}
	return "desktop watch grant denied: " + string(d.Cause) + ": " + d.Detail
}

// Unwrap lets errors.Is match ErrWatchDenied.
func (d *WatchDenial) Unwrap() error { return ErrWatchDenied }

// WatchCause returns the refusal cause of err ("" when err is not a denial).
func WatchCause(err error) WatchRefusal {
	var d *WatchDenial
	if errors.As(err, &d) {
		return d.Cause
	}
	return ""
}

func watchDenied(c WatchRefusal, format string, args ...any) error {
	return &WatchDenial{Cause: c, Detail: fmt.Sprintf(format, args...)}
}

// WatchSession is the Hub's live view of one guest Conduit session.
type WatchSession struct {
	// Live reports that this Hub's relay holds the session and its
	// transport has not ended.
	Live bool
	// Record is the session's registry row as the relay registered it.
	Record registry.SessionRecord
	// RelayGeneration is the relay's current registered generation.
	RelayGeneration int64
	// Admission is the registry's admission decision for a desktop-watch
	// stream to the desktop.
	Admission registry.Decision
}

// WatchLive reads the live state of guest sessions.
type WatchLive interface {
	GuestSession(ctx context.Context, sessionID string, want registry.Want) (WatchSession, error)
}

// RelayWatchLive is WatchLive over this Hub's relay and the shared
// registry.
type RelayWatchLive struct {
	Relay    *relay.Relay
	Registry *registry.Registry
}

// GuestSession implements WatchLive.
func (l RelayWatchLive) GuestSession(ctx context.Context, sessionID string, want registry.Want) (WatchSession, error) {
	var out WatchSession
	if l.Relay == nil || l.Registry == nil {
		return out, errors.New("desktop watch: relay not running")
	}
	out.RelayGeneration = l.Relay.Generation()
	ls, rec, ok := l.Relay.Local(ctx, sessionID)
	if ok && ls.Err() == nil {
		select {
		case <-ls.Done():
		default:
			out.Live = true
		}
	}
	out.Record = rec
	d, err := l.Registry.Admission(ctx, sessionID, want)
	if err != nil && d.Reason == registry.ReasonReadError {
		return out, err
	}
	out.Admission = d
	return out, nil
}

// WatchRequest asks for a Watch grant on a desktop.
type WatchRequest struct {
	ProjectID string
	DesktopID string
	// Subject is the viewer ("user:<id>").
	Subject string
}

// WatchGrant is a minted Watch grant and the exact session it is for.
type WatchGrant struct {
	Token  []byte
	Claims grant.Claims
	// Want is the registry expectation a stream open on Claims.Target must
	// meet.
	Want registry.Want
}

// WatchRenewal is a minted renewal grant.
type WatchRenewal struct {
	Token      []byte
	AuthzUntil time.Time
}

// WatchDesktops reads authoritative desktop rows.
type WatchDesktops interface {
	GetDesktop(ctx context.Context, id string) (*store.Desktop, error)
}

// WatchGrants issues and renews Watch grants.
type WatchGrants struct {
	Desktops WatchDesktops
	Guests   *GuestCredentials
	Live     WatchLive
	// Signer returns the grant signing key at now.
	Signer func(now time.Time) (*grant.Signer, error)
	Issuer string
	// Authorize decides whether subject may watch the live desktop d. It
	// runs at issuance and at every renewal. Required: nil refuses.
	Authorize func(ctx context.Context, d *store.Desktop, subject string) error
	Interval  time.Duration
	Now       func() time.Time

	// afterEligibility, when set (tests), runs after the durable
	// eligibility read and before the final live recheck.
	afterEligibility func()
}

func (w *WatchGrants) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *WatchGrants) interval() time.Duration {
	if w.Interval > 0 {
		return w.Interval.Truncate(time.Second)
	}
	return DefaultWatchInterval
}

// watchLaunch is the live launch state one decision is bound to.
type watchLaunch struct {
	desktop *store.Desktop
	binding *store.DesktopGuestBinding
	want    registry.Want
	target  grant.Target
}

func watchWant(d *store.Desktop) registry.Want {
	return registry.Want{
		ProjectID: d.ProjectID, ExecScope: d.ID,
		Incarnation: strconv.FormatInt(d.Incarnation, 10), Capability: grant.StreamKindDesktopWatch,
	}
}

// resolve loads the live desktop and its launch binding. allocation and
// incarnation, when set, must equal the live ones (a renewal names them).
func (w *WatchGrants) resolve(ctx context.Context, projectID, desktopID, subject string) (*watchLaunch, error) {
	if w.Desktops == nil || w.Guests == nil || w.Live == nil || w.Signer == nil || w.Authorize == nil {
		return nil, errors.New("desktop watch: grant service not configured")
	}
	d, err := w.Desktops.GetDesktop(ctx, desktopID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, watchDenied(WatchNoLaunch, "desktop not found")
	}
	if err != nil {
		return nil, err
	}
	if d.ProjectID != projectID || d.AllocationID == "" || d.Incarnation <= 0 {
		return nil, watchDenied(WatchNoLaunch, "desktop has no live launch in the project")
	}
	if err := w.Authorize(ctx, d, subject); err != nil {
		return nil, watchDenied(WatchUnauthorized, "%v", err)
	}
	b, err := w.Guests.Store.GetDesktopGuestBindingByLaunch(ctx, d.AllocationID, d.Incarnation)
	if errors.Is(err, store.ErrNotFound) {
		return nil, watchDenied(WatchNoLaunch, "no guest binding for the launch")
	}
	if err != nil {
		return nil, err
	}
	if LaunchOfBinding(b) != LaunchOfDesktop(d) || b.State != store.DesktopGuestRedeemed {
		return nil, watchDenied(WatchNoLaunch, "guest binding is not the live launch's")
	}
	if b.SessionID == "" || b.ConnectionEpoch <= 0 {
		return nil, watchDenied(WatchNotConnected, "no bound guest connection")
	}
	return &watchLaunch{
		desktop: d, binding: b, want: watchWant(d),
		target: grant.Target{
			Kind: grant.TargetKindDesktop, ID: d.AllocationID, EndpointIncarnation: strconv.FormatInt(d.Incarnation, 10),
			SessionID: b.SessionID, ConnectionEpoch: b.ConnectionEpoch,
		},
	}, nil
}

// checkLive verifies that the launch's bound connection is live on this
// Hub's relay at its current generation and admissible in the registry, at
// exactly the bound epoch.
func (w *WatchGrants) checkLive(ctx context.Context, l *watchLaunch) error {
	s, err := w.Live.GuestSession(ctx, l.target.SessionID, l.want)
	if err != nil {
		return err
	}
	r := s.Record
	switch {
	case !s.Live:
		return watchDenied(WatchStaleConnection, "no live transport")
	case r.SessionID != l.target.SessionID || r.PrincipalKind != registry.PrincipalDesktop || r.PrincipalID != l.target.ID:
		return watchDenied(WatchStaleConnection, "session is not the guest's")
	case r.ConnectionEpoch != l.target.ConnectionEpoch:
		return watchDenied(WatchStaleConnection, "session epoch %d is not the bound epoch %d", r.ConnectionEpoch, l.target.ConnectionEpoch)
	case s.RelayGeneration <= 0 || r.RelayGeneration != s.RelayGeneration:
		return watchDenied(WatchStaleConnection, "session relay generation %d is not the current %d", r.RelayGeneration, s.RelayGeneration)
	case !s.Admission.Admissible:
		return watchDenied(WatchNotAdmissible, "%s", s.Admission.Reason)
	}
	return nil
}

// decide runs the full recheck for l and returns the credential expiry
// that caps the decision.
func (w *WatchGrants) decide(ctx context.Context, l *watchLaunch) (time.Time, error) {
	if err := w.checkLive(ctx, l); err != nil {
		return time.Time{}, err
	}
	m, err := w.Guests.Media(ctx, l.binding.ID, l.target.SessionID, l.target.ConnectionEpoch)
	if err != nil {
		return time.Time{}, err
	}
	if !m.Eligible {
		return time.Time{}, watchDenied(WatchNotEligible, "%s", m.Reason)
	}
	if w.afterEligibility != nil {
		w.afterEligibility()
	}
	// The durable read may predate a disconnect or a replacement: read the
	// binding and the live connection again and require both unchanged.
	b, err := w.Guests.Store.GetDesktopGuestBinding(ctx, l.binding.ID)
	if err != nil {
		return time.Time{}, mapWatchStoreErr(err)
	}
	if b.State != store.DesktopGuestRedeemed || b.SessionID != l.target.SessionID || b.ConnectionEpoch != l.target.ConnectionEpoch ||
		LaunchOfBinding(b) != LaunchOfBinding(l.binding) {
		return time.Time{}, watchDenied(WatchStaleConnection, "bound connection changed")
	}
	if err := w.checkLive(ctx, l); err != nil {
		return time.Time{}, err
	}
	exp := earliestExpiry(l.binding.TokenExpiresAt, b.TokenExpiresAt)
	if exp.IsZero() {
		return time.Time{}, watchDenied(WatchCredential, "no guest credential expiry")
	}
	return exp, nil
}

func mapWatchStoreErr(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return watchDenied(WatchNoLaunch, "guest binding gone")
	}
	return err
}

func earliestExpiry(a, b *time.Time) time.Time {
	switch {
	case a == nil || b == nil:
		return time.Time{}
	case a.Before(*b):
		return *a
	}
	return *b
}

// deadline is the authorization deadline for a decision made at now: the
// earlier of now + interval and the credential expiry, in whole seconds,
// and at least one second ahead.
func (w *WatchGrants) deadline(now, credExpiry time.Time) (time.Time, error) {
	until := now.Add(w.interval())
	if credExpiry.Before(until) {
		until = credExpiry
	}
	until = until.Truncate(time.Second)
	if !until.After(now.Truncate(time.Second).Add(time.Second)) {
		return time.Time{}, watchDenied(WatchCredential, "guest credential expires at %s", credExpiry.UTC().Format(time.RFC3339))
	}
	return until, nil
}

// Issue authorizes req and mints a Watch grant for the desktop's bound,
// live guest connection.
func (w *WatchGrants) Issue(ctx context.Context, req WatchRequest) (*WatchGrant, error) {
	l, err := w.resolve(ctx, req.ProjectID, req.DesktopID, req.Subject)
	if err != nil {
		return nil, err
	}
	exp, err := w.decide(ctx, l)
	if err != nil {
		return nil, err
	}
	now := w.now()
	until, err := w.deadline(now, exp)
	if err != nil {
		return nil, err
	}
	signer, err := w.Signer(now)
	if err != nil {
		return nil, err
	}
	c := grant.Claims{
		Issuer: w.Issuer, Subject: req.Subject, ProjectID: l.desktop.ProjectID, Target: l.target,
		Stream:    grant.StreamHeader{Kind: grant.StreamKindDesktopWatch, Params: grant.DesktopWatchParams()},
		NotBefore: now, Expiry: now.Add(watchGrantValidity),
		AuthzUntil: until, AuthzInterval: w.interval(), Via: grant.ViaWatch,
	}
	if c.JTI, err = grant.NewJTI(); err != nil {
		return nil, err
	}
	tok, err := grant.Mint(signer, c)
	if err != nil {
		return nil, err
	}
	c.NotBefore, c.Expiry, c.AuthzUntil = c.NotBefore.Truncate(time.Second), c.Expiry.Truncate(time.Second), c.AuthzUntil.Truncate(time.Second)
	return &WatchGrant{Token: tok, Claims: c, Want: l.want}, nil
}

// Renew rechecks everything Issue checks for the stream streamID opened
// with open and, only if the stream's connection is still the bound, live
// one, mints a renewal grant.
//
// open must be the Hub-held claims of the stream's open grant (the
// WatchGrant.Claims Issue returned, kept by the Hub for that stream) or
// claims re-verified from the open grant token with the Hub's own keys.
// Never build it from client-supplied fields: the subject, project and
// stream binding it carries decide whom the renewal authorizes.
func (w *WatchGrants) Renew(ctx context.Context, desktopID string, open grant.Claims, streamID uint32) (*WatchRenewal, error) {
	if open.Target.Kind != grant.TargetKindDesktop || open.Stream.Kind != grant.StreamKindDesktopWatch || open.Via != grant.ViaWatch || streamID == 0 || open.JTI == "" {
		return nil, watchDenied(WatchMismatch, "not a desktop watch stream")
	}
	l, err := w.resolve(ctx, open.ProjectID, desktopID, open.Subject)
	if err != nil {
		return nil, err
	}
	if l.target != open.Target {
		// The launch moved on, or another connection is bound now: the old
		// stream gets no extension and the replacement is not served by it.
		return nil, watchDenied(WatchStaleConnection, "the stream's connection is no longer the bound one")
	}
	exp, err := w.decide(ctx, l)
	if err != nil {
		return nil, err
	}
	now := w.now()
	until, err := w.deadline(now, exp)
	if err != nil {
		return nil, err
	}
	signer, err := w.Signer(now)
	if err != nil {
		return nil, err
	}
	tok, err := grant.MintRenewal(signer, grant.RenewalClaims{
		Issuer: w.Issuer, Subject: open.Subject, ProjectID: open.ProjectID, Target: open.Target,
		Stream: open.Stream, Via: open.Via, Scope: open.Scope, StreamID: streamID, OpenJTI: open.JTI,
		AuthzUntil: until, NotBefore: now, Expiry: now.Add(watchGrantValidity),
	})
	if err != nil {
		return nil, err
	}
	return &WatchRenewal{Token: tok, AuthzUntil: until}, nil
}

// OpenWatch opens the desktop-watch stream for g on exactly the session g
// names, through this Hub's relay. The relay re-admits the session for the
// same expectation; the guest then verifies the grant against its own
// session and epoch. It returns the stream, its target-side ids and the
// guest session renewals travel on.
func OpenWatch(ctx context.Context, r *relay.Relay, g *WatchGrant) (conduit.Stream, relay.TargetStream, conduit.LocalSession, error) {
	if r == nil || g == nil {
		return nil, relay.TargetStream{}, nil, errors.New("desktop watch: relay not running")
	}
	return r.OpenLocalWithSession(ctx, g.Claims.Target.SessionID, g.Want, &conduitv1.StreamOpen{
		Kind:   conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH,
		Params: grant.DesktopWatchParams(),
		Grant:  g.Token,
	})
}
