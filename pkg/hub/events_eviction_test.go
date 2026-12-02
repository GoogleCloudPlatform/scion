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

package hub

import (
	"bufio"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/eventstreams"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/ssemetrics"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type capturedLogRecord struct {
	Level   slog.Level
	Message string
	Attrs   map[string]any
}

type capturingLogHandler struct {
	mu      sync.Mutex
	records []capturedLogRecord
}

func (h *capturingLogHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }

func (h *capturingLogHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]any)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, capturedLogRecord{
		Level:   r.Level,
		Message: r.Message,
		Attrs:   attrs,
	})
	h.mu.Unlock()
	return nil
}

func (h *capturingLogHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *capturingLogHandler) WithGroup(_ string) slog.Handler      { return h }

func (h *capturingLogHandler) snapshot() []capturedLogRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]capturedLogRecord, len(h.records))
	copy(out, h.records)
	return out
}

func collectEventMetricCounts(t *testing.T, reader *sdkmetric.ManualReader, metricName, attrKey string) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	out := make(map[string]int64)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != metricName {
				continue
			}
			for _, p := range m.Data.(metricdata.Sum[int64]).DataPoints {
				val, _ := p.Attributes.Value(attribute.Key(attrKey))
				out[val.AsString()] = p.Value
			}
		}
	}
	return out
}

func TestChannelEventPublisher_EvictOnConsecutiveDrops(t *testing.T) {
	logHandler := &capturingLogHandler{}
	pub := NewChannelEventPublisher()
	pub.log = slog.New(logHandler)
	defer pub.Close()

	stalledCh, stalledEvicted, unsubStalled := pub.SubscribeEvictable("project.p1.agent.status")
	defer unsubStalled()

	healthyCh, healthyEvicted, unsubHealthy := pub.SubscribeEvictable("project.p1.agent.status")
	defer unsubHealthy()

	// Fill the 64-slot buffer of stalledCh while keeping healthyCh drained.
	for i := range DefaultSubscriberBufferSize {
		pub.PublishRaw("project.p1.agent.status", map[string]int{"seq": i})
		<-healthyCh
	}

	// Publish DefaultMaxConsecutiveDrops-1 more events: must not evict yet.
	for i := range DefaultMaxConsecutiveDrops - 1 {
		pub.PublishRaw("project.p1.agent.status", map[string]int{"drop": i})
		<-healthyCh
	}

	pub.mu.RLock()
	stillSubscribed := len(pub.subscribers["project.p1.agent.status"])
	pub.mu.RUnlock()
	if stillSubscribed != 2 {
		t.Fatalf("subscribers before threshold = %d, want 2", stillSubscribed)
	}

	// One more drop hits the consecutive-drops threshold: stalledCh must be evicted and closed.
	pub.PublishRaw("project.p1.agent.status", map[string]int{"drop": DefaultMaxConsecutiveDrops - 1})
	<-healthyCh

	// Drain the 64 buffered events, then confirm the channel is closed.
	for i := range DefaultSubscriberBufferSize {
		if _, ok := <-stalledCh; !ok {
			t.Fatalf("stalledCh closed prematurely after %d buffered events", i)
		}
	}
	select {
	case _, ok := <-stalledCh:
		if ok {
			t.Fatal("stalledCh received unexpected extra event instead of closing")
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("stalledCh was not closed after exceeding consecutive drop threshold")
	}

	// Calling unsubscribe after eviction must be a safe no-op.
	unsubStalled()
	if !stalledEvicted() {
		t.Fatal("stalledEvicted() = false, want true")
	}
	if healthyEvicted() {
		t.Fatal("healthyEvicted() = true, want false")
	}

	// Healthy subscriber must still receive subsequent events.
	pub.PublishRaw("project.p1.agent.status", map[string]string{"after": "eviction"})
	if _, ok := <-healthyCh; !ok {
		t.Fatal("healthyCh was unexpectedly closed")
	}

	// Drop logs must be aggregated (far fewer than 256 drop log lines), and
	// an eviction warning must be recorded.
	dropLogs := 0
	evictLogs := 0
	for _, rec := range logHandler.snapshot() {
		if rec.Level == slog.LevelDebug && strings.Contains(rec.Message, "dropped") {
			dropLogs++
		}
		if rec.Level == slog.LevelWarn && strings.Contains(rec.Message, "evicted") {
			evictLogs++
			if got := rec.Attrs["reason"]; got != ssemetrics.EvictReasonConsecutiveDrops {
				t.Errorf("eviction log reason = %v, want %q", got, ssemetrics.EvictReasonConsecutiveDrops)
			}
		}
	}
	if dropLogs != 1 {
		t.Errorf("got %d debug drop log lines for %d drops, want 1 (aggregated)", dropLogs, DefaultMaxConsecutiveDrops)
	}
	if evictLogs != 1 {
		t.Errorf("got %d warn eviction log lines, want 1", evictLogs)
	}
}

func TestChannelEventPublisher_EvictOnFullDurationAndRecovery(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	pub := NewChannelEventPublisherWithOptions(
		WithMaxConsecutiveDrops(1000),
		WithMaxFullDuration(30*time.Second),
	)
	pub.nowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	defer pub.Close()

	ch, wasEvicted, unsub := pub.SubscribeEvictable("project.p1.agent.status")
	defer unsub()

	// Fill buffer at t=0.
	for i := range DefaultSubscriberBufferSize {
		pub.PublishRaw("project.p1.agent.status", map[string]int{"seq": i})
	}

	// First drop at t=0 sets fullSince = t0.
	pub.PublishRaw("project.p1.agent.status", map[string]string{"phase": "drop1"})

	// Drop at t=20s: still under 30s, must not evict.
	advance(20 * time.Second)
	pub.PublishRaw("project.p1.agent.status", map[string]string{"phase": "drop2"})

	// Drain 2 events and publish 1: successful send must reset fullSince and consecutiveDrops.
	<-ch
	<-ch
	pub.PublishRaw("project.p1.agent.status", map[string]string{"phase": "recovered"})
	// Refill the last slot.
	pub.PublishRaw("project.p1.agent.status", map[string]string{"phase": "refill"})

	// Advance 15s (t=35s overall, > 30s since original t0) and drop: new fullSince starts at t=35s,
	// so it must NOT evict yet.
	advance(15 * time.Second)
	pub.PublishRaw("project.p1.agent.status", map[string]string{"phase": "new-stall-start"})

	// Advance 29s (t=64s, 29s since new fullSince): still under 30s, must NOT evict.
	advance(29 * time.Second)
	pub.PublishRaw("project.p1.agent.status", map[string]string{"phase": "almost-evict"})

	pub.mu.RLock()
	activeBefore := len(pub.subscribers["project.p1.agent.status"])
	pub.mu.RUnlock()
	if activeBefore != 1 {
		t.Fatalf("subscriber evicted early at 29s full duration (active=%d)", activeBefore)
	}

	// Advance 1s more (30s since new fullSince): must evict now.
	advance(time.Second)
	pub.PublishRaw("project.p1.agent.status", map[string]string{"phase": "evict-now"})

	for range DefaultSubscriberBufferSize {
		if _, ok := <-ch; !ok {
			t.Fatal("channel closed before buffered events were drained")
		}
	}
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("expected closed channel after full-duration eviction")
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("channel was not closed after exceeding maxFullDuration")
	}
	if !wasEvicted() {
		t.Fatal("wasEvicted() = false after full-duration eviction, want true")
	}
}

