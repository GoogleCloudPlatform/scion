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

// Package statusrelay implements a lightweight Unix-socket status coalescer
// hosted inside `sciontool init`. Short-lived `sciontool hook` processes send
// routine active-work status transitions (thinking, executing, working) to
// this relay so sub-second tool bursts are collapsed via a 500 ms trailing-edge
// dwell debounce with return-to-current cancellation before POSTing to the Hub.
//
// Urgent, sticky, terminal, and phase-level updates bypass the relay and POST
// immediately and synchronously from the hook process after sending a cancel
// datagram to clear any pending timer.
package statusrelay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"time"

	state "github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/wakesock"
)

const (
	// SocketName is the Unix domain datagram socket filename under
	// <agent-home>/.scion/ used by hook processes to send status updates and
	// cancel signals to sciontool init.
	SocketName = "status-relay.sock"

	// DefaultDebounce is the trailing-edge dwell window for active-work status
	// transitions (thinking, executing, working).
	DefaultDebounce = 500 * time.Millisecond

	// DefaultPostTimeout bounds a single Hub status POST emitted by the relay.
	DefaultPostTimeout = 5 * time.Second

	// DefaultFlushTimeout bounds flushing a pending status update during
	// graceful shutdown.
	DefaultFlushTimeout = 3 * time.Second

	maxDatagramBytes = 8192
	msgQueueDepth    = 64
)

// SocketPath returns <agentHome>/.scion/status-relay.sock, or "" when
// agentHome is empty.
func SocketPath(agentHome string) string {
	if agentHome == "" {
		return ""
	}
	return filepath.Join(agentHome, ".scion", SocketName)
}

// MessageKind identifies the type of datagram sent to the status relay.
type MessageKind string

const (
	// KindUpdate submits a routine active-work status update for debouncing.
	KindUpdate MessageKind = "update"

	// KindCancel cancels any pending debounced update and records the
	// urgent/sticky/phase activity that was sent synchronously by the caller.
	KindCancel MessageKind = "cancel"
)

// Message is the JSON wire envelope transmitted over the Unix datagram socket.
type Message struct {
	Kind     MessageKind       `json:"kind"`
	Update   *hub.StatusUpdate `json:"update,omitempty"`
	Activity state.Activity    `json:"activity,omitempty"`
	// SentAtUnixNano records when a cancel was sent (Unix nanoseconds) so the
	// relay can detect when an in-flight debounced POST overlapped an urgent
	// direct POST and re-assert Update after the in-flight emit finishes.
	SentAtUnixNano int64 `json:"sentAtUnixNano,omitempty"`
}

// IsDebouncedUpdate reports whether u is a routine active-work activity
// transition eligible for trailing-edge dwell debouncing (thinking, executing,
// or working with no phase change or special payload fields).
//
// All urgent, sticky, terminal, and phase-changing updates (waiting_for_input,
// blocked, idle, completed, harness_error, quota_exhausted, limits_exceeded,
// crashed, stalled, offline, initializing, or any Phase != "") return false
// and must bypass debouncing synchronously.
func IsDebouncedUpdate(u hub.StatusUpdate) bool {
	if u.Phase != "" || u.Heartbeat || u.ExitCode != nil || u.ExitReason != "" ||
		u.CurrentTurns != nil || u.CurrentModelCalls != nil || u.StartedAt != "" ||
		u.SSHHostKey != "" || u.ReportedRuntime != nil || len(u.StartupWarnings) > 0 ||
		u.TaskSummary != "" || len(u.Metadata) > 0 {
		return false
	}
	switch u.Activity {
	case state.ActivityThinking, state.ActivityExecuting, state.ActivityWorking:
		return true
	default:
		return false
	}
}

