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

package desktop

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// Default viewer connection limits and frame pacing.
const (
	DefaultMaxViewers  = 16
	DefaultWSReadLimit = 64 * 1024 // 64 KiB

	// DefaultViewerMinFrameInterval is the provisional per-viewer minimum
	// interval (8 Hz ceiling) for ordinary (unmarked, non-renewal) full-frame
	// Raw fanout writes so continuous 10-20+ Hz 720p full-frame updates cannot
	// saturate browser Network Service / Mojo IPC and delay KeyUp delivery.
	// Initial connect, geometry-change, and correlated renewal full frames
	// bypass this interval.
	DefaultViewerMinFrameInterval = 125 * time.Millisecond
)

// defaultCheckOrigin enforces same-origin host matching when an Origin header
// is present, rejecting cross-origin browser WebSocket upgrades.
func defaultCheckOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

// CaptureSource abstracts the single upstream desktop capture & input
// connection (either a real TCP RFB/WayVNC endpoint via RFBCaptureSource or an
// in-memory SyntheticCaptureSource for simulation/component tests).
type CaptureSource interface {
	InputSink
	// Start begins reading frames from upstream and calls onFrame for each
	// framebuffer update until ctx is cancelled or Close is called.
	Start(ctx context.Context, onFrame func(*Framebuffer)) error
	// LatestFrame returns the most recently captured framebuffer (may be nil).
	LatestFrame() *Framebuffer
	// Close tears down the upstream capture connection.
	Close() error
}

// ViewerIdentity describes the authenticated principal and role of a viewer
// WebSocket connection.
type ViewerIdentity struct {
	ViewerID       string
	PrincipalID    string
	PrincipalKind  string
	Role           string // "owner", "operator", "viewer"
	GrantID        string
	GrantCreatedAt time.Time
	DisplayName    string // Human-readable name (never a raw UUID or contact data)
}

// outboundFrame binds an encoded RFB framebuffer update to the exact capture
// and observation metadata that produced it so the WS writer records delivery
// only after WriteMessage succeeds and revalidates against current gate state.
type outboundFrame struct {
	payload    []byte
	sessionGen int64
	controlGen int64
	obsSeq     uint64
	width      uint16
	height     uint16
	frameSeq   uint64
	healthy    bool
	// immediate marks initial-connect, geometry-change, and correlated
	// observation renewal full frames that must bypass ordinary frame pacing.
	immediate bool
}

// viewerConn represents one connected downstream WebSocket RFB viewer.
type viewerConn struct {
	id               string
	identity         ViewerIdentity
	conn             *websocket.Conn
	markerNegotiated bool

	sendMu    sync.Mutex
	hasQueued bool
	queued    outboundFrame
	notifyCh  chan struct{}

	closeOnce   sync.Once
	closedCh    chan struct{}
	sendBlocked atomic.Bool
}

func (v *viewerConn) enqueue(frame outboundFrame) {
	select {
	case <-v.closedCh:
		return
	default:
	}

	// Coalesce to the single latest frame so memory is O(1) per viewer and
	// viewers converge to fresh state without ever letting an older or
	// ordinary frame clobber an immediate correlated renewal frame.
	v.sendMu.Lock()
	if v.hasQueued {
		v.sendBlocked.Store(true)
		existing := v.queued
		if existing.immediate && (!frame.immediate ||
			frame.obsSeq < existing.obsSeq ||
			frame.controlGen < existing.controlGen ||
			frame.sessionGen < existing.sessionGen) {
			v.sendMu.Unlock()
			return
		}
		if existing.immediate && frame.immediate &&
			frame.obsSeq == existing.obsSeq &&
			frame.controlGen == existing.controlGen &&
			frame.sessionGen == existing.sessionGen &&
			frame.frameSeq < existing.frameSeq {
			v.sendMu.Unlock()
			return
		}
	}
	v.queued = frame
	v.hasQueued = true
	v.sendMu.Unlock()

	select {
	case v.notifyCh <- struct{}{}:
	default:
	}
}

func (v *viewerConn) dequeue() (outboundFrame, bool) {
	v.sendMu.Lock()
	defer v.sendMu.Unlock()
	if !v.hasQueued {
		return outboundFrame{}, false
	}
	f := v.queued
	v.queued = outboundFrame{}
	v.hasQueued = false
	return f, true
}

func (v *viewerConn) close() {
	v.closeOnce.Do(func() {
		close(v.closedCh)
		if v.conn != nil {
			_ = v.conn.Close()
		}
	})
}

// SessionMultiplexer connects ONCE to a CaptureSource and fans out framebuffer
// updates to N independent WebSocket RFB viewers (noVNC-compatible) in either
// connection order (driver-first or observer-first), while routing all
// client-to-server input through the authoritative InputGate.
type SessionMultiplexer struct {
	mu                     sync.RWMutex
	allocationID           string
	desktopName            string
	source                 CaptureSource
	gate                   *InputGate
	viewers                map[string]*viewerConn
	revocationEpoch        uint64
	maxViewers             int
	wsReadLimit            int64
	latestFrame            *Framebuffer
	closed                 bool
	cancelSource           context.CancelFunc
	viewerSeq              atomic.Int64
	viewerMinFrameInterval atomic.Int64
	upgrader               websocket.Upgrader
	beforeWriteHook        func(viewerID string)
}

// NewSessionMultiplexer creates a single-capture multiplexer backed by source
// and fenced to allocationID.
func NewSessionMultiplexer(allocationID, desktopName string, sessionGen, controlGen int64, source CaptureSource) *SessionMultiplexer {
	if desktopName == "" {
		desktopName = "Scion Desktop"
	}
	gate := NewInputGate(sessionGen, controlGen, source)
	gate.SetInstanceID(allocationID)
	// A Watch-only source fixes the capability before the allocation can be
	// published, so no later path can activate an operator on it.
	if wo, ok := source.(interface{ WatchOnly() bool }); ok && wo.WatchOnly() {
		gate.EnableWatchOnly()
	}
	m := &SessionMultiplexer{
		allocationID: allocationID,
		desktopName:  desktopName,
		source:       source,
		gate:         gate,
		viewers:      make(map[string]*viewerConn),
		maxViewers:   DefaultMaxViewers,
		wsReadLimit:  DefaultWSReadLimit,
		upgrader: websocket.Upgrader{
			Subprotocols: []string{"binary"},
			CheckOrigin:  defaultCheckOrigin,
		},
	}
	m.viewerMinFrameInterval.Store(int64(DefaultViewerMinFrameInterval))
	type livenessCallbackSetter interface {
		SetLivenessCallbacks(onLiveness, onStalled func())
	}
	if setter, ok := source.(livenessCallbackSetter); ok {
		setter.SetLivenessCallbacks(gate.RecordCaptureLiveness, gate.MarkCaptureStalled)
	}
	if initial := source.LatestFrame(); initial != nil {
		m.onUpstreamFrame(initial)
	}
	return m
}

