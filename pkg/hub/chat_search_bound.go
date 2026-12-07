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
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// Chat search bounds (ptone/scion#7586, chat search design v3 section 6.2).
// One search must never stall the hub: each search has a hard time limit,
// a principal runs at most one search at a time, and a small hub-wide cap
// applies.
const (
	// DefaultChatSearchMaxConcurrent is the configured default of the
	// hub-wide cap, on both backends (design v4 erratum E1). On SQLite it is
	// also the search reader's connection cap (entc.SQLiteSearchReaderMaxOpen),
	// so a search never queues for a connection. On Postgres the effective
	// cap is clamped to a quarter of the shared pool (EffectiveChatSearchCap).
	DefaultChatSearchMaxConcurrent = 2
	// ChatSearchMaxQueryRunes is the longest accepted search term.
	ChatSearchMaxQueryRunes = 256
	// chatSearchSlowThreshold is the duration from which a search that
	// succeeded still writes the slow-search log line.
	chatSearchSlowThreshold = 500 * time.Millisecond
	// pgQueryCanceled is SQLSTATE 57014 (query_canceled): a statement
	// stopped by statement_timeout or a cancel request.
	pgQueryCanceled = "57014"
)

// Chat search outcomes, the metric's outcome attribute. A busy refusal ran
// no search and is counted in its own counter, not in the duration histogram.
const (
	chatSearchOutcomeOK        = "ok"
	chatSearchOutcomeTimeout   = "timeout"
	chatSearchOutcomeCanceled  = "canceled"  // the client went away (the UI aborts superseded searches)
	chatSearchOutcomePreempted = "preempted" // superseded by a newer search from the same principal
	chatSearchOutcomeError     = "error"
)

// chatSearchKey identifies a search request for per-principal deduplication
// (joining an identical in-flight search). Two searches by the same principal
// match iff they have the same key and both are joinable.
type chatSearchKey struct {
	query           string
	conversationKey string
	projectID       string
	cursor          string
	limit           int
	credentialID    string
}

// chatSearchFlightResult holds the outcome of a completed search flight so
// any joined caller can write the exact same HTTP response.
type chatSearchFlightResult struct {
	write     func(http.ResponseWriter)
	preempted bool
	canceled  bool
}

type searchAcquireStatus int

const (
	searchAcquired  searchAcquireStatus = iota // caller owns the flight and holds a gate slot
	searchJoined                               // caller joined an identical in-flight search
	searchBusy                                 // hub-wide cap is full (other principals hold all slots)
	searchCanceled                             // caller's context ended while waiting to take over its slot
	searchPreempted                            // flight was superseded while waiting to take over its slot
)

type searchFlight struct {
	principal string
	key       chatSearchKey
	canJoin   bool

	// ctx is the flight's execution context (detached from any single caller's
	// cancellation so joined callers keep the search alive if the owner leaves).
	ctx    context.Context
	cancel context.CancelFunc

	// preempted is set before cancel when a newer search from the same
	// principal supersedes this flight.
	preempted atomic.Bool

	// done is closed after result is written and any held gate slot is released.
	done   chan struct{}
	result *chatSearchFlightResult

	// waiters is guarded by searchGate.mu: active callers attached to this flight.
	waiters int
}

// searchGate bounds concurrent chat searches: at most cap searches hub-wide,
// and at most one running search per principal. When the same principal starts
// a new search while one is in flight:
//   - If the query, scope, cursor, limit and credential match (and both are
//     joinable), the caller joins the in-flight search and receives its result.
//   - Otherwise, the in-flight search is canceled (preempted) and the new
//     search waits for it to unwind before taking a slot, preserving the
//     per-user concurrency limit of one.
//
// If the hub-wide cap is full (held by other principals), the caller is
// refused immediately (429) without queueing.
type searchGate struct {
	slots chan struct{}

	mu         sync.Mutex
	inFlight   map[string]*searchFlight
	activeSlot map[string]<-chan struct{}
}

func newSearchGate(capacity int) *searchGate {
	if capacity < 1 {
		capacity = 1
	}
	return &searchGate{
		slots:      make(chan struct{}, capacity),
		inFlight:   make(map[string]*searchFlight),
		activeSlot: make(map[string]<-chan struct{}),
	}
}

