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

package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/util/ssrfclient"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

// Compile-time checks that Adapter satisfies voiceproto.Provider,
// LocalSpeechDiscarder, TranscriptSynthesizer, memory.MemoryRefreshProvider,
// and memory.MemoryLifecycleProvider.
var (
	_ voiceproto.Provider                    = (*Adapter)(nil)
	_ voiceproto.LocalSpeechDiscarder        = (*Adapter)(nil)
	_ voiceproto.TranscriptSynthesizer       = (*Adapter)(nil)
	_ voiceproto.CatalogRefresher            = (*Adapter)(nil)
	_ voiceproto.VerifiedSpeechInputReporter = (*Adapter)(nil)
	_ memory.MemoryRefreshProvider           = (*Adapter)(nil)
	_ memory.MemoryLifecycleProvider         = (*Adapter)(nil)
)

const defaultMaxSeenReceiptRefs = 128

// Metrics exposes thread-safe counters for observability and offline verification.
type Metrics struct {
	SuppressedPreambles  int
	WaitingCuesEmitted   int
	InvariantOverrides   int
	ToolCallsReceived    int
	DelayedRepliesSpoken int
}

const maxReaderQueue = 64

var errReaderQueueOverflow = fmt.Errorf("%w: upstream event queue overflow", voiceproto.ErrProviderUnavailable)

// connReader owns all ReadJSON calls for one primary WebSocket connection using
// mutex-guarded bounded state (never a blocking channel send) so stopAndJoin on
// resetConnLocked/Close can never deadlock. Overflow never drops frames silently:
// exceeding maxReaderQueue records a terminal overflow error and exits the reader
// goroutine so in-turn reads fail closed and between-turn reads mark the next
// turn Unavailable and reset the connection.
type connReader struct {
	conn   *websocket.Conn
	mu     sync.Mutex
	notify chan struct{}
	done   chan struct{}

	stopped    bool
	err        error
	queue      []serverEvent
	overflowed bool
}

func startConnReader(conn *websocket.Conn) *connReader {
	r := &connReader{
		conn:   conn,
		notify: make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
	go func() {
		defer close(r.done)
		for {
			var ev serverEvent
			err := conn.ReadJSON(&ev)
			r.mu.Lock()
			if r.stopped {
				r.mu.Unlock()
				return
			}
			if err != nil {
				r.err = err
				r.signalLocked()
				r.mu.Unlock()
				return
			}
			if len(r.queue) >= maxReaderQueue {
				// Never silently drop frames: record terminal overflow error,
				// wake any waiting consumer, and exit cleanly without blocking.
				r.overflowed = true
				r.err = errReaderQueueOverflow
				r.signalLocked()
				r.mu.Unlock()
				return
			}
			r.queue = append(r.queue, ev)
			r.signalLocked()
			r.mu.Unlock()
		}
	}()
	return r
}

func (r *connReader) signalLocked() {
	select {
	case r.notify <- struct{}{}:
	default:
	}
}

func (r *connReader) stopAndJoin() {
	r.mu.Lock()
	r.stopped = true
	r.queue = nil
	r.signalLocked()
	r.mu.Unlock()
	_ = r.conn.Close()
	<-r.done
}

func (r *connReader) consumeOverflow() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	ov := r.overflowed
	r.overflowed = false
	return ov
}

func (r *connReader) readNext(ctx context.Context, timerC <-chan time.Time) (serverEvent, error, bool) {
	for {
		r.mu.Lock()
		if len(r.queue) > 0 {
			ev := r.queue[0]
			r.queue = r.queue[1:]
			r.mu.Unlock()
			return ev, nil, false
		}
		if r.err != nil {
			err := r.err
			r.mu.Unlock()
			return serverEvent{}, err, false
		}
		if r.stopped {
			r.mu.Unlock()
			return serverEvent{}, errors.New("connection is not open"), false
		}
		r.mu.Unlock()

		select {
		case <-r.notify:
		case <-ctx.Done():
			return serverEvent{}, ctx.Err(), false
		case <-timerC:
			return serverEvent{}, nil, true
		}
	}
}

// Adapter implements voiceproto.Provider against the OpenAI Realtime GA
// WebSocket API in manual turn-based mode.
type Adapter struct {
	cfg    Config
	dialer *websocket.Dialer

	// turnMu serializes WebSocket lifecycle and turn-based wire exchanges so
	// concurrent callers never interleave reads/writes on the primary connection.
	turnMu            sync.Mutex
	conn              *websocket.Conn
	reader            *connReader
	closed            bool
	pendingToolCallID string
	priorResponseIDs  map[string]bool
	priorItemIDs      map[string]bool
	lastOpDeadline    time.Duration
	lastOpFromCtx     bool

	// synthCtx is cancelled on Close() so any in-flight isolated synthesis
	// connections terminate promptly.
	synthCtx    context.Context
	synthCancel context.CancelFunc

	// cacheMu guards audioCache, missingAudio, seenReceiptRefs, and metrics
	// independently so TryTakeLocalSpeech and Metrics reads do not block on I/O.
	cacheMu              sync.Mutex
	audioCache           map[string][]byte
	audioTranscripts     map[string]string
	audioCacheOrder      []string
	audioCacheBytes      int
	missingAudio         map[string]error
	missingAudioOrder    []string
	seenReceiptRefs      map[string]bool
	seenReceiptRefsOrder []string
	metrics              Metrics

	// synthSem bounds concurrent isolated synthesis connections.
	synthSem chan struct{}

	// memMu guards pending personal memory snapshot updates independently of
	// turnMu so RefreshMemoryContext never blocks behind an in-flight provider
	// turn and enforces monotonic version + paused-precedence ordering.
	memMu         sync.Mutex
	memorySnap    memory.Snapshot
	memoryEnabled bool
	memoryDirty   bool
}

// NewAdapter validates cfg and constructs an OpenAI Realtime GA turn-based adapter.
// No network connection is opened until Connect or the first provider call.
func NewAdapter(cfg Config) (*Adapter, error) {
	norm, err := cfg.normalized()
	if err != nil {
		return nil, err
	}
	dialer := &websocket.Dialer{
		HandshakeTimeout: norm.TurnTimeout,
	}
	if norm.RequireTLS {
		transport := ssrfclient.NewTransport(ssrfclient.Config{
			Dialer: &net.Dialer{
				Timeout:   norm.TurnTimeout,
				KeepAlive: 30 * time.Second,
			},
		})
		dialer.Proxy = nil
		dialer.NetDialContext = transport.DialContext
	}
	synthCtx, synthCancel := context.WithCancel(context.Background())
	return &Adapter{
		cfg:              norm,
		dialer:           dialer,
		priorResponseIDs: make(map[string]bool),
		priorItemIDs:     make(map[string]bool),
		synthCtx:         synthCtx,
		synthCancel:      synthCancel,
		audioCache:       make(map[string][]byte),
		audioTranscripts: make(map[string]string),
		missingAudio:     make(map[string]error),
		seenReceiptRefs:  make(map[string]bool),
		synthSem:         make(chan struct{}, norm.MaxConcurrentSyntheses),
		memorySnap:       norm.Memory.Clone(),
		memoryEnabled:    norm.MemoryEnabled,
	}, nil
}

// ProviderFamily implements voiceproto.ProviderFamilyReporter.
func (*Adapter) ProviderFamily() string { return "openai" }

// HasVerifiedSpeechInput implements voiceproto.VerifiedSpeechInputReporter.
// OpenAI Realtime enables input audio transcription, so spoken follow-ups
// can carry independent verified input evidence.
func (*Adapter) HasVerifiedSpeechInput() bool { return true }

// Metrics returns a point-in-time snapshot of adapter counters.
func (a *Adapter) Metrics() Metrics {
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	return a.metrics
}

// Connect resolves server-side credentials, dials the OpenAI Realtime GA
// WebSocket endpoint using Bearer auth (never the legacy beta header), and
// completes the session.created -> session.update -> session.updated handshake.
func (a *Adapter) Connect(ctx context.Context) error {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	return a.ensureConnectedLocked(ctx)
}

// Close closes any active primary WebSocket connection, zeroes cached audio,
// cancels any in-flight isolated syntheses, and marks the adapter closed.
func (a *Adapter) Close() error {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	a.closed = true
	a.pendingToolCallID = ""
	clear(a.priorResponseIDs)
	clear(a.priorItemIDs)
	a.synthCancel()
	a.clearCaches()
	if a.conn == nil {
		return nil
	}
	if a.reader != nil {
		a.reader.stopAndJoin()
		a.reader = nil
		a.conn = nil
		return nil
	}
	err := a.conn.Close()
	a.conn = nil
	return err
}