// SetBeforeWriteHook installs an optional hook invoked in the WebSocket writer
// goroutine immediately before WriteMessage (for deterministic blocked-writer
// and superseded-refresh tests).
func (m *SessionMultiplexer) SetBeforeWriteHook(fn func(viewerID string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.beforeWriteHook = fn
}

// UpdatePrincipalRole updates the cached role for all live viewers of
// principalID under m.mu and advances revocationEpoch so concurrent upgrades
// observe the updated role atomically.
func (m *SessionMultiplexer) UpdatePrincipalRole(principalID, newRole string) {
	m.mu.Lock()
	m.revocationEpoch++
	for _, v := range m.viewers {
		if v.identity.PrincipalID == principalID {
			v.identity.Role = newRole
		}
	}
	m.gate.UpdateViewerRoles(principalID, newRole)
	m.mu.Unlock()
}

// ScheduleRenewal enqueues a complete healthy current full frame for every
// connected viewer that currently owes observation renewal (including on an
// idle desktop with no upstream pixel changes).
func (m *SessionMultiplexer) ScheduleRenewal() {
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return
	}
	cur := m.latestFrame
	viewers := make([]*viewerConn, 0, len(m.viewers))
	for _, v := range m.viewers {
		viewers = append(viewers, v)
	}
	m.mu.RUnlock()

	if cur == nil || cur.OutputPowerOff || !cur.CaptureHealthy || cur.CaptureStalled || cur.Width == 0 || cur.Height == 0 {
		return
	}
	st := m.gate.Status()
	if !st.FrameReady {
		return
	}
	encoded := EncodeRFBFramebufferUpdateRaw(cur)
	if len(encoded) == 0 {
		return
	}
	for _, v := range viewers {
		needs, obsSeq, sessGen, ctrlGen := m.gate.ViewerNeedsRenewal(v.id)
		if !needs || obsSeq == 0 {
			continue
		}
		v.enqueue(outboundFrame{
			payload:    encoded,
			sessionGen: sessGen,
			controlGen: ctrlGen,
			obsSeq:     obsSeq,
			width:      cur.Width,
			height:     cur.Height,
			frameSeq:   cur.Sequence,
			healthy:    true,
			immediate:  true,
		})
	}
}

// CheckLiveViewer verifies that connectionID is an active viewer connection on
// this multiplexer's allocation belonging to principalID.
func (m *SessionMultiplexer) CheckLiveViewer(allocationID, connectionID, principalID string) error {
	m.mu.RLock()
	closed := m.closed
	m.mu.RUnlock()
	if closed {
		return fmt.Errorf("%w: desktop session closed", ErrTargetConnectionUnavailable)
	}
	return m.gate.CheckLiveViewer(allocationID, connectionID, principalID)
}

// CheckLiveViewerGrant verifies that connectionID is an active viewer
// connection on this multiplexer's allocation belonging to principalID AND,
// when expectedGrantID is non-empty, opened under that exact participant grant
// so an old pre-loss tab can never inherit a fresh post-return grant.
func (m *SessionMultiplexer) CheckLiveViewerGrant(allocationID, connectionID, principalID, expectedGrantID string) error {
	if err := m.CheckLiveViewer(allocationID, connectionID, principalID); err != nil {
		return err
	}
	if expectedGrantID == "" {
		return nil
	}
	m.mu.RLock()
	vc := m.viewers[connectionID]
	m.mu.RUnlock()
	if vc == nil || vc.identity.GrantID != expectedGrantID {
		return fmt.Errorf("%w: viewer connection %q belongs to a superseded grant", ErrTargetConnectionUnavailable, connectionID)
	}
	return nil
}

// LiveViewers returns a deterministic snapshot of all currently connected
// viewer sessions on allocationID.
func (m *SessionMultiplexer) LiveViewers(allocationID string) ([]LiveViewerInfo, error) {
	m.mu.RLock()
	closed := m.closed
	m.mu.RUnlock()
	if closed {
		return nil, fmt.Errorf("%w: desktop session closed", ErrTargetConnectionUnavailable)
	}
	return m.gate.LiveViewers(allocationID)
}

// ActivateOperator activates principalID on the host gate for allocationID,
// expectedGen, and an active drivingConnID belonging to principalID, and
// immediately schedules full-frame renewal for connected viewers so idle
// desktops progress without upstream pixel change.
func (m *SessionMultiplexer) ActivateOperator(allocationID string, expectedGen int64, principalID, principalKind, drivingConnID string) error {
	m.mu.RLock()
	closed := m.closed
	m.mu.RUnlock()
	if closed {
		return fmt.Errorf("%w: desktop session closed", ErrTargetConnectionUnavailable)
	}
	if err := m.gate.ActivateOperator(allocationID, expectedGen, principalID, principalKind, drivingConnID); err != nil {
		return err
	}
	m.ScheduleRenewal()
	return nil
}

// RequireFreshObservation invalidates viewer observation readiness and
// immediately schedules full-frame renewal for connected viewers.
func (m *SessionMultiplexer) RequireFreshObservation() {
	m.gate.RequireFreshObservation()
	m.ScheduleRenewal()
}

// SetCheckOrigin overrides the WebSocket Origin validator (e.g. with the Hub's
// origin checker).
func (m *SessionMultiplexer) SetCheckOrigin(fn func(*http.Request) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if fn != nil {
		m.upgrader.CheckOrigin = fn
	}
}

// SetMaxViewers configures the maximum concurrent viewers allowed on this
// desktop session.
func (m *SessionMultiplexer) SetMaxViewers(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n > 0 {
		m.maxViewers = n
	}
}

// SetViewerMinFrameInterval configures the per-viewer minimum interval between
// ordinary (unmarked, non-renewal) full-frame Raw writes. Values <= 0 disable
// pacing. Initial connect, geometry-change, and correlated renewal full frames
// always bypass this interval.
func (m *SessionMultiplexer) SetViewerMinFrameInterval(d time.Duration) {
	if d < 0 {
		d = 0
	}
	m.viewerMinFrameInterval.Store(int64(d))
}

// ViewerMinFrameInterval returns the configured per-viewer minimum interval
// for ordinary (unmarked, non-renewal) full-frame Raw writes.
func (m *SessionMultiplexer) ViewerMinFrameInterval() time.Duration {
	return time.Duration(m.viewerMinFrameInterval.Load())
}

// Start launches the single upstream capture loop in a background goroutine.
func (m *SessionMultiplexer) Start(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	m.mu.Lock()
	m.cancelSource = cancel
	m.mu.Unlock()
	go func() {
		_ = m.source.Start(ctx, m.onUpstreamFrame)
	}()
}

// Gate returns the authoritative Host Input Gate for this desktop session.
func (m *SessionMultiplexer) Gate() *InputGate {
	return m.gate
}

// Status returns the live gate & capture readiness status.
func (m *SessionMultiplexer) Status() GateStatus {
	return m.gate.Status()
}

// LiveViewerCount returns the number of currently connected WebSocket viewers.
func (m *SessionMultiplexer) LiveViewerCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.viewers)
}

// DisconnectPrincipal immediately closes all live WebSocket streams belonging
// to principalID (used on participant revocation) and pauses control if they
// were the active operator.
func (m *SessionMultiplexer) DisconnectPrincipal(principalID string) {
	m.DisconnectPrincipalBefore(principalID, time.Time{})
}

// DisconnectPrincipalBefore immediately closes all live WebSocket streams
// belonging to principalID whose grant predates or equals cutoff (or all
// streams for principalID when cutoff is zero), and unregisters them from the
// InputGate (which pauses control and releases held input if one was driving).
// Connections opened under a genuinely newer grant (GrantCreatedAt > cutoff)
// are preserved untouched.
func (m *SessionMultiplexer) DisconnectPrincipalBefore(principalID string, cutoff time.Time) {
	m.mu.Lock()
	m.revocationEpoch++
	var toClose []*viewerConn
	for id, v := range m.viewers {
		if v.identity.PrincipalID != principalID {
			continue
		}
		if !cutoff.IsZero() && !v.identity.GrantCreatedAt.IsZero() && v.identity.GrantCreatedAt.After(cutoff) {
			continue
		}
		toClose = append(toClose, v)
		delete(m.viewers, id)
	}
	m.mu.Unlock()
	for _, v := range toClose {
		m.gate.UnregisterViewer(v.id)
		v.close()
	}
}