// SendUpdate transmits a debounced status update to the relay socket at
// sockPath. Returns an error if the socket is unavailable or the datagram
// cannot be written, allowing the caller to fall back to a direct Hub POST.
func SendUpdate(sockPath string, update hub.StatusUpdate) error {
	if sockPath == "" {
		return errors.New("status relay socket path is empty")
	}
	data, err := json.Marshal(Message{
		Kind:   KindUpdate,
		Update: &update,
	})
	if err != nil {
		return fmt.Errorf("marshal status relay update: %w", err)
	}
	if len(data) > maxDatagramBytes {
		return fmt.Errorf("status relay payload exceeds %d bytes", maxDatagramBytes)
	}
	return wakesock.SendDatagram(sockPath, data)
}

// SendCancel sends a best-effort cancel datagram to sockPath before an urgent,
// sticky, terminal, or phase update is POSTed synchronously. Recording the
// activity keeps the relay's last-emitted state synchronized so a subsequent
// return to an earlier active-work activity is not falsely suppressed.
func SendCancel(sockPath string, activity state.Activity) {
	if sockPath == "" {
		return
	}
	data, err := json.Marshal(Message{
		Kind:           KindCancel,
		Activity:       activity,
		SentAtUnixNano: time.Now().UnixNano(),
	})
	if err != nil {
		return
	}
	_ = wakesock.SendDatagram(sockPath, data)
}

// SendCancelUpdate sends a best-effort cancel datagram carrying the urgent
// status update and send timestamp. If a debounced POST was already in flight
// when the caller initiated the urgent POST, the relay re-asserts update after
// the in-flight emit completes so the stale debounced state cannot overwrite
// the urgent state on the Hub.
func SendCancelUpdate(sockPath string, update hub.StatusUpdate) {
	if sockPath == "" {
		return
	}
	u := update
	data, err := json.Marshal(Message{
		Kind:           KindCancel,
		Update:         &u,
		Activity:       update.Activity,
		SentAtUnixNano: time.Now().UnixNano(),
	})
	if err != nil {
		return
	}
	if len(data) > maxDatagramBytes {
		SendCancel(sockPath, update.Activity)
		return
	}
	_ = wakesock.SendDatagram(sockPath, data)
}

// Timer is the subset of *time.Timer used by Relay's debounce loop.
// Tests may inject a fake implementation via Config.NewTimer to advance
// debounce timers deterministically without real-time sleeps.
type Timer interface {
	C() <-chan time.Time
	Reset(d time.Duration) bool
	Stop() bool
}

type realTimer struct {
	t *time.Timer
}

func (rt *realTimer) C() <-chan time.Time        { return rt.t.C }
func (rt *realTimer) Reset(d time.Duration) bool { return rt.t.Reset(d) }
func (rt *realTimer) Stop() bool                 { return rt.t.Stop() }

func newRealTimer(d time.Duration) Timer {
	return &realTimer{t: time.NewTimer(d)}
}

// Config configures a Relay.
type Config struct {
	// SocketPath is the Unix datagram socket path to bind. Ignored when
	// DisableSocket is true.
	SocketPath string

	// Owner, when non-nil and UID > 0 while running as root, receives
	// ownership of the socket so agent-UID hook processes can write to it.
	Owner *wakesock.Owner

	// DisableSocket skips binding a Unix socket (useful for direct unit tests).
	DisableSocket bool

	// Debounce is the trailing-edge dwell window (default DefaultDebounce).
	Debounce time.Duration

	// PostTimeout bounds each Hub status POST (default DefaultPostTimeout).
	PostTimeout time.Duration

	// FlushTimeout bounds flushing a pending update on Stop (default DefaultFlushTimeout).
	FlushTimeout time.Duration

	// NewTimer constructs the debounce timer used by the relay loop.
	// Nil defaults to time.NewTimer. Intended for deterministic tests.
	NewTimer func(d time.Duration) Timer

	// Sender delivers a settled status update to the Hub. Required.
	Sender func(ctx context.Context, update hub.StatusUpdate) error
}