// PlanUtterance sends a committed user utterance turn to OpenAI Realtime GA
// with manual turn boundaries (input_audio_buffer.append -> commit ->
// response.create with output_modalities: ["text"]), assembles complete
// arguments until terminal response.done (status == "completed"), and proposes
// either a validated send_agent_message tool call or a grounded clarification.
func (a *Adapter) PlanUtterance(ctx context.Context, req voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	hasAudio := len(req.AudioPCM16) > 0
	hasTranscript := strings.TrimSpace(req.Transcript) != ""
	if !hasAudio && !hasTranscript {
		return voiceproto.ProviderPlan{}, fmt.Errorf("%w: utterance audio or transcript is required", voiceproto.ErrInvalidProviderResponse)
	}

	// Validate and convert audio before acquiring connection or sending frames.
	var pcm24k []byte
	if hasAudio {
		format := req.AudioFormat
		if format == (voiceproto.AudioFormat{}) {
			format = a.cfg.AudioFormat
		}
		var err error
		pcm24k, err = ToOpenAIPCM24k(req.AudioPCM16, format)
		if err != nil {
			return voiceproto.ProviderPlan{}, err
		}
	}

	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	a.lastOpDeadline, a.lastOpFromCtx = 0, false

	// If a previous tool call never ran RespondToReceipt, reset the connection
	// so stale tool state cannot corrupt the new turn.
	if a.pendingToolCallID != "" {
		a.resetConnLocked()
	}

	// Between-turn reader overflow: fail closed (mark turn Unavailable) and
	// reset the connection before starting the new turn.
	priorOverflow := false
	if a.reader != nil && a.reader.consumeOverflow() {
		priorOverflow = true
		a.resetConnLocked()
	}

	if err := a.ensureConnectedLocked(ctx); err != nil {
		return voiceproto.ProviderPlan{}, a.tagPlanPhase(ctx, voiceproto.PlanPhaseSetup, err)
	}

	var commitAt time.Time
	if hasAudio {
		if err := a.sendAudioUtteranceLocked(ctx, pcm24k); err != nil {
			return voiceproto.ProviderPlan{}, a.tagPlanPhase(ctx, voiceproto.PlanPhaseAudioWrite, fmt.Errorf("openai realtime: send audio utterance: %w", err))
		}
		commitAt = time.Now()
	} else {
		userText := req.Transcript
		if view := sanitizeActiveView(req.ActiveView); view != "" {
			userText = fmt.Sprintf("[active_view=%s] %s", view, req.Transcript)
		}
		itemEv := conversationItemCreateEvent{
			Type: "conversation.item.create",
			Item: conversationItemBody{
				Type: "message",
				Role: "user",
				Content: []conversationContent{
					{Type: "input_text", Text: userText},
				},
			},
		}
		if err := a.writeJSONLocked(ctx, itemEv); err != nil {
			return voiceproto.ProviderPlan{}, a.tagPlanPhase(ctx, voiceproto.PlanPhaseTextWrite, fmt.Errorf("openai realtime: send text item: %w", err))
		}
		if err := a.writeJSONLocked(ctx, buildPlanningResponseCreate(a.cfg)); err != nil {
			return voiceproto.ProviderPlan{}, a.tagPlanPhase(ctx, voiceproto.PlanPhaseTextWrite, fmt.Errorf("openai realtime: send planning response.create: %w", err))
		}
	}

	type assembledCall struct {
		itemID    string
		callID    string
		name      string
		argsBuf   strings.Builder
		finalArgs string
		hasFinal  bool
	}

	var (
		activeResponseID string
		textBuf          strings.Builder
		textDone         string
		sawPremature     bool
		callsByKey       = make(map[string]*assembledCall)
		callOrder        []string
		donePayload      *serverResponsePayload
		diag             = &voiceproto.EnvelopeDiagnostics{}
		evKey            = voiceproto.EvidenceTurnKey{UtteranceID: req.UtteranceID}
		evBucket         = voiceproto.NewEvidenceBucket(evKey, "openai_input_transcription")
		currentItemID    string
	)
	evBucket.RequireItemBinding()
	if priorOverflow {
		evBucket.MarkUnavailable()
	}
	defer func() {
		if currentItemID != "" {
			a.priorItemIDs[currentItemID] = true
		}
	}()

	getOrCreateCall := func(itemID, callID string) *assembledCall {
		key := itemID
		if key == "" {
			key = callID
		}
		if key == "" {
			key = fmt.Sprintf("_anon_%d", len(callOrder))
		}
		if fc, ok := callsByKey[key]; ok {
			if fc.itemID == "" && itemID != "" {
				fc.itemID = itemID
			}
			if fc.callID == "" && callID != "" {
				fc.callID = callID
			}
			return fc
		}
		fc := &assembledCall{itemID: itemID, callID: callID}
		callsByKey[key] = fc
		callOrder = append(callOrder, key)
		return fc
	}

	for envelopes := 0; ; envelopes++ {
		ev, err := a.readEventLocked(ctx)
		if err != nil {
			if ctx.Err() != nil {
				evBucket.Cancel()
			}
			phase := voiceproto.PlanPhaseFirstRead
			if envelopes > 0 {
				phase = voiceproto.PlanPhaseLaterRead
			}
			tagged := a.tagPlanPhase(ctx, phase, fmt.Errorf("openai realtime: read plan response: %w", err))
			if pe, ok := tagged.(*voiceproto.PlanPhaseError); ok {
				pe.Envelope = diag
			}
			return voiceproto.ProviderPlan{}, tagged
		}

		recordOpenAIEnvelope(diag, ev, commitAt)

		// Ignore late/duplicate events from any prior completed response.
		evRespID := eventResponseID(ev)
		if evRespID != "" && a.priorResponseIDs[evRespID] {
			continue
		}
		if ev.Type == "response.created" && evRespID != "" {
			if activeResponseID == "" {
				activeResponseID = evRespID
			}
			continue
		}
		if activeResponseID != "" && evRespID != "" && evRespID != activeResponseID {
			// Stale or unrelated response event: ignore without merging.
			continue
		}
		if activeResponseID == "" && evRespID != "" && strings.HasPrefix(ev.Type, "response.") {
			activeResponseID = evRespID
		}

		switch ev.Type {
		case "input_audio_buffer.committed":
			if ev.ItemID != "" && !a.priorItemIDs[ev.ItemID] {
				currentItemID = ev.ItemID
				evBucket.SetCommittedItemID(ev.ItemID)
			}

		case "conversation.item.input_audio_transcription.delta":
			_ = evBucket.AddInput(evKey, ev.ItemID, ev.Delta, false, time.Now())

		case "conversation.item.input_audio_transcription.completed":
			_ = evBucket.AddInput(evKey, ev.ItemID, ev.Transcript, true, time.Now())

		case "conversation.item.input_audio_transcription.failed":
			if ev.ItemID == "" || !a.priorItemIDs[ev.ItemID] {
				evBucket.MarkUnavailable()
			}

		case "error":
			a.resetConnLocked()
			tagged := a.tagPlanPhase(ctx, voiceproto.PlanPhaseLaterRead, fmt.Errorf("%w: upstream error event during planning", voiceproto.ErrProviderUnavailable))
			if pe, ok := tagged.(*voiceproto.PlanPhaseError); ok {
				pe.Envelope = diag
			}
			return voiceproto.ProviderPlan{}, tagged

		case "response.output_audio.delta", "response.output_audio.done",
			"response.output_audio_transcript.delta", "response.output_audio_transcript.done":
			// Quiet planning defense-in-depth (P56): discard any premature
			// audio or audio-transcript deltas emitted during planning.
			if !sawPremature {
				sawPremature = true
				a.cacheMu.Lock()
				a.metrics.SuppressedPreambles++
				a.cacheMu.Unlock()
			}

		case "response.output_text.delta":
			if ev.Delta != "" {
				if textBuf.Len()+len(ev.Delta) > a.cfg.MaxTextBytes {
					a.resetConnLocked()
					return voiceproto.ProviderPlan{}, fmt.Errorf("%w: planning text exceeded max byte limit", voiceproto.ErrInvalidProviderResponse)
				}
				textBuf.WriteString(ev.Delta)
			}

		case "response.output_text.done":
			if len(ev.Text) > a.cfg.MaxTextBytes {
				a.resetConnLocked()
				return voiceproto.ProviderPlan{}, fmt.Errorf("%w: planning text exceeded max byte limit", voiceproto.ErrInvalidProviderResponse)
			}
			if ev.Text != "" {
				textDone = ev.Text
			}

		case "response.output_item.added":
			if ev.Item != nil && ev.Item.Type == "function_call" {
				fc := getOrCreateCall(ev.Item.ID, ev.Item.CallID)
				if ev.Item.Name != "" {
					fc.name = ev.Item.Name
				}
				if ev.Item.Arguments != "" {
					if fc.argsBuf.Len()+len(ev.Item.Arguments) > a.cfg.MaxTextBytes {
						a.resetConnLocked()
						return voiceproto.ProviderPlan{}, fmt.Errorf("%w: function call arguments exceeded max byte limit", voiceproto.ErrInvalidProviderResponse)
					}
					fc.argsBuf.WriteString(ev.Item.Arguments)
				}
			}

		case "response.function_call_arguments.delta":
			fc := getOrCreateCall(ev.ItemID, ev.CallID)
			if ev.Name != "" {
				fc.name = ev.Name
			}
			if ev.Delta != "" {
				if fc.argsBuf.Len()+len(ev.Delta) > a.cfg.MaxTextBytes {
					a.resetConnLocked()
					return voiceproto.ProviderPlan{}, fmt.Errorf("%w: function call arguments exceeded max byte limit", voiceproto.ErrInvalidProviderResponse)
				}
				fc.argsBuf.WriteString(ev.Delta)
			}

		case "response.function_call_arguments.done":
			fc := getOrCreateCall(ev.ItemID, ev.CallID)
			if ev.Name != "" {
				fc.name = ev.Name
			}
			if len(ev.Arguments) > a.cfg.MaxTextBytes {
				a.resetConnLocked()
				return voiceproto.ProviderPlan{}, fmt.Errorf("%w: function call arguments exceeded max byte limit", voiceproto.ErrInvalidProviderResponse)
			}
			fc.finalArgs = ev.Arguments
			fc.hasFinal = true

		case "response.output_item.done":
			if ev.Item != nil && ev.Item.Type == "function_call" {
				fc := getOrCreateCall(ev.Item.ID, ev.Item.CallID)
				if ev.Item.Name != "" {
					fc.name = ev.Item.Name
				}
				if ev.Item.CallID != "" {
					fc.callID = ev.Item.CallID
				}
				if ev.Item.Arguments != "" && !fc.hasFinal {
					fc.finalArgs = ev.Item.Arguments
					fc.hasFinal = true
				}
			}

		case "response.done":
			if activeResponseID != "" {
				a.priorResponseIDs[activeResponseID] = true
			}
			if ev.Response != nil && ev.Response.ID != "" {
				a.priorResponseIDs[ev.Response.ID] = true
			}
			donePayload = ev.Response
		}

		if donePayload != nil {
			break
		}
	}

	if donePayload == nil || donePayload.Status != "completed" {
		a.resetConnLocked()
		return voiceproto.ProviderPlan{}, a.tagPlanPhase(ctx, voiceproto.PlanPhaseLaterRead, fmt.Errorf("%w: planning response did not complete cleanly", voiceproto.ErrInvalidProviderResponse))
	}

	// Cross-check assembled function calls against response.done output items.
	for _, item := range donePayload.Output {
		if item.Type != "function_call" {
			continue
		}
		fc := getOrCreateCall(item.ID, item.CallID)
		if fc.callID != "" && item.CallID != "" && fc.callID != item.CallID {
			a.resetConnLocked()
			return voiceproto.ProviderPlan{}, fmt.Errorf("%w: conflicting call_id in response.done output", voiceproto.ErrInvalidProviderResponse)
		}
		if fc.name != "" && item.Name != "" && fc.name != item.Name {
			a.resetConnLocked()
			return voiceproto.ProviderPlan{}, fmt.Errorf("%w: conflicting tool name in response.done output", voiceproto.ErrInvalidProviderResponse)
		}
		if fc.callID == "" {
			fc.callID = item.CallID
		}
		if fc.name == "" {
			fc.name = item.Name
		}
		if item.Arguments != "" {
			if fc.hasFinal && fc.finalArgs != item.Arguments {
				a.resetConnLocked()
				return voiceproto.ProviderPlan{}, fmt.Errorf("%w: conflicting tool arguments in response.done output", voiceproto.ErrInvalidProviderResponse)
			}
			fc.finalArgs = item.Arguments
			fc.hasFinal = true
		}
	}

	// Strict fail-closed tool call validation.
	if len(callOrder) > 1 {
		a.resetConnLocked()
		return voiceproto.ProviderPlan{}, fmt.Errorf("%w: multiple tool calls in single planning turn", voiceproto.ErrInvalidProviderResponse)
	}

	if len(callOrder) == 1 {
		fc := callsByKey[callOrder[0]]
		kinds := effectiveRecallKinds(a.cfg)
		allowPropose := a.cfg.MemoryEnabled
		allowList := a.cfg.MemoryEnabled
		if a.cfg.Catalog != nil {
			allowPropose = a.cfg.Catalog.AllowsMemoryPropose()
			allowList = a.cfg.Catalog.AllowsMemoryList()
		}
		if fc.name == recall.ToolName {
			if len(kinds) == 0 {
				a.resetConnLocked()
				return voiceproto.ProviderPlan{}, &voiceproto.ReadDisabledError{}
			}
			rc, err := a.readCallFromPlan(fc.callID, fc.finalArgs, fc.hasFinal, fc.argsBuf.String(), req.RequestID)
			if err != nil {
				a.resetConnLocked()
				return voiceproto.ProviderPlan{}, err
			}
			// Quiet read: any text emitted beside the call is discarded.
			a.pendingToolCallID = rc.ProviderToolCallID
			a.cacheMu.Lock()
			a.metrics.ToolCallsReceived++
			a.cacheMu.Unlock()
			// Seal the provider's input transcription so the session can
			// corroborate the read against what the user actually said.
			if hasAudio && a.cfg.EvidenceWaitTimeout > 0 && !evBucket.HasFinal() && !evBucket.IsUnavailable() {
				if err := a.drainInputEvidenceLocked(ctx, evKey, evBucket, time.Now()); err != nil {
					return voiceproto.ProviderPlan{}, err
				}
			}
			sealedEv := evBucket.Seal(time.Now())
			return voiceproto.ProviderPlan{
				ReadCall: rc,
				Evidence: sealedEv.ToInputEvidence(),
			}, nil
		}
		if fc.name == catalog.RequestHelpToolName && a.cfg.Catalog != nil {
			callID := strings.TrimSpace(fc.callID)
			if callID == "" {
				a.resetConnLocked()
				return voiceproto.ProviderPlan{}, fmt.Errorf("%w: request_help missing call_id", voiceproto.ErrInvalidProviderResponse)
			}
			rawArgs := fc.finalArgs
			if !fc.hasFinal {
				rawArgs = fc.argsBuf.String()
			}
			var parsedArgs struct {
				Mode string `json:"mode"`
			}
			if err := json.Unmarshal([]byte(rawArgs), &parsedArgs); err != nil {
				a.resetConnLocked()
				return voiceproto.ProviderPlan{}, fmt.Errorf("%w: malformed request_help arguments json", voiceproto.ErrInvalidProviderResponse)
			}
			var negative bool
			switch strings.ToLower(strings.TrimSpace(parsedArgs.Mode)) {
			case "capabilities":
				negative = false
			case "limits":
				negative = true
			default:
				a.resetConnLocked()
				return voiceproto.ProviderPlan{}, fmt.Errorf("%w: invalid request_help mode %q", voiceproto.ErrInvalidProviderResponse, parsedArgs.Mode)
			}
			if !sawPremature && (textBuf.Len() > 0 || textDone != "") {
				a.cacheMu.Lock()
				a.metrics.SuppressedPreambles++
				a.cacheMu.Unlock()
			}
			a.cacheMu.Lock()
			a.metrics.ToolCallsReceived++
			a.cacheMu.Unlock()
			// Hub owns the prepared help answer (no function_call_output sent
			// on this upstream WebSocket); reset cleanly for the next turn.
			a.resetConnLocked()
			return voiceproto.ProviderPlan{
				RequestHelpCall: &voiceproto.RequestHelpCall{
					ProviderToolCallID: callID,
					RequestID:          req.RequestID,
					Negative:           negative,
				},
			}, nil
		}
		if fc.name == voiceproto.PendingReplyToolName && a.cfg.SpokenPlayTool {
			callID := strings.TrimSpace(fc.callID)
			if callID == "" {
				a.resetConnLocked()
				return voiceproto.ProviderPlan{}, fmt.Errorf("%w: play_pending_reply missing call_id", voiceproto.ErrInvalidProviderResponse)
			}
			rawArgs := fc.finalArgs
			if !fc.hasFinal {
				rawArgs = fc.argsBuf.String()
			}
			var args map[string]any
			if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
				a.resetConnLocked()
				return voiceproto.ProviderPlan{}, fmt.Errorf("%w: malformed play_pending_reply arguments json", voiceproto.ErrInvalidProviderResponse)
			}
			intent, perr := voiceproto.ParsePendingReplyArgs(args)
			if perr != nil {
				a.resetConnLocked()
				return voiceproto.ProviderPlan{}, fmt.Errorf("%w: %v", voiceproto.ErrInvalidProviderResponse, perr)
			}
			a.cacheMu.Lock()
			a.metrics.ToolCallsReceived++
			a.cacheMu.Unlock()
			// Seal the provider's input transcription so the session can
			// corroborate the call against what the user actually said.
			if a.cfg.EvidenceWaitTimeout > 0 && !evBucket.HasFinal() && !evBucket.IsUnavailable() {
				if err := a.drainInputEvidenceLocked(ctx, evKey, evBucket, time.Now()); err != nil {
					return voiceproto.ProviderPlan{}, err
				}
			}
			sealedEv := evBucket.Seal(time.Now())
			// Hub owns the spoken answer and playback; no function_call_output
			// is sent on this upstream WebSocket.
			a.resetConnLocked()
			return voiceproto.ProviderPlan{
				PendingReplyCall: &voiceproto.PendingReplyCall{
					ProviderToolCallID: callID,
					RequestID:          req.RequestID,
					Intent:             intent,
				},
				Evidence: sealedEv.ToInputEvidence(),
			}, nil
		}
		if fc.name == proposeMemoryToolName && allowPropose {
			callID := strings.TrimSpace(fc.callID)
			if callID == "" {
				a.resetConnLocked()
				return voiceproto.ProviderPlan{}, fmt.Errorf("%w: propose_memory missing call_id", voiceproto.ErrInvalidProviderResponse)
			}
			rawArgs := fc.finalArgs
			if !fc.hasFinal {
				rawArgs = fc.argsBuf.String()
			}
			var parsedArgs struct {
				Kind        string `json:"kind"`
				Key         string `json:"key"`
				Value       string `json:"value"`
				DisplayText string `json:"display_text"`
				ScopeHint   string `json:"scope_hint"`
			}
			if err := json.Unmarshal([]byte(rawArgs), &parsedArgs); err != nil {
				a.resetConnLocked()
				return voiceproto.ProviderPlan{}, fmt.Errorf("%w: malformed propose_memory arguments json", voiceproto.ErrInvalidProviderResponse)
			}
			if !sawPremature && (textBuf.Len() > 0 || textDone != "") {
				a.cacheMu.Lock()
				a.metrics.SuppressedPreambles++
				a.cacheMu.Unlock()
			}
			a.cacheMu.Lock()
			a.metrics.ToolCallsReceived++
			a.cacheMu.Unlock()
			// Confirmation is asynchronous via the browser card (no immediate
			// function_call_output on this upstream WebSocket), so reset cleanly.
			a.resetConnLocked()
			return voiceproto.ProviderPlan{
				ProposeMemoryCall: &memory.ProposeMemoryCall{
					ProviderToolCallID: callID,
					RequestID:          req.RequestID,
					Kind:               strings.TrimSpace(parsedArgs.Kind),
					Key:                strings.TrimSpace(parsedArgs.Key),
					Value:              strings.TrimSpace(parsedArgs.Value),
					DisplayText:        strings.TrimSpace(parsedArgs.DisplayText),
					ScopeHint:          strings.TrimSpace(parsedArgs.ScopeHint),
				},
			}, nil
		}
		if fc.name == listMemoryToolName && allowList {
			callID := strings.TrimSpace(fc.callID)
			if callID == "" {
				a.resetConnLocked()
				return voiceproto.ProviderPlan{}, fmt.Errorf("%w: list_memory missing call_id", voiceproto.ErrInvalidProviderResponse)
			}
			if !sawPremature && (textBuf.Len() > 0 || textDone != "") {
				a.cacheMu.Lock()
				a.metrics.SuppressedPreambles++
				a.cacheMu.Unlock()
			}
			a.cacheMu.Lock()
			a.metrics.ToolCallsReceived++
			a.cacheMu.Unlock()
			// Deterministic Hub-authored read does not send function_call_output
			// on this upstream WebSocket; reset cleanly for the next turn.
			a.resetConnLocked()
			return voiceproto.ProviderPlan{
				ListMemoryCall: &memory.ListMemoryCall{
					ProviderToolCallID: callID,
					RequestID:          req.RequestID,
				},
			}, nil
		}
		if fc.name != sendAgentMessageToolName {
			a.resetConnLocked()
			return voiceproto.ProviderPlan{}, fmt.Errorf("%w: unsupported tool name", voiceproto.ErrInvalidProviderResponse)
		}
		callID := strings.TrimSpace(fc.callID)
		if callID == "" {
			a.resetConnLocked()
			return voiceproto.ProviderPlan{}, fmt.Errorf("%w: tool call missing call_id", voiceproto.ErrInvalidProviderResponse)
		}
		rawArgs := fc.finalArgs
		if !fc.hasFinal {
			rawArgs = fc.argsBuf.String()
		}
		var parsedArgs struct {
			TargetHint  string `json:"target_hint"`
			ProjectHint string `json:"project_hint"`
			Body        string `json:"body"`
		}
		if err := json.Unmarshal([]byte(rawArgs), &parsedArgs); err != nil {
			a.resetConnLocked()
			return voiceproto.ProviderPlan{}, fmt.Errorf("%w: malformed tool arguments json", voiceproto.ErrInvalidProviderResponse)
		}
		targetHint := strings.TrimSpace(parsedArgs.TargetHint)
		projectHint := strings.TrimSpace(parsedArgs.ProjectHint)
		body := strings.TrimSpace(parsedArgs.Body)
		if targetHint == "" || body == "" {
			a.resetConnLocked()
			return voiceproto.ProviderPlan{}, fmt.Errorf("%w: tool call missing required target_hint or body", voiceproto.ErrInvalidProviderResponse)
		}

		// Quiet planning: if text was also emitted alongside the tool call,
		// count it as a suppressed preamble and discard it.
		if !sawPremature && (textBuf.Len() > 0 || textDone != "") {
			a.cacheMu.Lock()
			a.metrics.SuppressedPreambles++
			a.cacheMu.Unlock()
		}

		a.pendingToolCallID = callID
		a.cacheMu.Lock()
		a.metrics.ToolCallsReceived++
		a.cacheMu.Unlock()

		call := &voiceproto.ProviderToolCall{
			ProviderToolCallID: callID,
			RequestID:          req.RequestID,
			TargetHint:         targetHint,
			ProjectHint:        projectHint,
			Body:               body,
		}

		if a.cfg.WaitingCueEnabled {
			cuePCM := voiceproto.GenerateWaitingCuePCM(a.cfg.AudioFormat)
			a.cacheMu.Lock()
			a.metrics.WaitingCuesEmitted++
			a.cacheMu.Unlock()
			if a.cfg.OnWaitingCue != nil {
				a.cfg.OnWaitingCue(ctx, call.RequestID, cuePCM)
			}
		}

		// Drain for conversation.item.input_audio_transcription.completed if
		// configured and not yet received (design §2.2).
		responseDoneAt := time.Now()
		if a.cfg.EvidenceWaitTimeout > 0 && !evBucket.HasFinal() && !evBucket.IsUnavailable() {
			if err := a.drainInputEvidenceLocked(ctx, evKey, evBucket, responseDoneAt); err != nil {
				return voiceproto.ProviderPlan{}, err
			}
		}
		sealedEv := evBucket.Seal(time.Now())

		return voiceproto.ProviderPlan{
			ToolCall: call,
			Evidence: sealedEv.ToInputEvidence(),
		}, nil
	}

	// No-tool direct outcome path: gate through shared provider-neutral
	// ValidateDirectAnswer (direct answers, Hub-rendered canonical
	// clarifications, and truthful limitations).
	if hasAudio && a.cfg.EvidenceWaitTimeout > 0 && !evBucket.HasFinal() && !evBucket.IsUnavailable() {
		if err := a.drainInputEvidenceLocked(ctx, evKey, evBucket, time.Now()); err != nil {
			return voiceproto.ProviderPlan{}, err
		}
	}
	sealedNoToolEv := evBucket.Seal(time.Now())
	var noToolEvidence *voiceproto.InputEvidence
	if hasAudio {
		noToolEvidence = sealedNoToolEv.ToInputEvidence()
	}

	replyText := strings.TrimSpace(textBuf.String())
	if replyText == "" {
		replyText = strings.TrimSpace(textDone)
	}
	if outcome, ok := voiceproto.ValidateDirectAnswer(replyText, voiceproto.DirectAnswerCheckContext{
		Transcript: req.Transcript,
		Directory:  a.cfg.Directory,
		Catalog:    a.cfg.Catalog,
	}); ok {
		outCopy := outcome
		if outCopy.Kind == voiceproto.DirectOutcomeClarification && len(outCopy.Candidates) < 2 {
			// Standalone routing questions (no named candidates) preserve the
			// validated question text so Session's resolveDirectOutcome
			// re-validates and Hub-renders CanonicalClarificationText(nil).
			outCopy.Text = replyText
		}
		return voiceproto.ProviderPlan{
			DirectReply: outCopy.Text,
			Direct:      &outCopy,
			Evidence:    noToolEvidence,
		}, nil
	}

	// Deterministic fallback ONLY for verified text turns that explicitly
	// target an ambiguous authorized agent (never on audio-only turns or withdrawals).
	if !hasAudio && hasTranscript {
		if fallback := voiceproto.AmbiguousTranscriptFallback(req.Transcript, a.cfg.Directory); fallback != "" {
			out, _ := voiceproto.ValidateDirectAnswer(fallback, voiceproto.DirectAnswerCheckContext{
				Transcript: req.Transcript,
				Directory:  a.cfg.Directory,
			})
			if out.Kind != voiceproto.DirectOutcomeClarification {
				out = voiceproto.DirectOutcome{
					Kind: voiceproto.DirectOutcomeClarification,
					Text: fallback,
				}
			}
			return voiceproto.ProviderPlan{
				DirectReply: out.Text,
				Direct:      &out,
			}, nil
		}
	}

	if replyText != "" && !sawPremature {
		a.cacheMu.Lock()
		a.metrics.SuppressedPreambles++
		a.cacheMu.Unlock()
	}
	return voiceproto.ProviderPlan{Evidence: noToolEvidence}, nil
}