// PauseAndCloseAllViewers pauses control on the host InputGate (releasing any
// held keys/buttons) and closes every live viewer stream without tearing down
// the underlying desktop allocation (used when hub.desktops is disabled live).
func (m *SessionMultiplexer) PauseAndCloseAllViewers() {
	m.closeAllViewers()
	st := m.gate.Status()
	if !st.ControlPaused || st.ActiveOperatorID != "" {
		_, _ = m.gate.PauseAndAcknowledge(st.InstanceID, st.ControlGeneration+1)
	}
}

// closeAllViewers ends every live viewer stream without closing the source.
func (m *SessionMultiplexer) closeAllViewers() {
	m.mu.Lock()
	m.revocationEpoch++
	viewers := make([]*viewerConn, 0, len(m.viewers))
	for id, v := range m.viewers {
		viewers = append(viewers, v)
		delete(m.viewers, id)
	}
	m.mu.Unlock()
	for _, v := range viewers {
		m.gate.UnregisterViewer(v.id)
		v.close()
	}
}

// Close tears down the upstream capture and closes all connected viewer
// streams (used on Desktop deletion). Safe to call multiple times.
func (m *SessionMultiplexer) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	cancel := m.cancelSource
	viewers := make([]*viewerConn, 0, len(m.viewers))
	for id, v := range m.viewers {
		viewers = append(viewers, v)
		delete(m.viewers, id)
	}
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	for _, v := range viewers {
		m.gate.UnregisterViewer(v.id)
		v.close()
	}
	if m.source != nil {
		return m.source.Close()
	}
	return nil
}

// onUpstreamFrame handles a new frame from the single upstream capture source,
// updates gray-screen detection on the InputGate, and fans out the encoded RFB
// FramebufferUpdate to all connected viewers.
func (m *SessionMultiplexer) onUpstreamFrame(fb *Framebuffer) {
	m.gate.UpdateFrame(fb)

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.latestFrame = fb
	viewers := make([]*viewerConn, 0, len(m.viewers))
	for _, v := range m.viewers {
		viewers = append(viewers, v)
	}
	m.mu.Unlock()

	if fb == nil || fb.OutputPowerOff || fb.Width == 0 || fb.Height == 0 {
		if m.gate.WatchOnly() {
			// Upstream loss on a Watch-only console: end every viewer stream
			// so no stale image stays painted. Viewers see unavailability.
			m.closeAllViewers()
		}
		return
	}
	encoded := EncodeRFBFramebufferUpdateRaw(fb)
	if len(encoded) == 0 {
		return
	}
	isHealthy := fb.CaptureHealthy && !fb.CaptureStalled && !fb.OutputPowerOff
	for _, v := range viewers {
		needs, obsSeq, sessGen, ctrlGen := m.gate.ViewerNeedsRenewal(v.id)
		v.enqueue(outboundFrame{
			payload:    encoded,
			sessionGen: sessGen,
			controlGen: ctrlGen,
			obsSeq:     obsSeq,
			width:      fb.Width,
			height:     fb.Height,
			frameSeq:   fb.Sequence,
			healthy:    isHealthy,
			immediate:  needs,
		})
	}
}

// ServeViewerWS upgrades an authenticated HTTP request to a noVNC-compatible
// binary RFB 3.8 WebSocket stream, registers the viewer with the InputGate,
// streams frames from the single capture source, and enforces server-side
// input gating on every client-to-server message.
func (m *SessionMultiplexer) ServeViewerWS(w http.ResponseWriter, r *http.Request, ident ViewerIdentity) error {
	return m.ServeViewerWSAuthorized(w, r, ident, nil)
}

// isCurrentViewer reports whether vc is still the active connection registered
// under viewerID.
func (m *SessionMultiplexer) isCurrentViewer(viewerID string, vc *viewerConn) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.viewers[viewerID] == vc
}