func TestChannelEventPublisher_AggregatedDropLogs(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	logHandler := &capturingLogHandler{}
	pub := NewChannelEventPublisherWithOptions(
		WithMaxConsecutiveDrops(500),
		WithMaxFullDuration(5*time.Minute),
		WithDropLogInterval(30*time.Second),
	)
	pub.log = slog.New(logHandler)
	pub.nowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	defer pub.Close()

	_, unsub := pub.Subscribe("project.p1.agent.status")
	defer unsub()

	for i := range DefaultSubscriberBufferSize {
		pub.PublishRaw("project.p1.agent.status", map[string]int{"seq": i})
	}

	// Drop 100 events within the first interval: only 1 debug log (for drop #1).
	for i := range 100 {
		pub.PublishRaw("project.p1.agent.status", map[string]int{"drop": i})
	}

	// Advance past the drop log interval and drop 50 more events: should emit
	// 1 more aggregated debug log carrying the 99 queued drops + 1 triggering drop = 100.
	advance(30 * time.Second)
	for i := range 50 {
		pub.PublishRaw("project.p1.agent.status", map[string]int{"drop2": i})
	}

	var dropRecs []capturedLogRecord
	for _, rec := range logHandler.snapshot() {
		if rec.Level == slog.LevelDebug && strings.Contains(rec.Message, "dropped") {
			dropRecs = append(dropRecs, rec)
		}
	}
	if len(dropRecs) != 2 {
		t.Fatalf("got %d aggregated drop logs for 150 drops across 2 intervals, want 2", len(dropRecs))
	}
	if got, ok := dropRecs[0].Attrs["dropped"].(int64); !ok || got != 1 {
		t.Errorf("first drop log dropped=%v, want 1", dropRecs[0].Attrs["dropped"])
	}
	if got, ok := dropRecs[1].Attrs["dropped"].(int64); !ok || got != 100 {
		t.Errorf("second drop log dropped=%v, want 100", dropRecs[1].Attrs["dropped"])
	}
}