// RespondToReceipt delivers the Hub's authoritative ToolResultMessage back to
// OpenAI Realtime GA as a function_call_output item bound to providerToolCallID,
// triggers a tool-free audio response.create, collects audio and transcript
// until response.done, and enforces the shared receipt invariant.
func (a *Adapter) RespondToReceipt(ctx context.Context, providerToolCallID string, receipt voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error) {
	callID := strings.TrimSpace(providerToolCallID)
	if callID == "" {
		return voiceproto.SpokenResponse{}, fmt.Errorf("%w: provider_tool_call_id is required", voiceproto.ErrInvalidProviderResponse)
	}
	if err := receipt.Validate(); err != nil {
		return voiceproto.SpokenResponse{}, fmt.Errorf("%w: invalid tool receipt: %v", voiceproto.ErrInvalidProviderResponse, err)
	}

	a.turnMu.Lock()
	defer a.turnMu.Unlock()

	if a.closed {
		return voiceproto.SpokenResponse{}, fmt.Errorf("%w: adapter is closed", voiceproto.ErrProviderUnavailable)
	}
	if a.pendingToolCallID == "" || callID != a.pendingToolCallID {
		a.resetConnLocked()
		return voiceproto.SpokenResponse{}, fmt.Errorf("%w: stale or mismatched provider_tool_call_id", voiceproto.ErrInvalidProviderResponse)
	}
	if a.conn == nil {
		a.pendingToolCallID = ""
		return voiceproto.SpokenResponse{}, fmt.Errorf("%w: primary connection lost before receipt response", voiceproto.ErrProviderUnavailable)
	}

	// Clear pendingToolCallID immediately so this call_id can never be replayed.
	a.pendingToolCallID = ""

	outputJSON, err := json.Marshal(buildToolResponseMap(receipt))
	if err != nil {
		a.resetConnLocked()
		return voiceproto.SpokenResponse{}, fmt.Errorf("openai realtime: marshal tool receipt: %w", err)
	}

	itemEv := conversationItemCreateEvent{
		Type: "conversation.item.create",
		Item: conversationItemBody{
			Type:   "function_call_output",
			CallID: callID,
			Output: string(outputJSON),
		},
	}
	if err := a.writeJSONLocked(ctx, itemEv); err != nil {
		return voiceproto.SpokenResponse{}, fmt.Errorf("openai realtime: send function_call_output: %w", err)
	}
	if err := a.writeJSONLocked(ctx, buildReceiptResponseCreate()); err != nil {
		return voiceproto.SpokenResponse{}, fmt.Errorf("openai realtime: send receipt response.create: %w", err)
	}

	var (
		activeResponseID string
		audioBuf         bytes.Buffer
		transcriptBuf    strings.Builder
		transcriptDone   string
		donePayload      *serverResponsePayload
	)

	for {
		ev, err := a.readEventLocked(ctx)
		if err != nil {
			return voiceproto.SpokenResponse{}, fmt.Errorf("openai realtime: read receipt response: %w", err)
		}

		evRespID := eventResponseID(ev)
		if evRespID != "" && a.priorResponseIDs[evRespID] {
			continue
		}
		if ev.Type == "response.created" && evRespID != "" {
			if activeResponseID == "" {
				activeResponseID = evRespID
			}
			continue
		}
		if activeResponseID != "" && evRespID != "" && evRespID != activeResponseID {
			continue
		}
		if activeResponseID == "" && evRespID != "" && strings.HasPrefix(ev.Type, "response.") {
			activeResponseID = evRespID
		}

		switch ev.Type {
		case "error":
			a.resetConnLocked()
			return voiceproto.SpokenResponse{}, fmt.Errorf("%w: upstream error event during receipt response", voiceproto.ErrProviderUnavailable)

		case "response.function_call_arguments.delta", "response.function_call_arguments.done":
			a.resetConnLocked()
			return voiceproto.SpokenResponse{}, fmt.Errorf("%w: during receipt response", voiceproto.ErrUnexpectedToolCall)

		case "response.output_item.added", "response.output_item.done":
			if ev.Item != nil && ev.Item.Type == "function_call" {
				a.resetConnLocked()
				return voiceproto.SpokenResponse{}, fmt.Errorf("%w: during receipt response", voiceproto.ErrUnexpectedToolCall)
			}

		case "response.output_audio.delta":
			if ev.Delta != "" {
				decoded, err := base64.StdEncoding.DecodeString(ev.Delta)
				if err != nil {
					a.resetConnLocked()
					return voiceproto.SpokenResponse{}, fmt.Errorf("%w: invalid base64 audio delta", voiceproto.ErrInvalidProviderResponse)
				}
				if audioBuf.Len()+len(decoded) > a.cfg.MaxTurnAudioBytes {
					a.resetConnLocked()
					return voiceproto.SpokenResponse{}, fmt.Errorf("%w: upstream audio exceeded per-turn byte limit", voiceproto.ErrInvalidProviderResponse)
				}
				_, _ = audioBuf.Write(decoded)
			}

		case "response.output_audio_transcript.delta":
			if ev.Delta != "" {
				if transcriptBuf.Len()+len(ev.Delta) > a.cfg.MaxTextBytes {
					a.resetConnLocked()
					return voiceproto.SpokenResponse{}, fmt.Errorf("%w: receipt transcript exceeded max byte limit", voiceproto.ErrInvalidProviderResponse)
				}
				transcriptBuf.WriteString(ev.Delta)
			}

		case "response.output_audio_transcript.done":
			if len(ev.Transcript) > a.cfg.MaxTextBytes {
				a.resetConnLocked()
				return voiceproto.SpokenResponse{}, fmt.Errorf("%w: receipt transcript exceeded max byte limit", voiceproto.ErrInvalidProviderResponse)
			}
			if ev.Transcript != "" {
				transcriptDone = ev.Transcript
			}

		case "response.done":
			if activeResponseID != "" {
				a.priorResponseIDs[activeResponseID] = true
			}
			if ev.Response != nil && ev.Response.ID != "" {
				a.priorResponseIDs[ev.Response.ID] = true
			}
			donePayload = ev.Response
		}

		if donePayload != nil {
			break
		}
	}

	if donePayload == nil || donePayload.Status != "completed" {
		a.resetConnLocked()
		return voiceproto.SpokenResponse{}, fmt.Errorf("%w: receipt response did not complete cleanly", voiceproto.ErrInvalidProviderResponse)
	}
	for _, item := range donePayload.Output {
		if item.Type == "function_call" {
			a.resetConnLocked()
			return voiceproto.SpokenResponse{}, fmt.Errorf("%w: function_call in receipt response.done output", voiceproto.ErrUnexpectedToolCall)
		}
	}

	rawText := strings.TrimSpace(transcriptBuf.String())
	if rawText == "" {
		rawText = strings.TrimSpace(transcriptDone)
	}

	safeText, invReason := voiceproto.EnforceReceiptInvariantWithDirectory(receipt, rawText, a.cfg.Directory)
	a.recordSeenReceiptRef(receipt.RequestID)

	if invReason != "" {
		clear(audioBuf.Bytes())
		audioBuf.Reset()
		a.cacheMu.Lock()
		a.metrics.InvariantOverrides++
		a.cacheMu.Unlock()
		a.markMissingAudio(receipt.RequestID, &voiceproto.ReceiptInvariantError{Reason: invReason})
		return voiceproto.SpokenResponse{
			Text:                  safeText,
			FrameCount:            1,
			RawProviderTranscript: rawText,
			InvariantOverridden:   true,
		}, nil
	}

	if audioBuf.Len() == 0 {
		a.markMissingAudio(receipt.RequestID, voiceproto.ErrReceiptAudioMissing)
		return voiceproto.SpokenResponse{
			Text:                  safeText,
			FrameCount:            1,
			RawProviderTranscript: rawText,
		}, nil
	}

	rawPCM := audioBuf.Bytes()
	a.putCachedAudioWithTranscript(receipt.RequestID, rawPCM, rawText)

	frameCount := 1
	if bpf := a.cfg.AudioFormat.BytesPerFrame(); bpf > 0 {
		// Compute frame count at target sample rate.
		scaledBytes := len(rawPCM)
		if a.cfg.AudioFormat.SampleRateHz != openaiSampleRateHz {
			scaledBytes = int((int64(len(rawPCM)/2)*int64(a.cfg.AudioFormat.SampleRateHz)+openaiSampleRateHz-1)/openaiSampleRateHz) * 2
		}
		frameCount = (scaledBytes + bpf - 1) / bpf
		if frameCount < 1 {
			frameCount = 1
		}
	}

	return voiceproto.SpokenResponse{
		Text:                  safeText,
		FrameCount:            frameCount,
		RawProviderTranscript: rawText,
	}, nil
}

