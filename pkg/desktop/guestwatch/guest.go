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

// Package guestwatch is the managed desktop guest's end of a Watch
// (ptone/scion#13142): the guest-side Conduit target that accepts a
// short-lived, renewable, watch-only capture grant, pins it to the guest's
// one local capture source, enforces its deadline locally even when the Hub
// is unreachable, and filters the RFB conversation to display traffic only.
//
// The guest accepts nothing else on its Conduit session: no tcp, pty, ssh,
// logs or events stream, no listener, no RPC (lifecycle or otherwise). The
// grant names no host, port or path; the guest dials only the capture source
// it was configured with.
package guestwatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/grant"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/target"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

// Close reasons of a watch stream.
const (
	ReasonUnsupportedKind  = "unsupported_kind"
	ReasonGrantInvalid     = "grant_invalid"
	ReasonExpired          = target.ReasonAuthzExpired
	ReasonCaptureUnavail   = "capture_unavailable"
	ReasonWatchOnly        = "watch_only"
	ReasonNoSessionBinding = "no_session_binding"
)

// ErrUntracked refuses a renewal for a stream that is not open here: never
// opened, already ended, or already expired. An expired grant is never
// reopened by a renewal; the Hub must issue a fresh grant on a new stream.
var ErrUntracked = errors.New("guestwatch: renewal for a stream that is not open")

// ErrNoCredential refuses a grant while the guest holds no unexpired
// workload credential.
var ErrNoCredential = errors.New("guestwatch: guest credential expired")

// Guest serves the watch streams of one desktop guest session.
type Guest struct {
	// AllocationID and ProjectID are the guest's own identity (the desktop
	// principal id and its project), from its launch configuration.
	AllocationID string
	ProjectID    string
	// Keys verifies grants. Only keys the guest fetched from the Hub over
	// its own authenticated channel belong here. Required.
	Keys *target.KeyHolder
	// Replay consumes grant and renewal jtis. Required.
	Replay grant.ReplayCache
	// Issuer, when set, must equal every grant's iss.
	Issuer string
	// ClockSkew is passed to grant verification.
	ClockSkew time.Duration
	// Clock drives deadlines (nil = real time).
	Clock clock.Clock
	// CredentialExpiry returns the expiry of the guest's current workload
	// credential, as the Hub last returned it from redeem or refresh. A
	// watch deadline never passes it. Required.
	CredentialExpiry func() time.Time
	// DialCapture connects to the guest-local capture source. It is fixed
	// configuration: nothing in a grant or StreamOpen selects what it
	// dials. Required.
	DialCapture func(ctx context.Context) (io.ReadWriteCloser, error)
	// OnDeny, if set, observes every viewer message the guest refused.
	OnDeny func(streamID uint32, d Denial)
	// OnRenewal, if set, observes the outcome of every renewal delivered
	// on the session: the enforced deadline, or the refusal.
	OnRenewal func(streamID uint32, until time.Time, err error)
	// Logger receives diagnostics (default slog.Default()).
	Logger *slog.Logger

	mu      sync.Mutex
	streams map[streamKey]*watchStream
}

type streamKey struct {
	sessionID string
	epoch     int64
	streamID  uint32
}

// watchStream is one open watch stream and its local deadline.
type watchStream struct {
	open grant.Claims
	// grantUntil is the latest authz_until the Hub granted (open or
	// accepted renewal); until is the enforced deadline, never later than
	// the guest credential expiry read when it was set.
	grantUntil time.Time
	until      time.Time
	timer      clock.Timer
	gate       *gate
}

func (g *Guest) clk() clock.Clock {
	if g.Clock == nil {
		return clock.Real()
	}
	return g.Clock
}

func (g *Guest) log() *slog.Logger {
	if g.Logger == nil {
		return slog.Default()
	}
	return g.Logger
}

// Configure returns c with the guest's stream, renewal and RPC handlers.
func (g *Guest) Configure(c conduit.Config) conduit.Config {
	c.StreamHandler = g
	c.OnStreamRenewal = func(ctx context.Context, streamID uint32, credential []byte) {
		if len(credential) == 0 {
			return
		}
		until, err := g.Renew(ctx, streamID, credential)
		if err != nil {
			g.log().Warn("guestwatch: renewal refused", "stream_id", streamID, "error", err)
		}
		if g.OnRenewal != nil {
			g.OnRenewal(streamID, until, err)
		}
	}
	c.RPCHandler = conduit.RPCHandlerFunc(RefuseRPC)
	return c
}

// Hello is the guest's Conduit Hello: a desktop principal at its
// Hub-minted incarnation that serves the desktop-watch stream and nothing
// else, and no RPC.
func Hello(allocationID, incarnation string) *conduitv1.Hello {
	return &conduitv1.Hello{
		PrincipalKind: conduitv1.PrincipalKind_PRINCIPAL_KIND_DESKTOP,
		PrincipalId:   allocationID,
		Capabilities: &conduitv1.Capabilities{
			StreamKinds:         []string{grant.StreamKindDesktopWatch},
			EndpointIncarnation: incarnation,
		},
	}
}

