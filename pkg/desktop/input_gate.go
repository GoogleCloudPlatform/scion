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
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

// ErrInstanceMismatch is returned when a host control or observation command
// carries an allocation_id that does not match the gate's bound desktop
// instance.
var ErrInstanceMismatch = errors.New("desktop instance allocation_id mismatch")

// ErrTargetConnectionUnavailable is returned when control pre-check or host
// activation targets a connection_id that is absent, disconnected, or belongs
// to a different principal on this desktop allocation.
var ErrTargetConnectionUnavailable = errors.New("target viewer connection is unavailable")

// ErrWatchOnly is returned when control activation or input injection is
// attempted on a desktop whose capability is Watch only.
var ErrWatchOnly = errors.New("desktop is watch only")

// Observation marker negotiation constants for correlated WebSocket RFB streams.
const (
	ObservationMarkerMessageType = "scion.observation_marker"
	ObservationMarkerHeader      = "X-Scion-Observation-Marker"
	ObservationMarkerQueryParam  = "scion_obs_marker"
)

// ObservationMarker is emitted on a viewer WebSocket connection as a JSON text
// control frame immediately after a full RFB refresh binary frame write
// completes and passes gate revalidation (only when the client negotiated
// correlation markers).
//
// Browser-render integration gap (Phase 1.1): echoing this marker proves
// authenticated WebSocket stream delivery correlation on this connection only;
// it does not prove browser canvas decode or visual paint (owned by Phase 1.2).
type ObservationMarker struct {
	Type              string `json:"type"`
	AllocationID      string `json:"allocation_id"`
	ConnectionID      string `json:"connection_id"`
	TabLabel          string `json:"tab_label,omitempty"`
	ObservationSeq    uint64 `json:"observation_seq"`
	SessionGeneration int64  `json:"session_generation"`
	ControlGeneration int64  `json:"control_generation"`
	Width             uint16 `json:"width"`
	Height            uint16 `json:"height"`
	CorrelationToken  string `json:"correlation_token"`
}

// LiveViewerInfo describes one currently connected viewer session on a desktop
// allocation, including its stable desktop-unique human-readable tab label.
type LiveViewerInfo struct {
	ConnectionID  string    `json:"connection_id"`
	PrincipalID   string    `json:"principal_id"`
	PrincipalKind string    `json:"principal_kind"`
	Role          string    `json:"role"`
	DisplayName   string    `json:"display_name"`
	TabLabel      string    `json:"tab_label"`
	ConnectedAt   time.Time `json:"connected_at"`
}