// DiscardLocalSpeech immediately invalidates and zeroes any unused cached
// receipt or clarification audio (or missing-audio marker) for refID when
// Session skips playback (barge-in, presence away, queued turn, cancel, or
// disconnect), preventing an unused cache hit from ever being replayed.
func (a *Adapter) DiscardLocalSpeech(refID string) {
	if refID == "" {
		return
	}
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	if pcm, ok := a.audioCache[refID]; ok {
		a.audioCacheBytes -= len(pcm)
		clear(pcm)
		delete(a.audioCache, refID)
		delete(a.audioTranscripts, refID)
		a.audioCacheOrder = removeOrderKey(a.audioCacheOrder, refID)
	}
	if _, ok := a.missingAudio[refID]; ok {
		delete(a.missingAudio, refID)
		a.missingAudioOrder = removeOrderKey(a.missingAudioOrder, refID)
	}
	if !a.seenReceiptRefs[refID] {
		a.seenReceiptRefs[refID] = true
		a.seenReceiptRefsOrder = append(a.seenReceiptRefsOrder, refID)
		for len(a.seenReceiptRefsOrder) > defaultMaxSeenReceiptRefs {
			oldest := a.seenReceiptRefsOrder[0]
			a.seenReceiptRefsOrder = a.seenReceiptRefsOrder[1:]
			delete(a.seenReceiptRefs, oldest)
		}
	}
}