func TestChannelEventPublisher_DropAndEvictionMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	rec, err := ssemetrics.New(mp)
	if err != nil {
		t.Fatalf("ssemetrics.New: %v", err)
	}

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	pub := NewChannelEventPublisherWithOptions(
		WithMaxConsecutiveDrops(5),
		WithMaxFullDuration(10*time.Second),
	)
	pub.nowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	pub.SetPublishMetrics(rec)
	defer pub.Close()

	// 1. Evict by consecutive drops.
	ch1, _, unsub1 := pub.SubscribeEvictable("project.p1.agent.status")
	defer unsub1()
	for i := range DefaultSubscriberBufferSize + 5 {
		pub.PublishRaw("project.p1.agent.status", map[string]int{"i": i})
	}
	for range DefaultSubscriberBufferSize {
		<-ch1
	}
	select {
	case _, ok := <-ch1:
		if ok {
			t.Fatal("ch1 received extra event instead of closing")
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("ch1 was not closed after consecutive drop eviction")
	}

	// 2. Evict by full duration.
	ch2, _, unsub2 := pub.SubscribeEvictable("agent.a1.status")
	defer unsub2()
	for i := range DefaultSubscriberBufferSize + 1 {
		pub.PublishRaw("agent.a1.status", map[string]int{"i": i})
	}
	advance(10 * time.Second)
	pub.PublishRaw("agent.a1.status", map[string]int{"trigger": 1})
	for range DefaultSubscriberBufferSize {
		<-ch2
	}
	select {
	case _, ok := <-ch2:
		if ok {
			t.Fatal("ch2 received extra event instead of closing")
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("ch2 was not closed after full duration eviction")
	}

	dropped := collectEventMetricCounts(t, reader, ssemetrics.MetricEventsDropped, ssemetrics.AttrSubjectClass)
	if dropped["project.agent.status"] != 5 {
		t.Errorf("dropped[project.agent.status] = %d, want 5 (all=%v)", dropped["project.agent.status"], dropped)
	}
	if dropped["agent.status"] != 2 {
		t.Errorf("dropped[agent.status] = %d, want 2 (all=%v)", dropped["agent.status"], dropped)
	}

	evicted := collectEventMetricCounts(t, reader, ssemetrics.MetricSubscribersEvicted, ssemetrics.AttrReason)
	if evicted[ssemetrics.EvictReasonConsecutiveDrops] != 1 {
		t.Errorf("evicted[consecutive_drops] = %d, want 1 (all=%v)", evicted[ssemetrics.EvictReasonConsecutiveDrops], evicted)
	}
	if evicted[ssemetrics.EvictReasonFullDuration] != 1 {
		t.Errorf("evicted[full_duration] = %d, want 1 (all=%v)", evicted[ssemetrics.EvictReasonFullDuration], evicted)
	}
}

func TestChannelEventPublisher_ConcurrentEvictUnsubscribeCloseStress(t *testing.T) {
	baseGoroutines := runtime.NumGoroutine()

	pub := NewChannelEventPublisherWithOptions(
		WithMaxConsecutiveDrops(8),
		WithMaxFullDuration(50*time.Millisecond),
		WithDropLogInterval(20*time.Millisecond),
	)
	pub.log = slog.New(&capturingLogHandler{})

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	var wg sync.WaitGroup
	var evictedCount atomic.Int64

	// Concurrent publishers hammering subjects.
	for pIdx := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; ctx.Err() == nil; i++ {
				pub.PublishRaw("project.p1.agent.status", map[string]int{"p": id, "i": i})
				if i%16 == 0 {
					runtime.Gosched()
				}
			}
		}(pIdx)
	}

	// Stalled subscribers that never read and should be evicted cleanly.
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				ch, _, unsub := pub.SubscribeEvictable("project.p1.agent.status", "project.p1.>")
				// Wait for channel to be evicted (or ctx end), then drain to observe close.
				timer := time.NewTimer(100 * time.Millisecond)
				select {
				case <-ctx.Done():
					timer.Stop()
					unsub()
					return
				case <-timer.C:
				}
				// Drain until closed or empty.
			drain:
				for {
					select {
					case _, ok := <-ch:
						if !ok {
							evictedCount.Add(1)
							break drain
						}
					default:
						break drain
					}
				}
				unsub()
			}
		}()
	}

	// Churning subscribers that subscribe, read a little, and unsubscribe concurrently.
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				ch, _, unsub := pub.SubscribeEvictable("project.p1.agent.status")
				for range 4 {
					select {
					case _, ok := <-ch:
						if !ok {
							goto done
						}
					case <-ctx.Done():
						unsub()
						return
					default:
					}
				}
			done:
				unsub()
			}
		}()
	}

	<-ctx.Done()
	// Close publisher concurrently while goroutines are finishing.
	pub.Close()
	pub.Close() // idempotent
	wg.Wait()

	if evictedCount.Load() == 0 {
		t.Log("note: stress test completed without observing a drained eviction before ctx end, checking no panics/races")
	}

	// Verify no goroutine leak from the publisher itself.
	runtime.GC()
	if after := runtime.NumGoroutine(); after > baseGoroutines+10 {
		t.Errorf("goroutine count grew from %d to %d", baseGoroutines, after)
	}
}

type blockingFlushRecorder struct {
	*httptest.ResponseRecorder
	flushes        atomic.Int32
	headersFlushed chan struct{}
	unblockFlush   chan struct{}
}

func (b *blockingFlushRecorder) Flush() {
	n := b.flushes.Add(1)
	if n == 1 {
		close(b.headersFlushed)
		return
	}
	if n == 2 {
		<-b.unblockFlush
	}
}