func (g *InputGate) generateCorrelationTokenLocked() (string, error) {
	var b [16]byte
	readFn := g.randRead
	if readFn == nil {
		readFn = rand.Read
	}
	if _, err := readFn(b[:]); err != nil {
		return "", fmt.Errorf("generate correlation token: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// RejectionReason classifies why the Host Input Gate dropped an input event.
type RejectionReason string

const (
	RejectStaleGeneration      RejectionReason = "stale_generation"
	RejectControlPaused        RejectionReason = "control_paused"
	RejectNotActiveOperator    RejectionReason = "not_active_operator"
	RejectNotDrivingConnection RejectionReason = "not_driving_connection"
	RejectViewerRole           RejectionReason = "viewer_role"
	RejectBlindInput           RejectionReason = "blind_input_not_ready"
	RejectTargetUnconfirmed    RejectionReason = "target_not_confirmed"
	RejectCaptureUnhealthy     RejectionReason = "capture_unhealthy"
	RejectCaptureStalled       RejectionReason = "capture_stalled"
	RejectGrayScreen           RejectionReason = "gray_screen_detected"
	RejectUnknownViewer        RejectionReason = "unknown_viewer"
	RejectWatchOnly            RejectionReason = "watch_only"
)

// InputEventRecord is a structured event-level audit entry keyed by
// control_generation for correlation evidence around handoff cutoffs.
type InputEventRecord struct {
	Timestamp         time.Time       `json:"timestamp"`
	ViewerID          string          `json:"viewer_id"`
	PrincipalID       string          `json:"principal_id"`
	ControlGeneration int64           `json:"control_generation"`
	EventGeneration   int64           `json:"event_generation"`
	Kind              InputEventKind  `json:"kind"`
	Keysym            uint32          `json:"keysym,omitempty"`
	KeyDown           bool            `json:"key_down,omitempty"`
	Accepted          bool            `json:"accepted"`
	RejectionReason   RejectionReason `json:"rejection_reason,omitempty"`
}

// GenerationMetrics summarizes accepted/rejected input counts for one
// control_generation.
type GenerationMetrics struct {
	ControlGeneration int64                     `json:"control_generation"`
	Accepted          int64                     `json:"accepted"`
	Rejected          int64                     `json:"rejected"`
	RejectedByReason  map[RejectionReason]int64 `json:"rejected_by_reason"`
	PauseAckedAt      *time.Time                `json:"pause_acked_at,omitempty"`
	ActivatedAt       *time.Time                `json:"activated_at,omitempty"`
}

// ControlAck is returned by the Host Input Gate when pausing/advancing
// control_generation so the Hub can verify old input is fenced and modifiers
// released before enabling the next active operator.
type ControlAck struct {
	ControlGeneration int64     `json:"control_generation"`
	Paused            bool      `json:"paused"`
	Applied           bool      `json:"applied"`
	ReleasedModifiers []string  `json:"released_modifiers,omitempty"`
	ReleasedKeysyms   []uint32  `json:"released_keysyms,omitempty"`
	ReleasedButtons   uint8     `json:"released_buttons,omitempty"`
	DiscardedQueued   int       `json:"discarded_queued"`
	AckedAt           time.Time `json:"acked_at"`
}

// InputSink receives accepted input events and synthesized modifier key-up
// releases to inject into the upstream Linux desktop session.
type InputSink interface {
	InjectInput(ev InputEvent) error
}

// ViewerSession tracks one authenticated viewer connection's authorization and
// correlated frame-observation readiness.
type ViewerSession struct {
	ViewerID      string
	PrincipalID   string
	PrincipalKind string
	Role          string // "owner", "operator", "viewer"
	DisplayName   string
	TabLabel      string
	ConnectedAt   time.Time

	// Per-connection monotonic observation sequence invalidated on control
	// change, late activation, reconnect, explicit reset, geometry/session
	// change, or capture loss.
	RequiredObservationSeq    uint64
	DeliveredObservationSeq   uint64
	DeliveredCorrelationToken string
	AckedObservationSeq       uint64
	NeedsRenewal              bool

	// Metadata of the last frame whose WebSocket write completed successfully.
	LastDeliveredSessionGen int64
	LastDeliveredControlGen int64
	LastDeliveredWidth      uint16
	LastDeliveredHeight     uint16
	LastDeliveredFrameSeq   uint64

	// TargetConfirmed requires explicit target confirmation after handback
	// or observation reset.
	TargetConfirmed   bool
	ConfirmedTargetID string
}

// InputGate enforces server-side exclusive control, generation fencing,
// blind-input blocking, observer exclusion, correlated observation renewal,
// and modifier key-up release.
type InputGate struct {
	mu sync.Mutex

	// watchOnly is a one-way capability: once set no operator can be
	// activated and no input event can be accepted.
	watchOnly bool

	instanceID             string
	sessionGen             int64
	controlGen             int64
	activatedGen           int64
	activatedPrincipalID   string
	activatedPrincipalKind string
	activatedDrivingConnID string

	activeOperatorID   string
	activeOperatorKind string
	drivingConnID      string
	controlPaused      bool

	// Current upstream frame & capture health state.
	frameReady          bool
	captureHealthy      bool
	captureStalled      bool
	grayScreenDetected  bool
	lastFrameCapturedAt time.Time
	lastLivenessAt      time.Time
	captureStaleTimeout time.Duration
	// awaitRecovery is set when a stall is declared. Healthy frames from the
	// generation that stalled (or an older one) are discarded until a frame
	// from a newer session generation arrives.
	awaitRecovery  bool
	stalledSessGen int64
	frameWidth     uint16
	frameHeight    uint16
	frameSeq       uint64

	// Currently held keysyms (modifiers and ordinary keys) and pointer buttons
	// on the upstream desktop, synthesized as releases on pause/handoff.
	heldKeysyms     map[uint32]bool
	heldPointerMask uint8
	lastPointerX    uint16
	lastPointerY    uint16

	// Pending queued events discarded on generation advance.
	queued []queuedInput

	viewers          map[string]*ViewerSession
	principalNameKey map[string]string // principalID -> desktop-unique base display name
	usedBaseNames    map[string]string // lower(baseName) -> principalID
	principalTabSeq  map[string]int64  // principalID -> monotonic tab counter (never decremented)
	sink             InputSink
	onHostPause      func(ControlAck)
	// onSessionGen reports each capture session generation advance adopted
	// from the authoritative capture source (invoked outside the mutex).
	onSessionGen func(sessionGen int64)

	// Structured per-generation metrics and bounded event trace.
	metrics  map[int64]*GenerationMetrics
	trace    []InputEventRecord
	now      func() time.Time
	randRead func([]byte) (int, error)
}

type queuedInput struct {
	viewerID string
	ev       InputEvent
}

// NewInputGate constructs an InputGate starting in control_paused=true with
// zero active operator and frame_ready=false (fail-closed until a live healthy
// frame arrives).
func NewInputGate(sessionGen, controlGen int64, sink InputSink) *InputGate {
	if sessionGen <= 0 {
		sessionGen = 1
	}
	if controlGen <= 0 {
		controlGen = 1
	}
	return &InputGate{
		sessionGen:          sessionGen,
		controlGen:          controlGen,
		controlPaused:       true,
		frameReady:          false,
		captureHealthy:      false,
		captureStalled:      false,
		grayScreenDetected:  true,
		captureStaleTimeout: 5 * time.Second,
		heldKeysyms:         make(map[uint32]bool),
		viewers:             make(map[string]*ViewerSession),
		principalNameKey:    make(map[string]string),
		usedBaseNames:       make(map[string]string),
		principalTabSeq:     make(map[string]int64),
		sink:                sink,
		metrics:             make(map[int64]*GenerationMetrics),
		now:                 time.Now,
		randRead:            rand.Read,
	}
}

// SetRandReader overrides the CSPRNG reader used to mint correlation tokens
// (used to verify fail-closed behavior on entropy source errors).
func (g *InputGate) SetRandReader(fn func([]byte) (int, error)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if fn != nil {
		g.randRead = fn
	} else {
		g.randRead = rand.Read
	}
}

// SetInstanceID binds this gate to one desktop instance (allocation_id) so
// commands targeting a different instance are rejected without mutation.
func (g *InputGate) SetInstanceID(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.instanceID = id
}

// InstanceID returns the desktop allocation_id bound to this gate.
func (g *InputGate) InstanceID() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.instanceID
}

func (g *InputGate) checkInstanceLocked(allocationID string) error {
	if g.instanceID != "" || allocationID != "" {
		if allocationID != g.instanceID {
			return fmt.Errorf("%w: gate=%q, got=%q", ErrInstanceMismatch, g.instanceID, allocationID)
		}
	}
	return nil
}

// SetCaptureStaleTimeout configures the maximum age of capture liveness before
// the gate treats capture as stalled.
func (g *InputGate) SetCaptureStaleTimeout(d time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.captureStaleTimeout = d
}

// SetClock overrides the gate's clock (used in deterministic staleness tests).
func (g *InputGate) SetClock(fn func() time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if fn != nil {
		g.now = fn
	}
}

// SetOnHostPause registers a callback invoked (outside the gate mutex)
// whenever a host-initiated pause occurs (such as the active operator's last
// viewer disconnecting), allowing the Hub to synchronize DB state.
func (g *InputGate) SetOnHostPause(fn func(ControlAck)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.onHostPause = fn
}

// SetOnSessionGeneration registers a callback invoked (outside the gate
// mutex, before UpdateFrame returns) whenever the gate adopts a strictly higher
// capture session generation from the capture source, allowing the Hub to
// persist the advance before any viewer observes it.
func (g *InputGate) SetOnSessionGeneration(fn func(sessionGen int64)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.onSessionGen = fn
}

// invalidateAllViewersLocked advances RequiredObservationSeq for every
// connected viewer, clearing any prior correlation token, marking renewal owed,
// and clearing prior target confirmation.
func (g *InputGate) invalidateAllViewersLocked() {
	for _, v := range g.viewers {
		v.RequiredObservationSeq++
		v.NeedsRenewal = true
		v.DeliveredCorrelationToken = ""
		v.TargetConfirmed = false
		v.ConfirmedTargetID = ""
	}
}

// MarkCaptureStalled explicitly marks the upstream capture as stalled (holding
// an old image with no live updates) and invalidates viewer readiness.
func (g *InputGate) MarkCaptureStalled() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.markCaptureStalledLocked()
}

// markCaptureStalledLocked fences the capture: readiness, observations and
// target confirmations are invalidated, queued input is dropped, and the
// locally tracked held keys and buttons are forgotten without writing
// anything upstream (the old consumer is fenced by the capture source, and a
// fresh consumer starts with nothing held).
func (g *InputGate) markCaptureStalledLocked() {
	g.captureStalled = true
	g.frameReady = false
	g.awaitRecovery = true
	g.stalledSessGen = g.sessionGen
	g.queued = nil
	g.heldKeysyms = make(map[uint32]bool)
	g.heldPointerMask = 0
	g.invalidateAllViewersLocked()
}

// RecordCaptureLiveness updates the upstream capture liveness timestamp
// without requiring a full pixel change, preventing false stalls on idle
// static desktops.
func (g *InputGate) RecordCaptureLiveness() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.captureHealthy || g.captureStalled || g.awaitRecovery {
		return
	}
	// Liveness only refreshes the backstop clock. Readiness is restored
	// exclusively by a complete healthy frame (UpdateFrame).
	g.lastLivenessAt = g.now().UTC()
}