// TryTakeLocalSpeech atomically checks and consumes any local-only speech
// outcome (non-verbal cue, cached receipt audio, local missing-audio failure,
// or receipt/non-remote-purpose guard) under cacheMu with zero upstream calls
// and zero budget charge.
//
// Network-capable CanonicalSynthesizer hooks are intentionally NOT invoked
// here; when a missingAudio entry has a CanonicalSynthesizer configured,
// TryTakeLocalSpeech returns handled=false so callers acquire rate-limiter
// budget before invoking SynthesizeSpeech.
//
// Only positively-identified fresh remote work (SynthesisPurposeClarification,
// SynthesisPurposeDelayedReply, SynthesisPurposeOffer) returns handled=false
// on a local cache miss; receipt playback ALWAYS stays local even after
// history eviction.
func (a *Adapter) TryTakeLocalSpeech(ctx context.Context, refID, text string, format voiceproto.AudioFormat) ([][]byte, bool, error) {
	frames, _, handled, err := a.tryTakeLocalSpeechWithTranscript(ctx, refID, text, format)
	return frames, handled, err
}

// TryTakeLocalSpeechWithTranscript is TryTakeLocalSpeech that also returns the
// provider's output transcript stored with cached audio. The transcript is
// empty when the provider reported none for this audio; it is never derived
// from text.
func (a *Adapter) TryTakeLocalSpeechWithTranscript(ctx context.Context, refID, text string, format voiceproto.AudioFormat) ([][]byte, string, bool, error) {
	return a.tryTakeLocalSpeechWithTranscript(ctx, refID, text, format)
}

func (a *Adapter) tryTakeLocalSpeechWithTranscript(ctx context.Context, refID, text string, format voiceproto.AudioFormat) ([][]byte, string, bool, error) {
	if err := format.Validate(); err != nil {
		return nil, "", true, fmt.Errorf("%w: invalid audio format: %v", voiceproto.ErrInvalidConfig, err)
	}

	purpose := voiceproto.SynthesisPurposeFromContext(ctx)

	// 1. Local non-verbal cues: zero network, zero budget.
	if purpose == voiceproto.SynthesisPurposeCue || voiceproto.IsCueRequest(refID, text) {
		return [][]byte{voiceproto.GenerateWaitingCuePCM(format)}, "", true, nil
	}

	a.cacheMu.Lock()
	// 2. Context already cancelled: atomically evict & zero any local entry
	//    and never fall through to remote synthesis.
	if err := ctx.Err(); err != nil {
		if refID != "" {
			if pcm, ok := a.audioCache[refID]; ok {
				a.audioCacheBytes -= len(pcm)
				clear(pcm)
				delete(a.audioCache, refID)
				delete(a.audioTranscripts, refID)
				a.audioCacheOrder = removeOrderKey(a.audioCacheOrder, refID)
			}
			if _, ok := a.missingAudio[refID]; ok {
				delete(a.missingAudio, refID)
				a.missingAudioOrder = removeOrderKey(a.missingAudioOrder, refID)
			}
		}
		a.cacheMu.Unlock()
		return nil, "", true, err
	}

	if refID != "" {
		// 3. Single-use audio cache hit.
		if pcm, ok := a.audioCache[refID]; ok {
			transcript := a.audioTranscripts[refID]
			a.audioCacheBytes -= len(pcm)
			delete(a.audioCache, refID)
			delete(a.audioTranscripts, refID)
			a.audioCacheOrder = removeOrderKey(a.audioCacheOrder, refID)
			a.cacheMu.Unlock()
			frames, err := FrameOpenAIPCM(pcm, format)
			clear(pcm)
			return frames, transcript, true, err
		}

		// 4. Missing-audio marker. Exact recall never falls back to
		//    canonical synthesis.
		if reason, ok := a.missingAudio[refID]; ok {
			if a.cfg.CanonicalSynthesizer != nil && purpose != voiceproto.SynthesisPurposeExactRecall {
				// Keep network-capable CanonicalSynthesizer outside the
				// local-only path so it remains subject to rate-limiter budget.
				a.cacheMu.Unlock()
				return nil, "", false, nil
			}
			delete(a.missingAudio, refID)
			a.missingAudioOrder = removeOrderKey(a.missingAudioOrder, refID)
			a.cacheMu.Unlock()
			if reason == nil {
				reason = voiceproto.ErrSpeechUnavailable
			}
			return nil, "", true, reason
		}

		// 5. Stale/evicted/already-consumed receipt guard.
		if a.seenReceiptRefs[refID] {
			a.cacheMu.Unlock()
			return nil, "", true, voiceproto.ErrSpeechUnavailable
		}
	}
	a.cacheMu.Unlock()

	// 6. Positive identification gate: ONLY explicitly tagged fresh remote work
	//    (delayed replies, text-planned clarifications, offers) may enter remote
	//    synthesis. Receipt playback and untagged calls always stay local even
	//    after history eviction.
	if !purpose.IsFreshRemoteWork() {
		return nil, "", true, voiceproto.ErrSpeechUnavailable
	}

	return nil, "", false, nil
}