// ServeViewerWSAuthorized is ServeViewerWS with an optional recheck callback
// invoked under the multiplexer lock immediately before registering the viewer
// (fencing concurrent participant revocation against in-flight upgrades).
func (m *SessionMultiplexer) ServeViewerWSAuthorized(w http.ResponseWriter, r *http.Request, ident ViewerIdentity, recheck func() (string, bool)) error {
	m.mu.RLock()
	closed := m.closed
	latest := m.latestFrame
	atCap := len(m.viewers) >= m.maxViewers
	upgrader := m.upgrader
	readLimit := m.wsReadLimit
	m.mu.RUnlock()
	if closed {
		http.Error(w, "desktop session closed", http.StatusGone)
		return errors.New("desktop session closed")
	}
	if atCap {
		http.Error(w, "desktop viewer limit reached", http.StatusTooManyRequests)
		return errors.New("desktop viewer limit reached")
	}

	markerNegotiated := r.Header.Get(ObservationMarkerHeader) == "1" || r.URL.Query().Get(ObservationMarkerQueryParam) == "1"
	var respHeader http.Header
	if markerNegotiated {
		respHeader = http.Header{ObservationMarkerHeader: []string{"1"}}
	}

	ws, err := upgrader.Upgrade(w, r, respHeader)
	if err != nil {
		return err
	}
	ws.SetReadLimit(readLimit)

	viewerID := ident.ViewerID
	if viewerID == "" {
		viewerID = fmt.Sprintf("v-%d", m.viewerSeq.Add(1))
		ident.ViewerID = viewerID
	}

	vc := &viewerConn{
		id:               viewerID,
		identity:         ident,
		conn:             ws,
		markerNegotiated: markerNegotiated,
		notifyCh:         make(chan struct{}, 1),
		closedCh:         make(chan struct{}),
	}

	// Perform RFB 3.8 handshake directly on the WebSocket binary stream
	// (compatible with noVNC and standard WebSocket RFB clients).
	initW, initH := uint16(1024), uint16(768)
	if latest != nil && latest.Width > 0 && latest.Height > 0 {
		initW, initH = latest.Width, latest.Height
	}
	if err := m.performRFBServerHandshake(ws, initW, initH); err != nil {
		vc.close()
		return err
	}

	// Register viewer without holding m.mu across DB I/O: check revocationEpoch
	// before calling recheck outside the lock, then validate epoch + register
	// both mux viewer and gate role atomically inside m.mu.
	const maxRecheckAttempts = 3
	registered := false
	for attempt := 0; attempt < maxRecheckAttempts; attempt++ {
		m.mu.RLock()
		epochBefore := m.revocationEpoch
		m.mu.RUnlock()

		if recheck != nil {
			role, stillAllowed := recheck()
			if !stillAllowed {
				vc.close()
				return errors.New("participant access revoked during stream handshake")
			}
			if role != "" {
				ident.Role = role
				vc.identity.Role = role
			}
		}

		var evicted *viewerConn
		m.mu.Lock()
		old := m.viewers[viewerID]
		if m.closed || (old == nil && len(m.viewers) >= m.maxViewers) {
			m.mu.Unlock()
			vc.close()
			return errors.New("desktop session unavailable")
		}
		if recheck != nil && m.revocationEpoch != epochBefore {
			m.mu.Unlock()
			continue
		}
		if old != nil {
			evicted = old
		}
		m.viewers[viewerID] = vc
		ident.ViewerID = viewerID
		m.gate.RegisterViewerWithIdentity(ident)
		latest = m.latestFrame
		registered = true
		m.mu.Unlock()
		if evicted != nil {
			evicted.close()
		}
		break
	}
	if !registered {
		vc.close()
		return errors.New("concurrent revocation raced with stream registration")
	}

	// Immediately enqueue the latest non-empty frame so late-joining viewers
	// (in either driver-first or observer-first order) see the live screen
	// right away; delivery is recorded strictly AFTER WriteMessage succeeds.
	if latest != nil && !latest.OutputPowerOff && latest.Width > 0 && latest.Height > 0 {
		if encoded := EncodeRFBFramebufferUpdateRaw(latest); len(encoded) > 0 {
			_, obsSeq, sessGen, ctrlGen := m.gate.ViewerNeedsRenewal(viewerID)
			vc.enqueue(outboundFrame{
				payload:    encoded,
				sessionGen: sessGen,
				controlGen: ctrlGen,
				obsSeq:     obsSeq,
				width:      latest.Width,
				height:     latest.Height,
				frameSeq:   latest.Sequence,
				healthy:    latest.CaptureHealthy && !latest.CaptureStalled,
				immediate:  true,
			})
		}
	}

	defer func() {
		m.mu.Lock()
		isCurrent := m.viewers[viewerID] == vc
		if isCurrent {
			delete(m.viewers, viewerID)
		}
		m.mu.Unlock()
		if isCurrent {
			// Disconnecting the live viewer leaves the underlying desktop
			// allocation alive and pauses control if this was the active
			// operator's driving connection.
			m.gate.UnregisterViewer(viewerID)
		}
		vc.close()
	}()

	// Writer goroutine: delivery is recorded strictly AFTER WriteMessage succeeds.
	// Ordinary (unmarked, non-renewal) full frames are paced per viewer with a
	// 1-slot trailing-edge flush timer so continuous 10-20+ Hz upstream updates
	// never saturate a viewer while idle transitions always converge to the
	// latest screen state. Correlated renewal, initial-connect, and
	// geometry-change full frames bypass pacing immediately.
	go func() {
		var (
			hasPending          bool
			pending             outboundFrame
			lastUnmarkedWriteAt time.Time
			paceTimer           *time.Timer
			paceTimerCh         <-chan time.Time
		)
		stopPaceTimer := func() {
			if paceTimer != nil {
				if !paceTimer.Stop() {
					select {
					case <-paceTimer.C:
					default:
					}
				}
				paceTimerCh = nil
			}
		}
		defer stopPaceTimer()

		armPaceTimer := func(d time.Duration) {
			if d <= 0 {
				d = time.Nanosecond
			}
			if paceTimer == nil {
				paceTimer = time.NewTimer(d)
			} else {
				if !paceTimer.Stop() {
					select {
					case <-paceTimer.C:
					default:
					}
				}
				paceTimer.Reset(d)
			}
			paceTimerCh = paceTimer.C
		}

		sentW, sentH := initW, initH
		writeFrame := func(item outboundFrame) bool {
			if item.width > 0 && item.height > 0 && (item.width != sentW || item.height != sentH) {
				item.payload = withDesktopSizeRect(item.payload, item.width, item.height)
				sentW, sentH = item.width, item.height
			}
			m.mu.RLock()
			hook := m.beforeWriteHook
			m.mu.RUnlock()
			if hook != nil {
				hook(viewerID)
			}
			_ = ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := ws.WriteMessage(websocket.BinaryMessage, item.payload); err != nil {
				vc.close()
				return false
			}
			if item.healthy && item.obsSeq > 0 {
				marker, ok := m.gate.CompleteFrameWrite(viewerID, item.obsSeq, item.sessionGen, item.controlGen, item.width, item.height, item.frameSeq)
				if ok && vc.markerNegotiated {
					if markerBytes, err := json.Marshal(marker); err == nil {
						_ = ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
						if err := ws.WriteMessage(websocket.TextMessage, markerBytes); err != nil {
							vc.close()
							return false
						}
					}
				}
			}
			return true
		}

		for {
			select {
			case <-vc.closedCh:
				return
			default:
			}

			select {
			case <-vc.closedCh:
				return
			case <-vc.notifyCh:
				item, ok := vc.dequeue()
				if !ok {
					continue
				}
				if item.immediate {
					if !writeFrame(item) {
						return
					}
					if hasPending && pending.frameSeq <= item.frameSeq {
						hasPending = false
						pending = outboundFrame{}
						stopPaceTimer()
					}
					continue
				}

				minInterval := m.ViewerMinFrameInterval()
				if minInterval <= 0 || lastUnmarkedWriteAt.IsZero() {
					hasPending = false
					pending = outboundFrame{}
					stopPaceTimer()
					if !writeFrame(item) {
						return
					}
					lastUnmarkedWriteAt = time.Now()
					continue
				}

				elapsed := time.Since(lastUnmarkedWriteAt)
				if elapsed >= minInterval {
					hasPending = false
					pending = outboundFrame{}
					stopPaceTimer()
					if !writeFrame(item) {
						return
					}
					lastUnmarkedWriteAt = time.Now()
					continue
				}

				pending = item
				if !hasPending {
					hasPending = true
					armPaceTimer(minInterval - elapsed)
				}

			case <-paceTimerCh:
				paceTimerCh = nil
				if !hasPending {
					continue
				}
				if newer, ok := vc.dequeue(); ok {
					if newer.immediate {
						if !writeFrame(newer) {
							return
						}
						if pending.frameSeq <= newer.frameSeq {
							hasPending = false
							pending = outboundFrame{}
							continue
						}
					} else {
						pending = newer
					}
				}
				item := pending
				hasPending = false
				pending = outboundFrame{}
				if !writeFrame(item) {
					return
				}
				lastUnmarkedWriteAt = time.Now()
			}
		}
	}()

	// Reader loop: parse RFB client messages, enforce InputGate on all input.
	for {
		msgType, data, err := ws.ReadMessage()
		if err != nil {
			return nil
		}
		if msgType != websocket.BinaryMessage || len(data) == 0 {
			continue
		}
		// FramebufferUpdateRequest NEVER confers observation readiness on its
		// own; an incremental request while renewal is owed triggers a full
		// refresh even on an idle desktop with unchanged pixels.
		if data[0] == RFBMsgFramebufferUpdateRequest && len(data) >= 10 {
			incremental := data[1] != 0
			needs, obsSeq, sessGen, ctrlGen := m.gate.ViewerNeedsRenewal(viewerID)
			if !incremental || needs {
				m.mu.RLock()
				cur := m.latestFrame
				m.mu.RUnlock()
				if cur != nil && !cur.OutputPowerOff && cur.Width > 0 && cur.Height > 0 {
					if encoded := EncodeRFBFramebufferUpdateRaw(cur); len(encoded) > 0 {
						vc.enqueue(outboundFrame{
							payload:    encoded,
							sessionGen: sessGen,
							controlGen: ctrlGen,
							obsSeq:     obsSeq,
							width:      cur.Width,
							height:     cur.Height,
							frameSeq:   cur.Sequence,
							healthy:    cur.CaptureHealthy && !cur.CaptureStalled,
							immediate:  needs,
						})
					}
				}
			}
			continue
		}

		// Parse input messages (KeyEvent, PointerEvent, ClientCutText) and
		// submit them through the authoritative Host Input Gate only if this
		// connection is still the active session for viewerID.
		if !m.isCurrentViewer(viewerID, vc) {
			return nil
		}
		ev, isInput, parseErr := ParseRFBClientInput(data, m.gate.Status().ControlGeneration)
		if parseErr != nil || !isInput {
			continue
		}
		m.gate.SubmitInput(viewerID, ev)
	}
}