// UpdateViewerRoles updates the cached role for all live viewer sessions
// belonging to principalID (used on role change/downgrade).
func (g *InputGate) UpdateViewerRoles(principalID, newRole string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, v := range g.viewers {
		if v.PrincipalID == principalID {
			v.Role = newRole
		}
	}
}

const maxTabDisplayNameRunes = 64

// sanitizeDisplayName strips control and Unicode format/BiDi characters,
// collapses whitespace, bounds length, and falls back to a neutral label
// ("Participant" or "Agent") without ever using raw UUIDs or contact data.
func sanitizeDisplayName(raw, principalKind string) string {
	var b strings.Builder
	b.Grow(len(raw))
	lastSpace := true
	runeCount := 0
	for _, r := range raw {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if unicode.IsSpace(r) {
			if !lastSpace && runeCount < maxTabDisplayNameRunes {
				b.WriteByte(' ')
				runeCount++
				lastSpace = true
			}
			continue
		}
		if runeCount >= maxTabDisplayNameRunes {
			break
		}
		b.WriteRune(r)
		runeCount++
		lastSpace = false
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" {
		if principalKind == "agent" {
			return "Agent"
		}
		return "Participant"
	}
	return cleaned
}

func (g *InputGate) allocateTabLabelLocked(principalID, principalKind, displayName string) (resolvedDisplayName, tabLabel string) {
	if g.principalNameKey == nil {
		g.principalNameKey = make(map[string]string)
	}
	if g.usedBaseNames == nil {
		g.usedBaseNames = make(map[string]string)
	}
	if g.principalTabSeq == nil {
		g.principalTabSeq = make(map[string]int64)
	}

	cleanName := sanitizeDisplayName(displayName, principalKind)

	base, ok := g.principalNameKey[principalID]
	if !ok {
		base = cleanName
		isTaken := func(candidate string) bool {
			other, exists := g.usedBaseNames[strings.ToLower(candidate)]
			return exists && other != principalID
		}
		if isTaken(base) {
			for n := 2; ; n++ {
				cand := fmt.Sprintf("%s (%d)", cleanName, n)
				if !isTaken(cand) {
					base = cand
					break
				}
			}
		}
		g.principalNameKey[principalID] = base
		g.usedBaseNames[strings.ToLower(base)] = principalID
	}

	g.principalTabSeq[principalID]++
	seq := g.principalTabSeq[principalID]
	return cleanName, fmt.Sprintf("%s · Tab %d", base, seq)
}

// RegisterViewer registers a viewer connection with its authenticated
// principal and role. It starts with RequiredObservationSeq=1 and
// NeedsRenewal=true (blind input blocked until a valid refresh write completes
// and is explicitly acknowledged).
func (g *InputGate) RegisterViewer(viewerID, principalID, principalKind, role string) {
	g.RegisterViewerWithIdentity(ViewerIdentity{
		ViewerID:      viewerID,
		PrincipalID:   principalID,
		PrincipalKind: principalKind,
		Role:          role,
	})
}

// RegisterViewerWithIdentity registers a viewer connection, allocates a stable,
// desktop-unique, human-readable tab label (never exposing raw principal or
// connection UUIDs or private contact data), and returns the allocated tab label.
func (g *InputGate) RegisterViewerWithIdentity(ident ViewerIdentity) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	displayName, tabLabel := g.allocateTabLabelLocked(ident.PrincipalID, ident.PrincipalKind, ident.DisplayName)
	g.viewers[ident.ViewerID] = &ViewerSession{
		ViewerID:               ident.ViewerID,
		PrincipalID:            ident.PrincipalID,
		PrincipalKind:          ident.PrincipalKind,
		Role:                   ident.Role,
		DisplayName:            displayName,
		TabLabel:               tabLabel,
		ConnectedAt:            g.now().UTC(),
		RequiredObservationSeq: 1,
		NeedsRenewal:           true,
	}
	return tabLabel
}