// acquire obtains a search slot for principal, joins an identical in-flight
// search, or preempts a different in-flight search by the same principal.
//
// When status is searchAcquired or searchJoined, the returned finish func must
// be called exactly once (with the flight result for searchAcquired, or nil
// for searchJoined).
func (g *searchGate) acquire(reqCtx context.Context, principal string, key chatSearchKey, canJoin bool) (*searchFlight, searchAcquireStatus, func(*chatSearchFlightResult)) {
	if reqCtx.Err() != nil {
		return nil, searchCanceled, nil
	}

	g.mu.Lock()
	if prev := g.inFlight[principal]; prev != nil {
		if prev.canJoin && canJoin && prev.key == key && prev.waiters > 0 && prev.ctx.Err() == nil {
			prev.waiters++
			g.mu.Unlock()
			var leaveOnce sync.Once
			leave := func(_ *chatSearchFlightResult) {
				leaveOnce.Do(func() {
					g.mu.Lock()
					prev.waiters--
					shouldCancel := prev.waiters == 0
					g.mu.Unlock()
					if shouldCancel {
						prev.cancel()
					}
				})
			}
			return prev, searchJoined, leave
		}
		// Different query/scope (or non-joinable): preempt the previous flight.
		// If the previous flight is already unwinding because all waiters left
		// or its context ended, keep its canceled outcome rather than marking
		// it preempted.
		if prev.waiters > 0 && prev.ctx.Err() == nil {
			prev.preempted.Store(true)
		}
		prev.cancel()
	}

	fCtx, fCancel := context.WithCancel(context.WithoutCancel(reqCtx))
	f := &searchFlight{
		principal: principal,
		key:       key,
		canJoin:   canJoin,
		ctx:       fCtx,
		cancel:    fCancel,
		done:      make(chan struct{}),
		waiters:   1,
	}
	g.inFlight[principal] = f

	waitFor := g.activeSlot[principal]
	if waitFor == nil {
		select {
		case g.slots <- struct{}{}:
			slotDone := make(chan struct{})
			g.activeSlot[principal] = slotDone
			g.mu.Unlock()
			stopWatch := g.watchCaller(reqCtx, f)
			return f, searchAcquired, g.makeFinish(principal, f, slotDone, stopWatch)
		default:
			delete(g.inFlight, principal)
			g.mu.Unlock()
			fCancel()
			close(f.done)
			return nil, searchBusy, nil
		}
	}
	g.mu.Unlock()

	stopWatch := g.watchCaller(reqCtx, f)
	for {
		select {
		case <-waitFor:
		case <-f.ctx.Done():
			stopWatch()
			g.mu.Lock()
			if g.inFlight[principal] == f {
				delete(g.inFlight, principal)
			}
			g.mu.Unlock()
			fCancel()
			if f.preempted.Load() {
				f.result = &chatSearchFlightResult{preempted: true, write: writeChatSearchPreempted}
				close(f.done)
				return f, searchPreempted, nil
			}
			f.result = &chatSearchFlightResult{canceled: true}
			close(f.done)
			return f, searchCanceled, nil
		}

		g.mu.Lock()
		if f.ctx.Err() != nil {
			if g.inFlight[principal] == f {
				delete(g.inFlight, principal)
			}
			g.mu.Unlock()
			stopWatch()
			fCancel()
			if f.preempted.Load() {
				f.result = &chatSearchFlightResult{preempted: true, write: writeChatSearchPreempted}
				close(f.done)
				return f, searchPreempted, nil
			}
			f.result = &chatSearchFlightResult{canceled: true}
			close(f.done)
			return f, searchCanceled, nil
		}
		if nextWait := g.activeSlot[principal]; nextWait != nil {
			waitFor = nextWait
			g.mu.Unlock()
			continue
		}
		select {
		case g.slots <- struct{}{}:
			slotDone := make(chan struct{})
			g.activeSlot[principal] = slotDone
			g.mu.Unlock()
			return f, searchAcquired, g.makeFinish(principal, f, slotDone, stopWatch)
		default:
			if g.inFlight[principal] == f {
				delete(g.inFlight, principal)
			}
			g.mu.Unlock()
			stopWatch()
			fCancel()
			f.result = &chatSearchFlightResult{write: writeChatSearchBusy}
			close(f.done)
			return f, searchBusy, nil
		}
	}
}

func (g *searchGate) watchCaller(reqCtx context.Context, f *searchFlight) func() {
	var once sync.Once
	drop := func() {
		once.Do(func() {
			g.mu.Lock()
			f.waiters--
			shouldCancel := f.waiters == 0
			g.mu.Unlock()
			if shouldCancel {
				f.cancel()
			}
		})
	}
	stop := context.AfterFunc(reqCtx, drop)
	return func() {
		stop()
		drop()
	}
}

func (g *searchGate) makeFinish(principal string, f *searchFlight, slotDone chan struct{}, stopWatch func()) func(*chatSearchFlightResult) {
	var once sync.Once
	return func(res *chatSearchFlightResult) {
		once.Do(func() {
			f.result = res
			g.mu.Lock()
			if g.inFlight[principal] == f {
				delete(g.inFlight, principal)
			}
			if g.activeSlot[principal] == slotDone {
				delete(g.activeSlot, principal)
			}
			<-g.slots
			close(slotDone)
			close(f.done)
			g.mu.Unlock()
			stopWatch()
			f.cancel()
		})
	}
}