// Relay coalesces routine active-work status updates over a local Unix
// datagram socket using a trailing-edge dwell debounce with return-to-current
// cancellation.
type Relay struct {
	cfg Config

	mu         sync.Mutex
	started    bool
	stopped    bool
	sockCloser io.Closer
	msgCh      chan Message
	stopCh     chan struct{}
	doneCh     chan struct{}
	stopCtx    context.Context

	// onTimerBeforeDrain is a test-only hook invoked inside loop right after
	// timerC fires and before drainQueued runs. Always nil in production.
	onTimerBeforeDrain func()
}

// New constructs a Relay with validated defaults.
func New(cfg Config) (*Relay, error) {
	if cfg.Sender == nil {
		return nil, errors.New("status relay: Sender is required")
	}
	if cfg.Debounce <= 0 {
		cfg.Debounce = DefaultDebounce
	}
	if cfg.PostTimeout <= 0 {
		cfg.PostTimeout = DefaultPostTimeout
	}
	if cfg.FlushTimeout <= 0 {
		cfg.FlushTimeout = DefaultFlushTimeout
	}
	if cfg.NewTimer == nil {
		cfg.NewTimer = newRealTimer
	}
	return &Relay{
		cfg:    cfg,
		msgCh:  make(chan Message, msgQueueDepth),
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}, nil
}

// Start binds the Unix datagram socket (unless DisableSocket is true) and
// launches the background debounce loop. Calling Start more than once is a
// no-op.
func (r *Relay) Start(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.started || r.stopped {
		return nil
	}
	if !r.cfg.DisableSocket {
		closer, err := wakesock.ListenDatagram(r.cfg.SocketPath, wakesock.Options{
			Owner: r.cfg.Owner,
		}, maxDatagramBytes, r.handleDatagram)
		if err != nil {
			return err
		}
		r.sockCloser = closer
	}
	r.started = true
	go r.loop(ctx)
	return nil
}