// LiveViewers returns a deterministic snapshot of all currently connected
// viewer sessions on allocationID.
func (g *InputGate) LiveViewers(allocationID string) ([]LiveViewerInfo, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.checkInstanceLocked(allocationID); err != nil {
		return nil, err
	}
	out := make([]LiveViewerInfo, 0, len(g.viewers))
	for _, v := range g.viewers {
		out = append(out, LiveViewerInfo{
			ConnectionID:  v.ViewerID,
			PrincipalID:   v.PrincipalID,
			PrincipalKind: v.PrincipalKind,
			Role:          v.Role,
			DisplayName:   v.DisplayName,
			TabLabel:      v.TabLabel,
			ConnectedAt:   v.ConnectedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ConnectedAt.Equal(out[j].ConnectedAt) {
			return out[i].ConnectedAt.Before(out[j].ConnectedAt)
		}
		if out[i].TabLabel != out[j].TabLabel {
			return out[i].TabLabel < out[j].TabLabel
		}
		return out[i].ConnectionID < out[j].ConnectionID
	})
	return out, nil
}

// ViewerTabLabel returns the stable allocated tab label for a live viewer
// connection belonging to principalID on allocationID.
func (g *InputGate) ViewerTabLabel(allocationID, connectionID, principalID string) (string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.checkInstanceLocked(allocationID); err != nil {
		return "", false
	}
	v, ok := g.viewers[connectionID]
	if !ok || v.PrincipalID != principalID {
		return "", false
	}
	return v.TabLabel, true
}

// ViewerNeedsRenewal returns (needsRenewal, requiredObsSeq, sessionGen, controlGen)
// for viewerID so the multiplexer can schedule a fresh full refresh.
func (g *InputGate) ViewerNeedsRenewal(viewerID string) (needs bool, obsSeq uint64, sessionGen, controlGen int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	v, ok := g.viewers[viewerID]
	if !ok {
		return false, 0, g.sessionGen, g.controlGen
	}
	return v.NeedsRenewal || v.DeliveredObservationSeq != v.RequiredObservationSeq, v.RequiredObservationSeq, g.sessionGen, g.controlGen
}

// UnregisterViewer removes a disconnected viewer. If it was the active
// operator's driving connection (or the active operator's last remaining
// connection when no driving connection was bound yet), control transitions
// immediately to paused (never silently transferring drive to a sibling tab
// and never auto-resuming on reconnect), held modifiers are released, and the
// host-pause callback is notified.
func (g *InputGate) UnregisterViewer(viewerID string) *ControlAck {
	g.mu.Lock()
	v, ok := g.viewers[viewerID]
	if !ok {
		g.mu.Unlock()
		return nil
	}
	delete(g.viewers, viewerID)
	if !g.controlPaused && v.PrincipalID == g.activeOperatorID {
		shouldPause := false
		if g.drivingConnID != "" {
			shouldPause = (viewerID == g.drivingConnID)
		} else {
			otherActive := false
			for _, rem := range g.viewers {
				if rem.PrincipalID == g.activeOperatorID {
					otherActive = true
					break
				}
			}
			shouldPause = !otherActive
		}
		if shouldPause {
			ack := g.pauseLocked(g.controlGen + 1)
			cb := g.onHostPause
			g.mu.Unlock()
			if cb != nil {
				cb(ack)
			}
			return &ack
		}
	}
	g.mu.Unlock()
	return nil
}

// EnableWatchOnly permanently marks the gate Watch only. There is no way to
// clear it: control capability requires a different source configuration.
func (g *InputGate) EnableWatchOnly() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.watchOnly = true
}

// WatchOnly reports whether the gate refuses all control and input.
func (g *InputGate) WatchOnly() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.watchOnly
}

// UpdateFrame updates the gate's view of upstream capture health and geometry.
// Pixel color alone cannot establish failure or readiness:
//   - Healthy uniform-gray content (CaptureHealthy=true, !OutputPowerOff,
//     !CaptureStalled, non-empty dimensions) is READY and does NOT false-fail.
//   - Disconnected / OutputPowerOff / !CaptureHealthy fails readiness.
//   - Stalled capture (CaptureStalled=true or stale CapturedAt) fails
//     readiness even when holding an old non-gray image.
func (g *InputGate) UpdateFrame(fb *Framebuffer) {
	g.mu.Lock()
	prev := g.sessionGen
	g.updateFrameLocked(fb)
	cur := g.sessionGen
	cb := g.onSessionGen
	g.mu.Unlock()
	if cb != nil && cur > prev {
		cb(cur)
	}
}

func (g *InputGate) updateFrameLocked(fb *Framebuffer) {
	now := g.now().UTC()
	if fb == nil || fb.OutputPowerOff || fb.Width == 0 || fb.Height == 0 || len(fb.Pixels) < int(fb.Width)*int(fb.Height)*4 {
		g.frameReady = false
		g.captureHealthy = false
		g.captureStalled = false
		g.grayScreenDetected = true
		g.invalidateAllViewersLocked()
		return
	}
	capturedAt := fb.CapturedAt
	if capturedAt.IsZero() {
		capturedAt = now
	}
	isStale := fb.CaptureStalled || (g.captureStaleTimeout > 0 && now.Sub(capturedAt) > g.captureStaleTimeout)
	if !fb.CaptureHealthy || isStale {
		g.frameReady = false
		g.captureHealthy = fb.CaptureHealthy
		g.captureStalled = isStale
		g.grayScreenDetected = IsGrayOrBlankFrame(fb)
		g.lastFrameCapturedAt = capturedAt
		g.invalidateAllViewersLocked()
		return
	}

	if g.awaitRecovery {
		if fb.SessionGeneration <= g.stalledSessGen {
			// Late frame from the stalled generation: never restores readiness.
			return
		}
		g.awaitRecovery = false
	}

	geomChanged := fb.Width != g.frameWidth || fb.Height != g.frameHeight
	if fb.SessionGeneration > g.sessionGen {
		g.sessionGen = fb.SessionGeneration
		geomChanged = true
	}
	g.frameReady = true
	g.captureHealthy = true
	g.captureStalled = false
	g.grayScreenDetected = false
	g.lastFrameCapturedAt = capturedAt
	g.lastLivenessAt = capturedAt
	g.frameWidth = fb.Width
	g.frameHeight = fb.Height
	g.frameSeq = fb.Sequence
	if geomChanged {
		g.invalidateAllViewersLocked()
	}
}