func (m *SessionMultiplexer) performRFBServerHandshake(ws *websocket.Conn, width, height uint16) error {
	_ = ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := ws.WriteMessage(websocket.BinaryMessage, []byte(RFBProtocolVersion38)); err != nil {
		return err
	}
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, clientVer, err := ws.ReadMessage()
	if err != nil || len(clientVer) < 12 {
		return fmt.Errorf("RFB client version handshake failed: %w", err)
	}
	// Offer SecurityType None (1) because Scion Hub already authenticated the
	// WebSocket upgrade.
	if err := ws.WriteMessage(websocket.BinaryMessage, []byte{1, RFBSecurityNone}); err != nil {
		return err
	}
	_, secChoice, err := ws.ReadMessage()
	if err != nil || len(secChoice) < 1 || secChoice[0] != RFBSecurityNone {
		return fmt.Errorf("RFB security negotiation failed: %w", err)
	}
	// SecurityResult OK (uint32(0)).
	if err := ws.WriteMessage(websocket.BinaryMessage, []byte{0, 0, 0, 0}); err != nil {
		return err
	}
	// ClientInit (1 byte shared-flag).
	_, clientInit, err := ws.ReadMessage()
	if err != nil || len(clientInit) < 1 {
		return fmt.Errorf("RFB ClientInit failed: %w", err)
	}
	// ServerInit.
	if err := ws.WriteMessage(websocket.BinaryMessage, EncodeRFBServerInit(width, height, m.desktopName)); err != nil {
		return err
	}
	_ = ws.SetReadDeadline(time.Time{})
	return nil
}

// SyntheticCaptureSource is an in-memory CaptureSource for [SIMULATION] and
// [COMPONENT] tests. It records every injected input event and allows tests to
// push live or gray-screen frames deterministically.
type SyntheticCaptureSource struct {
	mu       sync.Mutex
	latest   *Framebuffer
	onFrame  func(*Framebuffer)
	injected []InputEvent
	closed   bool
	seq      uint64
	started  chan struct{}
	once     sync.Once
}

// NewSyntheticCaptureSource constructs a SyntheticCaptureSource with an
// optional initial framebuffer (nil starts in gray/unready state).
func NewSyntheticCaptureSource(initial *Framebuffer) *SyntheticCaptureSource {
	return &SyntheticCaptureSource{
		latest:  initial,
		started: make(chan struct{}),
	}
}

// WaitStarted blocks until Start has registered its frame callback.
func (s *SyntheticCaptureSource) WaitStarted() {
	<-s.started
}

// Start registers the frame callback and blocks until ctx is done.
func (s *SyntheticCaptureSource) Start(ctx context.Context, onFrame func(*Framebuffer)) error {
	s.mu.Lock()
	s.onFrame = onFrame
	cur := s.latest
	s.mu.Unlock()
	s.once.Do(func() { close(s.started) })
	if cur != nil && onFrame != nil {
		onFrame(cur)
	}
	<-ctx.Done()
	return nil
}

// PushFrame delivers a new framebuffer to the multiplexer.
func (s *SyntheticCaptureSource) PushFrame(fb *Framebuffer) {
	s.mu.Lock()
	if fb != nil && fb.Sequence == 0 {
		s.seq++
		fb.Sequence = s.seq
	}
	s.latest = fb
	cb := s.onFrame
	s.mu.Unlock()
	if cb != nil {
		cb(fb)
	}
}

// LatestFrame returns the latest pushed framebuffer.
func (s *SyntheticCaptureSource) LatestFrame() *Framebuffer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.latest
}

// InjectInput records an input event accepted by the Host Input Gate.
func (s *SyntheticCaptureSource) InjectInput(ev InputEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("capture source closed")
	}
	s.injected = append(s.injected, ev)
	return nil
}

// InjectedEvents returns a copy of all input events injected into upstream.
func (s *SyntheticCaptureSource) InjectedEvents() []InputEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]InputEvent, len(s.injected))
	copy(out, s.injected)
	return out
}

// Close marks the synthetic source closed.
func (s *SyntheticCaptureSource) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}

// MakeLiveTestFrame builds a valid non-gray 32-bpp framebuffer with distinct
// marker pixels for tests.
func MakeLiveTestFrame(width, height uint16, sessionGen int64, marker byte) *Framebuffer {
	pixels := make([]byte, int(width)*int(height)*4)
	for i := 0; i < len(pixels); i += 4 {
		pixels[i] = 0x20
		pixels[i+1] = 0x30
		pixels[i+2] = 0x40
		pixels[i+3] = 0xFF
	}
	// Draw a visible marker block so IsGrayOrBlankFrame returns false.
	if len(pixels) >= 16 {
		pixels[0] = marker
		pixels[1] = 0xEE
		pixels[2] = 0x11
		pixels[3] = 0xFF
	}
	return &Framebuffer{
		Width:             width,
		Height:            height,
		SessionGeneration: sessionGen,
		Sequence:          1,
		CapturedAt:        time.Now().UTC(),
		CaptureHealthy:    true,
		Pixels:            pixels,
	}
}

// MakeGrayTestFrame builds an UNHEALTHY uniform flat gray framebuffer (the
// WayVNC 0.9.1 gray-screen negative control where capture failed).
func MakeGrayTestFrame(width, height uint16, sessionGen int64) *Framebuffer {
	pixels := make([]byte, int(width)*int(height)*4)
	for i := 0; i < len(pixels); i += 4 {
		pixels[i] = 0x80
		pixels[i+1] = 0x80
		pixels[i+2] = 0x80
		pixels[i+3] = 0xFF
	}
	return &Framebuffer{
		Width:             width,
		Height:            height,
		SessionGeneration: sessionGen,
		Sequence:          1,
		CapturedAt:        time.Now().UTC(),
		CaptureHealthy:    false,
		Pixels:            pixels,
	}
}

// MakeHealthyUniformGrayTestFrame builds a HEALTHY uniform-gray framebuffer
// (design ruling D2: healthy uniform-gray content must NOT false-fail).
func MakeHealthyUniformGrayTestFrame(width, height uint16, sessionGen int64) *Framebuffer {
	fb := MakeGrayTestFrame(width, height, sessionGen)
	fb.CaptureHealthy = true
	return fb
}

// RFBCaptureSource connects ONCE over TCP to a real upstream RFB 3.8 server
// (e.g. WayVNC / TigerVNC on an isolated Linux desktop), negotiates Raw 32-bpp
// framebuffer updates, probes idle server liveness with a 1x1 non-incremental
// keepalive request, and forwards accepted input events.
type RFBCaptureSource struct {
	addr       string
	sessionGen int64

	livenessInterval time.Duration
	livenessTimeout  time.Duration
	writeTimeout     time.Duration
	onLiveness       func()
	onStalled        func()
	// consumerFence, when set, must make the old upstream input consumer
	// unable to dispatch any event still queued on the old connection (for a
	// Linux session: terminate and replace the RFB server process). Recovery
	// from a declared stall is only attempted when it succeeds.
	consumerFence func(ctx context.Context) error

	// requireSecurity selects the only acceptable upstream security type
	// (RFBSecurityNone by default). There is no fallback to another type.
	requireSecurity byte
	password        rfbSecret
	watchOnly       bool

	mu     sync.Mutex
	conn   net.Conn
	latest *Framebuffer
	seq    uint64
	closed bool
	// probeDeadline is the response deadline of the outstanding liveness
	// probe (zero when none). It is measured from when the probe was due, not
	// from when its write completed.
	probeDeadline time.Time
	// fenced is set once the capture is declared stalled or overdue; every
	// later input event is rejected before any byte is written.
	fenced  bool
	writeMu sync.Mutex
}

// Production capture-liveness budget. A frozen peer is declared stalled
// interval+timeout (2s) after its last complete update, within 2.5s of the
// freeze under normal scheduling.
const (
	DefaultRFBLivenessInterval = 500 * time.Millisecond
	DefaultRFBLivenessTimeout  = 1500 * time.Millisecond
)

