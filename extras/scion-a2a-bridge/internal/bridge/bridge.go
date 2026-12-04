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

package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/extras/scion-a2a-bridge/internal/identity"
	"github.com/GoogleCloudPlatform/scion/extras/scion-a2a-bridge/internal/state"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
)

var (
	ErrAgentNotFound  = errors.New("agent not found")
	ErrContextUnknown = errors.New("unknown context ID")
	ErrTaskTerminal   = errors.New("task is in a terminal state")
	ErrTimeout        = errors.New("timeout waiting for agent response")
)

// Bridge is the core bridge logic that ties together state management,
// hub client operations, and message translation.
type Bridge struct {
	store     state.Store
	hubClient hubclient.Client
	minter    *identity.TokenMinter
	config    *Config
	snapshot  *SnapshotHolder // atomic snapshot of effective config (hot-apply)
	broker    *BrokerServer
	streams   *StreamManager
	push      *PushDispatcher
	metrics   *Metrics
	log       *slog.Logger

	// sdkRequestHandler holds the SDK RequestHandler for multi-transport use (gRPC, REST).
	sdkRequestHandler a2asrv.RequestHandler

	// activeTasks is a best-effort local cache mapping taskID to routing/lifecycle
	// metadata. On cache miss, the DB is queried via FindActiveTaskForAgent.
	tasksMu     sync.RWMutex
	activeTasks map[string]activeTaskEntry

	// agentTasks maps agentKey (projectID:agentSlug) to active task IDs,
	// used as a local cache for reverse lookup when broker messages arrive.
	agentTasks map[string][]string

	// lastSweptAt is a unix timestamp used by maybeOpportunisticSweep to
	// throttle opportunistic sweeps to at most once per interval per instance.
	lastSweptAt atomic.Int64

	// wg tracks background goroutines to drain on shutdown.
	wg sync.WaitGroup

	// notifier accelerates event delivery via PostgreSQL NOTIFY/LISTEN.
	// nil in plugin/SQLite mode; polling remains the correctness floor.
	notifier *Notifier

	// oidcCache caches proxied OIDC discovery and JWKS responses from the hub.
	oidcCache *oidcProxyCache

	// sdkTaskStore is the durable SDK task store (PostgresTaskStore) used in
	// standalone mode for execution leases, reaping, and retention. nil in
	// plugin mode.
	sdkTaskStore *PostgresTaskStore

	// barrierStore wraps sdkTaskStore with deterministic create-completion
	// barriers. The executor uses it to wait for store.Create to commit
	// before attempting ClaimExecution (Constraint 2). nil in plugin mode.
	barrierStore *BarrierTaskStore

	// oidcClientOnce ensures the shared OIDC HTTP client is created exactly once.
	oidcClientOnce sync.Once
	// oidcClient is the cached HTTP client for reaching the hub's OIDC endpoints.
	oidcClient *http.Client

	// federatedUserAuthOnce and federatedUserAuth hold the authenticator for
	// the bridge credential sent with every hub call made for a federated
	// user (federatedUserBridgeAuth).
	federatedUserAuthOnce sync.Once
	federatedUserAuth     *identity.MintingAuth

	// agentCache caches lookupAgent results to avoid listing all agents per call.
	agentCacheMu sync.RWMutex
	agentCache   map[string]*agentCacheEntry

	// transportSrc and transportMode hold the resolved transport-layer OIDC
	// auth (IAP / Cloud Run invoker). Stored so callerHubClient can compose
	// transport auth into per-caller hub clients.
	transportSrc  transportauth.TokenSource
	transportMode transportauth.HeaderMode

	// v0RESTEnabled is true when the v0.3 REST compatibility handler is active.
	// Used by GenerateAgentCard to conditionally advertise the REST interface.
	v0RESTEnabled bool

	// launchPollInterval is the poll interval while waiting for a launching
	// agent; 0 uses hubclient's default. Tests shorten it.
	launchPollInterval time.Duration
	// launchKeepAlive, when positive, replaces the interval at which a
	// legacy task waiting for a launch is touched against the stale-task
	// reaper. Tests shorten it.
	launchKeepAlive time.Duration
	// firstSends holds, per task, a channel closed when the task's first
	// send has completed or failed, while that send waits for a launching
	// agent. A follow-up on the task waits for it, so it never reaches the
	// agent before the original message (see beginFirstSend).
	firstSendMu sync.Mutex
	firstSends  map[string]chan struct{}

	// shutdownCtx is cancelled during graceful shutdown.
	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc

	// replyPollSem caps the reply poll reads in flight in this process
	// (reply_poll.concurrency). nil means no cap.
	replyPollSem chan struct{}

	// replyWaits holds the (reader, agent ID) keys of the executor calls in
	// this process that wait for a reply through a reply poller (plugin mode);
	// maps waitKey -> holder token. A second concurrent call with the same key
	// is refused.
	replyWaitsMu sync.Mutex
	replyWaits   map[string]string

	// replyWaitStore coordinates the same-caller reply-wait concurrency guard
	// across standalone bridge replicas. When non-nil (wired automatically by
	// SetSDKTaskStore), acquireReplyWait/heartbeatReplyWait/releaseReplyWait
	// use this shared lease store instead of the in-process replyWaits map.
	replyWaitStore replyWaitLeaseStore
}

type agentCacheEntry struct {
	agent    *hubclient.Agent
	cachedAt time.Time
}

const agentCacheTTL = 3 * time.Minute

type activeTaskEntry struct {
	aKey      string
	createdAt time.Time
	// userCaller is true when the task's call came from a user caller;
	// callerUserID is then that user's ID (for a federated user, the hub
	// account ID the hub named for its credential). Otherwise the task is
	// in the admin class (a call without a caller, or an agent caller). The
	// push path accepts a message for the task only from the matching user
	// topic (pushAcceptReason).
	userCaller   bool
	callerUserID string
	// pollerLive marks a task whose executor call has a live reply poller.
	// Pushed messages for the task are dropped while it is set.
	pollerLive bool
}

// BridgeOption configures optional Bridge behaviour.
type BridgeOption func(*Bridge)

// WithTransportAuth stores the resolved transport-layer OIDC auth so that
// per-caller hub clients include it in their HTTP transport chain.
func WithTransportAuth(src transportauth.TokenSource, mode transportauth.HeaderMode) BridgeOption {
	return func(b *Bridge) {
		b.transportSrc = src
		b.transportMode = mode
	}
}

// New creates a new Bridge instance. Options (e.g. WithTransportAuth) are
// applied after construction.
func New(store state.Store, hubClient hubclient.Client, minter *identity.TokenMinter, cfg *Config, metrics *Metrics, log *slog.Logger, opts ...BridgeOption) *Bridge {
	ctx, cancel := context.WithCancel(context.Background())
	b := &Bridge{
		store:          store,
		hubClient:      hubClient,
		minter:         minter,
		config:         cfg,
		metrics:        metrics,
		log:            log,
		streams:        NewStreamManager(cfg.Bridge.MaxSubscribers),
		push:           NewPushDispatcher(store, cfg, log, ctx),
		activeTasks:    make(map[string]activeTaskEntry),
		agentTasks:     make(map[string][]string),
		oidcCache:      newOIDCProxyCache(oidcProxyCacheTTL),
		agentCache:     make(map[string]*agentCacheEntry),
		shutdownCtx:    ctx,
		shutdownCancel: cancel,
		replyPollSem:   make(chan struct{}, cfg.ReplyPoll.MaxConcurrent()),
		replyWaits:     make(map[string]string),
	}
	for _, opt := range opts {
		opt(b)
	}
	b.wg.Add(1)
	go b.janitor()
	return b
}

// janitor periodically reaps stale active tasks from the database and
// evicts stale agent cache entries.
func (b *Bridge) janitor() {
	defer b.wg.Done()

	maxAge := 2 * b.effectiveConfig().Timeouts.SendMessage
	if maxAge == 0 {
		maxAge = 4 * time.Minute
	}
	interval := maxAge / 2
	if interval < 30*time.Second {
		interval = 30 * time.Second
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-b.shutdownCtx.Done():
			return
		case <-ticker.C:
			b.reapStaleTasks(b.shutdownCtx, maxAge)
			b.evictStaleAgentCache()
			b.reapStaleSDKExecutions(b.shutdownCtx, maxAge)
		}
	}
}

// reapStaleSDKExecutions reaps SDK tasks with expired execution leases.
// No-op when sdkTaskStore is nil (plugin mode).
//
// ReapStaleTasks atomically transitions each stale task to failed AND inserts
// its terminal Final=true event within a single transaction — no separate
// event emission is needed here.
func (b *Bridge) reapStaleSDKExecutions(ctx context.Context, leaseTimeout time.Duration) {
	if b.sdkTaskStore == nil {
		return
	}
	reapedIDs, err := b.sdkTaskStore.ReapStaleTasks(ctx, leaseTimeout)
	// ReapStaleTasks may return partial successes alongside aggregated errors.
	if len(reapedIDs) > 0 {
		b.log.Warn("janitor: reaped stale SDK execution leases", "count", len(reapedIDs), "task_ids", reapedIDs)
	}
	if err != nil {
		b.log.Error("janitor: errors reaping stale SDK execution leases", "error", err)
	}
}

// reapStaleTasks queries the DB for stale active tasks and CAS-transitions
// them to failed. Each instance runs this independently; CAS ensures exactly
// one instance wins per task.
func (b *Bridge) reapStaleTasks(ctx context.Context, maxAge time.Duration) {
	cutoff := time.Now().Add(-maxAge)
	tasks, err := b.store.ListStaleActiveTasks(ctx, cutoff, 100)
	if err != nil {
		b.log.Error("janitor: listing stale tasks", "error", err)
		return
	}
	for _, task := range tasks {
		changed, err := b.store.UpdateTaskState(ctx, task.ID, TaskStateFailed)
		if err != nil {
			b.log.Error("janitor: failing stale task", "taskID", task.ID, "error", err)
			continue
		}
		if changed {
			// We won the CAS — emit the failure event and push.
			b.log.Warn("janitor: reaping stale task", "task_id", task.ID, "age_cutoff", maxAge)
			failPayload, _ := json.Marshal(TaskStatusUpdate{
				TaskID: task.ID,
				Status: TaskStatus{State: TaskStateFailed},
			})
			if _, err := b.store.AppendTaskEvent(ctx, &state.TaskEvent{
				TaskID:  task.ID,
				Kind:    "status",
				Payload: failPayload,
				Final:   true,
			}); err != nil {
				b.log.Error("failed to append task event", "task_id", task.ID, "kind", "status", "error", err)
			}
			failEvent := StreamEvent{
				StatusUpdate: &TaskStatusUpdate{
					TaskID: task.ID,
					Status: TaskStatus{State: TaskStateFailed},
					Final:  true,
				},
			}
			b.push.Dispatch(ctx, task.ID, failEvent)
			if b.metrics != nil {
				b.metrics.TasksCompleted.WithLabelValues(TaskStateFailed).Inc()
			}
		}
		// Unregister from local cache regardless of who won the CAS.
		aKey := agentKey(task.ProjectID, task.AgentSlug)
		b.unregisterActiveTask(task.ID, aKey)
	}
}