// isCaptureCurrentlyStalledLocked checks both explicit stall state and
// upstream liveness timeout (separate from pixel-change time so static idle
// desktops with live capture stay ready).
func (g *InputGate) isCaptureCurrentlyStalledLocked(now time.Time) bool {
	if g.captureStalled {
		return true
	}
	liveness := g.lastLivenessAt
	if liveness.IsZero() {
		liveness = g.lastFrameCapturedAt
	}
	if g.captureStaleTimeout > 0 && !liveness.IsZero() && now.Sub(liveness) > g.captureStaleTimeout {
		return true
	}
	return false
}

// CompleteFrameWrite records that the WebSocket writer goroutine completed
// writing a full refresh bound to (obsSeq, sessionGen, controlGen, width,
// height, frameSeq) to viewerID. Revalidates against current gate state under
// lock so superseded, stale, or unhealthy writes confer zero readiness.
//
// When viewerID already holds a delivered correlation token for this exact
// (obsSeq, sessionGen, controlGen, width, height), that token is preserved so
// continuous upstream frames do not starve an in-flight client ack, and
// (zero, false) is returned so duplicate markers are not spammed on every
// frame. When a new token is needed and CSPRNG fails, CompleteFrameWrite fails
// closed without marking delivery or emitting a marker.
func (g *InputGate) CompleteFrameWrite(viewerID string, obsSeq uint64, sessionGen, controlGen int64, width, height uint16, frameSeq uint64) (ObservationMarker, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	v, ok := g.viewers[viewerID]
	if !ok {
		return ObservationMarker{}, false
	}
	now := g.now().UTC()
	if !g.frameReady || !g.captureHealthy || g.isCaptureCurrentlyStalledLocked(now) {
		return ObservationMarker{}, false
	}
	if obsSeq == 0 || obsSeq != v.RequiredObservationSeq {
		return ObservationMarker{}, false
	}
	if sessionGen != g.sessionGen || controlGen != g.controlGen || width != g.frameWidth || height != g.frameHeight {
		return ObservationMarker{}, false
	}
	if frameSeq == 0 {
		frameSeq = 1
	}
	if v.DeliveredObservationSeq == obsSeq &&
		v.DeliveredCorrelationToken != "" &&
		v.LastDeliveredSessionGen == sessionGen &&
		v.LastDeliveredControlGen == controlGen &&
		v.LastDeliveredWidth == width &&
		v.LastDeliveredHeight == height {
		v.LastDeliveredFrameSeq = frameSeq
		v.NeedsRenewal = false
		return ObservationMarker{}, false
	}
	token, err := g.generateCorrelationTokenLocked()
	if err != nil {
		return ObservationMarker{}, false
	}
	v.DeliveredObservationSeq = obsSeq
	v.DeliveredCorrelationToken = token
	v.LastDeliveredSessionGen = sessionGen
	v.LastDeliveredControlGen = controlGen
	v.LastDeliveredWidth = width
	v.LastDeliveredHeight = height
	v.LastDeliveredFrameSeq = frameSeq
	v.NeedsRenewal = false
	return ObservationMarker{
		Type:              ObservationMarkerMessageType,
		AllocationID:      g.instanceID,
		ConnectionID:      viewerID,
		TabLabel:          v.TabLabel,
		ObservationSeq:    obsSeq,
		SessionGeneration: sessionGen,
		ControlGeneration: controlGen,
		Width:             width,
		Height:            height,
		CorrelationToken:  token,
	}, true
}

// AckViewerObservationCorrelated records an authenticated, correlated viewer
// observation acknowledgment bound to (allocationID, connectionID, principalID,
// correlationToken, obsSeq, sessionGen, controlGen, width, height).
// Serialized under g.mu with CompleteFrameWrite so an early acknowledgment
// before write completion is rejected and cannot authorize a later frame.
func (g *InputGate) AckViewerObservationCorrelated(allocationID, connectionID, principalID, correlationToken string, obsSeq uint64, sessionGen, controlGen int64, width, height uint16) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.checkInstanceLocked(allocationID); err != nil {
		return err
	}
	if principalID == "" {
		return fmt.Errorf("principal_id is required")
	}
	if connectionID == "" {
		return fmt.Errorf("connection_id is required")
	}
	if correlationToken == "" {
		return fmt.Errorf("correlation_token is required")
	}
	v, ok := g.viewers[connectionID]
	if !ok {
		return fmt.Errorf("unknown viewer connection %q", connectionID)
	}
	if v.PrincipalID != principalID {
		return fmt.Errorf("viewer connection %q does not belong to principal %q", connectionID, principalID)
	}
	return g.ackViewerLocked(v, correlationToken, obsSeq, sessionGen, controlGen, width, height)
}

func (g *InputGate) ackViewerLocked(v *ViewerSession, correlationToken string, obsSeq uint64, sessionGen, controlGen int64, width, height uint16) error {
	now := g.now().UTC()
	if !g.frameReady || !g.captureHealthy || g.isCaptureCurrentlyStalledLocked(now) {
		return fmt.Errorf("cannot acknowledge observation while capture is unhealthy or stalled")
	}
	if obsSeq == 0 || obsSeq != v.RequiredObservationSeq {
		return fmt.Errorf("observation_seq mismatch: got %d, required %d", obsSeq, v.RequiredObservationSeq)
	}
	if v.DeliveredObservationSeq != obsSeq {
		return fmt.Errorf("viewer %q refresh write for observation_seq %d has not completed", v.ViewerID, obsSeq)
	}
	if v.DeliveredCorrelationToken == "" || subtle.ConstantTimeCompare([]byte(v.DeliveredCorrelationToken), []byte(correlationToken)) != 1 {
		return fmt.Errorf("viewer %q correlation_token mismatch", v.ViewerID)
	}
	if sessionGen != g.sessionGen || controlGen != g.controlGen || width != g.frameWidth || height != g.frameHeight {
		return fmt.Errorf("observation metadata mismatch: got (%d,%d,%dx%d), current (%d,%d,%dx%d)",
			sessionGen, controlGen, width, height, g.sessionGen, g.controlGen, g.frameWidth, g.frameHeight)
	}
	if v.LastDeliveredSessionGen != g.sessionGen ||
		v.LastDeliveredControlGen != g.controlGen ||
		v.LastDeliveredWidth != g.frameWidth ||
		v.LastDeliveredHeight != g.frameHeight {
		return fmt.Errorf("viewer %q delivered frame metadata does not match current state", v.ViewerID)
	}
	v.AckedObservationSeq = obsSeq
	return nil
}