func TestWebEventsSSE_EvictedSubscriberEndsStreamAndReconnects(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	rec, err := ssemetrics.New(mp)
	if err != nil {
		t.Fatalf("ssemetrics.New: %v", err)
	}

	ws := newDevAuthWebServer(t)
	ws.SetEventStreamMetrics(rec)
	pub := NewChannelEventPublisherWithOptions(WithMaxConsecutiveDrops(4))
	pub.log = slog.New(&capturingLogHandler{})
	ws.SetEventPublisher(pub)
	ws.SetAuthzService(NewAuthzService(mockSuperAdminStore(DevUserID), nil))
	t.Cleanup(pub.Close)

	// 1. Open first SSE stream with a writer that stalls on the first event flush,
	// deterministically filling the 64-slot subscriber channel and triggering eviction.
	rec1 := &blockingFlushRecorder{
		ResponseRecorder: httptest.NewRecorder(),
		headersFlushed:   make(chan struct{}),
		unblockFlush:     make(chan struct{}),
	}
	req1 := httptest.NewRequest(http.MethodGet, "/events?sub=project.test.>", nil)
	handlerDone := make(chan struct{})
	go func() {
		defer close(handlerDone)
		devSignedIn(t, ws).ServeHTTP(rec1, req1)
	}()

	select {
	case <-rec1.headersFlushed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSE headers flush")
	}

	// Trigger the first event so the handler blocks inside Flush(), then fill the
	// 64-slot buffer and drop 4 consecutive events to trigger eviction.
	pub.PublishRaw("project.test.agent.status", map[string]int{"seq": -1})
	deadline := time.Now().Add(2 * time.Second)
	for rec1.flushes.Load() < 2 && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	for i := range DefaultSubscriberBufferSize + 4 {
		pub.PublishRaw("project.test.agent.status", map[string]int{"seq": i})
	}

	pub.mu.RLock()
	remaining := len(pub.subscribers["project.test.>"])
	pub.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("subscribers after eviction = %d, want 0", remaining)
	}

	// Unblock the stalled writer; the handler must drain buffered events, observe
	// the closed channel, and return cleanly with CloseEvicted.
	close(rec1.unblockFlush)
	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("evicted SSE stream handler did not exit on closed channel")
	}

	closes := collectEventMetricCounts(t, reader, ssemetrics.MetricCloses, ssemetrics.AttrReason)
	if closes[string(eventstreams.CloseEvicted)] != 1 {
		t.Errorf("sse closes[evicted] = %d, want 1 (all=%v)", closes[string(eventstreams.CloseEvicted)], closes)
	}
	if closes[string(eventstreams.ClosePublisher)] != 0 {
		t.Errorf("sse closes[publisher] = %d, want 0 before publisher Close (all=%v)", closes[string(eventstreams.ClosePublisher)], closes)
	}

	// 2. A fresh SSE client must be able to reconnect and receive new events.
	ts := httptest.NewServer(devSignedIn(t, ws))
	defer ts.Close()

	resp2, err := http.Get(ts.URL + "/events?sub=project.test.>")
	if err != nil {
		t.Fatalf("reconnect SSE connect: %v", err)
	}
	defer func() { _ = resp2.Body.Close() }()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("reconnect SSE status = %d, want 200", resp2.StatusCode)
	}

	pub.PublishRaw("project.test.agent.status", map[string]string{"reconnected": "yes"})

	gotEvent := make(chan string, 1)
	streamEOF := make(chan struct{})
	go func() {
		defer close(streamEOF)
		scanner := bufio.NewScanner(resp2.Body)
		for scanner.Scan() {
			line := scanner.Text()
			if strings.Contains(line, `"reconnected":"yes"`) {
				select {
				case gotEvent <- line:
				default:
				}
			}
		}
	}()

	select {
	case <-gotEvent:
	case <-time.After(2 * time.Second):
		t.Fatal("reconnected SSE client did not receive newly published event")
	}

	// Closing the publisher itself must still record ClosePublisher (not CloseEvicted).
	pub.Close()
	select {
	case <-streamEOF:
	case <-time.After(2 * time.Second):
		t.Fatal("reconnected SSE client did not observe EOF on publisher Close")
	}

	// Wait briefly for the server handler's defer stream.Close to run.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		closes = collectEventMetricCounts(t, reader, ssemetrics.MetricCloses, ssemetrics.AttrReason)
		if closes[string(eventstreams.ClosePublisher)] == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if closes[string(eventstreams.ClosePublisher)] != 1 {
		t.Errorf("sse closes[publisher] after pub.Close = %d, want 1 (all=%v)", closes[string(eventstreams.ClosePublisher)], closes)
	}
	if closes[string(eventstreams.CloseEvicted)] != 1 {
		t.Errorf("sse closes[evicted] after pub.Close = %d, want 1 (all=%v)", closes[string(eventstreams.CloseEvicted)], closes)
	}
}

