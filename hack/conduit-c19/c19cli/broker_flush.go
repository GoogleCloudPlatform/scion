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

package c19cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/hack/conduit-c19/c19driver"
	"github.com/GoogleCloudPlatform/scion/internal/conduittest"
	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
)

// brokerFlushSeparator matches pkg/agent/msgbuffer.go's "\n\n" join separator.
const brokerFlushSeparator = "\n\n"

// brokerFlushMaxAttempts and brokerFlushRetryBackoff mirror
// pkg/agent/msgbuffer.go's default pre-paste retry bounds (v2.22 §2.4).
const (
	brokerFlushMaxAttempts  = 3
	brokerFlushRetryBackoff = 500 * time.Millisecond
)

type queuedMsg struct {
	id   string
	text string
}

type flushOutcome struct {
	status       int
	outcome      string
	err          error
	callDuration time.Duration
}

type agentFlushQueue struct {
	mu            sync.Mutex
	flushMu       sync.Mutex // serializes /deliver calls per agent (mirrors msgbuffer flushGate)
	pending       []queuedMsg
	timer         *time.Timer
	groupExpected int           // when > 0, hold debounce up to groupMaxWait until this many messages arrive
	groupMaxWait  time.Duration // bounded safety cap while waiting for a multi-row large-body group
}

// c19BrokerFlusher is the fake broker's control-channel HTTP handler +
// debounced message flusher. It mirrors pkg/agent/msgbuffer.go and v2.22
// §1.6/§2.4:
//   - receives Hub POST /api/v1/agents/{slug}/message over the control channel,
//   - coalesces messages per agent over a configurable debounce window joined
//     with "\n\n",
//   - splits flushes along message boundaries to stay within MaxDeliverText
//     (512 KiB), MaxDeliverRequestBytes (760 KiB), and MaxDeliverMessages (64),
//   - serializes flushes per agent with a per-agent lock,
//   - retries proven-not-reached responses up to 3 times (500ms apart) reusing
//     the same delivery_id.
//
// Deviation from production: production uses a fixed 2s debounce window; C19
// allows a shorter --broker-debounce (CLI default 500ms) so high-rate C19 runs
// complete flushes within the test window. This deviation is disclosed in the
// JSON report (broker_flush_mode, broker_debounce_ms) and README.
type c19BrokerFlusher struct {
	broker           *conduittest.Broker
	debounce         time.Duration
	extraSubmits     int
	extraSubmitDelay time.Duration

	deliver429s         atomic.Int64
	deliver503s         atomic.Int64
	notReachedExhausted atomic.Int64

	mu                sync.Mutex
	slugToID          map[string]string
	queues            map[string]*agentFlushQueue
	outcomes          map[string]flushOutcome
	waiters           map[string][]chan flushOutcome
	callLatencies     []time.Duration
	callRegular       []time.Duration
	callLarge         []time.Duration
	notReachedDetails []string
	wg                sync.WaitGroup
}

func newC19BrokerFlusher(slugToID map[string]string, debounce time.Duration, extraSubmits int, extraSubmitDelay time.Duration) *c19BrokerFlusher {
	if debounce <= 0 {
		debounce = 500 * time.Millisecond
	}
	cp := make(map[string]string, len(slugToID))
	for k, v := range slugToID {
		cp[k] = v
	}
	return &c19BrokerFlusher{
		debounce:         debounce,
		extraSubmits:     extraSubmits,
		extraSubmitDelay: extraSubmitDelay,
		slugToID:         cp,
		queues:           make(map[string]*agentFlushQueue),
		outcomes:         make(map[string]flushOutcome),
		waiters:          make(map[string][]chan flushOutcome),
	}
}

func (f *c19BrokerFlusher) SetBroker(b *conduittest.Broker) {
	f.mu.Lock()
	f.broker = b
	f.mu.Unlock()
}