// chatSearchBackend names the backend of a web chat store for the metric
// and log: "postgres" or "sqlite".
func chatSearchBackend(wcs WebChatStore) string {
	if _, ok := wcs.(*pgWebChatStore); ok {
		return "postgres"
	}
	return "sqlite"
}

// EffectiveChatSearchCap returns the hub-wide search cap for a backend
// ("sqlite" or "postgres"), and whether the Postgres clamp lowered the
// configured value (design v4 erratum E1). configured <= 0 means the default
// (DefaultChatSearchMaxConcurrent). On Postgres, search shares the hub's main
// pool of poolMaxOpen connections, so the cap is
// max(1, min(configured, floor(poolMaxOpen / 4))): searches hold at most a
// quarter of the pool and always at least one connection. poolMaxOpen <= 0
// (unknown) is read as the hub's default Postgres pool of 5, the value
// config.applyDatabasePoolDefaults sets. On SQLite search has its own
// read-only handle, so there is no clamp.
func EffectiveChatSearchCap(configured int, backend string, poolMaxOpen int) (effective int, clamped bool) {
	if configured <= 0 {
		configured = DefaultChatSearchMaxConcurrent
	}
	if backend != "postgres" {
		return configured, false
	}
	if poolMaxOpen <= 0 {
		poolMaxOpen = 5
	}
	limit := poolMaxOpen / 4
	if limit < 1 {
		limit = 1
	}
	if configured > limit {
		return limit, true
	}
	return configured, false
}

// ChatSearchCapStartupLine returns the one startup log line for a clamped
// Postgres search cap (numbers only), and false when the clamp did not lower
// the configured value.
func ChatSearchCapStartupLine(configured int, backend string, poolMaxOpen int) (string, bool) {
	effective, clamped := EffectiveChatSearchCap(configured, backend, poolMaxOpen)
	if !clamped {
		return "", false
	}
	if configured <= 0 {
		configured = DefaultChatSearchMaxConcurrent
	}
	return fmt.Sprintf("Chat search: max_concurrent %d lowered to %d (a quarter of the Postgres pool of %d)", configured, effective, poolMaxOpen), true
}

// chatSearchGateFor returns the hub's search gate, built on first use with
// the effective cap for the store's backend.
func (s *Server) chatSearchGateFor(wcs WebChatStore) *searchGate {
	s.chatSearchGateOnce.Do(func() {
		capacity, _ := EffectiveChatSearchCap(s.config.ChatSearchMaxConcurrent, chatSearchBackend(wcs), s.config.DatabaseMaxOpenConns)
		s.chatSearchGate = newSearchGate(capacity)
	})
	return s.chatSearchGate
}

// chatSearchTimeout returns the configured search time limit.
func (s *Server) chatSearchTimeout() time.Duration {
	if s.config.ChatSearchTimeout > 0 {
		return s.config.ChatSearchTimeout
	}
	return DefaultChatSearchTimeout
}

// writeChatSearchTimeout writes the answer to a search that passed its time
// limit. Chat search and the Decisions search (design D9) share it.
func writeChatSearchTimeout(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable, "SEARCH_TIMEOUT",
		"Search took too long. Try a longer phrase or search one space.", nil)
}

// writeChatSearchBusy writes the 429 response when the hub-wide search cap is
// full.
func writeChatSearchBusy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	writeError(w, http.StatusTooManyRequests, "SEARCH_BUSY",
		"Another search is still running. Try again in a moment.", nil)
}

// writeChatSearchPreempted writes the 409 response when a search was
// superseded by a newer search from the same principal and the original client
// is still connected.
func writeChatSearchPreempted(w http.ResponseWriter) {
	writeError(w, http.StatusConflict, "SEARCH_PREEMPTED",
		"Search was superseded by a newer search.", nil)
}

// isChatSearchTimeout reports whether a search failed because its time
// limit passed: the context deadline (SQLite interrupt, or a client-side
// wait) or Postgres statement_timeout (SQLSTATE 57014).
func isChatSearchTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgQueryCanceled
}

// chatSearchShape describes one search for the slow-search log line and the
// metric. It never holds the term, a conversation key, a user ID or a
// project ID (design v3 section 6.5): only sizes, counts and labels.
type chatSearchShape struct {
	backend      string
	path         string // "like" in Phase 1
	scope        string // "conversation", "project" or "all"
	projectCount int
	termLen      int // in runes
	results      int
	hasCursor    bool
	outcome      string
	duration     time.Duration
}