func TestChannelEventPublisher_DefaultSubscribeNeverEvicts(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	rec, err := ssemetrics.New(mp)
	if err != nil {
		t.Fatalf("ssemetrics.New: %v", err)
	}

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	logHandler := &capturingLogHandler{}
	pub := NewChannelEventPublisherWithOptions(
		WithMaxConsecutiveDrops(4),
		WithMaxFullDuration(5*time.Second),
		WithDropLogInterval(30*time.Second),
	)
	pub.log = slog.New(logHandler)
	pub.nowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	pub.SetPublishMetrics(rec)
	defer pub.Close()

	ch, unsub := pub.Subscribe("project.p1.agent.status")
	defer unsub()

	// Fill the buffer and drop far past both consecutive-drops and full-duration thresholds.
	for i := range DefaultSubscriberBufferSize + 20 {
		pub.PublishRaw("project.p1.agent.status", map[string]int{"i": i})
	}
	advance(2 * time.Minute)
	pub.PublishRaw("project.p1.agent.status", map[string]string{"late": "drop"})

	pub.mu.RLock()
	active := len(pub.subscribers["project.p1.agent.status"])
	pub.mu.RUnlock()
	if active != 1 {
		t.Fatalf("default Subscribe subscriber count = %d, want 1 (must never be evicted)", active)
	}

	// Drain buffer and verify subsequent events still arrive.
	for range DefaultSubscriberBufferSize {
		if _, ok := <-ch; !ok {
			t.Fatal("default Subscribe channel closed unexpectedly")
		}
	}
	pub.PublishRaw("project.p1.agent.status", map[string]string{"after": "stall"})
	select {
	case evt, ok := <-ch:
		if !ok {
			t.Fatal("default Subscribe channel closed after stall")
		}
		if !strings.Contains(string(evt.Data), `"after":"stall"`) {
			t.Fatalf("unexpected post-stall event: %s", evt.Data)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("default Subscribe did not receive post-stall event")
	}

	dropped := collectEventMetricCounts(t, reader, ssemetrics.MetricEventsDropped, ssemetrics.AttrSubjectClass)
	if dropped["project.agent.status"] != 21 {
		t.Errorf("dropped[project.agent.status] = %d, want 21", dropped["project.agent.status"])
	}
	evicted := collectEventMetricCounts(t, reader, ssemetrics.MetricSubscribersEvicted, ssemetrics.AttrReason)
	if len(evicted) != 0 {
		t.Errorf("evicted metrics = %v, want empty for non-evictable Subscribe", evicted)
	}
}

func TestChannelEventPublisher_EvictRecheckSkipsRecoveredSubscriber(t *testing.T) {
	pub := NewChannelEventPublisherWithOptions(
		WithMaxConsecutiveDrops(4),
		WithMaxFullDuration(30*time.Second),
	)
	pub.log = slog.New(&capturingLogHandler{})
	defer pub.Close()

	ch, wasEvicted, unsub := pub.SubscribeEvictable("project.p1.agent.status")
	defer unsub()

	// Grab the registered subscriber and simulate the race window between
	// fanOut releasing RLock and evictSubscribers acquiring Lock:
	// fill buffer + 3 drops, then drain 1 and publish 1 so the subscriber
	// recovers (consecutiveDrops=0, fullSince=zero).
	for i := range DefaultSubscriberBufferSize + 3 {
		pub.PublishRaw("project.p1.agent.status", map[string]int{"i": i})
	}
	pub.mu.RLock()
	sub := pub.subscribers["project.p1.agent.status"][0]
	pub.mu.RUnlock()

	// Drain one slot and publish a fresh event to reset drop tracking.
	<-ch
	pub.PublishRaw("project.p1.agent.status", map[string]string{"recovered": "yes"})

	// Now invoke evictSubscribers with a stale candidate queued before recovery.
	pub.evictSubscribers([]evictionCandidate{{
		sub:    sub,
		reason: ssemetrics.EvictReasonConsecutiveDrops,
	}})

	if wasEvicted() {
		t.Fatal("recovered subscriber was evicted despite write-lock recheck")
	}
	pub.mu.RLock()
	active := len(pub.subscribers["project.p1.agent.status"])
	pub.mu.RUnlock()
	if active != 1 {
		t.Fatalf("subscribers after skipped eviction = %d, want 1", active)
	}

	// Drain buffered events and confirm channel stays open and receives new events.
	for range DefaultSubscriberBufferSize {
		if _, ok := <-ch; !ok {
			t.Fatal("recovered subscriber channel closed unexpectedly")
		}
	}
	pub.PublishRaw("project.p1.agent.status", map[string]string{"after": "recheck"})
	select {
	case evt, ok := <-ch:
		if !ok || !strings.Contains(string(evt.Data), `"after":"recheck"`) {
			t.Fatalf("expected post-recheck event, got ok=%v data=%s", ok, evt.Data)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("timed out waiting for event on recovered subscriber")
	}
}

func TestChannelEventPublisher_FanOutPanicDoesNotLeakRLock(t *testing.T) {
	pub := NewChannelEventPublisher()
	pub.log = slog.New(&capturingLogHandler{})
	defer pub.Close()

	_, unsub := pub.Subscribe("project.p1.agent.status")
	defer unsub()

	// Fill the buffer so the next publish enters the drop branch and calls pub.now().
	for i := range DefaultSubscriberBufferSize {
		pub.PublishRaw("project.p1.agent.status", map[string]int{"i": i})
	}

	pub.nowFn = func() time.Time {
		panic("simulated panic under RLock")
	}

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		pub.PublishRaw("project.p1.agent.status", map[string]string{"trigger": "panic"})
	}()
	if recovered == nil {
		t.Fatal("expected panic from nowFn during fanOut")
	}

	// Reset nowFn and verify write-lock operations (Subscribe/Close) do not deadlock.
	pub.nowFn = nil
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, unsub2 := pub.Subscribe("project.p1.agent.status")
		unsub2()
		pub.Close()
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("deadlock after panic in fanOut: RLock was leaked")
	}
}

// newStallingStore returns a *hubstorefakes.HookStore whose first intercepted
// call signals firstEntered and blocks until releaseFirst is closed, and sends
// matching sentinel IDs ("agent-after-stall") on sentinel.
func newStallingStore() (st *hubstorefakes.HookStore, firstEntered chan struct{}, releaseFirst chan struct{}, sentinel chan string) {
	firstEntered = make(chan struct{})
	releaseFirst = make(chan struct{})
	sentinel = make(chan string, 1)
	var firstOnce sync.Once
	gate := func(id string) {
		firstOnce.Do(func() {
			close(firstEntered)
			<-releaseFirst
		})
		if id == "agent-after-stall" {
			select {
			case sentinel <- id:
			default:
			}
		}
	}
	st = &hubstorefakes.HookStore{
		OnGetNotificationSubscriptions: func(_ context.Context, agentID string) ([]store.NotificationSubscription, error) {
			gate(agentID)
			return nil, nil
		},
		OnGetNotificationSubscriptionsByProjectScope: func(_ context.Context, _ string) ([]store.NotificationSubscription, error) {
			return nil, nil
		},
		OnListAgents: func(_ context.Context, _ store.AgentFilter, _ store.ListOptions) (*store.ListResult[store.Agent], error) {
			return &store.ListResult[store.Agent]{}, nil
		},
		OnGetAgent: func(_ context.Context, id string) (*store.Agent, error) {
			gate(id)
			return nil, store.ErrNotFound
		},
		OnListWaitingFiresForTarget: func(_ context.Context, targetID string, _ int) ([]string, error) {
			gate(targetID)
			return nil, nil
		},
	}
	return st, firstEntered, releaseFirst, sentinel
}