// SynthesizeSpeech returns framed PCM16 audio for refID, consuming local
// receipt/cue speech via TryTakeLocalSpeech first, running CanonicalSynthesizer
// under caller rate-limiter budget when configured for a missing-audio marker,
// and using an isolated, short-lived, tool-free WebSocket connection only for
// positively-identified fresh remote work.
func (a *Adapter) SynthesizeSpeech(ctx context.Context, refID string, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, error) {
	frames, _, err := a.synthesizeSpeech(ctx, refID, text, format, frameCount)
	return frames, err
}

// SynthesizeSpeechWithTranscript implements voiceproto.TranscriptSynthesizer.
// It follows the exact same paths as SynthesizeSpeech (zero extra provider
// calls) and additionally returns the provider's output audio transcript for
// isolated remote synthesis. The transcript is empty whenever the provider did
// not report one (local cues, cached audio, canonical fallback, or an isolated
// turn without output_audio_transcript); it is never fabricated from input text.
func (a *Adapter) SynthesizeSpeechWithTranscript(ctx context.Context, refID string, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, string, error) {
	return a.synthesizeSpeech(ctx, refID, text, format, frameCount)
}

// SynthesizeCatchupRecap implements voiceproto.CatchupRecapSynthesizer over an
// isolated, tool-free OpenAI Realtime WebSocket turn using the shared grouped
// catch-up summarizer system instruction and structured JSON prompt.
func (a *Adapter) SynthesizeCatchupRecap(ctx context.Context, req voiceproto.CatchupRecapRequest, format voiceproto.AudioFormat) ([][]byte, string, error) {
	if len(req.Groups) == 0 {
		return nil, "", fmt.Errorf("%w: catch-up recap groups are required", voiceproto.ErrInvalidProviderResponse)
	}
	recapCtx := voiceproto.WithSynthesisPurpose(ctx, voiceproto.SynthesisPurposeCatchupRecap)
	return a.synthesizeIsolated(recapCtx, speech.FormatCatchupRecapPrompt(req), format)
}

func (a *Adapter) synthesizeSpeech(ctx context.Context, refID string, text string, format voiceproto.AudioFormat, _ int) ([][]byte, string, error) {
	frames, transcript, handled, err := a.tryTakeLocalSpeechWithTranscript(ctx, refID, text, format)
	if handled {
		return frames, transcript, err
	}

	// Budgeted CanonicalSynthesizer fallback for missing/overridden receipt audio.
	if reason, ok := a.takeMissingAudio(refID); ok {
		if reason == nil {
			reason = voiceproto.ErrSpeechUnavailable
		}
		if a.cfg.CanonicalSynthesizer != nil && voiceproto.SynthesisPurposeFromContext(ctx) != voiceproto.SynthesisPurposeExactRecall {
			frames, err := a.cfg.CanonicalSynthesizer(ctx, text, format)
			if err != nil {
				return nil, "", fmt.Errorf("%w: canonical synthesizer: %v", reason, err)
			}
			if len(frames) == 0 {
				return nil, "", reason
			}
			return frames, "", nil
		}
		return nil, "", reason
	}

	// Defense-in-depth: never open an isolated synthesis connection unless
	// positively identified as fresh remote work.
	if !voiceproto.SynthesisPurposeFromContext(ctx).IsFreshRemoteWork() {
		return nil, "", voiceproto.ErrSpeechUnavailable
	}

	if strings.TrimSpace(text) == "" {
		return nil, "", fmt.Errorf("%w: synthesis text is required", voiceproto.ErrInvalidProviderResponse)
	}
	return a.synthesizeIsolated(ctx, text, format)
}

func (a *Adapter) synthesizeIsolated(ctx context.Context, text string, format voiceproto.AudioFormat) ([][]byte, string, error) {
	a.turnMu.Lock()
	closed := a.closed
	a.turnMu.Unlock()
	if closed {
		return nil, "", fmt.Errorf("%w: adapter is closed", voiceproto.ErrProviderUnavailable)
	}

	// Link caller ctx with adapter's session-scoped synthCtx so Close() cancels
	// active syntheses cleanly.
	synthCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopCancel := context.AfterFunc(a.synthCtx, cancel)
	defer stopCancel()

	select {
	case a.synthSem <- struct{}{}:
		defer func() { <-a.synthSem }()
	case <-synthCtx.Done():
		return nil, "", synthCtx.Err()
	}

	secret, err := a.cfg.resolveCredential(synthCtx)
	if err != nil {
		return nil, "", err
	}

	headers := http.Header{}
	headers.Set("Authorization", "Bearer "+secret)

	dialCtx, dialCancel := context.WithTimeout(synthCtx, a.cfg.TurnTimeout)
	defer dialCancel()

	conn, resp, err := a.dialer.DialContext(dialCtx, a.cfg.dialURL(), headers)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, "", newSanitizedIOError("openai realtime: dial synthesis endpoint: "+redactSecret(err.Error(), secret), err)
	}
	defer func() { _ = conn.Close() }()
	conn.SetReadLimit(a.cfg.MaxWSReadBytes)

	// Wait for session.created.
	createdEv, err := a.readEventConn(synthCtx, conn)
	if err != nil {
		return nil, "", newSanitizedIOError("openai realtime: read synthesis session.created: "+redactSecret(err.Error(), secret), err)
	}
	if createdEv.Type == "error" || createdEv.Type != "session.created" {
		return nil, "", fmt.Errorf("%w: expected session.created on synthesis connection", voiceproto.ErrInvalidProviderResponse)
	}

	// Configure tool-free audio-only synthesis session.
	sessionUpdate := buildSynthesisSessionUpdate(a.cfg)
	promptText := text
	switch voiceproto.SynthesisPurposeFromContext(ctx) {
	case voiceproto.SynthesisPurposeOffer:
		sessionUpdate = buildOfferSynthesisSessionUpdate(a.cfg)
		promptText = speech.FormatOfferReadAloudPrompt(text)
	case voiceproto.SynthesisPurposeCatchupRecap:
		sessionUpdate = buildRecapSynthesisSessionUpdate(a.cfg)
	}
	if err := a.writeJSONConn(synthCtx, conn, sessionUpdate); err != nil {
		return nil, "", fmt.Errorf("openai realtime: send synthesis session.update: %w", err)
	}
	for {
		ev, err := a.readEventConn(synthCtx, conn)
		if err != nil {
			return nil, "", fmt.Errorf("openai realtime: read synthesis session.updated: %w", err)
		}
		if ev.Type == "error" {
			return nil, "", fmt.Errorf("%w: upstream error during synthesis session setup", voiceproto.ErrProviderUnavailable)
		}
		if ev.Type == "session.updated" {
			if err := validateSessionUpdated(ev); err != nil {
				return nil, "", err
			}
			break
		}
	}

	// Send input_text item + tool-free audio response.create.
	itemEv := conversationItemCreateEvent{
		Type: "conversation.item.create",
		Item: conversationItemBody{
			Type: "message",
			Role: "user",
			Content: []conversationContent{
				{Type: "input_text", Text: promptText},
			},
		},
	}
	if err := a.writeJSONConn(synthCtx, conn, itemEv); err != nil {
		return nil, "", fmt.Errorf("openai realtime: send synthesis text item: %w", err)
	}
	if err := a.writeJSONConn(synthCtx, conn, buildReceiptResponseCreate()); err != nil {
		return nil, "", fmt.Errorf("openai realtime: send synthesis response.create: %w", err)
	}

	var (
		audioBuf       bytes.Buffer
		transcriptBuf  strings.Builder
		transcriptDone string
		donePayload    *serverResponsePayload
	)
	for {
		ev, err := a.readEventConn(synthCtx, conn)
		if err != nil {
			return nil, "", fmt.Errorf("openai realtime: read synthesis response: %w", err)
		}
		switch ev.Type {
		case "error":
			return nil, "", fmt.Errorf("%w: upstream error during speech synthesis", voiceproto.ErrProviderUnavailable)

		case "response.function_call_arguments.delta", "response.function_call_arguments.done":
			return nil, "", voiceproto.ErrUnexpectedToolCall

		case "response.output_item.added", "response.output_item.done":
			if ev.Item != nil && ev.Item.Type == "function_call" {
				return nil, "", voiceproto.ErrUnexpectedToolCall
			}

		case "response.output_audio.delta":
			if ev.Delta != "" {
				decoded, err := base64.StdEncoding.DecodeString(ev.Delta)
				if err != nil {
					return nil, "", fmt.Errorf("%w: invalid base64 audio delta in synthesis", voiceproto.ErrInvalidProviderResponse)
				}
				if audioBuf.Len()+len(decoded) > a.cfg.MaxTurnAudioBytes {
					return nil, "", fmt.Errorf("%w: synthesis audio exceeded per-turn byte limit", voiceproto.ErrInvalidProviderResponse)
				}
				_, _ = audioBuf.Write(decoded)
			}

		case "response.output_audio_transcript.delta":
			if ev.Delta != "" {
				if transcriptBuf.Len()+len(ev.Delta) > a.cfg.MaxTextBytes {
					return nil, "", fmt.Errorf("%w: synthesis transcript exceeded max byte limit", voiceproto.ErrInvalidProviderResponse)
				}
				transcriptBuf.WriteString(ev.Delta)
			}

		case "response.output_audio_transcript.done":
			if len(ev.Transcript) > a.cfg.MaxTextBytes {
				return nil, "", fmt.Errorf("%w: synthesis transcript exceeded max byte limit", voiceproto.ErrInvalidProviderResponse)
			}
			if ev.Transcript != "" {
				transcriptDone = ev.Transcript
			}

		case "response.done":
			donePayload = ev.Response
		}
		if donePayload != nil {
			break
		}
	}

	if donePayload == nil || donePayload.Status != "completed" {
		return nil, "", fmt.Errorf("%w: synthesis response did not complete cleanly", voiceproto.ErrInvalidProviderResponse)
	}
	for _, item := range donePayload.Output {
		if item.Type == "function_call" {
			return nil, "", voiceproto.ErrUnexpectedToolCall
		}
	}
	if audioBuf.Len() == 0 {
		return nil, "", voiceproto.ErrSpeechUnavailable
	}

	transcript := strings.TrimSpace(transcriptDone)
	if transcript == "" {
		transcript = strings.TrimSpace(transcriptBuf.String())
	}

	a.cacheMu.Lock()
	a.metrics.DelayedRepliesSpoken++
	a.cacheMu.Unlock()

	frames, err := FrameOpenAIPCM(audioBuf.Bytes(), format)
	if err != nil {
		return nil, "", err
	}
	return frames, transcript, nil
}