// AttemptStats returns the cumulative count of HTTP 429 and 503 responses
// observed across every /deliver attempt (including retried attempts) so
// retried 429s are never hidden from http_429_count.
func (f *c19BrokerFlusher) AttemptStats() (deliver429s, deliver503s int64) {
	return f.deliver429s.Load(), f.deliver503s.Load()
}

// DeliverCallStats returns copies of per-attempt /deliver call durations
// recorded inside flushBatch (all, regular, and 512 KiB).
func (f *c19BrokerFlusher) DeliverCallStats() (all, regular, large []time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	all = append([]time.Duration(nil), f.callLatencies...)
	regular = append([]time.Duration(nil), f.callRegular...)
	large = append([]time.Duration(nil), f.callLarge...)
	return all, regular, large
}

// ResetDeliverCallStats clears recorded /deliver call durations (called after
// the unloaded baseline phase so baseline calls do not mix into load calls).
func (f *c19BrokerFlusher) ResetDeliverCallStats() {
	f.mu.Lock()
	f.callLatencies = nil
	f.callRegular = nil
	f.callLarge = nil
	f.mu.Unlock()
}

// NotReachedExhaustedStats returns the count and per-batch details of /deliver
// batches that exhausted pre-paste retries on 503/not_reached.
func (f *c19BrokerFlusher) NotReachedExhaustedStats() (int64, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.notReachedExhausted.Load(), append([]string(nil), f.notReachedDetails...)
}

func (f *c19BrokerFlusher) resolveAgentID(slugOrID string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id, ok := f.slugToID[slugOrID]; ok {
		return id
	}
	return slugOrID
}

func (f *c19BrokerFlusher) queueFor(agentID string) *agentFlushQueue {
	f.mu.Lock()
	defer f.mu.Unlock()
	q, ok := f.queues[agentID]
	if !ok {
		q = &agentFlushQueue{}
		f.queues[agentID] = q
	}
	return q
}

// ServeHTTP handles Hub->broker control-channel dispatches
// (POST /api/v1/agents/{slug}/message).
func (f *c19BrokerFlusher) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, "/api/v1/agents/") || !strings.HasSuffix(r.URL.Path, "/message") {
		http.NotFound(w, r)
		return
	}
	slugOrID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/agents/"), "/message")
	var req struct {
		MessageID         string `json:"message_id"`
		Message           string `json:"message"`
		DeliveryText      string `json:"delivery_text"`
		Interrupt         bool   `json:"interrupt"`
		StructuredMessage *struct {
			Msg string `json:"msg"`
		} `json:"structured_message"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	text := req.DeliveryText
	if text == "" && req.StructuredMessage != nil {
		text = req.StructuredMessage.Msg
	}
	if text == "" {
		text = req.Message
	}
	agentID := f.resolveAgentID(slugOrID)
	f.enqueue(agentID, queuedMsg{id: req.MessageID, text: text}, req.Interrupt)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"accepted"}`))
}

// BeginGroup tells the flusher that expectedCount rows for agentID are being
// posted sequentially as a single coalesced large body. Until expectedCount
// rows arrive (or maxWait elapses), the flusher uses maxWait instead of the
// short sliding debounce so slow /message POSTs under churn cannot split a
// 512 KiB delivery into sub-threshold flushes.
func (f *c19BrokerFlusher) BeginGroup(agentID string, expectedCount int, maxWait time.Duration) {
	if expectedCount <= 1 {
		return
	}
	if maxWait <= 0 {
		maxWait = 15 * time.Second
	}
	q := f.queueFor(agentID)
	q.mu.Lock()
	// Flush any prior periodic messages already buffered for this agent so they
	// do not mix into the 33-row large-body group and trigger an early flush or
	// overflow MaxDeliverText.
	var prior []queuedMsg
	if len(q.pending) > 0 {
		if q.timer != nil {
			q.timer.Stop()
			q.timer = nil
		}
		prior = q.pending
		q.pending = nil
	}
	q.groupExpected = expectedCount
	q.groupMaxWait = maxWait
	q.mu.Unlock()
	if len(prior) > 0 {
		f.spawnFlush(agentID, q, prior)
	}
}