// RefuseRPC answers every RPC on the guest's media session with 403: the
// session carries no lifecycle, input or management call.
func RefuseRPC(context.Context, *conduitv1.RpcRequest) *conduitv1.RpcResponse {
	return &conduitv1.RpcResponse{Status: http.StatusForbidden}
}

// deadline returns the enforced deadline for a granted authz_until: the
// earlier of it and the current credential expiry.
func (g *Guest) deadline(grantUntil time.Time) time.Time {
	exp := g.CredentialExpiry()
	if exp.Before(grantUntil) {
		return exp
	}
	return grantUntil
}

// HandleStreamOpen implements conduit.StreamHandler.
func (g *Guest) HandleStreamOpen(ctx context.Context, open *conduitv1.StreamOpen, ps conduit.PendingStream) error {
	if open.GetKind() != conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH {
		return ps.Reject(conduit.CloseProtocolError, ReasonUnsupportedKind)
	}
	w := conduit.WelcomeFromContext(ctx)
	if w == nil {
		return ps.Reject(conduit.CloseForbidden, ReasonNoSessionBinding)
	}
	if g.Keys == nil || g.Replay == nil || g.CredentialExpiry == nil || g.DialCapture == nil {
		return ps.Reject(conduit.CloseForbidden, ReasonGrantInvalid)
	}
	b := target.BindingFromWelcome(w)
	clk := g.clk()
	v := &target.Verifier{
		Identity:  target.IdentityFromWelcome(grant.TargetKindDesktop, g.AllocationID, g.ProjectID, w),
		Keys:      g.Keys,
		Replay:    g.Replay,
		Issuer:    g.Issuer,
		ClockSkew: g.ClockSkew,
		Now:       clk.Now,

		RequireDeadlineFor: grant.SubjectUserPrefix,
	}
	claims, err := v.VerifyStreamOpen(ctx, b, open, target.Acting{})
	if err != nil {
		g.log().Warn("guestwatch: refused watch stream", "stream_id", ps.ID(), "error", err)
		return ps.Reject(conduit.CloseForbidden, ReasonGrantInvalid)
	}
	until := g.deadline(claims.AuthzUntil)
	if !clk.Now().Before(until) {
		g.log().Warn("guestwatch: refused watch stream past its deadline", "stream_id", ps.ID(), "error", ErrNoCredential)
		return ps.Reject(conduit.CloseUnauthenticated, ReasonExpired)
	}
	capture, err := g.DialCapture(ctx)
	if err != nil {
		g.log().Warn("guestwatch: capture source unavailable", "stream_id", ps.ID(), "error", err)
		return ps.Reject(conduit.CloseForbidden, ReasonCaptureUnavail)
	}
	st, err := ps.Accept()
	if err != nil {
		_ = capture.Close()
		return err
	}
	k := streamKey{b.SessionID, b.ConnectionEpoch, st.ID()}
	ws := &watchStream{open: *claims, grantUntil: claims.AuthzUntil, until: until}
	ws.gate = newGate(clk, st, capture)
	ws.gate.setUntil(until)
	g.mu.Lock()
	if g.streams == nil {
		g.streams = map[streamKey]*watchStream{}
	}
	g.streams[k] = ws
	g.armLocked(k, ws)
	g.mu.Unlock()

	filter := &ClientFilter{OnDeny: func(d Denial) {
		if g.OnDeny != nil {
			g.OnDeny(st.ID(), d)
		}
	}}
	go func() {
		err := pipe(ws.gate, st, capture, filter)
		g.untrack(k, ws)
		if errors.Is(err, ErrProtocol) {
			ws.gate.shut(conduit.CloseForbidden, ReasonWatchOnly)
			return
		}
		ws.gate.shut(conduit.CloseNormal, "")
	}()
	return nil
}

// armLocked (re)arms ws's timer for its deadline. g.mu is held.
func (g *Guest) armLocked(k streamKey, ws *watchStream) {
	if ws.timer != nil {
		ws.timer.Stop()
	}
	c := g.clk()
	ws.timer = c.AfterFunc(ws.until.Sub(c.Now()), func() { g.expire(k, ws) })
}

// expire ends the stream at its deadline. A timer that outlived a renewal
// re-arms instead.
func (g *Guest) expire(k streamKey, ws *watchStream) {
	g.mu.Lock()
	if g.streams[k] != ws {
		g.mu.Unlock()
		return
	}
	if g.clk().Now().Before(ws.until) {
		g.armLocked(k, ws)
		g.mu.Unlock()
		return
	}
	delete(g.streams, k)
	g.mu.Unlock()
	// The close runs off the timer callback, which a fake clock runs
	// synchronously inside Advance; the gate is already shut for writers.
	ws.gate.expire()
}

func (g *Guest) untrack(k streamKey, ws *watchStream) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.streams[k] == ws {
		if ws.timer != nil {
			ws.timer.Stop()
		}
		delete(g.streams, k)
	}
}