// ConfirmViewerTarget records explicit operator/agent target confirmation for
// viewerID on allocationID after observing and acknowledging a fresh frame.
func (g *InputGate) ConfirmViewerTarget(allocationID, viewerID, targetID string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.checkInstanceLocked(allocationID); err != nil {
		return err
	}
	v, ok := g.viewers[viewerID]
	if !ok {
		return fmt.Errorf("unknown viewer %q", viewerID)
	}
	if targetID == "" {
		return fmt.Errorf("target_id is required")
	}
	now := g.now().UTC()
	if !g.frameReady || !g.captureHealthy || g.isCaptureCurrentlyStalledLocked(now) {
		return fmt.Errorf("cannot confirm target while capture is unhealthy or stalled")
	}
	if !g.viewerObservedLocked(v) {
		return fmt.Errorf("viewer %q must acknowledge a fresh frame before confirming target", viewerID)
	}
	v.TargetConfirmed = true
	v.ConfirmedTargetID = targetID
	return nil
}

// ConfirmViewerTargetByPrincipal confirms the active target for all observed
// viewer connections belonging to principalID on allocationID.
func (g *InputGate) ConfirmViewerTargetByPrincipal(allocationID, principalID, targetID string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.checkInstanceLocked(allocationID); err != nil {
		return err
	}
	if targetID == "" {
		return fmt.Errorf("target_id is required")
	}
	now := g.now().UTC()
	if !g.frameReady || !g.captureHealthy || g.isCaptureCurrentlyStalledLocked(now) {
		return fmt.Errorf("cannot confirm target while capture is unhealthy or stalled")
	}
	confirmed := 0
	for _, v := range g.viewers {
		if v.PrincipalID != principalID {
			continue
		}
		if !g.viewerObservedLocked(v) {
			continue
		}
		v.TargetConfirmed = true
		v.ConfirmedTargetID = targetID
		confirmed++
	}
	if confirmed == 0 {
		return fmt.Errorf("no observed viewer connection for principal %q on current generation (%d/%d)", principalID, g.sessionGen, g.controlGen)
	}
	return nil
}

func (g *InputGate) viewerObservedLocked(v *ViewerSession) bool {
	return v.RequiredObservationSeq > 0 &&
		v.DeliveredObservationSeq == v.RequiredObservationSeq &&
		v.AckedObservationSeq == v.RequiredObservationSeq &&
		v.LastDeliveredSessionGen == g.sessionGen &&
		v.LastDeliveredControlGen == g.controlGen &&
		v.LastDeliveredWidth == g.frameWidth &&
		v.LastDeliveredHeight == g.frameHeight
}

// RequireFreshObservation resets observation readiness (advancing each
// viewer's per-connection observation_seq) and clears target confirmation.
func (g *InputGate) RequireFreshObservation() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.invalidateAllViewersLocked()
}

// PauseAndAcknowledge enforces desktop-instance fencing (allocation_id) and
// strict monotonic generation fencing under the same mutex as input dispatch:
//   - Instance mismatch (allocationID != gate instance): returns error with
//     zero host state mutation.
//   - Lower generation (newControlGen < current): rejected without mutation.
//   - Duplicate pause for an already-activated generation: rejected without
//     undoing activation.
//   - Duplicate pause for an already-paused current generation: idempotent ack.
//   - Strictly higher generation: fences previous operator, discards queued
//     events, synthesizes key-up releases for held keys/modifiers, invalidates
//     all viewers' observation sequences, and returns the pause ack.
func (g *InputGate) PauseAndAcknowledge(allocationID string, newControlGen int64) (ControlAck, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.checkInstanceLocked(allocationID); err != nil {
		return ControlAck{}, err
	}
	now := g.now().UTC()
	if newControlGen < g.controlGen {
		return ControlAck{
			ControlGeneration: g.controlGen,
			Paused:            g.controlPaused,
			Applied:           false,
			AckedAt:           now,
		}, nil
	}
	if newControlGen == g.controlGen {
		if !g.controlPaused && g.activatedGen == newControlGen {
			// Never undo an already-activated generation on a duplicate pause.
			return ControlAck{
				ControlGeneration: g.controlGen,
				Paused:            false,
				Applied:           false,
				AckedAt:           now,
			}, nil
		}
		if g.controlPaused {
			return ControlAck{
				ControlGeneration: g.controlGen,
				Paused:            true,
				Applied:           true,
				AckedAt:           now,
			}, nil
		}
	}
	return g.pauseLocked(newControlGen), nil
}