// OTelChatSearchMetrics records hub_chat_search_duration_seconds, a
// histogram of every search that ran (attributes backend, path, scope and
// outcome: ok, timeout, canceled, preempted or error), and
// hub_chat_search_busy_total, a counter of searches refused by the gate
// (attribute backend).
type OTelChatSearchMetrics struct {
	duration metric.Float64Histogram
	busy     metric.Int64Counter
}

// NewOTelChatSearchMetrics creates the histogram. The OTel name
// hub.chat.search.duration with unit "s" is exported to Prometheus as
// hub_chat_search_duration_seconds.
func NewOTelChatSearchMetrics(mp metric.MeterProvider) (*OTelChatSearchMetrics, error) {
	if mp == nil {
		return nil, errors.New("otel chat search metrics: nil MeterProvider")
	}
	h, err := mp.Meter(instrumentationScope).Float64Histogram("hub.chat.search.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Duration of web chat searches."),
		metric.WithExplicitBucketBoundaries(0.01, 0.05, 0.1, 0.25, 0.5, 1, 2, 3, 5, 10))
	if err != nil {
		return nil, err
	}
	b, err := mp.Meter(instrumentationScope).Int64Counter("hub.chat.search.busy",
		metric.WithUnit("{search}"),
		metric.WithDescription("Web chat searches refused because the search gate was full."))
	if err != nil {
		return nil, err
	}
	return &OTelChatSearchMetrics{duration: h, busy: b}, nil
}

// SetChatSearchMetrics wires the search histogram. Until it is set, searches
// are only logged.
func (s *Server) SetChatSearchMetrics(m *OTelChatSearchMetrics) {
	s.chatSearchMetrics.Store(m)
}

// recordChatSearchBusy counts a search the gate refused. It ran no query,
// so it stays out of the duration histogram and writes no log line.
func (s *Server) recordChatSearchBusy(ctx context.Context, sh chatSearchShape) {
	if m := s.chatSearchMetrics.Load(); m != nil {
		m.busy.Add(spanFreeContext(ctx), 1, metric.WithAttributes(attribute.String("backend", sh.backend)))
	}
}

// chatSearchScope is the scope label of a search, taken from its request
// parameters (key, then projectId, as the handler scopes), so a search that
// ends inside the scope lookups is still recorded under the scope it asked
// for (round-3 item R3-01).
func chatSearchScope(conversationKey, projectID string) string {
	switch {
	case conversationKey != "":
		return "conversation"
	case projectID != "":
		return "project"
	default:
		return "all"
	}
}

// spanFreeContext returns ctx without its trace span. The search metric
// records use it so the SDK's trace-based exemplars cannot attach a sampled
// request's trace and span ids to the metric points: design 6.5 allows no
// identifier on the search signal (round-2 item R2-S1).
func spanFreeContext(ctx context.Context) context.Context {
	return trace.ContextWithSpanContext(ctx, trace.SpanContext{})
}

// recordChatSearch records a search in the histogram and, when it was slow,
// timed out or failed, writes one log line with its shape. A canceled search
// (the client went away) writes a debug line at most, so the aborts the UI
// sends on every superseded keystroke do not drown the slow and timeout
// signal.
//
// The log line is written WITHOUT the request context: the default handler
// adds the request id to any record whose context carries one, which would let
// an operator join the search shape to the request's access-log line. Design
// 6.5 allows no identifier on this line (round-1 item R1-08).
func (s *Server) recordChatSearch(ctx context.Context, logger *slog.Logger, sh chatSearchShape) {
	if m := s.chatSearchMetrics.Load(); m != nil {
		m.duration.Record(spanFreeContext(ctx), sh.duration.Seconds(), metric.WithAttributes(
			attribute.String("backend", sh.backend),
			attribute.String("path", sh.path),
			attribute.String("scope", sh.scope),
			attribute.String("outcome", sh.outcome),
		))
	}
	if sh.outcome == chatSearchOutcomeCanceled || sh.outcome == chatSearchOutcomePreempted {
		logger.Debug("chat search "+sh.outcome, "duration_ms", sh.duration.Milliseconds(), "backend", sh.backend, "scope", sh.scope)
		return
	}
	if sh.outcome == chatSearchOutcomeOK && sh.duration < chatSearchSlowThreshold {
		return
	}
	logger.Warn("chat search slow",
		"duration_ms", sh.duration.Milliseconds(),
		"timed_out", sh.outcome == chatSearchOutcomeTimeout,
		"outcome", sh.outcome,
		"backend", sh.backend,
		"path", sh.path,
		"scope", sh.scope,
		"project_count", sh.projectCount,
		"term_len", sh.termLen,
		"results", sh.results,
		"has_cursor", sh.hasCursor,
	)
}