// --- Internal helpers (caller must hold a.turnMu) ---

func (a *Adapter) ensureConnectedLocked(ctx context.Context) error {
	if a.closed {
		return fmt.Errorf("%w: adapter is closed", voiceproto.ErrProviderUnavailable)
	}
	a.applyPendingMemoryLocked()
	if a.conn != nil {
		return nil
	}

	secret, err := a.cfg.resolveCredential(ctx)
	if err != nil {
		return err
	}

	headers := http.Header{}
	headers.Set("Authorization", "Bearer "+secret)

	dialDeadline, dialFromCtx := a.effectiveDeadline(ctx)
	a.lastOpDeadline, a.lastOpFromCtx = time.Until(dialDeadline), dialFromCtx
	dialCtx, cancel := context.WithTimeout(ctx, a.cfg.TurnTimeout)
	defer cancel()

	conn, resp, err := a.dialer.DialContext(dialCtx, a.cfg.dialURL(), headers)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return newSanitizedIOError("openai realtime: dial endpoint: "+redactSecret(err.Error(), secret), err)
	}

	conn.SetReadLimit(a.cfg.MaxWSReadBytes)
	a.conn = conn
	a.reader = startConnReader(conn)
	a.pendingToolCallID = ""
	clear(a.priorResponseIDs)
	clear(a.priorItemIDs)

	// 1. Wait for initial session.created.
	createdEv, err := a.readEventLocked(ctx)
	if err != nil {
		a.resetConnLocked()
		return newSanitizedIOError("openai realtime: read session.created: "+redactSecret(err.Error(), secret), err)
	}
	if createdEv.Type == "error" || createdEv.Type != "session.created" {
		a.resetConnLocked()
		return fmt.Errorf("%w: expected session.created on connect", voiceproto.ErrInvalidProviderResponse)
	}

	// 2. Send session.update (turn_detection: null, output_modalities: ["text"], 24kHz PCM).
	if err := a.writeJSONLocked(ctx, buildSessionUpdate(a.cfg)); err != nil {
		a.resetConnLocked()
		return newSanitizedIOError("openai realtime: send session.update: "+redactSecret(err.Error(), secret), err)
	}

	// 3. Wait for session.updated and validate echoed session config before accepting audio.
	for {
		ev, err := a.readEventLocked(ctx)
		if err != nil {
			a.resetConnLocked()
			return newSanitizedIOError("openai realtime: read session.updated: "+redactSecret(err.Error(), secret), err)
		}
		if ev.Type == "error" {
			a.resetConnLocked()
			return fmt.Errorf("%w: upstream error during session.update", voiceproto.ErrInvalidProviderResponse)
		}
		if ev.Type == "session.updated" {
			if err := validateSessionUpdated(ev); err != nil {
				a.resetConnLocked()
				return err
			}
			return nil
		}
	}
}

func (a *Adapter) sendAudioUtteranceLocked(ctx context.Context, pcm24k []byte) error {
	chunkSize := a.cfg.AudioChunkBytes
	for offset := 0; offset < len(pcm24k); offset += chunkSize {
		end := offset + chunkSize
		if end > len(pcm24k) {
			end = len(pcm24k)
		}
		if err := a.writeJSONLocked(ctx, inputAudioAppendEvent{
			Type:  "input_audio_buffer.append",
			Audio: base64.StdEncoding.EncodeToString(pcm24k[offset:end]),
		}); err != nil {
			return err
		}
	}
	if err := a.writeJSONLocked(ctx, inputAudioCommitEvent{
		Type: "input_audio_buffer.commit",
	}); err != nil {
		return err
	}
	return a.writeJSONLocked(ctx, buildPlanningResponseCreate(a.cfg))
}

// RefreshMemoryContext records an updated personal memory snapshot for the
// next provider turn without acquiring turnMu or blocking on in-flight wire
// I/O. Monotonic version ordering and paused precedence prevent out-of-order
// refreshes from resurrecting stale memory.
func (a *Adapter) RefreshMemoryContext(snap memory.Snapshot) {
	a.memMu.Lock()
	defer a.memMu.Unlock()
	if snap.Version < a.memorySnap.Version {
		return
	}
	if snap.Version == a.memorySnap.Version && a.memorySnap.State == memory.StatePaused && snap.State != memory.StatePaused {
		return
	}
	a.memorySnap = snap.Clone()
	a.memoryDirty = true
}

// SetMemoryEnabled toggles whether personal memory instructions and the
// propose_memory / list_memory tools are advertised on subsequent turns
// without blocking on turnMu.
func (a *Adapter) SetMemoryEnabled(enabled bool) {
	a.memMu.Lock()
	defer a.memMu.Unlock()
	if a.memoryEnabled == enabled {
		return
	}
	a.memoryEnabled = enabled
	a.memoryDirty = true
}

// ClearMemoryContext resets the adapter's stored memory snapshot, version (to 0),
// and enabled flag so a non-memory reconnect never reuses retained memory and a
// subsequent memory-enabled reconnect can re-hydrate cleanly from any version.
func (a *Adapter) ClearMemoryContext() {
	a.memMu.Lock()
	defer a.memMu.Unlock()
	a.memorySnap = memory.Snapshot{State: memory.StateEmpty, Version: 0}
	a.memoryEnabled = false
	a.memoryDirty = true
}

func (a *Adapter) applyPendingMemoryLocked() {
	a.memMu.Lock()
	if !a.memoryDirty {
		a.memMu.Unlock()
		return
	}
	a.cfg.Memory = a.memorySnap.Clone()
	a.cfg.MemoryEnabled = a.memoryEnabled
	a.memoryDirty = false
	a.memMu.Unlock()
	a.resetConnLocked()
}

func (a *Adapter) resetConnLocked() {
	a.pendingToolCallID = ""
	clear(a.priorResponseIDs)
	clear(a.priorItemIDs)
	a.clearCaches()
	if a.reader != nil {
		a.reader.stopAndJoin()
		a.reader = nil
		a.conn = nil
		return
	}
	if a.conn != nil {
		_ = a.conn.Close()
		a.conn = nil
	}
}