// EndGroup clears an active large-body group expectation for agentID (e.g. if
// posting aborted early) and flushes any buffered rows so WaitForMessages
// never hangs.
func (f *c19BrokerFlusher) EndGroup(agentID string) {
	q := f.queueFor(agentID)
	q.mu.Lock()
	wasGrouped := q.groupExpected > 0
	q.groupExpected = 0
	q.groupMaxWait = 0
	if !wasGrouped || len(q.pending) == 0 {
		q.mu.Unlock()
		return
	}
	if q.timer != nil {
		q.timer.Stop()
		q.timer = nil
	}
	batch := q.pending
	q.pending = nil
	q.mu.Unlock()
	f.spawnFlush(agentID, q, batch)
}

func (f *c19BrokerFlusher) enqueue(agentID string, msg queuedMsg, immediate bool) {
	q := f.queueFor(agentID)
	q.mu.Lock()
	q.pending = append(q.pending, msg)
	totalLen := joinedBytes(q.pending)
	groupReady := q.groupExpected > 0 && len(q.pending) >= q.groupExpected
	shouldFlushNow := immediate || groupReady || len(q.pending) >= agentcontrol.MaxDeliverMessageIDs || totalLen >= agentcontrol.MaxDeliverText
	if shouldFlushNow {
		if q.timer != nil {
			q.timer.Stop()
			q.timer = nil
		}
		if groupReady || totalLen >= agentcontrol.MaxDeliverText {
			q.groupExpected = 0
			q.groupMaxWait = 0
		}
		batch := q.pending
		q.pending = nil
		q.mu.Unlock()
		f.spawnFlush(agentID, q, batch)
		return
	}
	if q.timer != nil {
		q.timer.Stop()
	}
	wait := f.debounce
	if q.groupExpected > 0 && q.groupMaxWait > wait {
		wait = q.groupMaxWait
	}
	q.timer = time.AfterFunc(wait, func() {
		q.mu.Lock()
		batch := q.pending
		q.pending = nil
		q.timer = nil
		q.groupExpected = 0
		q.groupMaxWait = 0
		q.mu.Unlock()
		if len(batch) > 0 {
			f.spawnFlush(agentID, q, batch)
		}
	})
	q.mu.Unlock()
}

func (f *c19BrokerFlusher) spawnFlush(agentID string, q *agentFlushQueue, batch []queuedMsg) {
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		f.flushBatch(context.Background(), agentID, q, batch)
	}()
}