// ErrCaptureOverdue is returned for input arriving after the liveness probe
// response deadline has expired or the capture has been declared stalled. No
// byte is written upstream and the event is never retried.
var ErrCaptureOverdue = errors.New("upstream RFB capture liveness overdue; input fenced")

var errCaptureStalled = errors.New("upstream RFB capture stalled")

// errAnswerOverdue marks a probe answer that completed after its response
// deadline (or after input was fenced); the capture loop declares the stall.
var errAnswerOverdue = errors.New("upstream RFB probe answered after its deadline")

// NewRFBCaptureSource creates a real TCP RFB 3.8 single-capture client.
func NewRFBCaptureSource(addr string, sessionGen int64) *RFBCaptureSource {
	if sessionGen <= 0 {
		sessionGen = 1
	}
	return &RFBCaptureSource{
		addr:             addr,
		sessionGen:       sessionGen,
		livenessInterval: DefaultRFBLivenessInterval,
		livenessTimeout:  DefaultRFBLivenessTimeout,
		writeTimeout:     1 * time.Second,
		requireSecurity:  RFBSecurityNone,
	}
}

// rfbSecret holds an upstream credential and never renders its contents.
type rfbSecret []byte

func (rfbSecret) String() string   { return "[redacted]" }
func (rfbSecret) GoString() string { return "[redacted]" }

// RequireVNCAuth makes the source accept ONLY RFB VNC Authentication
// (security type 2) using password. When the upstream does not offer type 2
// the handshake fails; the source never falls back to security type None.
func (r *RFBCaptureSource) RequireVNCAuth(password []byte) error {
	if len(password) == 0 {
		return errVNCAuthEmptyPassword
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requireSecurity = RFBSecurityVNCAuth
	r.password = append(rfbSecret(nil), password...)
	return nil
}

// SetWatchOnly marks the source view-only: InjectInput refuses every event
// without writing to the upstream connection. The flag cannot be cleared.
func (r *RFBCaptureSource) SetWatchOnly() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.watchOnly = true
}

// WatchOnly reports whether the source refuses all input.
func (r *RFBCaptureSource) WatchOnly() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.watchOnly
}

// SetWriteTimeout overrides the bounded TCP write deadline applied to upstream
// RFB input injection and capture loop writes.
func (r *RFBCaptureSource) SetWriteTimeout(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if d > 0 {
		r.writeTimeout = d
	}
}

func (r *RFBCaptureSource) writeWithDeadline(conn net.Conn, wire []byte) error {
	r.mu.Lock()
	timeout := r.writeTimeout
	onStalled := r.onStalled
	r.mu.Unlock()
	if timeout <= 0 {
		timeout = 1 * time.Second
	}

	r.writeMu.Lock()
	err := r.writeLocked(conn, wire, timeout)
	r.writeMu.Unlock()
	return r.finishWrite(conn, err, onStalled)
}

func (r *RFBCaptureSource) writeLocked(conn net.Conn, wire []byte, timeout time.Duration) error {
	_ = conn.SetWriteDeadline(time.Now().Add(timeout))
	_, err := conn.Write(wire)
	return err
}

func (r *RFBCaptureSource) finishWrite(conn net.Conn, err error, onStalled func()) error {
	if err != nil {
		_ = conn.Close()
		if onStalled != nil {
			// Invoke asynchronously so InjectInput called under InputGate.mu
			// never deadlocks acquiring g.mu inside MarkCaptureStalled.
			go onStalled()
		}
		return err
	}
	return nil
}

// SetLivenessTiming overrides the idle liveness probe interval and timeout.
func (r *RFBCaptureSource) SetLivenessTiming(interval, timeout time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if interval > 0 {
		r.livenessInterval = interval
	}
	if timeout > 0 {
		r.livenessTimeout = timeout
	}
}

// SetConsumerFence installs the recovery hook that guarantees the old upstream
// input consumer cannot dispatch events queued before the stall. Without it a
// declared stall is terminal for this source and control stays unavailable.
func (r *RFBCaptureSource) SetConsumerFence(fn func(ctx context.Context) error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.consumerFence = fn
}

// SetLivenessCallbacks wires callbacks for idle RFB liveness and stall events.
func (r *RFBCaptureSource) SetLivenessCallbacks(onLiveness, onStalled func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onLiveness = onLiveness
	r.onStalled = onStalled
}

// parseRFBDialTarget splits an upstream RFB address into (network, target).
// Addresses prefixed with "unix://" dial a Unix domain socket; all other
// addresses dial TCP.
func parseRFBDialTarget(addr string) (network, target string) {
	if sockPath, ok := strings.CutPrefix(addr, "unix://"); ok {
		return "unix", sockPath
	}
	return "tcp", addr
}

// Start connects to the upstream RFB server and streams framebuffer updates
// until ctx is cancelled or the server disconnects. After a declared stall it
// reconnects under a new session generation only when the consumer fence
// succeeds; otherwise it returns and capture stays unavailable.
func (r *RFBCaptureSource) Start(ctx context.Context, onFrame func(*Framebuffer)) error {
	for {
		err := r.runConnection(ctx, onFrame)
		if !errors.Is(err, errCaptureStalled) {
			return err
		}
		r.mu.Lock()
		fence := r.consumerFence
		closed := r.closed
		r.mu.Unlock()
		if fence == nil || closed || ctx.Err() != nil {
			return err
		}
		if fErr := fence(ctx); fErr != nil {
			return fmt.Errorf("fence stalled upstream consumer: %w", fErr)
		}
		r.mu.Lock()
		r.sessionGen++
		r.latest = nil
		r.mu.Unlock()
	}
}