func (a *Adapter) writeJSONConn(ctx context.Context, conn *websocket.Conn, payload any) error {
	if conn == nil {
		return errors.New("connection is not open")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline, fromCtx := a.effectiveDeadline(ctx)
	if err := conn.SetWriteDeadline(deadline); err != nil {
		return err
	}
	stopWatch := a.watchContextCancel(ctx, conn)
	err := conn.WriteJSON(payload)
	stopWatch()
	if err != nil {
		return classifyIOError(ctx, err, fromCtx)
	}
	return nil
}

func (a *Adapter) readEventConn(ctx context.Context, conn *websocket.Conn) (serverEvent, error) {
	if conn == nil {
		return serverEvent{}, errors.New("connection is not open")
	}
	if err := ctx.Err(); err != nil {
		return serverEvent{}, err
	}
	deadline, fromCtx := a.effectiveDeadline(ctx)
	if err := conn.SetReadDeadline(deadline); err != nil {
		return serverEvent{}, err
	}
	stopWatch := a.watchContextCancel(ctx, conn)
	var ev serverEvent
	err := conn.ReadJSON(&ev)
	stopWatch()
	if err != nil {
		return serverEvent{}, classifyIOError(ctx, err, fromCtx)
	}
	return ev, nil
}

func (a *Adapter) writeJSONLocked(ctx context.Context, payload any) error {
	if a.conn == nil {
		return errors.New("connection is not open")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline, fromCtx := a.effectiveDeadline(ctx)
	a.lastOpDeadline, a.lastOpFromCtx = time.Until(deadline), fromCtx
	if err := a.conn.SetWriteDeadline(deadline); err != nil {
		a.resetConnLocked()
		return err
	}
	stopWatch := a.watchContextCancel(ctx, a.conn)
	err := a.conn.WriteJSON(payload)
	stopWatch()
	if err != nil {
		a.resetConnLocked()
		return classifyIOError(ctx, err, fromCtx)
	}
	return nil
}

func (a *Adapter) readEventLocked(ctx context.Context) (serverEvent, error) {
	if a.conn == nil || a.reader == nil {
		return serverEvent{}, errors.New("connection is not open")
	}
	if err := ctx.Err(); err != nil {
		return serverEvent{}, err
	}
	deadline, fromCtx := a.effectiveDeadline(ctx)
	wait := time.Until(deadline)
	a.lastOpDeadline, a.lastOpFromCtx = wait, fromCtx
	if wait <= 0 {
		a.resetConnLocked()
		return serverEvent{}, context.DeadlineExceeded
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()

	ev, err, timedOut := a.reader.readNext(ctx, timer.C)
	if timedOut {
		a.resetConnLocked()
		return serverEvent{}, context.DeadlineExceeded
	}
	if err != nil {
		a.resetConnLocked()
		return serverEvent{}, classifyIOError(ctx, err, fromCtx)
	}
	return ev, nil
}

// drainInputEvidenceLocked reads trailing events after response.done via the
// non-blocking per-connection reader until conversation.item.input_audio_transcription.completed
// for the committed item arrives or EvidenceWaitTimeout elapses. Because no
// read deadline is set on the WebSocket, a drain timeout keeps the connection
// and pendingToolCallID intact so RespondToReceipt succeeds normally.
func (a *Adapter) drainInputEvidenceLocked(ctx context.Context, evKey voiceproto.EvidenceTurnKey, bucket *voiceproto.EvidenceBucket, responseDoneAt time.Time) error {
	if a.conn == nil || a.reader == nil {
		return nil
	}
	drainDeadline := responseDoneAt.Add(a.cfg.EvidenceWaitTimeout)
	fromCtx := false
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(drainDeadline) {
		drainDeadline = ctxDeadline
		fromCtx = true
	}
	wait := time.Until(drainDeadline)
	if wait <= 0 {
		if fromCtx {
			bucket.Cancel()
			a.resetConnLocked()
			return context.DeadlineExceeded
		}
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()

	for !bucket.HasFinal() && !bucket.IsUnavailable() {
		ev, err, timedOut := a.reader.readNext(ctx, timer.C)
		if timedOut {
			if fromCtx {
				bucket.Cancel()
				a.resetConnLocked()
				return context.DeadlineExceeded
			}
			// Normal drain timeout: keep a.conn and pendingToolCallID alive so
			// RespondToReceipt can complete cleanly on the same connection.
			return nil
		}
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				bucket.Cancel()
				a.resetConnLocked()
				return ctxErr
			}
			bucket.Cancel()
			a.resetConnLocked()
			return a.tagPlanPhase(ctx, voiceproto.PlanPhaseLaterRead, fmt.Errorf("%w: evidence drain read failed: %w", voiceproto.ErrProviderUnavailable, err))
		}
		if a.reader.consumeOverflow() {
			bucket.MarkUnavailable()
			return nil
		}
		evRespID := eventResponseID(ev)
		if evRespID != "" && a.priorResponseIDs[evRespID] {
			continue
		}
		switch ev.Type {
		case "input_audio_buffer.committed":
			if ev.ItemID != "" && !a.priorItemIDs[ev.ItemID] {
				bucket.SetCommittedItemID(ev.ItemID)
			}
		case "conversation.item.input_audio_transcription.delta":
			_ = bucket.AddInput(evKey, ev.ItemID, ev.Delta, false, time.Now())
		case "conversation.item.input_audio_transcription.completed":
			_ = bucket.AddInput(evKey, ev.ItemID, ev.Transcript, true, time.Now())
			if bucket.HasFinal() {
				bucket.SetProposalToFinalWait(time.Since(responseDoneAt))
				return nil
			}
		case "conversation.item.input_audio_transcription.failed":
			if ev.ItemID == "" || !a.priorItemIDs[ev.ItemID] {
				bucket.MarkUnavailable()
				return nil
			}
		case "error":
			bucket.Cancel()
			a.resetConnLocked()
			return a.tagPlanPhase(ctx, voiceproto.PlanPhaseLaterRead, fmt.Errorf("%w: upstream error event during evidence drain", voiceproto.ErrProviderUnavailable))
		}
	}
	return nil
}

func (a *Adapter) effectiveDeadline(ctx context.Context) (time.Time, bool) {
	d := time.Now().Add(a.cfg.TurnTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(d) {
		return ctxDeadline, true
	}
	return d, false
}

func classifyIOError(ctx context.Context, err error, deadlineFromCtx bool) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if deadlineFromCtx {
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return context.DeadlineExceeded
		}
	}
	return err
}

func (a *Adapter) watchContextCancel(ctx context.Context, conn *websocket.Conn) func() {
	if ctx.Done() == nil {
		return func() {}
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		select {
		case <-ctx.Done():
			_ = conn.SetReadDeadline(time.Now())
			_ = conn.SetWriteDeadline(time.Now())
		case <-done:
		}
	}()
	return func() {
		close(done)
		wg.Wait()
	}
}

// --- Sanitized diagnostics & cache helpers ---

type sanitizedIOError struct {
	msg   string
	cause error
}

func (e *sanitizedIOError) Error() string { return e.msg }
func (e *sanitizedIOError) Unwrap() error { return e.cause }

func newSanitizedIOError(redactedMsg string, raw error) error {
	return &sanitizedIOError{msg: redactedMsg, cause: sanitizeCause(raw)}
}

func sanitizeCause(err error) error {
	var closeErr *websocket.CloseError
	var netErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.As(err, &netErr) && netErr.Timeout():
		return context.DeadlineExceeded
	case errors.As(err, &closeErr):
		return &websocket.CloseError{Code: closeErr.Code}
	case errors.Is(err, io.ErrUnexpectedEOF):
		return io.ErrUnexpectedEOF
	case errors.Is(err, io.EOF):
		return io.EOF
	case errors.Is(err, voiceproto.ErrMissingCredentials):
		return voiceproto.ErrMissingCredentials
	case errors.Is(err, voiceproto.ErrInvalidConfig):
		return voiceproto.ErrInvalidConfig
	}
	return voiceproto.ErrConnectFailed
}

func (a *Adapter) tagPlanPhase(ctx context.Context, phase voiceproto.PlanPhase, err error) error {
	pe := &voiceproto.PlanPhaseError{
		Phase:      phase,
		DeadlineMS: a.lastOpDeadline.Milliseconds(),
		Err:        err,
	}
	var netErr net.Error
	isDeadline := errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout())
	switch {
	case errors.Is(err, context.Canceled):
		pe.Source = voiceproto.TimeoutSourceParentCanceled
	case isDeadline && (a.lastOpFromCtx || errors.Is(ctx.Err(), context.DeadlineExceeded)):
		pe.Source = voiceproto.TimeoutSourceParentDeadline
	case isDeadline:
		pe.Source = voiceproto.TimeoutSourceOpDeadline
	}
	return pe
}

func eventResponseID(ev serverEvent) string {
	if ev.ResponseID != "" {
		return ev.ResponseID
	}
	if ev.Response != nil {
		return ev.Response.ID
	}
	return ""
}

func recordOpenAIEnvelope(d *voiceproto.EnvelopeDiagnostics, ev serverEvent, commitAt time.Time) {
	kind := classifyOpenAIEvent(ev)
	d.Count++
	if d.Count == 1 {
		d.First = kind
		if !commitAt.IsZero() {
			ms := time.Since(commitAt).Milliseconds()
			d.FirstAfterActivityEndMS = &ms
		}
	}
	d.Last = kind
	if kind == voiceproto.EnvelopeKindServerContent {
		d.SawModelContent = true
	}
	if ev.Type == "response.done" && ev.Response != nil {
		if ev.Response.Status == "completed" {
			d.SawGenerationComplete = true
		}
		if ev.Response.Status == "cancelled" {
			d.SawInterrupted = true
		}
	}
}

func (a *Adapter) clearCaches() {
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	for k, pcm := range a.audioCache {
		clear(pcm)
		delete(a.audioCache, k)
	}
	clear(a.audioTranscripts)
	a.audioCacheOrder = nil
	a.audioCacheBytes = 0
	clear(a.missingAudio)
	a.missingAudioOrder = nil
}

func removeOrderKey(order []string, key string) []string {
	return slices.DeleteFunc(order, func(k string) bool { return k == key })
}

func (a *Adapter) recordSeenReceiptRef(refID string) {
	if refID == "" {
		return
	}
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	if !a.seenReceiptRefs[refID] {
		a.seenReceiptRefs[refID] = true
		a.seenReceiptRefsOrder = append(a.seenReceiptRefsOrder, refID)
		for len(a.seenReceiptRefsOrder) > defaultMaxSeenReceiptRefs {
			oldest := a.seenReceiptRefsOrder[0]
			a.seenReceiptRefsOrder = a.seenReceiptRefsOrder[1:]
			delete(a.seenReceiptRefs, oldest)
		}
	}
}

func (a *Adapter) putCachedAudio(refID string, pcm []byte) {
	a.putCachedAudioWithTranscript(refID, pcm, "")
}

func (a *Adapter) putCachedAudioWithTranscript(refID string, pcm []byte, transcript string) {
	if refID == "" || len(pcm) == 0 {
		return
	}
	if a.cfg.MaxAudioCacheBytes > 0 && len(pcm) > a.cfg.MaxAudioCacheBytes {
		return
	}
	cp := make([]byte, len(pcm))
	copy(cp, pcm)
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	if _, missing := a.missingAudio[refID]; missing {
		delete(a.missingAudio, refID)
		a.missingAudioOrder = removeOrderKey(a.missingAudioOrder, refID)
	}
	if prev, exists := a.audioCache[refID]; exists {
		a.audioCacheBytes -= len(prev)
		clear(prev)
	} else {
		a.audioCacheOrder = append(a.audioCacheOrder, refID)
	}
	a.audioCache[refID] = cp
	if a.audioTranscripts == nil {
		a.audioTranscripts = make(map[string]string)
	}
	if transcript != "" {
		a.audioTranscripts[refID] = transcript
	} else {
		delete(a.audioTranscripts, refID)
	}
	a.audioCacheBytes += len(cp)

	for len(a.audioCacheOrder) > 0 &&
		(len(a.audioCache) > a.cfg.MaxAudioCacheEntries || a.audioCacheBytes > a.cfg.MaxAudioCacheBytes) {
		oldest := a.audioCacheOrder[0]
		a.audioCacheOrder = a.audioCacheOrder[1:]
		if victim, ok := a.audioCache[oldest]; ok {
			a.audioCacheBytes -= len(victim)
			clear(victim)
			delete(a.audioCache, oldest)
			delete(a.audioTranscripts, oldest)
		}
	}
}

func (a *Adapter) markMissingAudio(refID string, reason error) {
	if refID == "" {
		return
	}
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	if prev, ok := a.audioCache[refID]; ok {
		a.audioCacheBytes -= len(prev)
		clear(prev)
		delete(a.audioCache, refID)
		delete(a.audioTranscripts, refID)
		a.audioCacheOrder = removeOrderKey(a.audioCacheOrder, refID)
	}
	if _, exists := a.missingAudio[refID]; !exists {
		a.missingAudioOrder = append(a.missingAudioOrder, refID)
	}
	a.missingAudio[refID] = reason
	for len(a.missingAudioOrder) > 0 && len(a.missingAudio) > a.cfg.MaxMissingAudioEntries {
		oldest := a.missingAudioOrder[0]
		a.missingAudioOrder = a.missingAudioOrder[1:]
		delete(a.missingAudio, oldest)
	}
}

func (a *Adapter) takeMissingAudio(refID string) (error, bool) {
	if refID == "" {
		return nil, false
	}
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	reason, ok := a.missingAudio[refID]
	if ok {
		delete(a.missingAudio, refID)
		a.missingAudioOrder = removeOrderKey(a.missingAudioOrder, refID)
	}
	return reason, ok
}

// RefreshCatalog updates the adapter's session catalog snapshot so the next
// session.update / response.create projects the new filtered read_context
// schema, memory tools, and capability instructions.
func (a *Adapter) RefreshCatalog(snap catalog.Snapshot) {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	if a.cfg.Catalog != nil && snap.Revision <= a.cfg.Catalog.Revision {
		return
	}
	s := snap
	a.cfg.Catalog = &s
	a.resetConnLocked()
}