func (g *InputGate) pauseLocked(newControlGen int64) ControlAck {
	g.controlGen = newControlGen
	g.controlPaused = true
	g.activeOperatorID = ""
	g.activeOperatorKind = ""
	g.drivingConnID = ""

	discarded := len(g.queued)
	g.queued = nil

	var releasedKeysyms []uint32
	for ks := range g.heldKeysyms {
		releasedKeysyms = append(releasedKeysyms, ks)
	}
	sort.Slice(releasedKeysyms, func(i, j int) bool { return releasedKeysyms[i] < releasedKeysyms[j] })
	var releasedMods []string
	for _, ks := range releasedKeysyms {
		if IsModifierKeysym(ks) {
			releasedMods = append(releasedMods, ModifierName(ks))
		}
		if g.sink != nil {
			_ = g.sink.InjectInput(InputEvent{
				Kind:              InputKindKey,
				Keysym:            ks,
				KeyDown:           false,
				ControlGeneration: g.controlGen,
			})
		}
		delete(g.heldKeysyms, ks)
	}

	releasedButtons := g.heldPointerMask
	if g.heldPointerMask != 0 {
		if g.sink != nil {
			_ = g.sink.InjectInput(InputEvent{
				Kind:              InputKindPointer,
				ButtonMask:        0,
				X:                 g.lastPointerX,
				Y:                 g.lastPointerY,
				ControlGeneration: g.controlGen,
			})
		}
		g.heldPointerMask = 0
	}

	g.invalidateAllViewersLocked()

	now := g.now().UTC()
	m := g.metricsLocked(g.controlGen)
	m.PauseAckedAt = &now

	return ControlAck{
		ControlGeneration: g.controlGen,
		Paused:            true,
		Applied:           true,
		ReleasedModifiers: releasedMods,
		ReleasedKeysyms:   releasedKeysyms,
		ReleasedButtons:   releasedButtons,
		DiscardedQueued:   discarded,
		AckedAt:           now,
	}
}

// CheckLiveViewer verifies that connectionID is an active, currently connected
// viewer session on allocationID belonging to principalID.
func (g *InputGate) CheckLiveViewer(allocationID, connectionID, principalID string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.checkInstanceLocked(allocationID); err != nil {
		return err
	}
	if connectionID == "" || principalID == "" {
		return fmt.Errorf("%w: connection_id and principal_id are required", ErrTargetConnectionUnavailable)
	}
	v, ok := g.viewers[connectionID]
	if !ok {
		return fmt.Errorf("%w: connection %q is not connected", ErrTargetConnectionUnavailable, connectionID)
	}
	if v.PrincipalID != principalID {
		return fmt.Errorf("%w: connection %q belongs to principal %q, not %q", ErrTargetConnectionUnavailable, connectionID, v.PrincipalID, principalID)
	}
	return nil
}

// ActivateOperator enables principalID as the sole active operator for
// expectedControlGen on allocationID, binding an explicit live drivingConnID
// belonging to principalID so only that designated tab/connection may inject
// input. Rejects instance mismatches, generation mismatches, unavailable or
// mismatched target connections, re-activation of a generation for a different
// principal/driving connection, and activation while not paused. Idempotent
// retries of the exact same decision succeed without mutating state.
func (g *InputGate) ActivateOperator(allocationID string, expectedControlGen int64, principalID, principalKind, drivingConnID string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.watchOnly {
		return ErrWatchOnly
	}
	if err := g.checkInstanceLocked(allocationID); err != nil {
		return err
	}
	if expectedControlGen != g.controlGen {
		return fmt.Errorf("control generation mismatch: gate at %d, activate requested %d", g.controlGen, expectedControlGen)
	}
	if principalID == "" {
		return fmt.Errorf("principal_id is required to activate operator")
	}
	if drivingConnID == "" {
		return fmt.Errorf("driving_conn_id is required to activate operator")
	}
	v, ok := g.viewers[drivingConnID]
	if !ok {
		return fmt.Errorf("%w: driving connection %q is not connected", ErrTargetConnectionUnavailable, drivingConnID)
	}
	if v.PrincipalID != principalID {
		return fmt.Errorf("%w: driving connection %q belongs to principal %q, not %q", ErrTargetConnectionUnavailable, drivingConnID, v.PrincipalID, principalID)
	}
	if g.activatedGen == expectedControlGen {
		if !g.controlPaused &&
			g.activatedPrincipalID == principalID &&
			g.activatedPrincipalKind == principalKind &&
			g.activatedDrivingConnID == drivingConnID {
			return nil
		}
		return fmt.Errorf("control generation %d already activated for principal %q; cannot reuse for %q", expectedControlGen, g.activatedPrincipalID, principalID)
	}
	if !g.controlPaused {
		return fmt.Errorf("cannot activate operator at generation %d while control is not paused", expectedControlGen)
	}
	g.activeOperatorID = principalID
	g.activeOperatorKind = principalKind
	g.drivingConnID = drivingConnID
	g.controlPaused = false
	g.activatedGen = expectedControlGen
	g.activatedPrincipalID = principalID
	g.activatedPrincipalKind = principalKind
	g.activatedDrivingConnID = drivingConnID
	g.invalidateAllViewersLocked()
	now := g.now().UTC()
	m := g.metricsLocked(g.controlGen)
	m.ActivatedAt = &now
	return nil
}

// EnqueueInput buffers an input event for later flush.
func (g *InputGate) EnqueueInput(viewerID string, ev InputEvent) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.queued = append(g.queued, queuedInput{viewerID: viewerID, ev: ev})
}

// FlushQueued processes any queued events through SubmitInput and clears the
// queue.
func (g *InputGate) FlushQueued() (accepted, rejected int) {
	g.mu.Lock()
	items := g.queued
	g.queued = nil
	g.mu.Unlock()
	for _, it := range items {
		if ok, _ := g.SubmitInput(it.viewerID, it.ev); ok {
			accepted++
		} else {
			rejected++
		}
	}
	return accepted, rejected
}