func (r *RFBCaptureSource) runConnection(ctx context.Context, onFrame func(*Framebuffer)) (retErr error) {
	r.mu.Lock()
	sessionGen := r.sessionGen
	r.mu.Unlock()
	network, target := parseRFBDialTarget(r.addr)
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, network, target)
	if err != nil {
		// Report output power-off / disconnected capture so the gate fails closed.
		if onFrame != nil {
			onFrame(&Framebuffer{OutputPowerOff: true, SessionGeneration: sessionGen})
		}
		return err
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = conn.Close()
		return nil
	}
	r.conn = conn
	r.fenced = false
	r.probeDeadline = time.Time{}
	r.mu.Unlock()

	defer func() {
		_ = conn.Close()
		// Upstream loss: drop the cached frame so nothing stale can be
		// replayed, then report the loss so the gate fails closed.
		r.mu.Lock()
		r.latest = nil
		r.mu.Unlock()
		if onFrame != nil {
			onFrame(&Framebuffer{OutputPowerOff: true, SessionGeneration: sessionGen})
		}
	}()

	// Single owner of stall declaration: whichever way the connection ends
	// (probe deadline, a message body that stops mid-way, or input fenced by
	// an overdue probe while an update was still arriving), the stall is
	// published here before the deferred close, and Start then runs the
	// consumer fence and reconnect.
	defer func() {
		if retErr == nil || errors.Is(retErr, errCaptureStalled) || ctx.Err() != nil {
			return
		}
		var netErr net.Error
		timedOut := errors.As(retErr, &netErr) && netErr.Timeout()
		r.writeMu.Lock()
		r.mu.Lock()
		wasFenced := r.fenced
		closed := r.closed
		onStalled := r.onStalled
		overdueAnswer := errors.Is(retErr, errAnswerOverdue)
		timedOut = timedOut || overdueAnswer
		if (timedOut || wasFenced) && !closed {
			r.fenced = true
		}
		r.mu.Unlock()
		r.writeMu.Unlock()
		if closed || (!timedOut && !wasFenced) {
			return
		}
		if onStalled != nil {
			onStalled()
		}
		retErr = errCaptureStalled
	}()

	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	br := bufio.NewReader(conn)
	// 1. ProtocolVersion handshake.
	ver := make([]byte, 12)
	if err := readExact(br, ver); err != nil {
		return err
	}
	if !upstreamSpeaksRFB38(ver) {
		return errors.New("upstream RFB server does not offer protocol 3.8")
	}
	if err := r.writeWithDeadline(conn, []byte(RFBProtocolVersion38)); err != nil {
		return err
	}
	// 2. Security negotiation.
	if err := r.negotiateSecurity(conn, br); err != nil {
		return err
	}
	// 3. ClientInit (shared=1).
	if err := r.writeWithDeadline(conn, []byte{1}); err != nil {
		return err
	}
	// 4. ServerInit.
	var initHdr [24]byte
	if err := readExact(br, initHdr[:]); err != nil {
		return err
	}
	width, height, err := validateUpstreamDimensions(int(binary.BigEndian.Uint16(initHdr[0:2])), int(binary.BigEndian.Uint16(initHdr[2:4])))
	if err != nil {
		return err
	}
	nameLen := binary.BigEndian.Uint32(initHdr[20:24])
	if nameLen > MaxRFBDesktopNameBytes {
		return fmt.Errorf("upstream RFB desktop name length %d exceeds cap %d", nameLen, MaxRFBDesktopNameBytes)
	}
	if nameLen > 0 {
		if _, err := io.CopyN(io.Discard, br, int64(nameLen)); err != nil {
			return err
		}
	}

	// Negotiate exact 32-bpp little-endian RGBX pixel format (R-shift 0,
	// G-shift 8, B-shift 16) matching EncodeRFBServerInit so upstream servers
	// advertising BGRX or 16-bpp convert to our wire format.
	if err := r.writeWithDeadline(conn, EncodeRFBSetPixelFormatRGBX32()); err != nil {
		return err
	}

	// Request Raw encoding plus DesktopSize so the upstream can resize live.
	setEnc := make([]byte, 12)
	setEnc[0] = RFBMsgSetEncodings
	binary.BigEndian.PutUint16(setEnc[2:4], 2)
	binary.BigEndian.PutUint32(setEnc[4:8], uint32(RFBEncodingRaw))
	desktopSizeEnc := RFBEncodingDesktopSize
	binary.BigEndian.PutUint32(setEnc[8:12], uint32(desktopSizeEnc))
	if err := r.writeWithDeadline(conn, setEnc); err != nil {
		return err
	}

	pixels := make([]byte, int(width)*int(height)*4)
	req := EncodeRFBFramebufferUpdateRequest(false, 0, 0, width, height)
	if err := r.writeWithDeadline(conn, req); err != nil {
		return err
	}

	probePending := false
	lastUpdate := time.Now()
	for {
		r.mu.Lock()
		interval := r.livenessInterval
		timeout := r.livenessTimeout
		onLiveness := r.onLiveness
		probeDeadline := r.probeDeadline
		r.mu.Unlock()

		// Idle: the next probe is due one interval after the last complete
		// update. Probing: the response deadline is fixed when the probe came
		// due, so a slow write cannot extend it.
		deadline := lastUpdate.Add(interval)
		if probePending {
			deadline = probeDeadline
		}
		_ = conn.SetReadDeadline(deadline)
		msgType, err := br.ReadByte()
		if err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				if probePending {
					// No complete update answered the probe in time; the
					// deferred handler fences input and declares the stall.
					return err
				}
				// Idle desktop: send a 1x1 non-incremental update request as a
				// standards-compliant RFC 6143 liveness probe.
				r.mu.Lock()
				r.probeDeadline = deadline.Add(timeout)
				r.mu.Unlock()
				probe := EncodeRFBFramebufferUpdateRequest(false, 0, 0, 1, 1)
				if wErr := r.writeWithDeadline(conn, probe); wErr != nil {
					return wErr
				}
				probePending = true
				continue
			}
			return err
		}
		// Reading the rest of a message must itself finish within the
		// liveness timeout; a partial message never renews liveness.
		// While a probe is outstanding the body can never outlast its
		// response deadline.
		bodyDeadline := time.Now().Add(timeout)
		if probePending && probeDeadline.Before(bodyDeadline) {
			bodyDeadline = probeDeadline
		}
		_ = conn.SetReadDeadline(bodyDeadline)
		switch msgType {
		case RFBMsgBell:
			// Bell has zero payload bytes.
			continue
		case RFBMsgSetColourMapEntries:
			var cmHdr [5]byte // 1 byte padding + u16 first-colour + u16 num-colours
			if err := readExact(br, cmHdr[:]); err != nil {
				return err
			}
			numColours := binary.BigEndian.Uint16(cmHdr[3:5])
			if numColours > MaxRFBColourMapEntries {
				return fmt.Errorf("upstream RFB SetColourMapEntries count %d exceeds cap %d", numColours, MaxRFBColourMapEntries)
			}
			if numColours > 0 {
				if _, err := io.CopyN(io.Discard, br, int64(numColours)*6); err != nil {
					return err
				}
			}
			continue
		case RFBMsgServerCutText:
			var ctHdr [7]byte // 3 bytes padding + u32 length
			if err := readExact(br, ctHdr[:]); err != nil {
				return err
			}
			ctLen := binary.BigEndian.Uint32(ctHdr[3:7])
			if ctLen > MaxRFBServerCutTextBytes {
				return fmt.Errorf("upstream RFB ServerCutText length %d exceeds cap %d", ctLen, MaxRFBServerCutTextBytes)
			}
			if ctLen > 0 {
				if _, err := io.CopyN(io.Discard, br, int64(ctLen)); err != nil {
					return err
				}
			}
			continue
		case RFBMsgFramebufferUpdate:
		default:
			return fmt.Errorf("unsupported upstream RFB server message type %d", msgType)
		}

		var hdr [3]byte
		if err := readExact(br, hdr[:]); err != nil {
			return err
		}
		numRects := binary.BigEndian.Uint16(hdr[1:3])
		if numRects > MaxRFBRectsPerUpdate {
			return fmt.Errorf("upstream RFB rectangle count %d exceeds cap %d", numRects, MaxRFBRectsPerUpdate)
		}
		resized := false
		coveredPixels := 0
		for i := uint16(0); i < numRects; i++ {
			var rect [12]byte
			if err := readExact(br, rect[:]); err != nil {
				return err
			}
			rx := int(binary.BigEndian.Uint16(rect[0:2]))
			ry := int(binary.BigEndian.Uint16(rect[2:4]))
			rw := int(binary.BigEndian.Uint16(rect[4:6]))
			rh := int(binary.BigEndian.Uint16(rect[6:8]))
			enc := int32(binary.BigEndian.Uint32(rect[8:12]))
			if enc == RFBEncodingDesktopSize {
				// The rectangle's width and height are the new framebuffer
				// size; the encoding carries no payload.
				nw, nh, err := validateUpstreamDimensions(rw, rh)
				if err != nil {
					return err
				}
				width, height = nw, nh
				pixels = make([]byte, int(width)*int(height)*4)
				resized = true
				coveredPixels = 0
				continue
			}
			if enc != RFBEncodingRaw {
				return fmt.Errorf("unexpected RFB encoding %d", enc)
			}
			if rw == 0 || rh == 0 || rx+rw > int(width) || ry+rh > int(height) {
				return fmt.Errorf("out-of-bounds RFB rectangle (%d,%d,%dx%d) for %dx%d", rx, ry, rw, rh, width, height)
			}
			rowBytes := rw * 4
			for row := 0; row < rh; row++ {
				dstOff := ((ry+row)*int(width) + rx) * 4
				if err := readExact(br, pixels[dstOff:dstOff+rowBytes]); err != nil {
					return err
				}
			}
			coveredPixels += rw * rh
		}
		if resized && coveredPixels < int(width)*int(height) {
			// The framebuffer was reallocated (zeroed) and this update did not
			// carry the whole new surface. Publishing it would show a black
			// frame, so withhold it and ask for the full new geometry; the
			// next update publishes real pixels.
			fullReq := EncodeRFBFramebufferUpdateRequest(false, 0, 0, width, height)
			if err := r.writeWithDeadline(conn, fullReq); err != nil {
				return err
			}
			continue
		}
		// A complete FramebufferUpdate is the only message that answers the
		// probe; bells, cut text and partial messages do not.
		r.mu.Lock()
		fencedNow := r.fenced
		r.mu.Unlock()
		if fencedNow || (probePending && !time.Now().Before(probeDeadline)) {
			// The answer completed at or after its response deadline, or after
			// input was already fenced as overdue: it cannot restore
			// readiness on this connection.
			return errAnswerOverdue
		}
		probePending = false
		lastUpdate = time.Now()
		r.mu.Lock()
		r.probeDeadline = time.Time{}
		r.mu.Unlock()
		if onLiveness != nil {
			onLiveness()
		}
		snap := make([]byte, len(pixels))
		copy(snap, pixels)
		r.mu.Lock()
		r.seq++
		fb := &Framebuffer{
			Width:             width,
			Height:            height,
			SessionGeneration: sessionGen,
			Sequence:          r.seq,
			CapturedAt:        time.Now().UTC(),
			CaptureHealthy:    true,
			Pixels:            snap,
		}
		r.latest = fb
		r.mu.Unlock()
		if onFrame != nil {
			onFrame(fb)
		}

		// Request the next update: a resize needs the whole new surface, so
		// ask non-incrementally; otherwise ask for changes only.
		incReq := EncodeRFBFramebufferUpdateRequest(!resized, 0, 0, width, height)
		if err := r.writeWithDeadline(conn, incReq); err != nil {
			return err
		}
	}
}