// Stop closes the Unix socket listener, drains any already-received messages,
// flushes a pending debounced status update if one exists, and waits for the
// loop to exit (bounded by ctx). Safe to call multiple times or on a nil Relay.
func (r *Relay) Stop(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	if !r.started || r.stopped {
		r.stopped = true
		r.mu.Unlock()
		return nil
	}
	r.stopped = true
	closer := r.sockCloser
	r.sockCloser = nil
	r.stopCtx = ctx
	r.mu.Unlock()

	if closer != nil {
		_ = closer.Close()
	}
	close(r.stopCh)

	select {
	case <-r.doneCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Submit enqueues a status update directly into the relay (used by tests and
// datagram dispatch).
func (r *Relay) Submit(update hub.StatusUpdate) {
	if r == nil {
		return
	}
	r.enqueue(Message{Kind: KindUpdate, Update: &update})
}

// Cancel enqueues a cancel signal directly into the relay.
func (r *Relay) Cancel(activity state.Activity) {
	if r == nil {
		return
	}
	r.enqueue(Message{
		Kind:           KindCancel,
		Activity:       activity,
		SentAtUnixNano: time.Now().UnixNano(),
	})
}

// CancelUpdate enqueues a cancel signal carrying the urgent status update and
// send timestamp directly into the relay (used by in-process init writers such
// as watchdogs and by unit tests).
func (r *Relay) CancelUpdate(update hub.StatusUpdate) {
	if r == nil {
		return
	}
	u := update
	r.enqueue(Message{
		Kind:           KindCancel,
		Update:         &u,
		Activity:       update.Activity,
		SentAtUnixNano: time.Now().UnixNano(),
	})
}

func (r *Relay) handleDatagram(payload []byte) {
	var msg Message
	if err := json.Unmarshal(payload, &msg); err != nil {
		log.Debug("Status relay ignored malformed datagram: %v", err)
		return
	}
	r.enqueue(msg)
}

func (r *Relay) enqueue(msg Message) {
	select {
	case r.msgCh <- msg:
	default:
		// Queue is full under extreme burst: drop the oldest queued entry and
		// keep the newest message so the latest state or cancel always wins.
		select {
		case <-r.msgCh:
		default:
		}
		select {
		case r.msgCh <- msg:
		default:
		}
	}
}

type emittedKey struct {
	activity state.Activity
	toolName string
}

func (r *Relay) loop(ctx context.Context) {
	defer close(r.doneCh)

	var (
		lastEmitted          emittedKey
		lastDebouncedEmitEnd time.Time
		pending              *hub.StatusUpdate
		timer                Timer
		timerC               <-chan time.Time
	)

	stopTimer := func() {
		if timer == nil {
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C():
			default:
			}
		}
		timerC = nil
	}
	defer stopTimer()

	armTimer := func() {
		if timer == nil {
			timer = r.cfg.NewTimer(r.cfg.Debounce)
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C():
				default:
				}
			}
			timer.Reset(r.cfg.Debounce)
		}
		timerC = timer.C()
	}

	emit := func(parent context.Context, timeout time.Duration, u hub.StatusUpdate, debounced bool) {
		if parent == nil {
			parent = context.Background()
		}
		postCtx, cancel := context.WithTimeout(parent, timeout)
		defer cancel()
		err := r.cfg.Sender(postCtx, u)
		if debounced {
			lastDebouncedEmitEnd = time.Now()
		}
		if err != nil {
			log.Debug("Status relay failed to emit %s: %v", u.Activity, err)
			return
		}
		lastEmitted = emittedKey{activity: u.Activity, toolName: u.ToolName}
	}

	apply := func(msg Message) {
		switch msg.Kind {
		case KindCancel:
			stopTimer()
			pending = nil
			lastEmitted = emittedKey{activity: msg.Activity}
			// If a debounced POST finished at or after this urgent cancel was
			// initiated, it may have landed at the Hub after the caller's
			// synchronous urgent POST. Re-assert the urgent update so the
			// stale debounced state cannot persist on the Hub.
			if msg.Update != nil && msg.SentAtUnixNano > 0 &&
				!lastDebouncedEmitEnd.IsZero() && lastDebouncedEmitEnd.UnixNano() >= msg.SentAtUnixNano {
				u := *msg.Update
				emit(ctx, r.cfg.PostTimeout, u, false)
				lastEmitted = emittedKey{activity: msg.Activity}
			}
		case KindUpdate:
			if msg.Update == nil {
				return
			}
			u := *msg.Update
			if !IsDebouncedUpdate(u) {
				stopTimer()
				pending = nil
				emit(ctx, r.cfg.PostTimeout, u, false)
				return
			}
			// Return-to-current cancellation: suppress only when both activity
			// and toolName match what the Hub already holds so switching tools
			// within executing (e.g. executing(A) -> thinking -> executing(B))
			// still updates ToolName on the Hub.
			if (emittedKey{activity: u.Activity, toolName: u.ToolName}) == lastEmitted {
				stopTimer()
				pending = nil
				return
			}
			pending = &u
			armTimer()
		}
	}

	drainQueued := func() {
		for {
			select {
			case msg := <-r.msgCh:
				apply(msg)
			default:
				return
			}
		}
	}

	flushPending := func() {
		stopTimer()
		drainQueued()
		if pending == nil {
			return
		}
		u := *pending
		pending = nil
		r.mu.Lock()
		stopCtx := r.stopCtx
		r.mu.Unlock()
		emit(stopCtx, r.cfg.FlushTimeout, u, true)
	}

	for {
		select {
		case <-r.stopCh:
			flushPending()
			return
		case <-ctx.Done():
			flushPending()
			return
		case msg := <-r.msgCh:
			apply(msg)
		case <-timerC:
			timerC = nil
			if r.onTimerBeforeDrain != nil {
				r.onTimerBeforeDrain()
			}
			// Process any already-queued cancel or return-to-current update
			// before emitting so a queued cancel never loses a select race.
			// If a newly queued update re-armed timerC, wait for that new
			// dwell window instead of emitting immediately.
			drainQueued()
			if timerC == nil && pending != nil {
				u := *pending
				pending = nil
				emit(ctx, r.cfg.PostTimeout, u, true)
			}
		}
	}
}