// SubmitInput evaluates an input event against every server-side safety gate.
func (g *InputGate) SubmitInput(viewerID string, ev InputEvent) (bool, RejectionReason) {
	g.mu.Lock()
	defer g.mu.Unlock()

	now := g.now().UTC()
	m := g.metricsLocked(g.controlGen)

	record := func(principalID string, accepted bool, reason RejectionReason) (bool, RejectionReason) {
		if accepted {
			m.Accepted++
		} else {
			m.Rejected++
			m.RejectedByReason[reason]++
		}
		g.trace = append(g.trace, InputEventRecord{
			Timestamp:         now,
			ViewerID:          viewerID,
			PrincipalID:       principalID,
			ControlGeneration: g.controlGen,
			EventGeneration:   ev.ControlGeneration,
			Kind:              ev.Kind,
			Keysym:            ev.Keysym,
			KeyDown:           ev.KeyDown,
			Accepted:          accepted,
			RejectionReason:   reason,
		})
		if len(g.trace) > 2000 {
			g.trace = g.trace[len(g.trace)-2000:]
		}
		return accepted, reason
	}

	v, ok := g.viewers[viewerID]
	if !ok {
		return record("", false, RejectUnknownViewer)
	}
	if g.watchOnly {
		return record(v.PrincipalID, false, RejectWatchOnly)
	}
	if v.Role != "owner" && v.Role != "operator" {
		return record(v.PrincipalID, false, RejectViewerRole)
	}
	if ev.ControlGeneration != 0 && ev.ControlGeneration < g.controlGen {
		return record(v.PrincipalID, false, RejectStaleGeneration)
	}
	if g.controlPaused {
		return record(v.PrincipalID, false, RejectControlPaused)
	}
	if ev.ControlGeneration != 0 && ev.ControlGeneration != g.controlGen {
		return record(v.PrincipalID, false, RejectStaleGeneration)
	}
	if v.PrincipalID != g.activeOperatorID {
		return record(v.PrincipalID, false, RejectNotActiveOperator)
	}
	if g.drivingConnID != "" && v.ViewerID != g.drivingConnID {
		return record(v.PrincipalID, false, RejectNotDrivingConnection)
	}
	if g.isCaptureCurrentlyStalledLocked(now) {
		return record(v.PrincipalID, false, RejectCaptureStalled)
	}
	if !g.frameReady || !g.captureHealthy {
		if g.grayScreenDetected {
			return record(v.PrincipalID, false, RejectGrayScreen)
		}
		return record(v.PrincipalID, false, RejectCaptureUnhealthy)
	}
	if !g.viewerObservedLocked(v) {
		return record(v.PrincipalID, false, RejectBlindInput)
	}
	if g.drivingConnID == "" || v.ViewerID != g.drivingConnID {
		return record(v.PrincipalID, false, RejectNotDrivingConnection)
	}
	if v.PrincipalKind == "agent" && !v.TargetConfirmed {
		return record(v.PrincipalID, false, RejectTargetUnconfirmed)
	}

	ev.ControlGeneration = g.controlGen
	if g.sink != nil {
		if err := g.sink.InjectInput(ev); err != nil {
			g.markCaptureStalledLocked()
			return record(v.PrincipalID, false, RejectCaptureStalled)
		}
	}
	// Held state is recorded only for events that were actually dispatched.
	if ev.Kind == InputKindKey {
		if ev.KeyDown {
			g.heldKeysyms[ev.Keysym] = true
		} else {
			delete(g.heldKeysyms, ev.Keysym)
		}
	}
	if ev.Kind == InputKindPointer {
		g.heldPointerMask = ev.ButtonMask
		g.lastPointerX = ev.X
		g.lastPointerY = ev.Y
	}
	return record(v.PrincipalID, true, "")
}

// GateStatus is a snapshot of the Host Input Gate's live state.
type GateStatus struct {
	InstanceID         string `json:"instance_id,omitempty"`
	SessionGeneration  int64  `json:"session_generation"`
	ControlGeneration  int64  `json:"control_generation"`
	ActiveOperatorID   string `json:"active_operator_id,omitempty"`
	ActiveOperatorKind string `json:"active_operator_kind,omitempty"`
	DrivingConnID      string `json:"driving_conn_id,omitempty"`
	ControlPaused      bool   `json:"control_paused"`
	FrameReady         bool   `json:"frame_ready"`
	CaptureHealthy     bool   `json:"capture_healthy"`
	CaptureStalled     bool   `json:"capture_stalled"`
	GrayScreenDetected bool   `json:"gray_screen_detected"`
	Width              uint16 `json:"width"`
	Height             uint16 `json:"height"`
	FrameSequence      uint64 `json:"frame_sequence"`
	ViewerCount        int    `json:"viewer_count"`
}

// Status returns a consistent snapshot of the gate state.
func (g *InputGate) Status() GateStatus {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now().UTC()
	stalled := g.isCaptureCurrentlyStalledLocked(now)
	ready := g.frameReady && g.captureHealthy && !stalled
	return GateStatus{
		InstanceID:         g.instanceID,
		SessionGeneration:  g.sessionGen,
		ControlGeneration:  g.controlGen,
		ActiveOperatorID:   g.activeOperatorID,
		ActiveOperatorKind: g.activeOperatorKind,
		DrivingConnID:      g.drivingConnID,
		ControlPaused:      g.controlPaused,
		FrameReady:         ready,
		CaptureHealthy:     g.captureHealthy,
		CaptureStalled:     stalled,
		GrayScreenDetected: g.grayScreenDetected,
		Width:              g.frameWidth,
		Height:             g.frameHeight,
		FrameSequence:      g.frameSeq,
		ViewerCount:        len(g.viewers),
	}
}

// MetricsSnapshot returns a copy of per-generation input acceptance/rejection
// metrics.
func (g *InputGate) MetricsSnapshot() map[int64]GenerationMetrics {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[int64]GenerationMetrics, len(g.metrics))
	for gen, m := range g.metrics {
		reasons := make(map[RejectionReason]int64, len(m.RejectedByReason))
		for k, v := range m.RejectedByReason {
			reasons[k] = v
		}
		cp := *m
		cp.RejectedByReason = reasons
		out[gen] = cp
	}
	return out
}

// TraceSnapshot returns a copy of the recorded event-level input trace.
func (g *InputGate) TraceSnapshot() []InputEventRecord {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]InputEventRecord, len(g.trace))
	copy(out, g.trace)
	return out
}

func (g *InputGate) metricsLocked(gen int64) *GenerationMetrics {
	m, ok := g.metrics[gen]
	if !ok {
		m = &GenerationMetrics{
			ControlGeneration: gen,
			RejectedByReason:  make(map[RejectionReason]int64),
		}
		g.metrics[gen] = m
	}
	return m
}