func waitSubscriberDrained(t *testing.T, pub *ChannelEventPublisher, pattern string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		pub.mu.RLock()
		subs := pub.subscribers[pattern]
		drained := len(subs) == 1 && len(subs[0].ch) == 0
		pub.mu.RUnlock()
		if drained {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %q subscriber to drain", pattern)
}

func TestNotificationDispatcher_SurvivesStallAndProcessesLaterEvents(t *testing.T) {
	pub := NewChannelEventPublisher()
	pub.log = slog.New(&capturingLogHandler{})
	defer pub.Close()

	st, firstEntered, releaseFirst, sentinel := newStallingStore()
	nd := NewNotificationDispatcher(st, pub, func() AgentDispatcher { return nil }, slog.New(&capturingLogHandler{}))
	nd.Start()
	defer nd.Stop()

	// 1. Trigger and block the first store call.
	pub.PublishRaw("project.p1.agent.status", AgentStatusEvent{
		AgentID:   "agent-0",
		ProjectID: "p1",
		Phase:     string(state.PhaseRunning),
		Activity:  string(state.ActivityWaitingForInput),
	})
	select {
	case <-firstEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for NotificationDispatcher first store call")
	}

	// 2. Publish 64 (buffer) + 256 (DefaultMaxConsecutiveDrops) + 5 events while blocked.
	for i := range DefaultSubscriberBufferSize + DefaultMaxConsecutiveDrops + 5 {
		pub.PublishRaw("project.p1.agent.status", AgentStatusEvent{
			AgentID:   "agent-burst",
			ProjectID: "p1",
			Phase:     string(state.PhaseRunning),
			Activity:  string(state.ActivityWaitingForInput),
			Detail:    &AgentDetail{CurrentTurns: i},
		})
	}

	// 3. Release the block; the dispatcher must still be subscribed and drain its buffer.
	close(releaseFirst)

	pub.mu.RLock()
	remaining := len(pub.subscribers["project.*.agent.status"])
	pub.mu.RUnlock()
	if remaining != 1 {
		t.Fatalf("NotificationDispatcher subscribers after stall = %d, want 1", remaining)
	}
	waitSubscriberDrained(t, pub, "project.*.agent.status")

	// 4. Publish a post-stall sentinel event and verify the dispatcher processes it.
	pub.PublishRaw("project.p1.agent.status", AgentStatusEvent{
		AgentID:   "agent-after-stall",
		ProjectID: "p1",
		Phase:     string(state.PhaseRunning),
		Activity:  string(state.ActivityWaitingForInput),
	})
	select {
	case <-sentinel:
	case <-time.After(2 * time.Second):
		t.Fatal("NotificationDispatcher did not process post-stall event")
	}
}

func TestLifecycleHookEvaluator_SurvivesStallAndProcessesLaterEvents(t *testing.T) {
	pub := NewChannelEventPublisher()
	pub.log = slog.New(&capturingLogHandler{})
	defer pub.Close()

	st, firstEntered, releaseFirst, sentinel := newStallingStore()
	eval := NewLifecycleHookEvaluator(st, pub, nil, slog.New(&capturingLogHandler{}))
	eval.Start()
	defer eval.Stop()

	pub.PublishRaw("project.p1.agent.status", AgentStatusEvent{
		AgentID:   "agent-0",
		ProjectID: "p1",
		Phase:     string(state.PhaseStopped),
	})
	select {
	case <-firstEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for LifecycleHookEvaluator first store call")
	}

	for i := range DefaultSubscriberBufferSize + DefaultMaxConsecutiveDrops + 5 {
		pub.PublishRaw("project.p1.agent.status", AgentStatusEvent{
			AgentID:   "agent-burst",
			ProjectID: "p1",
			Phase:     string(state.PhaseStopped),
			Detail:    &AgentDetail{CurrentTurns: i},
		})
	}

	close(releaseFirst)

	pub.mu.RLock()
	statusSubs := len(pub.subscribers["project.*.agent.status"])
	deletedSubs := len(pub.subscribers["project.*.agent.deleted"])
	pub.mu.RUnlock()
	if statusSubs != 1 || deletedSubs != 1 {
		t.Fatalf("LifecycleHookEvaluator subscribers after stall: status=%d deleted=%d, want 1/1", statusSubs, deletedSubs)
	}
	waitSubscriberDrained(t, pub, "project.*.agent.status")

	pub.PublishRaw("project.p1.agent.status", AgentStatusEvent{
		AgentID:   "agent-after-stall",
		ProjectID: "p1",
		Phase:     string(state.PhaseStopped),
	})
	select {
	case <-sentinel:
	case <-time.After(2 * time.Second):
		t.Fatal("LifecycleHookEvaluator did not process post-stall event")
	}
}

func TestMessageBrokerProxy_SurvivesStallAndProcessesLaterEvents(t *testing.T) {
	pub := NewChannelEventPublisher()
	pub.log = slog.New(&capturingLogHandler{})
	defer pub.Close()

	st, firstEntered, releaseFirst, sentinel := newStallingStore()
	bus := eventbus.NewInProcessEventBus(slog.New(&capturingLogHandler{}))
	defer func() { _ = bus.Close() }()

	proxy := NewMessageBrokerProxy(bus, st, pub, func() AgentDispatcher { return nil }, slog.New(&capturingLogHandler{}))
	proxy.Start()
	defer proxy.Stop()

	pub.PublishRaw("project.p1.agent.created", AgentCreatedEvent{
		AgentID:   "agent-0",
		ProjectID: "p1",
		Slug:      "agent-0",
	})
	select {
	case <-firstEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for MessageBrokerProxy first store call")
	}

	for range DefaultSubscriberBufferSize + DefaultMaxConsecutiveDrops + 5 {
		pub.PublishRaw("project.p1.agent.created", AgentCreatedEvent{
			AgentID:   "agent-burst",
			ProjectID: "p1",
			Slug:      "agent-burst",
		})
	}

	close(releaseFirst)

	pub.mu.RLock()
	remaining := len(pub.subscribers["project.>.agent.created"])
	pub.mu.RUnlock()
	if remaining != 1 {
		t.Fatalf("MessageBrokerProxy subscribers after stall = %d, want 1", remaining)
	}
	waitSubscriberDrained(t, pub, "project.>.agent.created")

	pub.PublishRaw("project.p1.agent.created", AgentCreatedEvent{
		AgentID:   "agent-after-stall",
		ProjectID: "p1",
		Slug:      "agent-after-stall",
	})
	select {
	case <-sentinel:
	case <-time.After(2 * time.Second):
		t.Fatal("MessageBrokerProxy did not process post-stall event")
	}
}

func TestTriggerAgentStatusNudger_SurvivesStallAndProcessesLaterEvents(t *testing.T) {
	pub := NewChannelEventPublisher()
	pub.log = slog.New(&capturingLogHandler{})
	defer pub.Close()

	st, firstEntered, releaseFirst, sentinel := newStallingStore()
	exp, ok := experiments.Default().Lookup(experiments.Triggers)
	if !ok {
		t.Fatalf("experiment %q not in default registry", experiments.Triggers)
	}
	exp.Default = true
	reg, err := experiments.NewRegistry([]experiments.Experiment{exp}, nil)
	if err != nil {
		t.Fatalf("experiments.NewRegistry: %v", err)
	}
	srv := &Server{
		store:       st,
		events:      pub,
		experiments: reg,
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.runTriggerAgentStatusNudger(ctx, &durablequeue.StoreQueue{})
	}()
	defer func() {
		cancel()
		<-done
	}()

	// Wait for the nudger goroutine to register its subscription.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		pub.mu.RLock()
		n := len(pub.subscribers["project.*.agent.status"])
		pub.mu.RUnlock()
		if n == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	pub.PublishRaw("project.p1.agent.status", AgentStatusEvent{
		AgentID:   "agent-0",
		ProjectID: "p1",
		Phase:     string(state.PhaseRunning),
	})
	select {
	case <-firstEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for trigger nudger first store call")
	}

	for i := range DefaultSubscriberBufferSize + DefaultMaxConsecutiveDrops + 5 {
		pub.PublishRaw("project.p1.agent.status", AgentStatusEvent{
			AgentID:   "agent-burst",
			ProjectID: "p1",
			Phase:     string(state.PhaseRunning),
			Detail:    &AgentDetail{CurrentTurns: i},
		})
	}

	close(releaseFirst)

	pub.mu.RLock()
	remaining := len(pub.subscribers["project.*.agent.status"])
	pub.mu.RUnlock()
	if remaining != 1 {
		t.Fatalf("trigger nudger subscribers after stall = %d, want 1", remaining)
	}
	waitSubscriberDrained(t, pub, "project.*.agent.status")

	pub.PublishRaw("project.p1.agent.status", AgentStatusEvent{
		AgentID:   "agent-after-stall",
		ProjectID: "p1",
		Phase:     string(state.PhaseRunning),
	})
	select {
	case <-sentinel:
	case <-time.After(2 * time.Second):
		t.Fatal("trigger nudger did not process post-stall event")
	}
}

type forwardingEvictableWrapper struct {
	*ChannelEventPublisher
	calls int
}

func (w *forwardingEvictableWrapper) SubscribeEvictable(patterns ...string) (<-chan Event, func() bool, func()) {
	w.calls++
	return w.ChannelEventPublisher.SubscribeEvictable(patterns...)
}

type nonEvictableWrapper struct {
	EventPublisher
}

func TestSubscribeEvictable_ForwardingAndFallback(t *testing.T) {
	pub := NewChannelEventPublisherWithOptions(WithMaxConsecutiveDrops(4))
	pub.log = slog.New(&capturingLogHandler{})
	defer pub.Close()

	// 1. A wrapper that forwards EvictableEventPublisher keeps eviction enabled.
	fwd := &forwardingEvictableWrapper{ChannelEventPublisher: pub}
	ch1, wasEvicted1, unsub1 := subscribeEvictable(fwd, "project.p1.agent.status")
	defer unsub1()
	if fwd.calls != 1 {
		t.Fatalf("forwarding wrapper SubscribeEvictable calls = %d, want 1", fwd.calls)
	}
	for i := range DefaultSubscriberBufferSize + 4 {
		pub.PublishRaw("project.p1.agent.status", map[string]int{"i": i})
	}
	for range DefaultSubscriberBufferSize {
		<-ch1
	}
	if _, ok := <-ch1; ok {
		t.Fatal("forwarded evictable subscription was not closed on eviction")
	}
	if !wasEvicted1() {
		t.Fatal("forwarded evictable subscription reported wasEvicted=false, want true")
	}

	// 2. A publisher that does not implement EvictableEventPublisher falls back
	// to drop-only Subscribe with wasEvicted returning false.
	plain := &nonEvictableWrapper{EventPublisher: pub}
	ch2, wasEvicted2, unsub2 := subscribeEvictable(plain, "project.p2.agent.status")
	defer unsub2()
	for i := range DefaultSubscriberBufferSize + 10 {
		pub.PublishRaw("project.p2.agent.status", map[string]int{"i": i})
	}
	if wasEvicted2() {
		t.Fatal("non-evictable fallback reported wasEvicted=true, want false")
	}
	pub.mu.RLock()
	remaining := len(pub.subscribers["project.p2.agent.status"])
	pub.mu.RUnlock()
	if remaining != 1 {
		t.Fatalf("non-evictable fallback subscribers = %d, want 1", remaining)
	}
	for range DefaultSubscriberBufferSize {
		<-ch2
	}
}

func TestChannelEventPublisher_OverlappingPatternsDeduplicated(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	rec, err := ssemetrics.New(mp)
	if err != nil {
		t.Fatalf("ssemetrics.New: %v", err)
	}

	const maxDrops = 5
	pub := NewChannelEventPublisherWithOptions(
		WithMaxConsecutiveDrops(maxDrops),
		WithMaxFullDuration(5*time.Minute),
	)
	pub.log = slog.New(&capturingLogHandler{})
	pub.SetPublishMetrics(rec)
	defer pub.Close()

	// Subscribe with overlapping and duplicate patterns that all match
	// "project.p1.agent.status".
	ch, wasEvicted, unsub := pub.SubscribeEvictable(
		"project.p1.agent.status",
		"project.p1.>",
		"project.p1.>",
	)
	defer unsub()

	// 1. Healthy delivery: a single publish must deliver exactly once.
	pub.PublishRaw("project.p1.agent.status", map[string]int{"seq": 0})
	select {
	case <-ch:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("expected event on overlapping subscription")
	}
	select {
	case extra := <-ch:
		t.Fatalf("received duplicate event on overlapping subscription: %+v", extra)
	default:
	}

	// 2. Fill the entire buffer with exactly DefaultSubscriberBufferSize publishes.
	for i := range DefaultSubscriberBufferSize {
		pub.PublishRaw("project.p1.agent.status", map[string]int{"fill": i})
	}
	if got := len(ch); got != DefaultSubscriberBufferSize {
		t.Fatalf("buffer len after %d publishes = %d, want %d", DefaultSubscriberBufferSize, got, DefaultSubscriberBufferSize)
	}
	if dropped := collectEventMetricCounts(t, reader, ssemetrics.MetricEventsDropped, ssemetrics.AttrSubjectClass); dropped["project.agent.status"] != 0 {
		t.Fatalf("dropped after exact buffer fill = %d, want 0 (duplicate sends overfilled buffer)", dropped["project.agent.status"])
	}

	// 3. Publish maxDrops-1 more events: must count as maxDrops-1 drops and NOT evict prematurely.
	for i := range maxDrops - 1 {
		pub.PublishRaw("project.p1.agent.status", map[string]int{"drop": i})
	}
	if wasEvicted() {
		t.Fatalf("evicted prematurely after %d drops (threshold %d)", maxDrops-1, maxDrops)
	}
	if dropped := collectEventMetricCounts(t, reader, ssemetrics.MetricEventsDropped, ssemetrics.AttrSubjectClass); dropped["project.agent.status"] != maxDrops-1 {
		t.Fatalf("dropped after %d publishes = %d, want %d", maxDrops-1, dropped["project.agent.status"], maxDrops-1)
	}

	// 4. One more publish hits maxDrops and evicts the subscriber cleanly.
	pub.PublishRaw("project.p1.agent.status", map[string]int{"drop": maxDrops - 1})
	for range DefaultSubscriberBufferSize {
		if _, ok := <-ch; !ok {
			t.Fatal("channel closed before buffered events were drained")
		}
	}
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("expected closed channel after eviction")
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("channel was not closed after reaching consecutive drop threshold")
	}
	if !wasEvicted() {
		t.Fatal("wasEvicted() = false after eviction, want true")
	}
	if dropped := collectEventMetricCounts(t, reader, ssemetrics.MetricEventsDropped, ssemetrics.AttrSubjectClass); dropped["project.agent.status"] != maxDrops {
		t.Fatalf("final dropped count = %d, want %d", dropped["project.agent.status"], maxDrops)
	}
	if evicted := collectEventMetricCounts(t, reader, ssemetrics.MetricSubscribersEvicted, ssemetrics.AttrReason); evicted[ssemetrics.EvictReasonConsecutiveDrops] != 1 {
		t.Fatalf("evicted count = %d, want 1", evicted[ssemetrics.EvictReasonConsecutiveDrops])
	}

	pub.mu.RLock()
	remExact := len(pub.subscribers["project.p1.agent.status"])
	remWild := len(pub.subscribers["project.p1.>"])
	pub.mu.RUnlock()
	if remExact != 0 || remWild != 0 {
		t.Fatalf("remaining subscribers after eviction: exact=%d wildcard=%d, want 0, 0", remExact, remWild)
	}
}