// RunSweep performs a full sweep pass: reaps stale tasks and purges old events.
// Safe to call from any goroutine; CAS in the store ensures exactly one
// instance wins per task even under concurrent sweeps.
func (b *Bridge) RunSweep(ctx context.Context) {
	maxAge := 2 * b.effectiveConfig().Timeouts.SendMessage
	if maxAge < 2*time.Minute {
		maxAge = 4 * time.Minute
	}
	b.reapStaleTasks(ctx, maxAge)

	if b.sdkTaskStore != nil {
		// Standalone mode: purge terminal SDK tasks and their correlated
		// events in a single transaction. This handles BOTH a2a_sdk_tasks
		// and a2a_task_events referentially; the unconditional
		// PurgeTaskEvents is skipped to avoid deleting events for tasks
		// that are still active (REQ-2).
		cutoff := time.Now().Add(-1 * time.Hour)
		tp, ep, err := b.sdkTaskStore.PurgeTasksAndEvents(ctx, cutoff)
		if err != nil {
			b.log.Error("failed to purge SDK tasks/events", "error", err)
		} else if tp > 0 || ep > 0 {
			b.log.Info("purged terminal SDK tasks and events", "tasks", tp, "events", ep)
		}
	} else {
		// Plugin mode: no SDK task store, so the only retention path is
		// time-based event purge (D8).
		purged, err := b.store.PurgeTaskEvents(ctx, time.Now().Add(-1*time.Hour))
		if err != nil {
			b.log.Error("failed to purge task events", "error", err)
		} else if purged > 0 {
			b.log.Info("purged old task events", "count", purged)
		}
	}
}

// maybeOpportunisticSweep fires a best-effort sweep if the throttle interval
// has elapsed. The CAS on lastSweptAt ensures at most one goroutine per
// interval actually runs the sweep. The goroutine is fire-and-forget: if
// Cloud Run throttles it after the request completes, the partial sweep
// leaves the remainder for the next trigger.
func (b *Bridge) maybeOpportunisticSweep(ctx context.Context) {
	const interval int64 = 120 // 2 minutes
	now := time.Now().Unix()
	last := b.lastSweptAt.Load()
	if now-last < interval {
		return
	}
	if !b.lastSweptAt.CompareAndSwap(last, now) {
		return // another goroutine won the CAS
	}
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		b.RunSweep(b.shutdownCtx)
	}()
}

// Shutdown gracefully drains background work.
func (b *Bridge) Shutdown() {
	b.shutdownCancel()
	b.wg.Wait()
	b.push.Wait()
}

// SetBroker wires the broker server for subscription management.
func (b *Bridge) SetBroker(broker *BrokerServer) {
	b.broker = broker
}

// SetNotifier wires the NOTIFY accelerator. When set, waitForTaskEvent
// and streamTaskEvents wake immediately on notification instead of waiting
// for the next poll timer. Pass nil to disable (SQLite / plugin mode).
func (b *Bridge) SetNotifier(n *Notifier) {
	b.notifier = n
}

// SetSDKTaskStore wires the durable SDK task store for execution leases,
// reaping, and retention, and wires it as the shared reply-wait lease store
// so same-caller concurrency checks hold across standalone replicas. When set,
// the janitor will also reap stale SDK execution leases and purge terminal SDK
// tasks/events. In non-standalone (plugin) mode this is nil and no SDK-level
// lifecycle management runs.
func (b *Bridge) SetSDKTaskStore(store *PostgresTaskStore) {
	b.sdkTaskStore = store
	if store != nil {
		b.replyWaitStore = store
	} else {
		b.replyWaitStore = nil
	}
}

// SetBarrierStore wires the barrier task store for deterministic
// create-completion signaling. Called during standalone mode initialization.
func (b *Bridge) SetBarrierStore(store *BarrierTaskStore) {
	b.barrierStore = store
}

// SetSnapshot wires the atomic config snapshot for hot-apply support.
func (b *Bridge) SetSnapshot(snap *SnapshotHolder) {
	b.snapshot = snap
}

// effectiveConfig returns the effective config from the snapshot if available,
// or the static config as fallback.
func (b *Bridge) effectiveConfig() *Config {
	if b.snapshot != nil {
		snap := b.snapshot.Load()
		return &snap.Config
	}
	return b.config
}

// SetSDKRequestHandler stores the SDK RequestHandler for multi-transport access.
func (b *Bridge) SetSDKRequestHandler(h a2asrv.RequestHandler) {
	b.sdkRequestHandler = h
}

// agentKey returns a composite key for project-scoped agent isolation.
func agentKey(projectID, agentSlug string) string {
	return projectID + ":" + agentSlug
}

// waitOptions configures waitForTaskEvent.
type waitOptions struct {
	// sdkStore, when non-nil, is the durable SDK task store: the execution
	// heartbeat is refreshed on each poll cycle to keep the lease alive, and
	// the wait starts at the task's durable cursor.
	sdkStore *PostgresTaskStore
	// startCursor is the event ID the wait starts after when sdkStore is nil.
	startCursor int64
	// acceptEvent, when non-nil, filters the events the wait may return:
	// any event it rejects advances the cursor and is skipped.
	acceptEvent func(state.TaskEvent) bool
	// replyWaitKey, replyWaitHolder, and replyWaitTTL identify the shared
	// same-caller reply-wait lease held by this call (when replyWaitStore is
	// wired). Refreshed alongside HeartbeatExecution on each poll cycle.
	replyWaitKey    string
	replyWaitHolder string
	replyWaitTTL    time.Duration
}

// lastTaskEventID reads a task's event log to its end and returns the ID of
// its last event (0 when it has none).
func (b *Bridge) lastTaskEventID(ctx context.Context, taskID string) (int64, error) {
	var cursor int64
	for {
		events, err := b.store.ReadTaskEvents(ctx, taskID, cursor, 100)
		if err != nil {
			return 0, err
		}
		if len(events) == 0 {
			return cursor, nil
		}
		cursor = events[len(events)-1].ID
	}
}