// FlushAll immediately flushes all pending per-agent queues and waits for all
// in-flight /deliver calls to complete before ctx expires.
func (f *c19BrokerFlusher) FlushAll(ctx context.Context) error {
	f.mu.Lock()
	agents := make([]string, 0, len(f.queues))
	queues := make([]*agentFlushQueue, 0, len(f.queues))
	for id, q := range f.queues {
		agents = append(agents, id)
		queues = append(queues, q)
	}
	f.mu.Unlock()

	for i, q := range queues {
		q.mu.Lock()
		if q.timer != nil {
			q.timer.Stop()
			q.timer = nil
		}
		batch := q.pending
		q.pending = nil
		q.mu.Unlock()
		if len(batch) > 0 {
			f.spawnFlush(agents[i], q, batch)
		}
	}

	done := make(chan struct{})
	go func() {
		f.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *c19BrokerFlusher) flushBatch(ctx context.Context, agentID string, q *agentFlushQueue, batch []queuedMsg) {
	q.flushMu.Lock()
	defer q.flushMu.Unlock()

	f.mu.Lock()
	broker := f.broker
	f.mu.Unlock()
	if broker == nil {
		f.recordOutcomes(batch, flushOutcome{err: errors.New("broker not initialized")})
		return
	}

	subFlushes := splitSubFlushes(batch)
	for _, sf := range subFlushes {
		ids := make([]string, 0, len(sf))
		parts := make([]string, 0, len(sf))
		for _, m := range sf {
			if m.id != "" {
				ids = append(ids, m.id)
			}
			parts = append(parts, m.text)
		}
		joined := strings.Join(parts, brokerFlushSeparator)
		text := joined
		req := &agentcontrol.DeliverRequest{
			V:          1,
			DeliveryID: "c19-" + uuid.NewString(),
			MessageIDs: ids,
			Op:         agentcontrol.OpPaste,
			Text:       &text,
			DeadlineMS: 92000,
			SubmitKeys: []string{"Enter"},
		}
		if f.extraSubmits > 0 {
			req.ExtraSubmits = &agentcontrol.ExtraSubmits{
				Count:   f.extraSubmits,
				DelayMS: int(f.extraSubmitDelay.Milliseconds()),
			}
		}

		var out flushOutcome
		isLarge := len(text) >= c19driver.LargeBodyMinBytes
		for attempt := 1; attempt <= brokerFlushMaxAttempts; attempt++ {
			callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			callStart := time.Now()
			status, resp, err := broker.DeliverMessage(callCtx, agentID, req)
			callDur := time.Since(callStart)
			cancel()
			if err == nil && status == http.StatusOK {
				f.mu.Lock()
				f.callLatencies = append(f.callLatencies, callDur)
				if isLarge {
					f.callLarge = append(f.callLarge, callDur)
				} else {
					f.callRegular = append(f.callRegular, callDur)
				}
				f.mu.Unlock()
			}
			switch status {
			case http.StatusTooManyRequests:
				f.deliver429s.Add(1)
			case http.StatusServiceUnavailable:
				f.deliver503s.Add(1)
			}
			out = flushOutcome{status: status, outcome: string(resp.Outcome), err: err, callDuration: callDur}
			if err == nil && status == http.StatusOK {
				break
			}
			if !isRetryablePrePaste(status, string(resp.Outcome), err, ctx.Err() == nil) || attempt == brokerFlushMaxAttempts {
				if attempt == brokerFlushMaxAttempts && (status == http.StatusServiceUnavailable || string(resp.Outcome) == "not_reached") {
					f.notReachedExhausted.Add(1)
					f.mu.Lock()
					if len(f.notReachedDetails) < 20 {
						f.notReachedDetails = append(f.notReachedDetails, fmt.Sprintf("agent=%s status=%d outcome=%s ids=%d", agentID, status, resp.Outcome, len(ids)))
					}
					f.mu.Unlock()
				}
				break
			}
			time.Sleep(brokerFlushRetryBackoff)
		}
		f.recordOutcomes(sf, out)
	}
}

func isRetryablePrePaste(status int, outcome string, err error, parentAlive bool) bool {
	// v2.22 §2.4: retry pre-send transport/connection errors (status == 0)
	// before the server responded, reusing the same delivery_id.
	if status == 0 && err != nil && parentAlive {
		return true
	}
	switch status {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusNotImplemented, http.StatusUnprocessableEntity:
		return true
	case http.StatusConflict:
		return outcome == string(agentcontrol.OutcomeBusy)
	default:
		return false
	}
}

func (f *c19BrokerFlusher) recordOutcomes(batch []queuedMsg, out flushOutcome) {
	f.mu.Lock()
	for _, m := range batch {
		if m.id == "" {
			continue
		}
		f.outcomes[m.id] = out
		if ws, ok := f.waiters[m.id]; ok {
			for _, ch := range ws {
				ch <- out
			}
			delete(f.waiters, m.id)
		}
	}
	f.mu.Unlock()
}

// WaitForMessages blocks until every message ID in msgIDs has been flushed by
// the broker and returns the combined outcome (first non-OK/error if any).
func (f *c19BrokerFlusher) WaitForMessages(ctx context.Context, msgIDs []string) (int, string, error) {
	var lastStatus = http.StatusOK
	var lastOutcome = string(agentcontrol.OutcomeDelivered)
	for _, id := range msgIDs {
		out, err := f.waitOne(ctx, id)
		if err != nil {
			return 0, "", err
		}
		if out.err != nil || out.status != http.StatusOK || out.outcome != string(agentcontrol.OutcomeDelivered) {
			return out.status, out.outcome, out.err
		}
		lastStatus = out.status
		lastOutcome = out.outcome
	}
	return lastStatus, lastOutcome, nil
}

// WaitForMessageCallDuration blocks until msgID has been flushed and returns
// its per-attempt /deliver call duration.
func (f *c19BrokerFlusher) WaitForMessageCallDuration(ctx context.Context, msgID string) (time.Duration, error) {
	out, err := f.waitOne(ctx, msgID)
	if err != nil {
		return 0, err
	}
	if out.err != nil {
		return out.callDuration, out.err
	}
	if out.status != http.StatusOK || out.outcome != string(agentcontrol.OutcomeDelivered) {
		return out.callDuration, fmt.Errorf("deliver baseline status=%d outcome=%q", out.status, out.outcome)
	}
	return out.callDuration, nil
}

func (f *c19BrokerFlusher) waitOne(ctx context.Context, msgID string) (flushOutcome, error) {
	f.mu.Lock()
	if out, ok := f.outcomes[msgID]; ok {
		f.mu.Unlock()
		return out, nil
	}
	ch := make(chan flushOutcome, 1)
	f.waiters[msgID] = append(f.waiters[msgID], ch)
	f.mu.Unlock()

	select {
	case out := <-ch:
		return out, nil
	case <-ctx.Done():
		return flushOutcome{}, fmt.Errorf("waiting for broker /deliver of message %s: %w", msgID, ctx.Err())
	}
}

func joinedBytes(msgs []queuedMsg) int {
	if len(msgs) == 0 {
		return 0
	}
	n := 0
	for i, m := range msgs {
		if i > 0 {
			n += len(brokerFlushSeparator)
		}
		n += len(m.text)
	}
	return n
}

// splitSubFlushes splits msgs along message boundaries so each sub-flush fits
// within v2.22 §1.6 limits (<= 64 messages, joined text <= 512 KiB).
func splitSubFlushes(msgs []queuedMsg) [][]queuedMsg {
	if len(msgs) == 0 {
		return nil
	}
	var out [][]queuedMsg
	var cur []queuedMsg
	curBytes := 0
	for _, m := range msgs {
		add := len(m.text)
		if len(cur) > 0 {
			add += len(brokerFlushSeparator)
		}
		if len(cur) > 0 && (len(cur) >= agentcontrol.MaxDeliverMessageIDs || curBytes+add > agentcontrol.MaxDeliverText) {
			out = append(out, cur)
			cur = nil
			curBytes = 0
			add = len(m.text)
		}
		cur = append(cur, m)
		curBytes += add
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

// splitChunksForJoin partitions body into chunks <= maxChunk bytes such that
// joining the chunks with sep ("\n\n") preserves len(body). Used for non-large
// messages that exceed maxMessageChunkBytes; 512 KiB deliveries instead post
// 33 x 15,000-byte rows whose coalesced Hub RenderDeliveryText envelopes land
// around 498 KiB (509,947 B).
func splitChunksForJoin(body string, maxChunk int, sep string) []string {
	if maxChunk <= 0 || len(body) <= maxChunk {
		return []string{body}
	}
	// Choose chunk count k so k chunks + (k-1)*len(sep) == len(body) and each
	// chunk <= maxChunk.
	k := (len(body) + maxChunk - 1) / maxChunk
	for {
		avail := len(body) - (k-1)*len(sep)
		if avail <= k*maxChunk {
			break
		}
		k++
	}
	payloadLen := len(body) - (k-1)*len(sep)
	base := payloadLen / k
	rem := payloadLen % k
	chunks := make([]string, 0, k)
	off := 0
	for i := 0; i < k; i++ {
		sz := base
		if i < rem {
			sz++
		}
		chunks = append(chunks, body[off:off+sz])
		off += sz
	}
	return chunks
}