// LatestFrame returns the most recently captured upstream frame.
func (r *RFBCaptureSource) LatestFrame() *Framebuffer {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.latest
}

// InjectInput writes an accepted RFB input event to the upstream RFB TCP server.
func (r *RFBCaptureSource) InjectInput(ev InputEvent) error {
	r.mu.Lock()
	conn := r.conn
	timeout := r.writeTimeout
	onStalled := r.onStalled
	watchOnly := r.watchOnly
	r.mu.Unlock()
	if watchOnly {
		return ErrWatchOnly
	}
	if conn == nil {
		return errors.New("upstream RFB not connected")
	}
	if timeout <= 0 {
		timeout = time.Second
	}
	var wire []byte
	switch ev.Kind {
	case InputKindKey:
		wire = EncodeRFBKeyEvent(ev.KeyDown, ev.Keysym)
	case InputKindPointer:
		wire = EncodeRFBPointerEvent(ev.ButtonMask, ev.X, ev.Y)
	case InputKindClipboard:
		wire = EncodeRFBClientCutText(ev.Text)
	default:
		return fmt.Errorf("unknown input event kind %q", ev.Kind)
	}
	// Admission and dispatch are serialized with the liveness watchdog: the
	// overdue check reads the clock itself, so a delayed timer callback cannot
	// let an event through after the probe deadline.
	r.writeMu.Lock()
	r.mu.Lock()
	wasFenced := r.fenced
	overdue := wasFenced || (!r.probeDeadline.IsZero() && !time.Now().Before(r.probeDeadline))
	if overdue {
		r.fenced = true
	}
	r.mu.Unlock()
	if overdue {
		r.writeMu.Unlock()
		if !wasFenced {
			// First fence of this connection: drop it so the read loop, which
			// owns stall declaration, runs the fence-and-recover path even if
			// an update body is still in flight.
			_ = conn.Close()
		}
		return ErrCaptureOverdue
	}
	err := r.writeLocked(conn, wire, timeout)
	r.writeMu.Unlock()
	return r.finishWrite(conn, err, onStalled)
}

// Close closes the upstream TCP connection.
func (r *RFBCaptureSource) Close() error {
	r.mu.Lock()
	r.closed = true
	conn := r.conn
	r.mu.Unlock()
	if conn != nil {
		if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			return err
		}
	}
	return nil
}

// validateUpstreamDimensions bounds an upstream-announced framebuffer size.
func validateUpstreamDimensions(w, h int) (uint16, uint16, error) {
	if w <= 0 || h <= 0 || w > int(MaxRFBDimension) || h > int(MaxRFBDimension) {
		return 0, 0, fmt.Errorf("invalid upstream RFB dimensions %dx%d", w, h)
	}
	if total := uint64(w) * uint64(h) * 4; total > MaxRFBFramebufferBytes {
		return 0, 0, fmt.Errorf("upstream RFB framebuffer size %d exceeds cap %d", total, MaxRFBFramebufferBytes)
	}
	return uint16(w), uint16(h), nil
}

// upstreamSpeaksRFB38 reports whether the 12-byte ProtocolVersion message
// announces major 3, minor >= 8 (the only handshake this client answers).
func upstreamSpeaksRFB38(ver []byte) bool {
	if len(ver) != 12 || string(ver[:8]) != "RFB 003." || ver[11] != '\n' {
		return false
	}
	for _, c := range ver[8:11] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return (int(ver[8]-'0')*100 + int(ver[9]-'0')*10 + int(ver[10]-'0')) >= 8
}

// maxRFBSecurityReasonBytes bounds the failure reason an upstream may send.
const maxRFBSecurityReasonBytes = 256

// negotiateSecurity runs the RFB 3.8 security handshake with a strict policy:
// only the configured security type is ever selected, and a server that does
// not offer it is refused (never downgraded). Errors are fixed strings; they
// never carry the server's reason text or any credential.
func (r *RFBCaptureSource) negotiateSecurity(conn net.Conn, br *bufio.Reader) error {
	r.mu.Lock()
	require := r.requireSecurity
	password := append([]byte(nil), r.password...)
	r.mu.Unlock()
	defer func() {
		for i := range password {
			password[i] = 0
		}
	}()

	nSec, err := br.ReadByte()
	if err != nil {
		return err
	}
	if nSec == 0 {
		return errors.New("RFB upstream offered no security types")
	}
	secTypes := make([]byte, nSec)
	if err := readExact(br, secTypes); err != nil {
		return err
	}
	if !slices.Contains(secTypes, require) {
		return fmt.Errorf("RFB upstream does not offer required security type %d", require)
	}
	if err := r.writeWithDeadline(conn, []byte{require}); err != nil {
		return err
	}
	if require == RFBSecurityVNCAuth {
		var challenge [vncAuthChallengeLen]byte
		if err := readExact(br, challenge[:]); err != nil {
			return err
		}
		resp, err := vncAuthResponse(challenge, password)
		if err != nil {
			return err
		}
		if err := r.writeWithDeadline(conn, resp[:]); err != nil {
			return err
		}
	}
	var secResult [4]byte
	if err := readExact(br, secResult[:]); err != nil {
		return err
	}
	if binary.BigEndian.Uint32(secResult[:]) != 0 {
		// RFB 3.8 follows a failure with a length-prefixed reason. Consume a
		// bounded amount for diagnostics hygiene but never surface it.
		var lenBuf [4]byte
		if readExact(br, lenBuf[:]) == nil {
			if n := binary.BigEndian.Uint32(lenBuf[:]); n <= maxRFBSecurityReasonBytes {
				_, _ = io.CopyN(io.Discard, br, int64(n))
			}
		}
		return errors.New("RFB upstream security failed")
	}
	return nil
}