// waitForTaskEvent polls the event log for a response event on the given task,
// with adaptive backoff. Returns the first response (content/message) event or
// a final event, whichever comes first, among the events opts.acceptEvent
// accepts.
func (b *Bridge) waitForTaskEvent(ctx context.Context, taskID string, timeout time.Duration, opts waitOptions) (*state.TaskEvent, error) {
	cursor := opts.startCursor
	interval := 100 * time.Millisecond
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	pollTimer := time.NewTimer(interval)
	defer pollTimer.Stop()

	heartbeatStore := opts.sdkStore
	ownerID := OwnerID()
	var ownerKey string
	if heartbeatStore != nil {
		// Continuations must start strictly after the last event reflected in
		// this task's durable snapshot. Derive the same owner key used by the
		// task store from authenticated route/caller context; never authorize
		// from a local cache or a process/global cursor.
		var ok bool
		var err error
		ownerKey, ok, err = buildOwnerKey(ctx)
		if err != nil {
			return nil, fmt.Errorf("derive task owner: %w", err)
		}
		if !ok {
			return nil, fmt.Errorf("task owner unavailable")
		}
		_, durableCursor, err := heartbeatStore.GetOwnedTaskSnapshotAndCursor(ctx, taskID, ownerKey)
		if err != nil {
			return nil, fmt.Errorf("load owned task cursor: %w", err)
		}
		cursor = durableCursor
	}

	// Register for NOTIFY acceleration (no-op if notifier is nil).
	var notifyCh <-chan struct{}
	if b.notifier != nil {
		var cleanup func()
		notifyCh, cleanup = b.notifier.Register(taskID)
		defer cleanup()
	}

	for {
		canceledLeaseRelease := false
		// STEP 1: Verify ownership BEFORE reading (Constraint 5).
		// CRIT-4: If heartbeat fails (lease lost, reaped, or stolen by
		// another replica), abort immediately. No post-loss event may be yielded.
		if heartbeatStore != nil {
			if hbErr := heartbeatStore.HeartbeatExecution(ctx, taskID, ownerID); hbErr != nil {
				// Cancellation atomically releases the lease and publishes a final
				// event. The authenticated task owner may consume that one terminal
				// boundary after lease release; every other lease loss still aborts.
				stored, _, snapshotErr := heartbeatStore.GetOwnedTaskSnapshotAndCursor(ctx, taskID, ownerKey)
				if snapshotErr != nil || stored == nil || stored.Task == nil || stored.Task.Status.State != a2a.TaskStateCanceled {
					return nil, fmt.Errorf("lease lost before read for task %s: %w", taskID, hbErr)
				}
				canceledLeaseRelease = true
			}
		}
		if b.replyWaitStore != nil && opts.replyWaitKey != "" && !canceledLeaseRelease {
			if rwErr := b.heartbeatReplyWait(ctx, opts.replyWaitKey, opts.replyWaitHolder, opts.replyWaitTTL); rwErr != nil {
				return nil, fmt.Errorf("reply wait lease lost before read for task %s: %w", taskID, rwErr)
			}
		}

		// STEP 2: Read events (ownership verified in step 1).
		events, err := b.store.ReadTaskEvents(ctx, taskID, cursor, 10)
		if err != nil {
			return nil, fmt.Errorf("reading task events: %w", err)
		}
		for _, ev := range events {
			cursor = ev.ID
			if canceledLeaseRelease && !isCanceledEvent(ev) {
				continue
			}
			if opts.acceptEvent != nil && !opts.acceptEvent(ev) {
				continue
			}
			if isResponseEvent(ev) || ev.Final {
				// STEP 3: Verify ownership IMMEDIATELY before returning.
				if heartbeatStore != nil {
					if hbErr := heartbeatStore.HeartbeatExecution(ctx, taskID, ownerID); hbErr != nil {
						stored, _, snapshotErr := heartbeatStore.GetOwnedTaskSnapshotAndCursor(ctx, taskID, ownerKey)
						if snapshotErr != nil || stored == nil || stored.Task == nil || stored.Task.Status.State != a2a.TaskStateCanceled || !isCanceledEvent(ev) {
							return nil, fmt.Errorf("lease lost before emit for task %s: %w", taskID, hbErr)
						}
					}
				}
				if b.replyWaitStore != nil && opts.replyWaitKey != "" && !canceledLeaseRelease && !isCanceledEvent(ev) {
					if rwErr := b.heartbeatReplyWait(ctx, opts.replyWaitKey, opts.replyWaitHolder, opts.replyWaitTTL); rwErr != nil {
						return nil, fmt.Errorf("reply wait lease lost before emit for task %s: %w", taskID, rwErr)
					}
				}
				return &ev, nil
			}
		}

		// Reset backoff when we got events (but none were response/final)
		if len(events) > 0 {
			interval = 100 * time.Millisecond
			if !pollTimer.Stop() {
				select {
				case <-pollTimer.C:
				default:
				}
			}
			pollTimer.Reset(interval)
			continue
		}

		// STEP 4: Wait for notification or poll timer.
		select {
		case <-notifyCh:
			// NOTIFY woke us — immediately re-read (reset backoff).
			interval = 100 * time.Millisecond
			if !pollTimer.Stop() {
				select {
				case <-pollTimer.C:
				default:
				}
			}
			pollTimer.Reset(interval)
		case <-pollTimer.C:
			interval = backoffInterval(interval)
			pollTimer.Reset(interval)
		case <-timer.C:
			return nil, ErrTimeout
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// isResponseEvent returns true for content events and for input-required
// status. Input-required is a nonterminal response boundary: the caller must
// regain control so it can continue the same task with additional input.
func isResponseEvent(ev state.TaskEvent) bool {
	if ev.Kind == "message" || ev.Kind == "artifact" {
		return true
	}
	if ev.Kind != "status" {
		return false
	}
	var update TaskStatusUpdate
	return json.Unmarshal(ev.Payload, &update) == nil && update.Status.State == TaskStateInputRequired
}

func isCanceledEvent(ev state.TaskEvent) bool {
	if ev.Kind != "status" || !ev.Final {
		return false
	}
	var update TaskStatusUpdate
	return json.Unmarshal(ev.Payload, &update) == nil && update.Status.State == TaskStateCanceled
}

// taskEventToTaskResult converts a stored TaskEvent to a TaskResult for
// blocking SendMessage callers.
func (b *Bridge) taskEventToTaskResult(taskID, contextID string, ev *state.TaskEvent) (*TaskResult, error) {
	result := &TaskResult{
		ID:        taskID,
		ContextID: contextID,
	}

	switch ev.Kind {
	case "message":
		var su TaskStatusUpdate
		if err := json.Unmarshal(ev.Payload, &su); err != nil {
			return nil, fmt.Errorf("unmarshal message event: %w", err)
		}
		result.Status = su.Status
		return result, nil
	case "status":
		var su TaskStatusUpdate
		if err := json.Unmarshal(ev.Payload, &su); err != nil {
			return nil, fmt.Errorf("unmarshal status event: %w", err)
		}
		result.Status = su.Status
		return result, nil
	case "artifact":
		var au TaskArtifactUpdate
		if err := json.Unmarshal(ev.Payload, &au); err != nil {
			return nil, fmt.Errorf("unmarshal artifact event: %w", err)
		}
		artState := TaskStateWorking
		if au.State != "" {
			artState = au.State
		}
		result.Status = TaskStatus{State: artState}
		result.Artifacts = []Artifact{au.Artifact}
		return result, nil
	default:
		return nil, fmt.Errorf("unknown event kind: %s", ev.Kind)
	}
}

// SendMessage handles an A2A SendMessage. When taskID is non-empty, the message
// is routed as a follow-up to an existing task (continuing the conversation).
// When blocking is true (the default), it waits for the agent response.
func (b *Bridge) SendMessage(ctx context.Context, projectSlug, agentSlug, contextID, existingTaskID string, parts []Part, blocking bool) (*TaskResult, error) {
	// A federated user is served only by the SDK executor
	// (ScionExecutor.Execute), which sends the text-only message the hub
	// accepts from it and re-checks its access before forwarding a reply.
	if caller := callerIdentityFromContext(ctx); caller != nil && caller.IsFederatedUser() {
		return nil, fmt.Errorf("%w: %q", ErrAgentNotFound, agentSlug)
	}

	// Follow-up on an existing task
	if existingTaskID != "" {
		return b.sendFollowUp(ctx, projectSlug, agentSlug, existingTaskID, parts, blocking)
	}

	agentCtx, launching, err := b.resolveContextLaunch(ctx, projectSlug, agentSlug, contextID)
	if err != nil {
		if isStartOutcomeUnknown(err) {
			return nil, err
		}
		return nil, fmt.Errorf("resolve context: %w", err)
	}

	caller := callerIdentityFromContext(ctx) // nil in legacy mode

	// writeClient: used for Hub write operations (send message, cancel interrupt).
	// In per-user mode, this is a short-lived client authenticated as the caller.
	// In legacy mode, it's the bridge admin client.
	writeClient := b.hubClient
	senderLabel := fmt.Sprintf("user:%s", b.config.Hub.User)

	if caller != nil {
		senderLabel = caller.SenderLabel()
		var clientErr error
		writeClient, clientErr = b.callerHubClient(caller)
		if clientErr != nil {
			return nil, fmt.Errorf("creating per-caller hub client: %w", clientErr)
		}
	}

	taskID := uuid.New().String()
	now := time.Now()
	task := &state.Task{
		ID:           taskID,
		ContextID:    agentCtx.ContextID,
		ProjectID:    agentCtx.ProjectID,
		AgentSlug:    agentCtx.AgentSlug,
		AgentID:      agentCtx.AgentID,
		State:        TaskStateSubmitted,
		CallerUserID: "", // default for legacy
		CreatedAt:    now,
		UpdatedAt:    now,
		Metadata:     "{}",
	}
	if caller != nil {
		task.CallerUserID = caller.CallerKey()
	}
	if err := b.store.CreateTask(ctx, task); err != nil {
		return nil, fmt.Errorf("create task: %w", err)
	}
	if b.metrics != nil {
		b.metrics.TasksCreated.WithLabelValues(agentCtx.ProjectID).Inc()
	}

	scionMsg := TranslateA2AToScion(parts)
	scionMsg.Sender = senderLabel
	scionMsg.Recipient = fmt.Sprintf("agent:%s", agentCtx.AgentSlug)
	scionMsg.Metadata = map[string]string{"a2aTaskId": taskID}

	if b.broker != nil {
		if caller != nil && !caller.IsAgent() {
			b.subscribeAllUserTopics(agentCtx.ProjectID)
		} else {
			// Legacy and federation callers use admin subscriptions.
			// Federation callers (agents) don't have personal user topics.
			b.subscribeAdminUserTopics(agentCtx.ProjectID)
		}
	}

	if !blocking {
		aKey := agentKey(agentCtx.ProjectID, agentCtx.AgentSlug)
		b.registerActiveTaskFor(taskID, aKey, caller)
		firstSent := b.beginFirstSend(taskID, launching)
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			defer firstSent()
			// An agent still launching is waited for first; the send's
			// own timeout starts after the wait.
			if err := b.waitTaskLaunch(b.shutdownCtx, taskID, launching, nil); err != nil {
				b.log.Warn("non-blocking send: agent did not start", "error", err, "task_id", taskID)
				b.unregisterActiveTask(taskID, aKey)
				return
			}
			sendCtx, cancel := context.WithTimeout(b.shutdownCtx, 30*time.Second)
			defer cancel()
			if _, err := writeClient.Agents().SendStructuredMessage(sendCtx, agentCtx.AgentID, scionMsg, false, false, false); err != nil {
				b.log.Error("non-blocking send failed", "error", err, "task_id", taskID)
				if _, err := b.store.UpdateTaskState(sendCtx, taskID, TaskStateFailed); err != nil {
					b.log.Error("failed to update task state", "error", err, "task_id", taskID)
				}
				b.unregisterActiveTask(taskID, aKey)
				return
			}
			if _, err := b.store.UpdateTaskState(sendCtx, taskID, TaskStateWorking); err != nil {
				b.log.Error("failed to update task state", "error", err, "task_id", taskID)
			}
		}()

		return &TaskResult{
			ID:        taskID,
			ContextID: agentCtx.ContextID,
			Status:    TaskStatus{State: TaskStateSubmitted},
		}, nil
	}

	// Blocking mode: register in activeTasks cache for correlation, then poll
	// the event log for the agent's response.
	aKey := agentKey(agentCtx.ProjectID, agentCtx.AgentSlug)
	b.registerActiveTaskFor(taskID, aKey, caller)

	// An agent still launching is waited for before the send; the response
	// wait below starts after the send.
	firstSent := b.beginFirstSend(taskID, launching)
	if err := b.waitTaskLaunch(ctx, taskID, launching, nil); err != nil {
		firstSent()
		b.unregisterActiveTask(taskID, aKey)
		return nil, fmt.Errorf("send message to agent: %w", err)
	}

	// firstSent runs after the failed write on a send failure, so a waiting
	// follow-up sees the task ended and is not sent.
	if _, err := writeClient.Agents().SendStructuredMessage(ctx, agentCtx.AgentID, scionMsg, false, false, false); err != nil {
		if _, err := b.store.UpdateTaskState(ctx, taskID, TaskStateFailed); err != nil {
			b.log.Error("failed to update task state", "error", err, "task_id", taskID)
		}
		firstSent()
		b.unregisterActiveTask(taskID, aKey)
		return nil, fmt.Errorf("send message to agent: %w", err)
	}
	firstSent()

	if _, err := b.store.UpdateTaskState(ctx, taskID, TaskStateWorking); err != nil {
		b.log.Error("failed to update task state", "error", err, "task_id", taskID)
	}

	timeout := b.effectiveConfig().Timeouts.SendMessage
	if timeout == 0 {
		timeout = 120 * time.Second
	}

	ev, err := b.waitForTaskEvent(ctx, taskID, timeout, waitOptions{})
	if err != nil {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		if _, updateErr := b.store.UpdateTaskState(cleanupCtx, taskID, TaskStateFailed); updateErr != nil {
			b.log.Error("failed to update task state", "error", updateErr, "task_id", taskID)
		}
		b.unregisterActiveTask(taskID, aKey)
		if errors.Is(err, ErrTimeout) {
			return nil, fmt.Errorf("timeout waiting for agent response after %v", timeout)
		}
		return nil, err
	}

	return b.taskEventToTaskResult(taskID, agentCtx.ContextID, ev)
}

// sendFollowUp routes a user message to an existing task's agent, continuing
// the conversation. Returns ErrTaskTerminal if the task has already completed.
func (b *Bridge) sendFollowUp(ctx context.Context, projectSlug, agentSlug, taskID string, parts []Part, blocking bool) (*TaskResult, error) {
	task, err := b.store.GetTask(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("get task: %w", err)
	}
	if task == nil {
		return nil, fmt.Errorf("%w: %s", ErrAgentNotFound, taskID)
	}
	if task.ProjectID != projectSlug || task.AgentSlug != agentSlug {
		return nil, fmt.Errorf("%w: task does not belong to %s/%s", ErrAgentNotFound, projectSlug, agentSlug)
	}
	if IsTerminalState(task.State) {
		return nil, fmt.Errorf("%w: state is %s", ErrTaskTerminal, task.State)
	}

	caller := callerIdentityFromContext(ctx)

	// Per-user/agent isolation: the follow-up caller must match the task's owner.
	if caller != nil && task.CallerUserID != "" && caller.CallerKey() != task.CallerUserID {
		return nil, fmt.Errorf("%w: %s", ErrAgentNotFound, taskID)
	}

	// Use per-caller client if caller identity is present.
	writeClient := b.hubClient
	senderLabel := fmt.Sprintf("user:%s", b.config.Hub.User)
	if caller != nil {
		senderLabel = caller.SenderLabel()
		var clientErr error
		writeClient, clientErr = b.callerHubClient(caller)
		if clientErr != nil {
			return nil, fmt.Errorf("creating per-caller hub client: %w", clientErr)
		}
	}

	agentID := task.AgentID
	if agent := b.lookupAgent(ctx, task.ProjectID, task.AgentSlug); agent != nil {
		agentID = agent.ID
	}

	scionMsg := TranslateA2AToScion(parts)
	scionMsg.Sender = senderLabel
	scionMsg.Recipient = fmt.Sprintf("agent:%s", task.AgentSlug)
	scionMsg.Metadata = map[string]string{"a2aTaskId": taskID}

	// Re-request broker subscriptions in case the broker reconnected since
	// the original task was created (subscriptions may have been lost).
	if b.broker != nil {
		if caller != nil && !caller.IsAgent() {
			b.subscribeAllUserTopics(task.ProjectID)
		} else {
			b.subscribeAdminUserTopics(task.ProjectID)
		}
	}

	if _, err := b.store.UpdateTaskState(ctx, taskID, TaskStateWorking); err != nil {
		b.log.Error("failed to update task state for follow-up", "error", err, "task_id", taskID)
	}

	if blocking {
		aKey := agentKey(task.ProjectID, task.AgentSlug)
		b.registerActiveTaskFor(taskID, aKey, caller)

		// A follow-up waits for the task's first send when that send is
		// still waiting for a launching agent, then for a launching agent
		// itself; the response wait below starts after the send.
		if err := b.awaitFirstSend(ctx, taskID); err != nil {
			b.failFollowUpTask(taskID)
			b.unregisterActiveTask(taskID, aKey)
			return nil, fmt.Errorf("send follow-up to agent: %w", err)
		}
		if err := b.ensureRunningBeforeFollowUp(ctx, agentID, taskID); err != nil {
			b.failFollowUpTask(taskID)
			b.unregisterActiveTask(taskID, aKey)
			return nil, fmt.Errorf("send follow-up to agent: %w", err)
		}

		if _, err := writeClient.Agents().SendStructuredMessage(ctx, agentID, scionMsg, false, false, false); err != nil {
			b.failFollowUpTask(taskID)
			b.unregisterActiveTask(taskID, aKey)
			return nil, fmt.Errorf("send follow-up to agent: %w", err)
		}

		timeout := b.effectiveConfig().Timeouts.SendMessage
		if timeout == 0 {
			timeout = 120 * time.Second
		}

		ev, err := b.waitForTaskEvent(ctx, taskID, timeout, waitOptions{})
		if err != nil {
			if errors.Is(err, ErrTimeout) {
				b.failFollowUpTask(taskID)
				b.unregisterActiveTask(taskID, aKey)
				return nil, fmt.Errorf("timeout waiting for agent response after %v", timeout)
			}
			b.failFollowUpTask(taskID)
			b.unregisterActiveTask(taskID, aKey)
			return nil, err
		}

		return b.taskEventToTaskResult(taskID, task.ContextID, ev)
	}

	// Non-blocking follow-up
	aKey := agentKey(task.ProjectID, task.AgentSlug)
	b.registerActiveTaskFor(taskID, aKey, caller)
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		// The task's first send, when still waiting for a launching
		// agent, and then a launching agent are waited for first; the
		// send's own timeout starts after the wait.
		if err := b.awaitFirstSend(b.shutdownCtx, taskID); err != nil {
			b.log.Warn("non-blocking follow-up: not sent", "error", err, "task_id", taskID)
			b.failFollowUpTask(taskID)
			b.unregisterActiveTask(taskID, aKey)
			return
		}
		if err := b.ensureRunningBeforeFollowUp(b.shutdownCtx, agentID, taskID); err != nil {
			b.log.Warn("non-blocking follow-up: agent did not start", "error", err, "task_id", taskID)
			b.failFollowUpTask(taskID)
			b.unregisterActiveTask(taskID, aKey)
			return
		}
		sendCtx, cancel := context.WithTimeout(b.shutdownCtx, 30*time.Second)
		defer cancel()
		if _, err := writeClient.Agents().SendStructuredMessage(sendCtx, agentID, scionMsg, false, false, false); err != nil {
			b.log.Error("non-blocking follow-up send failed", "error", err, "task_id", taskID)
			b.failFollowUpTask(taskID)
			b.unregisterActiveTask(taskID, aKey)
		}
	}()

	return &TaskResult{
		ID:        taskID,
		ContextID: task.ContextID,
		Status:    TaskStatus{State: TaskStateWorking},
	}, nil
}

// GetTask retrieves a task by ID. Per-user isolation: if CallerIdentity is
// present and the task has a CallerUserID, only the task's owner can read it.
func (b *Bridge) GetTask(ctx context.Context, taskID string) (*TaskResult, error) {
	task, err := b.store.GetTask(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("get task: %w", err)
	}
	if task == nil {
		return nil, nil
	}

	// Per-user/agent isolation: if the request has a caller identity AND the
	// task was created by a per-user/agent caller, deny access to other callers.
	// Legacy tasks (CallerUserID == "") are visible to all legacy callers
	// but NOT to per-user/agent callers (prevents information leakage across modes).
	caller := callerIdentityFromContext(ctx)
	if caller != nil && task.CallerUserID != "" && caller.CallerKey() != task.CallerUserID {
		return nil, nil // not found (avoids leaking existence)
	}
	if caller != nil && task.CallerUserID == "" {
		// Per-user/agent caller cannot see legacy tasks — prevents mode mixing.
		return nil, nil
	}

	return &TaskResult{
		ID:        task.ID,
		ContextID: task.ContextID,
		Status: TaskStatus{
			State: task.State,
		},
	}, nil
}

// ListTasks returns tasks for a given context. Per-user isolation:
// if CallerIdentity is present, only the caller's tasks are returned.
func (b *Bridge) ListTasks(ctx context.Context, contextID string) ([]TaskResult, error) {
	caller := callerIdentityFromContext(ctx)

	var tasks []state.Task
	var err error
	if caller != nil {
		// Per-user/agent mode: only list tasks created by this caller.
		tasks, err = b.store.ListTasksByContextAndCaller(ctx, contextID, caller.CallerKey())
	} else {
		tasks, err = b.store.ListTasksByContext(ctx, contextID)
	}
	if err != nil {
		return nil, fmt.Errorf("list tasks: %w", err)
	}

	results := make([]TaskResult, len(tasks))
	for i, t := range tasks {
		results[i] = TaskResult{
			ID:        t.ID,
			ContextID: t.ContextID,
			Status:    TaskStatus{State: t.State},
		}
	}
	return results, nil
}

// CancelTask cancels an in-progress task, notifying stream and push subscribers,
// and sending an interrupt to the Hub to stop the agent. Per-user isolation:
// if CallerIdentity is present and the task has a CallerUserID, only the
// task's owner can cancel it.
func (b *Bridge) CancelTask(ctx context.Context, taskID string) (*TaskResult, error) {
	task, err := b.store.GetTask(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("get task: %w", err)
	}
	if task == nil {
		return nil, nil
	}

	// Per-user/agent isolation (same logic as GetTask).
	caller := callerIdentityFromContext(ctx)
	if caller != nil && task.CallerUserID != "" && caller.CallerKey() != task.CallerUserID {
		return nil, nil // not found
	}
	if caller != nil && task.CallerUserID == "" {
		return nil, nil // per-user/agent caller cannot cancel legacy tasks
	}

	if IsTerminalState(task.State) {
		return nil, fmt.Errorf("task %s is already in terminal state: %s", taskID, task.State)
	}

	// Send interrupt to the agent via Hub, re-resolving if the stored AgentID is stale.
	// Use per-user client when CallerIdentity is present (M1). A federated
	// user gets no interrupt: the hub accepts only a text message from it.
	if b.hubClient != nil && task.AgentID != "" && !caller.IsFederatedUser() {
		targetAgentID := task.AgentID
		if agent := b.lookupAgent(ctx, task.ProjectID, task.AgentSlug); agent != nil {
			targetAgentID = agent.ID
		}
		cancelClient := b.hubClient
		senderLabel := fmt.Sprintf("user:%s", b.config.Hub.User)
		if caller != nil {
			senderLabel = caller.SenderLabel()
			cc, err := b.callerHubClient(caller)
			if err != nil {
				b.log.Error("CancelTask: failed to create per-caller client", "error", err, "task_id", taskID)
				return nil, fmt.Errorf("failed to cancel task")
			}
			cancelClient = cc
		}
		interruptMsg := &messages.StructuredMessage{
			Version:   1,
			Timestamp: time.Now().UTC().Format(time.RFC3339),
			Sender:    senderLabel,
			Recipient: fmt.Sprintf("agent:%s", task.AgentSlug),
			Msg:       "Task cancelled by A2A client.",
			Type:      messages.TypeInstruction,
			Metadata:  map[string]string{"a2aTaskId": taskID},
		}
		if _, err := cancelClient.Agents().SendStructuredMessage(ctx, targetAgentID, interruptMsg, true, false, false); err != nil {
			b.log.Error("failed to send cancel interrupt to agent", "error", err, "task_id", taskID, "agent_id", targetAgentID)
		}
	}

	// Unregister from local cache before CAS so concurrent broker messages
	// cannot overwrite the canceled state.
	aKey := agentKey(task.ProjectID, task.AgentSlug)
	b.unregisterActiveTask(taskID, aKey)

	changed, err := b.store.UpdateTaskState(ctx, taskID, TaskStateCanceled)
	if err != nil {
		b.log.Error("failed to update task state", "error", err, "task_id", taskID)
	}

	if changed {
		if b.metrics != nil {
			b.metrics.TasksCompleted.WithLabelValues(TaskStateCanceled).Inc()
		}
		cancelPayload, _ := json.Marshal(TaskStatusUpdate{
			TaskID: taskID,
			Status: TaskStatus{State: TaskStateCanceled},
		})
		if _, err := b.store.AppendTaskEvent(ctx, &state.TaskEvent{
			TaskID:  taskID,
			Kind:    "status",
			Payload: cancelPayload,
			Final:   true,
		}); err != nil {
			b.log.Error("failed to append task event", "task_id", taskID, "kind", "status", "error", err)
		}
		cancelEvent := StreamEvent{
			StatusUpdate: &TaskStatusUpdate{
				TaskID: taskID,
				Status: TaskStatus{State: TaskStateCanceled},
				Final:  true,
			},
		}
		b.push.Dispatch(ctx, taskID, cancelEvent)
	}

	return &TaskResult{
		ID:        task.ID,
		ContextID: task.ContextID,
		Status:    TaskStatus{State: TaskStateCanceled},
	}, nil
}

// HandleBrokerMessage processes a broker message inline: correlates to a taskID,
// writes events to the durable event log, CAS-updates task state, and
// conditionally dispatches push notifications. No in-memory fan-out is used;
// all consumers read from the event log.
//
// A message for a task whose executor call has a live reply poller is
// dropped: that call's reply is read from the caller's own conversation.
// Drop log lines carry a reason code, the topic kind and the sender kind
// only.
func (b *Bridge) HandleBrokerMessage(ctx context.Context, topic string, msg *messages.StructuredMessage) error {
	agentSlug := extractAgentIDFromSender(msg.Sender)
	if agentSlug == "" {
		b.logPushDrop(pushDropSender, topic, msg)
		return nil
	}

	projectID := extractProjectIDFromTopic(topic)
	if projectID == "" {
		b.logPushDrop(pushDropTopicKind, topic, msg)
		return nil
	}

	// Correlate to taskID; the topic is checked against the task's caller.
	taskID, err := b.correlateToTask(ctx, projectID, agentSlug, topic, msg)
	if err != nil {
		b.logPushDrop(pushDropReasonOf(err), topic, msg)
		return nil
	}

	// The call's reply poller owns its reply: no append, no state update,
	// no push dispatch for a pushed copy.
	if b.taskPollerLive(taskID) {
		b.logPushDrop(pushDropPollerOwns, topic, msg)
		return nil
	}

	// Metadata only: no message text at any level.
	b.log.Debug("handling broker message",
		"task_id", taskID,
		"type", msg.Type,
		"text_len", len(msg.Msg),
		"sender_kind", senderKindLabel(msg.Sender),
	)

	// Skip system messages — they don't produce events.
	if msg.Type == messages.TypeSystem {
		b.log.Debug("skipping system message in A2A bridge", "task_id", taskID)
		return nil
	}

	// Process the message and write to the event log.
	b.processAndAppendEvent(ctx, taskID, agentSlug, msg, "")
	return nil
}

// Reason codes of dropped broker messages, for log lines.
const (
	pushDropPollerOwns = "poller_owns"
	pushDropTopicUser  = "topic_user"
	pushDropTopicKind  = "topic_kind"
	pushDropSender     = "sender"
	pushDropProject    = "project"
	pushDropAgent      = "agent"
	pushDropNoTask     = "no_task"
)

// pushDropError is a correlation refusal with its reason code.
type pushDropError struct {
	reason string
}

func (e *pushDropError) Error() string {
	return "broker message dropped: " + e.reason
}

// pushDropReasonOf returns the reason code of a correlation error.
func pushDropReasonOf(err error) string {
	var drop *pushDropError
	if errors.As(err, &drop) {
		return drop.reason
	}
	return pushDropNoTask
}

// logPushDrop logs a dropped broker message with its reason code, the
// topic kind and the sender kind only: no topic string, no user or
// conversation identifiers and no message text.
func (b *Bridge) logPushDrop(reason, topic string, msg *messages.StructuredMessage) {
	b.log.Debug("dropping broker message",
		"reason", reason,
		"topic_kind", topicKindLabel(topic),
		"sender_kind", senderKindLabel(msg.Sender),
	)
}

// topicKindLabel returns the kind of a broker topic (agent, user,
// broadcast) or "unparseable".
func topicKindLabel(topic string) string {
	parsed, err := projectkeys.ParseTopic(topic)
	if err != nil {
		return "unparseable"
	}
	return string(parsed.Kind)
}

// senderKindLabel returns the kind of a sender address (agent, user),
// "none" when it is empty, or "other".
func senderKindLabel(sender string) string {
	if sender == "" {
		return "none"
	}
	kind, _, found := strings.Cut(sender, ":")
	if found && (kind == "agent" || kind == "user") {
		return kind
	}
	return "other"
}

// correlateToTask determines the taskID for a broker message. The topic is
// checked against the task's caller (Constraint 1).
//
// Plugin mode (sdkTaskStore == nil): the local cache of executor tasks is
// the only source, and every message must pass the acceptance table
// (correlatePluginTask). Standalone mode: the SDK store is authoritative.
func (b *Bridge) correlateToTask(ctx context.Context, projectID, agentSlug, topic string, msg *messages.StructuredMessage) (string, error) {
	if b.sdkTaskStore == nil {
		return b.correlatePluginTask(projectID, agentSlug, topic, msg)
	}
	if taskID := msg.Metadata["a2aTaskId"]; taskID != "" {
		return b.correlateWithMetadata(ctx, projectID, agentSlug, topic, taskID)
	}
	return b.correlateWithoutMetadata(ctx, projectID, agentSlug, topic)
}

// correlatePluginTask correlates a broker message in plugin mode. It fails
// closed: a message is accepted only from an agent sender, on a user topic
// of the task's project, from the task's agent, and on the topic of the
// task's caller (the admin topic for the admin class):
//
//	T1 user topic (P, U), user caller C: entry project == P, entry agent == X, C == U
//	T2 user topic (P, U), admin class:   entry project == P, entry agent == X, U == adminTopicUserID()
//	T3 non-user or unparseable topic:    never
//	T4 sender empty or not agent:<slug>: never
//
// With a2aTaskId metadata the named cache entry must pass; without it, the
// newest entry under (P, X) that passes is chosen.
//
// HandleBrokerMessage derives agentSlug and projectID from the same sender
// and topic, so there the sender and project compares below always agree.
// They are kept so that this function enforces T1-T4 on its own, whatever
// its caller passes (the acceptance table tests call it directly).
func (b *Bridge) correlatePluginTask(projectID, agentSlug, topic string, msg *messages.StructuredMessage) (string, error) {
	if sender := extractAgentIDFromSender(msg.Sender); sender == "" || sender != agentSlug {
		return "", &pushDropError{reason: pushDropSender}
	}
	parsed, err := projectkeys.ParseTopic(topic)
	if err != nil || parsed.Kind != projectkeys.TopicKindUser || parsed.Actor == "" {
		return "", &pushDropError{reason: pushDropTopicKind}
	}
	if parsed.ProjectID != projectID {
		return "", &pushDropError{reason: pushDropProject}
	}

	b.tasksMu.RLock()
	defer b.tasksMu.RUnlock()

	if taskID := msg.Metadata["a2aTaskId"]; taskID != "" {
		entry, ok := b.activeTasks[taskID]
		if !ok {
			return "", &pushDropError{reason: pushDropNoTask}
		}
		if reason := b.pushAcceptReason(entry, parsed.ProjectID, agentSlug, parsed.Actor); reason != "" {
			return "", &pushDropError{reason: reason}
		}
		return taskID, nil
	}

	reason := pushDropNoTask
	ids := b.agentTasks[agentKey(parsed.ProjectID, agentSlug)]
	for i := len(ids) - 1; i >= 0; i-- {
		entry, ok := b.activeTasks[ids[i]]
		if !ok {
			continue
		}
		r := b.pushAcceptReason(entry, parsed.ProjectID, agentSlug, parsed.Actor)
		if r == "" {
			return ids[i], nil
		}
		reason = r
	}
	return "", &pushDropError{reason: reason}
}

// pushAcceptReason checks a plugin-mode cache entry against a message's
// topic project, sender agent and topic user. It returns "" when the entry
// accepts the message, otherwise the reason code of the refusal.
func (b *Bridge) pushAcceptReason(entry activeTaskEntry, topicProject, senderAgent, topicUser string) string {
	entryProject, entryAgent, _ := strings.Cut(entry.aKey, ":")
	if entryProject != topicProject {
		return pushDropProject
	}
	if entryAgent != senderAgent {
		return pushDropAgent
	}
	want := b.adminTopicUserID()
	if entry.userCaller {
		want = entry.callerUserID
	}
	if want == "" || topicUser != want {
		return pushDropTopicUser
	}
	return ""
}

// correlateWithMetadata handles broker messages that carry a2aTaskId in
// standalone mode: the SDK store is authoritative, and a legacy row never
// stands in for SDK caller/route validation.
func (b *Bridge) correlateWithMetadata(ctx context.Context, projectID, agentSlug, topic, taskID string) (string, error) {
	sdkTask, callerUserID, sdkErr := b.sdkTaskStore.GetByIDAndAgent(ctx, taskID, projectID, agentSlug)
	if sdkErr == nil && sdkTask != nil {
		// A canceled SDK snapshot fences late broker delivery: no assistant
		// reply may be appended after a cross-replica cancel.
		if sdkTask.Task.Status.State == a2a.TaskStateCanceled {
			return "", &pushDropError{reason: pushDropNoTask}
		}
		if err := b.validateTopicUser(topic, callerUserID, taskID); err != nil {
			return "", err
		}
		if err := b.requireTopicUserForFederatedTask(ctx, topic, taskID); err != nil {
			return "", err
		}
		if err := b.requireAdminTopicForAgentTask(ctx, topic, callerUserID, taskID); err != nil {
			return "", err
		}
		return taskID, nil
	}
	// SDK miss/error → fail closed. A stale legacy row must not stand in
	// for SDK validation.
	b.log.Debug("SDK metadata correlation failed, fail closed",
		"task_id", taskID, "project", projectID, "agent", agentSlug)
	return "", &pushDropError{reason: pushDropNoTask}
}

// correlateWithoutMetadata handles broker messages without a2aTaskId in
// standalone mode, with the durable SDK store's ambiguity-safe uniqueness
// check. The local cache may accelerate the lookup but never authorizes
// alone.
func (b *Bridge) correlateWithoutMetadata(ctx context.Context, projectID, agentSlug, topic string) (string, error) {
	// Always call FindActiveSDKTaskForAgent first to enforce uniqueness.
	// This fails closed on ambiguity (multiple active tasks) and on empty
	// project/agent keys.
	sdkTaskID, callerUserID, sdkErr := b.sdkTaskStore.FindActiveSDKTaskForAgent(ctx, projectID, agentSlug)
	if sdkErr != nil {
		b.log.Debug("SDK no-metadata correlation failed, fail closed",
			"error", sdkErr, "project", projectID, "agent", agentSlug)
		return "", &pushDropError{reason: pushDropNoTask}
	}

	// Local cache can accelerate: if the cached candidate matches the
	// unique durable result, log the hit.
	aKey := agentKey(projectID, agentSlug)
	b.tasksMu.RLock()
	var cachedMatch bool
	if ids := b.agentTasks[aKey]; len(ids) > 0 {
		cachedMatch = ids[len(ids)-1] == sdkTaskID
	}
	b.tasksMu.RUnlock()

	if cachedMatch {
		b.log.Debug("no-metadata correlation: cache hit matches durable unique result",
			"task_id", sdkTaskID, "project", projectID, "agent", agentSlug)
	}

	// Validate topic user against stored caller.
	if err := b.validateTopicUser(topic, callerUserID, sdkTaskID); err != nil {
		return "", err
	}
	if err := b.requireTopicUserForFederatedTask(ctx, topic, sdkTaskID); err != nil {
		return "", err
	}
	if err := b.requireAdminTopicForAgentTask(ctx, topic, callerUserID, sdkTaskID); err != nil {
		return "", err
	}
	return sdkTaskID, nil
}

// requireAdminTopicForAgentTask is the standalone-mode check that a reply
// on another user's topic is not correlated to an agent caller's task
// (validateTopicUser accepts every topic for a task that stores no caller
// user ID, as agent callers' tasks do). The replies to an agent caller
// arrive on the bridge admin's user topic (subscribeAdminUserTopics), so
// only that topic or a topic with no user qualifies. It fails closed when
// the store cannot tell.
func (b *Bridge) requireAdminTopicForAgentTask(ctx context.Context, topic, callerUserID, taskID string) error {
	if callerUserID != "" {
		return nil
	}
	if topicUserID := extractUserIDFromTopic(topic); topicUserID == "" || topicUserID == b.adminTopicUserID() {
		return nil
	}
	agent, err := b.sdkTaskStore.IsAgentCallerTask(ctx, taskID)
	if err != nil {
		return fmt.Errorf("check task owner for %s: %w", taskID, err)
	}
	if agent {
		b.log.Warn("dropping message: another user's topic for an agent caller's task", "task_id", taskID)
		return &pushDropError{reason: pushDropTopicUser}
	}
	return nil
}

// requireTopicUserForFederatedTask is the standalone-mode check that a
// reply on a topic with no user (validateTopicUser accepts those) is not
// correlated to a task owned by a federated user caller: such a task takes
// replies only on its own account's user topic, which validateTopicUser has
// matched against the stored caller. It fails closed when the store cannot
// tell.
func (b *Bridge) requireTopicUserForFederatedTask(ctx context.Context, topic, taskID string) error {
	if extractUserIDFromTopic(topic) != "" {
		return nil
	}
	federated, err := b.sdkTaskStore.IsFederatedUserTask(ctx, taskID)
	if err != nil {
		return fmt.Errorf("check task owner for %s: %w", taskID, err)
	}
	if federated {
		b.log.Warn("dropping message: no user topic for a federated user's task", "task_id", taskID)
		return &pushDropError{reason: pushDropTopicUser}
	}
	return nil
}

// validateTopicUser checks that the topic's user matches the stored caller.
// Returns nil if validation passes or is not applicable.
func (b *Bridge) validateTopicUser(topic, callerUserID, taskID string) error {
	topicUserID := extractUserIDFromTopic(topic)
	if topicUserID == "" {
		return nil
	}
	if callerUserID != "" && topicUserID != callerUserID {
		b.log.Warn("dropping message: topic user mismatch", "task_id", taskID)
		return &pushDropError{reason: pushDropTopicUser}
	}
	return nil
}

// extractUserIDFromTopic extracts the user ID from a broker topic.
// Returns "" for non-user topics or parse failures.
func extractUserIDFromTopic(topic string) string {
	parsed, err := projectkeys.ParseTopic(topic)
	if err != nil {
		return ""
	}
	if parsed.Kind == projectkeys.TopicKindUser {
		return parsed.Actor
	}
	return ""
}

// processAndAppendEvent translates a broker message to an event, appends it to
// the event log, CAS-updates task state, and conditionally fires push notifications.
//
// dedupKey is the explicit dedup key the reply poller passes; the push path
// passes "", and the key is then taken from the message. The "poll:" prefix
// is reserved for the reply poller: a message's msgId with that prefix is
// ignored and the content hash is used instead, so only the poller can
// produce a poll: key.
func (b *Bridge) processAndAppendEvent(ctx context.Context, taskID, agentSlug string, msg *messages.StructuredMessage, dedupKey string) {
	// Determine the dedup key unless the caller passed one.
	if dedupKey == "" {
		if msgID, ok := msg.Metadata["msgId"]; ok && msgID != "" && !strings.HasPrefix(msgID, replyPollDedupPrefix) {
			dedupKey = msgID
		} else {
			// Generate a deterministic key from taskID + content hash.
			h := sha256.Sum256([]byte(taskID + msg.Msg + msg.Timestamp))
			dedupKey = fmt.Sprintf("%x", h[:16])
		}
	}

	if msg.Type == messages.TypeStateChange {
		taskState := MapActivityToTaskState(stateChangeActivity(msg))
		isFinal := IsTerminalState(taskState)

		statusPayload, _ := json.Marshal(TaskStatusUpdate{
			TaskID: taskID,
			Status: TaskStatus{State: taskState},
		})

		if _, err := b.store.AppendTaskEvent(ctx, &state.TaskEvent{
			TaskID:   taskID,
			Kind:     "status",
			Payload:  statusPayload,
			Final:    isFinal,
			DedupKey: dedupKey,
		}); err != nil {
			b.log.Error("failed to append task event", "task_id", taskID, "kind", "status", "error", err)
		}

		changed, err := b.store.UpdateTaskState(ctx, taskID, taskState)
		if err != nil {
			b.log.Error("failed to update task state", "error", err, "task_id", taskID)
		}

		if changed && isFinal {
			if b.metrics != nil {
				b.metrics.TasksCompleted.WithLabelValues(taskState).Inc()
			}
			// This instance won the CAS — dispatch push notifications.
			event := StreamEvent{
				StatusUpdate: &TaskStatusUpdate{
					TaskID: taskID,
					Status: TaskStatus{State: taskState},
					Final:  true,
				},
			}
			b.push.Dispatch(ctx, taskID, event)

			// Unregister from local cache.
			b.tasksMu.RLock()
			aKey := b.activeTasks[taskID].aKey
			b.tasksMu.RUnlock()
			if aKey == "" {
				aKey = agentKey("", agentSlug)
			}
			b.unregisterActiveTask(taskID, aKey)
		} else if changed {
			// Non-terminal state change — still dispatch push for subscribers.
			event := StreamEvent{
				StatusUpdate: &TaskStatusUpdate{
					TaskID: taskID,
					Status: TaskStatus{State: taskState},
					Final:  false,
				},
			}
			b.push.Dispatch(ctx, taskID, event)
		}
		return
	}

	// Content message — write to event log.
	// Touch the DB timestamp so the janitor doesn't reap active tasks
	// whose only recent activity is content messages.
	if err := b.store.TouchTask(ctx, taskID); err != nil {
		b.log.Error("failed to refresh task timestamp for content message",
			"task_id", taskID, "error", err)
	}

	a2aMsg, artifacts := TranslateScionToA2A(msg)

	currentState := TaskStateWorking
	legacyTerminal := false
	if task, err := b.store.GetTask(ctx, taskID); err != nil {
		b.log.Error("failed to get task for content message",
			"task_id", taskID, "error", err)
	} else if task != nil {
		currentState = task.State
		legacyTerminal = IsTerminalState(task.State)
	}

	// An input-needed message is the agent asking the caller a question. The
	// response state is derived from the message type, not from the legacy
	// store: SDK executor tasks have no legacy row, so the CAS below updates
	// nothing for them. The CAS is a best-effort update of the legacy row
	// when one exists (the store itself refuses to leave a terminal state).
	// For a legacy task that is already terminal, the artifact and message
	// events are not labelled input-required. Otherwise the artifact carries
	// the state so the question is not mistaken for the final answer.
	artifactState := ""
	if msg.Type == messages.TypeInputNeeded && !legacyTerminal {
		if _, err := b.store.UpdateTaskState(ctx, taskID, TaskStateInputRequired); err != nil {
			b.log.Error("failed to update task state", "error", err, "task_id", taskID)
		}
		currentState = TaskStateInputRequired
		artifactState = TaskStateInputRequired
	}

	// Write artifact events.
	for _, art := range artifacts {
		artPayload, _ := json.Marshal(TaskArtifactUpdate{
			TaskID:   taskID,
			Artifact: art,
			State:    artifactState,
		})
		if _, err := b.store.AppendTaskEvent(ctx, &state.TaskEvent{
			TaskID:   taskID,
			Kind:     "artifact",
			Payload:  artPayload,
			Final:    false,
			DedupKey: dedupKey + ":artifact:" + art.ArtifactID,
		}); err != nil {
			b.log.Error("failed to append task event", "task_id", taskID, "kind", "artifact", "error", err)
		}
		artEvent := StreamEvent{
			ArtifactUpdate: &TaskArtifactUpdate{
				TaskID:   taskID,
				Artifact: art,
				State:    artifactState,
			},
		}
		b.push.Dispatch(ctx, taskID, artEvent)
	}

	// Write message event.
	msgPayload, _ := json.Marshal(TaskStatusUpdate{
		TaskID: taskID,
		Status: TaskStatus{
			State:   currentState,
			Message: &a2aMsg,
		},
	})
	if _, err := b.store.AppendTaskEvent(ctx, &state.TaskEvent{
		TaskID:   taskID,
		Kind:     "message",
		Payload:  msgPayload,
		Final:    false,
		DedupKey: dedupKey + ":message",
	}); err != nil {
		b.log.Error("failed to append task event", "task_id", taskID, "kind", "message", "error", err)
	}

	statusEvent := StreamEvent{
		StatusUpdate: &TaskStatusUpdate{
			TaskID: taskID,
			Status: TaskStatus{
				State:   currentState,
				Message: &a2aMsg,
			},
			Final: false,
		},
	}
	b.push.Dispatch(ctx, taskID, statusEvent)
}

// stateChangeActivity returns the agent activity a state-change message
// reports. Hub notifications carry the activity in Status and a
// human-readable sentence in Msg ("x has reached a state of COMPLETED: ..."),
// so Status is authoritative; Msg is used only when Status is empty.
func stateChangeActivity(msg *messages.StructuredMessage) string {
	if msg == nil {
		return ""
	}
	if msg.Status != "" {
		return msg.Status
	}
	return msg.Msg
}

// failFollowUpTask centralises the failure-notification pattern for follow-up
// messages: update DB state via CAS, increment metrics, write failure event
// to the log, and dispatch push notifications.
func (b *Bridge) failFollowUpTask(taskID string) {
	changed, err := b.store.UpdateTaskState(b.shutdownCtx, taskID, TaskStateFailed)
	if err != nil {
		b.log.Error("failed to update task state", "error", err, "task_id", taskID)
	}
	if changed {
		if b.metrics != nil {
			b.metrics.TasksCompleted.WithLabelValues(TaskStateFailed).Inc()
		}
		failPayload, _ := json.Marshal(TaskStatusUpdate{
			TaskID: taskID,
			Status: TaskStatus{State: TaskStateFailed},
		})
		if _, err := b.store.AppendTaskEvent(b.shutdownCtx, &state.TaskEvent{
			TaskID:  taskID,
			Kind:    "status",
			Payload: failPayload,
			Final:   true,
		}); err != nil {
			b.log.Error("failed to append task event", "task_id", taskID, "kind", "status", "error", err)
		}
		failEvent := StreamEvent{
			StatusUpdate: &TaskStatusUpdate{
				TaskID: taskID,
				Status: TaskStatus{State: TaskStateFailed},
				Final:  true,
			},
		}
		b.push.Dispatch(b.shutdownCtx, taskID, failEvent)
	}
}

// callerHubClient creates a per-request Hub client authenticated as the caller.
// For UAT and external bearer callers (tokens the Hub already introspected
// via /api/v1/auth/me — Scion PATs and, under hubBearer, anything else the
// Hub accepted, e.g. a forwarded Google token), the original token is passed
// through to the Hub unchanged.
// For JWT callers, a fresh 5-minute JWT is minted for the caller's identity.
// For federation callers, the bridge's admin auth is used with the federation
// token passed via X-Scion-Federation-Token header.
//
// All cases compose transport auth (IAP / Cloud Run invoker) into the HTTP
// transport chain when configured, so per-caller clients can reach hubs behind
// identity-aware proxies.
func (b *Bridge) callerHubClient(caller *CallerIdentity) (hubclient.Client, error) {
	switch caller.TokenType {
	case "uat", "bearer":
		opts := []hubclient.Option{hubclient.WithBearerToken(caller.RawToken)}
		if b.transportSrc != nil {
			opts = append(opts, hubclient.WithTransportAuth(b.transportSrc, b.transportMode))
		}
		return hubclient.New(b.config.Hub.Endpoint, opts...)
	case "jwt":
		// Re-mint a 5-minute JWT for the caller's identity using the bridge's
		// signing key. This is the same infrastructure used for the bridge's
		// own admin identity.
		mintAuth := identity.NewMintingAuth(b.minter,
			caller.UserID, caller.Email, caller.Role, 5*time.Minute)
		opts := []hubclient.Option{hubclient.WithAuthenticator(mintAuth)}
		if b.transportSrc != nil {
			opts = append(opts, hubclient.WithTransportAuth(b.transportSrc, b.transportMode))
		}
		return hubclient.New(b.config.Hub.Endpoint, opts...)
	case "federation":
		// For federation callers, use the bridge's admin auth for Hub API
		// access, but inject the X-Scion-Federation-Token header so the Hub
		// can identify the federated agent. The bridge acts as a proxy:
		// its admin identity authorizes the API call, the federation header
		// carries the agent's identity for the Hub to validate.
		if b.minter == nil {
			return nil, fmt.Errorf("federation hub client: bridge has no signing key")
		}
		hubUserID := b.config.Hub.UserID
		if hubUserID == "" {
			hubUserID = b.config.Hub.User
		}
		mintAuth := identity.NewMintingAuth(b.minter,
			hubUserID, b.config.Hub.User, "admin", 5*time.Minute)

		// Compose: transport auth (IAP/invoker) → federation header injection.
		base := http.DefaultTransport
		if b.transportSrc != nil {
			base = transportauth.Wrap(base, b.transportSrc, b.transportMode)
		}

		fedTransport, err := newFederationHeaderTransport(base, caller.RawToken, b.config.Hub.Endpoint)
		if err != nil {
			return nil, err
		}

		// WithHTTPClient must come before WithAuthenticator so that the
		// federation header transport is set as the base before auth wraps it.
		opts := []hubclient.Option{
			hubclient.WithHTTPClient(&http.Client{
				Transport: fedTransport,
			}),
			hubclient.WithAuthenticator(mintAuth),
		}
		if b.transportSrc != nil {
			opts = append(opts, hubclient.WithTransportAuth(b.transportSrc, b.transportMode))
		}
		return hubclient.New(b.config.Hub.Endpoint, opts...)
	case "ge_exchange":
		// GE exchange: the Hub has already validated the Google credential and
		// returned a Hub access token (stored in RawToken). This token is used
		// directly as a bearer token for downstream Hub operations, just like
		// a UAT. Transport auth (IAP / Cloud Run invoker) is composed when
		// configured.
		opts := []hubclient.Option{hubclient.WithBearerToken(caller.RawToken)}
		if b.transportSrc != nil {
			opts = append(opts, hubclient.WithTransportAuth(b.transportSrc, b.transportMode))
		}
		return hubclient.New(b.config.Hub.Endpoint, opts...)
	default:
		return nil, fmt.Errorf("unknown token type: %s", caller.TokenType)
	}
}

// subscribeAllUserTopics subscribes to the wildcard user topic for per-user
// mode. This captures replies to all users' messages in the project.
// The broker's eventbus supports NATS-style * wildcards (confirmed by
// TestInProcessEventBus_WildcardSubscribe).
func (b *Bridge) subscribeAllUserTopics(projectID string) {
	pattern := projectkeys.AllUserTopic(projectID)
	if err := b.broker.RequestSubscription(pattern); err != nil {
		b.log.Warn("failed to request wildcard subscription", "pattern_kind", topicKindLabel(pattern), "error", err)
	}
}

// subscribeUserTopic subscribes to the user topic of userID alone, for a
// federated user caller (userID is its hub account ID): the bridge takes in
// that user's replies and no other user's.
func (b *Bridge) subscribeUserTopic(projectID, userID string) {
	pattern := projectkeys.UserTopic(projectID, userID)
	if err := b.broker.RequestSubscription(pattern); err != nil {
		b.log.Warn("failed to request subscription", "pattern", pattern, "error", err)
	}
}

// subscribeAdminUserTopics subscribes to the bridge admin's user topic (legacy mode).
// The hub publishes a reply on the recipient's user ID, so the topic is the
// admin's user ID when configured (adminTopicUserID).
func (b *Bridge) subscribeAdminUserTopics(projectID string) {
	pattern := projectkeys.UserTopic(projectID, b.adminTopicUserID())
	if err := b.broker.RequestSubscription(pattern); err != nil {
		b.log.Warn("failed to request subscription", "pattern_kind", topicKindLabel(pattern), "error", err)
	}
}

// GenerateAgentCard builds an agent card for the given project and agent,
// enriching it with metadata from the Hub API when available.
func (b *Bridge) GenerateAgentCard(ctx context.Context, projectSlug, agentSlug string) map[string]interface{} {
	name := agentSlug
	description := fmt.Sprintf("Scion agent %s in project %s", agentSlug, projectSlug)
	var skills []map[string]interface{}

	if agent := b.lookupAgent(ctx, projectSlug, agentSlug); agent != nil {
		if agent.Name != "" {
			name = agent.Name
		}
		if desc, ok := agent.Annotations["description"]; ok && desc != "" {
			description = desc
		} else if agent.TaskSummary != "" {
			description = agent.TaskSummary
		}
		if agent.Labels != nil {
			for k, v := range agent.Labels {
				if strings.HasPrefix(k, "skill/") {
					skills = append(skills, map[string]interface{}{
						"id":          strings.TrimPrefix(k, "skill/"),
						"name":        strings.TrimPrefix(k, "skill/"),
						"description": v,
					})
				}
			}
		}
	}

	return b.buildAgentCard(projectSlug, agentSlug, name, description, skills)
}

// buildAgentCard returns the agent card for agentSlug in projectSlug with
// the given display name, description and skills; with no skills, a single
// skill named after the agent.
func (b *Bridge) buildAgentCard(projectSlug, agentSlug, name, description string, skills []map[string]interface{}) map[string]interface{} {
	cfg := b.effectiveConfig()
	baseURL := strings.TrimRight(cfg.Bridge.ExternalURL, "/")
	agentURL := fmt.Sprintf("%s/projects/%s/agents/%s", baseURL, projectSlug, agentSlug)

	if len(skills) == 0 {
		skills = []map[string]interface{}{
			{
				"id":          agentSlug,
				"name":        name,
				"description": fmt.Sprintf("Interact with agent %s", name),
			},
		}
	}

	jsonrpcURL := agentURL + "/jsonrpc"
	card := map[string]interface{}{
		"name":        name,
		"description": description,
		"url":         agentURL,
		"version":     "1.0.0",
		"capabilities": map[string]bool{
			"streaming":         true,
			"pushNotifications": true,
		},
		"defaultInputModes":  []string{"text/plain", "application/json"},
		"defaultOutputModes": []string{"text/plain", "application/json"},
		"skills":             skills,
	}

	// Build supported interfaces list.
	interfaces := []map[string]interface{}{
		{
			"url":             jsonrpcURL,
			"protocolBinding": "JSONRPC",
			"protocolVersion": "1.0",
		},
	}
	// Only advertise REST v0.3 when the handler is active.
	if b.v0RESTEnabled {
		interfaces = append(interfaces, map[string]interface{}{
			"url":             agentURL,
			"protocolBinding": "REST",
			"protocolVersion": "0.3",
		})
		// v0.3 compatibility flat fields — legacy clients read these directly
		// instead of supportedInterfaces.
		card["protocolVersion"] = "0.3"
		card["preferredTransport"] = "REST"
	}
	card["supportedInterfaces"] = interfaces

	if cfg.Bridge.Provider.Organization != "" {
		card["provider"] = map[string]string{
			"organization": cfg.Bridge.Provider.Organization,
			"url":          cfg.Bridge.Provider.URL,
		}
	}

	return card
}

// lookupAgent fetches agent metadata from the Hub API, returning nil on failure.
// Results are cached for agentCacheTTL to avoid listing all agents on every call.
func (b *Bridge) lookupAgent(ctx context.Context, projectSlug, agentSlug string) *hubclient.Agent {
	cacheKey := projectSlug + ":" + agentSlug

	b.agentCacheMu.RLock()
	if entry, ok := b.agentCache[cacheKey]; ok && time.Since(entry.cachedAt) < agentCacheTTL {
		b.agentCacheMu.RUnlock()
		return entry.agent
	}
	b.agentCacheMu.RUnlock()

	if b.hubClient == nil {
		return nil
	}
	agentSvc := b.hubClient.Agents()
	if agentSvc == nil {
		return nil
	}
	agents, err := agentSvc.List(ctx, &hubclient.ListAgentsOptions{ProjectID: projectSlug})
	if err != nil {
		b.log.Debug("failed to list agents for card enrichment", "error", err)
		return nil
	}

	var result *hubclient.Agent
	for _, a := range agents.Agents {
		if a.Name == agentSlug || a.Slug == agentSlug {
			agentCopy := a
			result = &agentCopy
			break
		}
	}

	b.agentCacheMu.Lock()
	b.agentCache[cacheKey] = &agentCacheEntry{agent: result, cachedAt: time.Now()}
	b.agentCacheMu.Unlock()

	return result
}

func (b *Bridge) evictStaleAgentCache() {
	cutoff := 2 * agentCacheTTL
	b.agentCacheMu.Lock()
	for key, entry := range b.agentCache {
		if time.Since(entry.cachedAt) >= cutoff {
			delete(b.agentCache, key)
		}
	}
	b.agentCacheMu.Unlock()
}

// GetProjectConfig returns the configuration for a project slug, or nil if not configured.
// Returns a pointer to a copy to avoid aliasing the live config slice.
func (b *Bridge) GetProjectConfig(projectSlug string) *ProjectConfig {
	cfg := b.effectiveConfig()
	for i := range cfg.Projects {
		if cfg.Projects[i].Slug == projectSlug {
			pc := cfg.Projects[i]
			return &pc
		}
	}
	return nil
}

// isDeleteInProgress reports whether err is the hub's delete_in_progress
// answer.
func isDeleteInProgress(err error) bool {
	var apiErr *apiclient.APIError
	return errors.As(err, &apiErr) && apiErr.Code == apiclient.ErrCodeDeleteInProgress
}

// isStartOutcomeUnknown reports whether err is the hub's 504
// start_outcome_unknown answer to a synchronous create: the hub kept the
// agent, which may still be starting.
func isStartOutcomeUnknown(err error) bool {
	var apiErr *apiclient.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusGatewayTimeout && apiErr.Code == apiclient.ErrCodeStartOutcomeUnknown
}

// startOutcomeUnknownError reports an auto-provision synchronous create whose
// dispatch got no answer (504 start_outcome_unknown): the hub kept the agent,
// which may still be starting.
type startOutcomeUnknownError struct {
	slug string
	err  error
}

func (e *startOutcomeUnknownError) Error() string {
	return fmt.Sprintf("Could not confirm that agent %q started; the agent may still be starting (%v)", e.slug, e.err)
}

func (e *startOutcomeUnknownError) Unwrap() error { return e.err }

// agentBeingDeleted reports whether a listed agent is going away: it is
// soft-deleted, or a delete holds it. A delete holds it while its view
// reads deleting (the hub's finalizing step included), and also when it
// failed while finalizing (stage finalizing, typically a lapsed lease):
// teardown has run and the hub refuses to start it until a retry or force.
// Any other failed delete leaves the agent live, so it is not being
// deleted.
func agentBeingDeleted(a *hubclient.Agent) bool {
	if !a.DeletedAt.IsZero() {
		return true
	}
	if a.Deletion == nil {
		return false
	}
	return a.Deletion.State == hubclient.DeletionStateDeleting || a.Deletion.Stage == hubclient.DeletionStageFinalizing
}

// findAdoptableAgent returns (a copy of) the first listed agent whose name
// or slug is agentSlug, skipping agents that are being deleted
// (ptone/scion#3455); nil when there is none.
func findAdoptableAgent(agents []hubclient.Agent, agentSlug string) *hubclient.Agent {
	for i := range agents {
		a := &agents[i]
		if a.Name != agentSlug && a.Slug != agentSlug {
			continue
		}
		if agentBeingDeleted(a) {
			continue
		}
		found := *a
		return &found
	}
	return nil
}

// adoptAgent returns the adoptable agent's ID and project (empty when there
// is none) and, when its launch is still active (launched by another
// client, or by an earlier create of ours), the agent itself, so the caller
// waits for it before sending.
func adoptAgent(agents []hubclient.Agent, agentSlug string) (agentID, projectID string, launching *hubclient.Agent) {
	a := findAdoptableAgent(agents, agentSlug)
	if a == nil {
		return "", "", nil
	}
	if hubclient.LaunchActive(a) {
		launching = a
	}
	return a.ID, a.ProjectID, launching
}

// resolveContext maps an A2A context to a Scion agent, creating a new context if needed.
// It is a test convenience: the send paths use resolveContextLaunch, which
// also returns the agent to wait for. It is kept so the tests that resolve
// a context without a send stay unchanged.
func (b *Bridge) resolveContext(ctx context.Context, projectSlug, agentSlug, contextID string) (*state.Context, error) {
	agentCtx, _, err := b.resolveContextLaunch(ctx, projectSlug, agentSlug, contextID)
	return agentCtx, err
}

// resolveContextLaunch is resolveContext that also returns the agent to wait
// for before the first send: the create answer when the hub accepted the
// create asynchronously, or the adopted agent when it is still launching.
// It is nil when the agent needs no wait, and for an existing context.
func (b *Bridge) resolveContextLaunch(ctx context.Context, projectSlug, agentSlug, contextID string) (*state.Context, *hubclient.Agent, error) {
	if contextID != "" {
		existing, err := b.store.GetContext(ctx, contextID)
		if err != nil {
			return nil, nil, fmt.Errorf("get context: %w", err)
		}
		if existing != nil {
			if existing.ProjectID != projectSlug || existing.AgentSlug != agentSlug {
				return nil, nil, fmt.Errorf("%w: context does not belong to %s/%s", ErrContextUnknown, projectSlug, agentSlug)
			}
			if err := b.store.TouchContext(ctx, contextID); err != nil {
				b.log.Error("failed to touch context", "context_id", contextID, "error", err)
			}
			return existing, nil, nil
		}
		return nil, nil, fmt.Errorf("%w: %s", ErrContextUnknown, contextID)
	}

	agents, err := b.hubClient.Agents().List(ctx, &hubclient.ListAgentsOptions{ProjectID: projectSlug})
	if err != nil {
		return nil, nil, fmt.Errorf("list agents: %w", err)
	}

	agentID, projectID, launching := adoptAgent(agents.Agents, agentSlug)
	if agentID == "" {
		// Federation callers never trigger bridge auto-provisioning: they may
		// only reach existing agents.
		if caller := callerIdentityFromContext(ctx); caller != nil && caller.TokenType == "federation" {
			return nil, nil, fmt.Errorf("%w: %q", ErrAgentNotFound, agentSlug)
		}
		projectCfg := b.GetProjectConfig(projectSlug)
		if projectCfg == nil || !projectCfg.AutoProvision || projectCfg.DefaultTemplate == "" {
			return nil, nil, fmt.Errorf("%w: %q", ErrAgentNotFound, agentSlug)
		}

		b.log.Info("auto-provisioning agent", "slug", agentSlug, "project", projectSlug, "template", projectCfg.DefaultTemplate)
		created, err := b.hubClient.Agents().Create(ctx, &hubclient.CreateAgentRequest{
			Name:      agentSlug,
			ProjectID: projectSlug,
			Template:  projectCfg.DefaultTemplate,
			Labels:    map[string]string{"a2a-bridge/auto-provisioned": "true"},
			// A hub with async launch answers once the broker accepts the
			// create; the agent is then still launching (waited for below
			// by the caller). Other hubs answer synchronously.
			AcceptAsyncLaunch: b.effectiveConfig().asyncCreateEnabled(),
		})
		if err != nil {
			// The hub answers delete_in_progress when the agent this create
			// made was deleted before the create completed: an agent of
			// that name found now is the one being deleted, so it is not
			// adopted (ptone/scion#3455).
			if isDeleteInProgress(err) {
				return nil, nil, fmt.Errorf("auto-provision agent %q: %w", agentSlug, err)
			}
			// On 504 start_outcome_unknown from a synchronous create, the hub
			// kept the agent and it may still be starting without an active
			// async launch record: do not adopt and send while non-running,
			// and report that it may still be starting (ptone/scion#5133).
			if isStartOutcomeUnknown(err) {
				return nil, nil, &startOutcomeUnknownError{slug: agentSlug, err: err}
			}
			// Concurrent create may have succeeded; re-list to find the agent.
			retryAgents, retryErr := b.hubClient.Agents().List(ctx, &hubclient.ListAgentsOptions{ProjectID: projectSlug})
			if retryErr != nil {
				return nil, nil, fmt.Errorf("auto-provision agent %q: %w", agentSlug, err)
			}
			agentID, projectID, launching = adoptAgent(retryAgents.Agents, agentSlug)
			if agentID == "" {
				return nil, nil, fmt.Errorf("auto-provision agent %q: %w", agentSlug, err)
			}
		} else {
			agentID = created.Agent.ID
			projectID = created.Agent.ProjectID
			if hubclient.LaunchActive(created.Agent) {
				launching = created.Agent
			}
		}
	}
	if projectID == "" {
		projectID = projectSlug
	}

	newContextID := uuid.New().String()
	now := time.Now()
	agentCtx := &state.Context{
		ContextID:  newContextID,
		ProjectID:  projectID,
		AgentSlug:  agentSlug,
		AgentID:    agentID,
		CreatedAt:  now,
		LastActive: now,
	}
	if err := b.store.CreateContext(ctx, agentCtx); err != nil {
		return nil, nil, fmt.Errorf("create context: %w", err)
	}

	return agentCtx, launching, nil
}

// adminTopicUserID is the user the bridge admin credential is minted for:
// Hub.UserID when set, else Hub.User. Replies to calls without a caller are
// published on this user's topic.
func (b *Bridge) adminTopicUserID() string {
	if b.config == nil {
		return ""
	}
	if b.config.Hub.UserID != "" {
		return b.config.Hub.UserID
	}
	return b.config.Hub.User
}

// registerActiveTask registers a task in the admin class (no caller).
func (b *Bridge) registerActiveTask(taskID, aKey string) {
	b.registerActiveTaskFor(taskID, aKey, nil)
}

// registerActiveTaskFor registers a task with its caller for push
// correlation: a user caller's user ID, or the admin class for a nil caller
// or an agent caller. A re-registration (a continuation) keeps the earlier
// caller and poller mark.
func (b *Bridge) registerActiveTaskFor(taskID, aKey string, caller *CallerIdentity) {
	b.tasksMu.Lock()
	defer b.tasksMu.Unlock()
	entry := activeTaskEntry{aKey: aKey, createdAt: time.Now()}
	if caller != nil && !caller.IsAgent() {
		entry.userCaller = true
		entry.callerUserID = caller.UserID
	}
	// Only append to agentTasks if the task is not already registered,
	// preventing duplicate entries from concurrent follow-ups.
	if existing, exists := b.activeTasks[taskID]; exists {
		entry.userCaller = existing.userCaller
		entry.callerUserID = existing.callerUserID
		entry.pollerLive = existing.pollerLive
	} else {
		b.agentTasks[aKey] = append(b.agentTasks[aKey], taskID)
	}
	b.activeTasks[taskID] = entry
}

// setTaskPollerLive sets or clears a registered task's poller mark.
func (b *Bridge) setTaskPollerLive(taskID string, live bool) {
	b.tasksMu.Lock()
	defer b.tasksMu.Unlock()
	if entry, ok := b.activeTasks[taskID]; ok {
		entry.pollerLive = live
		b.activeTasks[taskID] = entry
	}
}

// taskPollerLive reports whether a task's executor call has a live reply
// poller in this process.
func (b *Bridge) taskPollerLive(taskID string) bool {
	b.tasksMu.RLock()
	defer b.tasksMu.RUnlock()
	return b.activeTasks[taskID].pollerLive
}

// replyWaitLeaseTTL returns the TTL for a same-caller reply-wait lease.
func (b *Bridge) replyWaitLeaseTTL() time.Duration {
	if b.config != nil && b.config.Timeouts.SendMessage > 0 {
		return b.config.Timeouts.SendMessage
	}
	return 120 * time.Second
}

// acquireReplyWait acquires the same-caller reply-wait slot for key and holder.
// In standalone mode (replyWaitStore != nil), this acquires an atomic shared
// lease in the backing store across all replicas; any store error or invalid
// input fails closed. In plugin mode (replyWaitStore == nil), it uses the
// in-process replyWaits map.
func (b *Bridge) acquireReplyWait(ctx context.Context, key, holder, taskID string, ttl time.Duration) (bool, error) {
	if key == "" || holder == "" || ttl <= 0 {
		return false, fmt.Errorf("invalid reply wait arguments")
	}
	if b.replyWaitStore != nil {
		return b.replyWaitStore.AcquireReplyWait(ctx, key, holder, taskID, ttl)
	}
	b.replyWaitsMu.Lock()
	defer b.replyWaitsMu.Unlock()
	if b.replyWaits == nil {
		b.replyWaits = make(map[string]string)
	}
	if _, busy := b.replyWaits[key]; busy {
		return false, nil
	}
	b.replyWaits[key] = holder
	return true, nil
}

// heartbeatReplyWait verifies and extends the shared reply-wait lease for key
// and holder. Fails closed on invalid input or lost lease. In plugin mode
// (replyWaitStore == nil), reply waits are in-process without TTL and callers
// do not heartbeat.
func (b *Bridge) heartbeatReplyWait(ctx context.Context, key, holder string, ttl time.Duration) error {
	if key == "" || holder == "" || ttl <= 0 {
		return fmt.Errorf("invalid reply wait heartbeat arguments")
	}
	if b.replyWaitStore == nil {
		return nil
	}
	return b.replyWaitStore.HeartbeatReplyWait(ctx, key, holder, ttl)
}

// releaseReplyWait ends the reply wait for key only if still held by holder.
func (b *Bridge) releaseReplyWait(ctx context.Context, key, holder string) {
	if key == "" || holder == "" {
		return
	}
	if b.replyWaitStore != nil {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := b.replyWaitStore.ReleaseReplyWait(rctx, key, holder); err != nil && b.log != nil {
			b.log.Error("failed to release reply wait lease", "error", err)
		}
		return
	}
	b.replyWaitsMu.Lock()
	defer b.replyWaitsMu.Unlock()
	if b.replyWaits[key] == holder {
		delete(b.replyWaits, key)
	}
}

func (b *Bridge) unregisterActiveTask(taskID, aKey string) {
	b.tasksMu.Lock()
	defer b.tasksMu.Unlock()
	delete(b.activeTasks, taskID)
	tasks := b.agentTasks[aKey]
	for i, t := range tasks {
		if t == taskID {
			b.agentTasks[aKey] = append(tasks[:i], tasks[i+1:]...)
			break
		}
	}
	if len(b.agentTasks[aKey]) == 0 {
		delete(b.agentTasks, aKey)
	}
}

// parseTopic extracts project and agent identifiers from a broker topic string.
func parseTopic(topic string) (projectID, agentSlug string, err error) {
	parsed, err := projectkeys.ParseTopic(topic)
	if err != nil {
		return "", "", fmt.Errorf("malformed topic: %s", topic)
	}
	if parsed.Kind == projectkeys.TopicKindAgent {
		agentSlug = parsed.Actor
	}
	return parsed.ProjectID, agentSlug, nil
}

func extractProjectIDFromTopic(topic string) string {
	projectID, _, _ := parseTopic(topic)
	return projectID
}

// AuthorizeExposed returns nil if the project is configured and the agent
// is exposed (or no allowlist is set). Returns ErrAgentNotFound to avoid
// leaking project existence.
func (b *Bridge) AuthorizeExposed(projectSlug, agentSlug string) error {
	g := b.GetProjectConfig(projectSlug)
	if g == nil {
		return ErrAgentNotFound
	}
	if len(g.ExposedAgents) == 0 {
		return nil
	}
	for _, a := range g.ExposedAgents {
		if a == agentSlug {
			return nil
		}
	}
	return ErrAgentNotFound
}

// AuthorizeTask verifies a task belongs to the given project and agent.
// Returns nil (not an error) if the task doesn't exist or doesn't match,
// so callers can return "not found" without leaking existence.
func (b *Bridge) AuthorizeTask(taskID, projectSlug, agentSlug string) (*state.Task, error) {
	task, err := b.store.GetTask(context.Background(), taskID)
	if err != nil {
		return nil, fmt.Errorf("get task: %w", err)
	}
	if task == nil || task.ProjectID != projectSlug || task.AgentSlug != agentSlug {
		return nil, nil
	}
	return task, nil
}

// AuthorizeContext verifies a context belongs to the given project and agent.
// Returns (true, nil) on success, (false, nil) when the context doesn't exist
// or doesn't match, and (false, err) on database errors.
func (b *Bridge) AuthorizeContext(contextID, projectSlug, agentSlug string) (bool, error) {
	ctx, err := b.store.GetContext(context.Background(), contextID)
	if err != nil {
		return false, fmt.Errorf("get context: %w", err)
	}
	if ctx == nil {
		return false, nil
	}
	return ctx.ProjectID == projectSlug && ctx.AgentSlug == agentSlug, nil
}

// extractAgentIDFromSender extracts agent identity from sender field.
func extractAgentIDFromSender(sender string) string {
	if strings.HasPrefix(sender, "agent:") {
		return strings.TrimPrefix(sender, "agent:")
	}
	return ""
}