// Renew applies the renewal grant token to the stream streamID of the
// session ctx belongs to and returns the new enforced deadline. It accepts
// only a renewal bound to this stream's open grant (target, session, epoch,
// project, subject, stream, origin, scope and open jti), consumed once, for a
// stream that is still open: an expired stream cannot be reopened. The new
// deadline is the earlier of the renewal's authz_until and the guest
// credential expiry now. On any error the deadline is unchanged.
func (g *Guest) Renew(ctx context.Context, streamID uint32, token []byte) (time.Time, error) {
	w := conduit.WelcomeFromContext(ctx)
	if w == nil {
		return time.Time{}, ErrUntracked
	}
	b := target.BindingFromWelcome(w)
	k := streamKey{b.SessionID, b.ConnectionEpoch, streamID}
	g.mu.Lock()
	defer g.mu.Unlock()
	ws := g.streams[k]
	now := g.clk().Now()
	if ws == nil || !now.Before(ws.until) {
		return time.Time{}, ErrUntracked
	}
	if g.Keys == nil {
		return time.Time{}, target.ErrNoKeys
	}
	c, err := grant.VerifyRenewal(ctx, token, g.Keys, grant.RenewalExpectation{
		Target:    ws.open.Target,
		ProjectID: ws.open.ProjectID,
		Subject:   ws.open.Subject,
		Stream:    ws.open.Stream,
		Via:       ws.open.Via,
		Scope:     ws.open.Scope,
		StreamID:  streamID,
		OpenJTI:   ws.open.JTI,
		Issuer:    g.issuer(ws),
		After:     ws.grantUntil,
		NotAfter:  now.Add(ws.open.AuthzInterval),
		ClockSkew: g.ClockSkew,
	}, g.Replay, now)
	if err != nil {
		return time.Time{}, err
	}
	until := g.deadline(c.AuthzUntil)
	if !now.Before(until) {
		return time.Time{}, fmt.Errorf("%w: renewal lands past the credential expiry", ErrNoCredential)
	}
	ws.grantUntil = c.AuthzUntil
	if until.After(ws.until) {
		ws.until = until
		ws.gate.setUntil(until)
		g.armLocked(k, ws)
	}
	return ws.until, nil
}

func (g *Guest) issuer(ws *watchStream) string {
	if g.Issuer != "" {
		return g.Issuer
	}
	return ws.open.Issuer
}

// OpenStreams returns how many watch streams are open.
func (g *Guest) OpenStreams() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.streams)
}

// gate is the forwarding switch of one watch stream: every write in either
// direction first checks that the gate is open and the deadline has not
// passed, so no byte is forwarded after the deadline even if the timer has
// not run yet.
type gate struct {
	clk     clock.Clock
	viewer  conduit.Stream
	capture io.ReadWriteCloser
	until   atomic.Int64 // unix nanos
	closed  atomic.Bool
	once    sync.Once
}

func newGate(clk clock.Clock, viewer conduit.Stream, capture io.ReadWriteCloser) *gate {
	return &gate{clk: clk, viewer: viewer, capture: capture}
}

func (g *gate) setUntil(t time.Time) { g.until.Store(t.UnixNano()) }

// open reports whether a byte may still be forwarded.
func (g *gate) open() bool {
	return !g.closed.Load() && g.clk.Now().UnixNano() < g.until.Load()
}

// expire shuts the gate at the deadline.
func (g *gate) expire() { g.shut(conduit.CloseUnauthenticated, ReasonExpired) }

// shut closes both sides once. Writers see the closed gate before the
// connections close.
func (g *gate) shut(code uint32, reason string) {
	g.once.Do(func() {
		g.closed.Store(true)
		_ = g.capture.Close()
		if code == conduit.CloseNormal {
			_ = g.viewer.Close()
			return
		}
		_ = g.viewer.CloseWithCode(code, reason)
	})
}

// errGateClosed ends a direction whose gate shut.
var errGateClosed = errors.New("guestwatch: watch stream closed")

// pipe forwards capture-to-viewer bytes unchanged and viewer-to-capture
// bytes through filter until either side ends, the filter refuses, or the
// gate shuts. It returns the first error (ErrProtocol for a refusal).
func pipe(gt *gate, viewer conduit.Stream, capture io.ReadWriteCloser, filter *ClientFilter) error {
	errc := make(chan error, 2)
	go func() { errc <- copyGated(gt, viewer, capture) }()
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := viewer.Read(buf)
			if n > 0 {
				out, ferr := filter.Feed(buf[:n])
				if len(out) > 0 {
					if !gt.open() {
						errc <- errGateClosed
						return
					}
					if _, werr := capture.Write(out); werr != nil {
						errc <- werr
						return
					}
				}
				if ferr != nil {
					errc <- ferr
					return
				}
			}
			if err != nil {
				errc <- err
				return
			}
		}
	}()
	err := <-errc
	if errors.Is(err, ErrProtocol) {
		return err
	}
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return err
}

// copyGated copies src to dst, checking the gate before every write.
func copyGated(gt *gate, dst io.Writer, src io.Reader) error {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if !gt.open() {
				return errGateClosed
			}
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if err != nil {
			return err
		}
	}
}
