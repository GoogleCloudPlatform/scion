// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/maintenance"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/rebuildpreflight"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
)

// operationParamAllowlist lists, per routine operation, the only parameters
// it accepts. Operations not listed here accept free-form parameters.
var operationParamAllowlist = map[string][]string{
	"update-binary":  maintenance.UpdateBinaryParams,
	"rebuild-server": {"branch", "force", "rerunOf"},
	"rebuild-web":    {"branch"},
	// The star reconciliation takes no parameters.
	entadapter.ChatStarReconcileKey: {},
	// The chat retention preview takes an optional window; the manual run
	// takes nothing.
	entadapter.ChatRetentionPreviewKey: {chatRetentionParamDays},
	entadapter.ChatRetentionRunKey:     {},
	// Decision retention preview and manual run take no parameters.
	entadapter.DecisionRetentionPreviewKey: {},
	entadapter.DecisionRetentionRunKey:     {},
	// The NFS orphan scan takes no parameters.
	entadapter.NFSOrphanScanKey: {},
}

// stringParamOperations lists the operations whose parameters must be JSON
// strings: parseMigrationParams drops any other value, which would run the
// operation as if the parameter were absent.
var stringParamOperations = map[string]bool{
	entadapter.ChatRetentionPreviewKey: true,
}

// checkStringParams refuses a run request whose "params" holds a value that
// is not a string.
func checkStringParams(body map[string]interface{}) error {
	m, _ := body["params"].(map[string]interface{})
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if _, ok := m[k].(string); !ok {
			return &maintenance.RequestError{Code: maintenance.CodeInvalidParam,
				Message: fmt.Sprintf("parameter %s must be a string", k)}
		}
	}
	return nil
}

// maintenanceOperationExperiments maps the operations that exist only while
// an experiment is on to that experiment. While it is off the operation is
// not listed and its routes answer 404.
var maintenanceOperationExperiments = map[string]string{
	entadapter.ChatRetentionPreviewKey:     experiments.ChatRetention,
	entadapter.ChatRetentionRunKey:         experiments.ChatRetention,
	entadapter.DecisionRetentionPreviewKey: experiments.DecisionRetention,
	entadapter.DecisionRetentionRunKey:     experiments.DecisionRetention,
	entadapter.NFSOrphanScanKey:            experiments.RuntimeOrphanReconcile,
}

// retiredManualMaintenanceOperations lists maintenance operation keys whose
// manual Maintenance UI card and HTTP endpoints have been retired while their
// internal row remains in the store for background startup coordination
// (claim fencing and snapshot retention).
var retiredManualMaintenanceOperations = map[string]bool{
	entadapter.UTCTimestampNormalizeKey: true,
}

// maintenanceOperationAvailable reports whether operation key is available
// through the manual maintenance HTTP API and UI (not retired, and its
// experiment, if any, is on).
func (s *Server) maintenanceOperationAvailable(key string) bool {
	if retiredManualMaintenanceOperations[key] {
		return false
	}
	name, gated := maintenanceOperationExperiments[key]
	return !gated || s.experimentEnabled(name)
}

// rawRequestParams returns the keys of a run request's "params" object,
// whatever the value types (parseMigrationParams drops non-strings, which
// must not let an unknown parameter through).
func rawRequestParams(body map[string]interface{}) map[string]string {
	keys := map[string]string{}
	if m, ok := body["params"].(map[string]interface{}); ok {
		for k := range m {
			keys[k] = ""
		}
	}
	return keys
}

// writeMaintenanceRequestError writes err as an API error, using the code and
// status of a *maintenance.RequestError (400 invalid_request otherwise).
func writeMaintenanceRequestError(w http.ResponseWriter, err error) {
	if re, ok := maintenance.IsRequestError(err); ok {
		writeError(w, re.HTTPStatus(), re.Code, re.Message, re.Details)
		return
	}
	writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, err.Error(), nil)
}

// maintenanceExclusiveGroups maps an operation key to every key whose runs
// it must not overlap. update-binary (sudo-install) and rebuild-server both
// stage <RepoPath>/scion.rebuild and install the hub binary, so they are one
// group. Keys not listed only exclude themselves.
var maintenanceExclusiveGroups = map[string][]string{
	"update-binary":  {"update-binary", "rebuild-server"},
	"rebuild-server": {"update-binary", "rebuild-server"},
}

func maintenanceExclusiveGroup(key string) []string {
	if g, ok := maintenanceExclusiveGroups[key]; ok {
		return g
	}
	return []string{key}
}

// maintenanceRunCreateMu serialises the in-flight check and run creation in
// createExclusiveMaintenanceRun, closing the check-then-create window within
// this hub process (a single-node hub is one process).
var maintenanceRunCreateMu sync.Mutex

// maintenanceGroupInFlight returns the in-flight run (running or restarting)
// of any operation in key's exclusive group, or nil.
func (s *Server) maintenanceGroupInFlight(ctx context.Context, key string) (*store.MaintenanceOperationRun, error) {
	for _, k := range maintenanceExclusiveGroup(key) {
		runs, err := s.store.ListMaintenanceRuns(ctx, k, 1)
		if err != nil {
			return nil, err
		}
		if len(runs) > 0 && maintenanceRunInFlight(runs[0].Status) {
			r := runs[0]
			return &r, nil
		}
	}
	return nil, nil
}

// createExclusiveMaintenanceRun creates run unless an operation in its
// exclusive group is in flight, in which case that run is returned and
// nothing is created. A run of the hub-binary group (update-binary,
// rebuild-server) is also refused with errHubRestartPending while a Restart
// Hub request is under way.
func (s *Server) createExclusiveMaintenanceRun(ctx context.Context, run *store.MaintenanceOperationRun) (*store.MaintenanceOperationRun, error) {
	maintenanceRunCreateMu.Lock()
	defer maintenanceRunCreateMu.Unlock()
	if hubBinaryOperation(run.OperationKey) && s.hubRestartPending() {
		return nil, errHubRestartPending
	}
	blocking, err := s.maintenanceGroupInFlight(ctx, run.OperationKey)
	if err != nil || blocking != nil {
		return blocking, err
	}
	if run.ClaimedByInstance == "" {
		run.ClaimedByInstance = s.InstanceID()
	}
	return nil, s.store.CreateMaintenanceRun(ctx, run)
}

// errHubRestartPending refuses a hub-binary run while Restart Hub is under
// way.
var errHubRestartPending = errors.New("a hub restart is in progress; retry once the hub is back")

// hubRestartHold is how long a Restart Hub reservation blocks hub-binary
// runs. The restart normally ends this process well within it; the bound
// only matters when a requested restart never happens.
const hubRestartHold = 2 * time.Minute

// hubBinaryOperation reports whether key installs the hub binary (the
// update-binary/rebuild-server exclusive group), which Restart Hub must not
// interleave with.
func hubBinaryOperation(key string) bool {
	_, ok := maintenanceExclusiveGroups[key]
	return ok
}

// hubRestartPending reports whether a Restart Hub reservation is active.
func (s *Server) hubRestartPending() bool {
	at := s.hubRestartReservedAt.Load()
	return at != 0 && time.Since(time.Unix(0, at)) < hubRestartHold
}

// maintenanceGroupRunning returns the latest run of key's exclusive group
// that is "running" (not "restarting"), or nil.
func (s *Server) maintenanceGroupRunning(ctx context.Context, key string) (*store.MaintenanceOperationRun, error) {
	for _, k := range maintenanceExclusiveGroup(key) {
		runs, err := s.store.ListMaintenanceRuns(ctx, k, 1)
		if err != nil {
			return nil, err
		}
		if len(runs) > 0 && runs[0].Status == store.MaintenanceStatusRunning {
			r := runs[0]
			return &r, nil
		}
	}
	return nil, nil
}

// reserveHubRestart puts Restart Hub in the hub-binary exclusive group.
//
// It refuses (returning the run) while an update-binary or rebuild-server
// run is "running": that covers the window between an update's Activate and
// its before-restart hook, where a restart would boot the new binary with no
// pending update. A "restarting" run does not block: its pending update is
// already durable, so a restart boots into the state boot reconciliation
// expects, and Restart Hub stays the in-UI way out when an update's own
// restart never ends the process.
//
// Otherwise it records a reservation, returning its stamp for
// releaseHubRestart, that refuses new hub-binary runs until the process
// exits (or hubRestartHold passes). The check and the reservation happen
// under the run-creation lock.
func (s *Server) reserveHubRestart(ctx context.Context) (blocking *store.MaintenanceOperationRun, stamp int64, err error) {
	maintenanceRunCreateMu.Lock()
	defer maintenanceRunCreateMu.Unlock()
	blocking, err = s.maintenanceGroupRunning(ctx, "update-binary")
	if err != nil || blocking != nil {
		return blocking, 0, err
	}
	stamp = time.Now().UnixNano()
	s.hubRestartReservedAt.Store(stamp)
	return nil, stamp, nil
}

// releaseHubRestart drops the Restart Hub reservation stamp (its restart
// could not be requested). A newer reservation by a concurrent restart is
// left in place.
func (s *Server) releaseHubRestart(stamp int64) {
	s.hubRestartReservedAt.CompareAndSwap(stamp, 0)
}

// writeHubRestartPending writes the 409 for a hub-binary run refused while
// Restart Hub is under way. The code is the exclusive group's (conflict).
func writeHubRestartPending(w http.ResponseWriter, key string) {
	writeError(w, http.StatusConflict, ErrCodeConflict,
		fmt.Sprintf("A hub restart is in progress; %s cannot start until the hub is back", key),
		map[string]interface{}{"operationKey": "restart"})
}

// writeMaintenanceInFlight writes the 409 for a request blocked by an
// in-flight run of key's exclusive group.
func writeMaintenanceInFlight(w http.ResponseWriter, key string, blocking *store.MaintenanceOperationRun) {
	msg := "Operation is already running"
	if blocking.OperationKey != key {
		msg = fmt.Sprintf("Operation %s is running; %s cannot run at the same time", blocking.OperationKey, key)
	}
	writeError(w, http.StatusConflict, ErrCodeConflict, msg, map[string]interface{}{
		"runId":        blocking.ID,
		"operationKey": blocking.OperationKey,
	})
}

// maintenanceRunInFlight reports whether a run in this status blocks a new
// run of the same operation: it is running, or it installed a binary and is
// waiting for the hub restart to be confirmed.
func maintenanceRunInFlight(status string) bool {
	return status == store.MaintenanceStatusRunning || status == store.MaintenanceStatusRestarting
}

// maintenanceRunTimeouts bounds whole runs of the listed operations.
// update-binary's own steps are bounded (10 min download phase plus short
// install/hook/restart deadlines); this is the backstop. Other operations
// (image builds, rebuilds) keep running until they finish, as before.
var maintenanceRunTimeouts = map[string]time.Duration{
	"update-binary": 20 * time.Minute,
	// Each batch of the star reconciliation is bounded too; this bounds
	// the sweeps together.
	entadapter.ChatStarReconcileKey: messageStarReconcileTimeout,
	// A preview or manual chat retention run stops its walk early enough
	// to record what it did before this.
	entadapter.ChatRetentionPreviewKey:     chatRetentionOpMaxDuration,
	entadapter.ChatRetentionRunKey:         chatRetentionOpMaxDuration,
	entadapter.DecisionRetentionPreviewKey: decisionRetentionOpMaxDuration,
	entadapter.DecisionRetentionRunKey:     decisionRetentionOpMaxDuration,
}

// maintenanceRunContext returns the context a run of key executes under.
func maintenanceRunContext(key string) (context.Context, context.CancelFunc) {
	if d, ok := maintenanceRunTimeouts[key]; ok {
		return context.WithTimeout(context.Background(), d)
	}
	return context.WithCancel(context.Background())
}

// maintenanceTargetCheckTimeout bounds the release lookups an operation
// request makes before its run is created (maintenance.TargetChecker).
const maintenanceTargetCheckTimeout = 20 * time.Second

// maintenanceCleanupTimeout bounds a cleanup write made after a failure.
const maintenanceCleanupTimeout = 10 * time.Second

// maintenanceCleanupContext returns the context for a cleanup that must run
// after a failure, whatever happened to parent (which may be the context
// that failed: cancelled, or past its deadline). It is detached from
// parent's cancellation, keeps parent's values (logging, trace) and has its
// own deadline.
func maintenanceCleanupContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), maintenanceCleanupTimeout)
}

// launchMaintenanceRun runs executor in the background for the already
// created run and records the outcome on it.
//
// An executor that restarts the hub (maintenance.RestartingExecutor) is given
// a before-restart hook that records the run as "restarting", with its log
// and result, and the system.pending_update row, before the restart is
// requested; the run then stays "restarting" for boot reconciliation
// (reconcilePendingUpdate) instead of being marked completed by a goroutine
// racing the shutdown. If the run fails after the hook (the restart could
// not be requested), the pending update is cleared again.
func (s *Server) launchMaintenanceRun(run *store.MaintenanceOperationRun, executor MaintenanceExecutor, params map[string]string) {
	s.launchMaintenanceRunWithBuf(run, executor, params, &runLogBuffer{})
}

func (s *Server) launchMaintenanceRunWithBuf(run *store.MaintenanceOperationRun, executor MaintenanceExecutor, params map[string]string, buf *runLogBuffer) {
	log := s.maintenanceLog
	key, runID := run.OperationKey, run.ID
	ownerID := run.ClaimedByInstance
	if buf == nil {
		buf = &runLogBuffer{}
	}

	go func() {
		restarting := false

		runCtx, cancel := maintenanceRunContext(key)
		defer cancel()

		// Writes after the run (its outcome, a pending update to clear) use
		// a detached, bounded context: runCtx may be past its deadline.
		cleanup := func(f func(ctx context.Context)) {
			ctx, cancel := maintenanceCleanupContext(runCtx)
			defer cancel()
			f(ctx)
		}

		// encode is encodeRunResult, logging a Result that could not be
		// encoded (the run then stores only its error).
		encode := func(result map[string]any) string {
			enc, err := encodeRunResult(result)
			if err != nil {
				log.Error("Failed to encode the run result; storing only its error", maintenanceLogAttrs(key, "run_id", runID, "error", err)...)
			}
			return enc
		}

		defer func() {
			if r := recover(); r != nil {
				log.Error("Operation executor panicked", maintenanceLogAttrs(key, "run_id", runID, "panic_type", fmt.Sprintf("%T", r))...)
				finishedAt := time.Now()
				run.CompletedAt = &finishedAt
				run.Status = store.MaintenanceStatusFailed
				run.Log = buf.String()
				result, resultPanicType := panicRunResult(executor, "executor panic")
				if resultPanicType != "" {
					log.Error("Operation executor's RunResult panicked; storing only the run error", maintenanceLogAttrs(key, "run_id", runID, "panic_type", resultPanicType)...)
				}
				run.Result = encode(result)
				cleanup(func(ctx context.Context) {
					if err := s.store.FinishMaintenanceRun(ctx, run, ownerID); err != nil {
						if errors.Is(err, store.ErrVersionConflict) {
							log.Warn("Operation claim was reclaimed; outcome not recorded", maintenanceLogAttrs(key, "run_id", runID, "status", run.Status)...)
						} else {
							log.Error("Failed to update run record after panic", maintenanceLogAttrs(key, "run_id", runID, "error", err)...)
						}
					}
					// A panic in or after the before-restart hook may leave
					// a pending update naming this failed run; nothing
					// restarts, so remove it (a no-op when it names another
					// run or none).
					s.clearPendingUpdateFor(ctx, runID)
				})
			}
		}()

		var execErr error
		if re, ok := executor.(maintenance.RestartingExecutor); ok {
			execErr = re.RunWithBeforeRestart(runCtx, buf, params,
				func(ctx context.Context, p maintenance.PendingRestart) error {
					if err := s.markRunRestartingWithResult(ctx, run, buf, p, reportedRunResult(executor)); err != nil {
						return err
					}
					restarting = true
					return nil
				})
		} else {
			execErr = executor.Run(runCtx, buf, params)
		}

		finishedAt := time.Now()
		run.Log = buf.String()

		switch {
		case execErr != nil:
			run.CompletedAt = &finishedAt
			run.Status = store.MaintenanceStatusFailed
			// The executor's own result (maintenance.ResultReporter), with
			// the run's error added last (rebuildpreflight.MergeFinal).
			result := rebuildpreflight.MergeFinal(reportedRunResult(executor), execErr.Error())
			if re, ok := maintenance.IsRequestError(execErr); ok {
				result["code"] = re.Code
				if re.Details != nil {
					result["details"] = re.Details
				}
			}
			run.Result = encode(result)
			if restarting {
				cleanup(func(ctx context.Context) { s.clearPendingUpdateFor(ctx, runID) })
			}
			log.Error("Operation failed", maintenanceLogAttrs(key, "run_id", runID, "error", execErr, "duration", finishedAt.Sub(run.StartedAt))...)
			// This writes the run log to the hub log. It is safe only while no
			// executor writes into buf anything that can carry a credential:
			// the output of a child given one (for example a database DSN)
			// must be captured and redacted before it reaches buf, never
			// streamed into it.
			log.Debug("Operation failure log output", maintenanceLogAttrs(key, "run_id", runID, "log", run.Log)...)
		case restarting:
			// Status, result and log were written before the restart, and
			// boot reconciliation completes the run. Nothing more is
			// written: a late write from this (exiting) process must never
			// overwrite the outcome the restarted hub records.
			log.Info("Operation installed an update, hub restart requested", maintenanceLogAttrs(key, "run_id", runID)...)
			return
		default:
			run.CompletedAt = &finishedAt
			run.Status = store.MaintenanceStatusCompleted
			run.Result = encode(rebuildpreflight.MergeFinal(reportedRunResult(executor), ""))
			log.Info("Operation completed successfully", maintenanceLogAttrs(key, "run_id", runID, "duration", finishedAt.Sub(run.StartedAt))...)
		}

		cleanup(func(ctx context.Context) {
			if err := s.store.FinishMaintenanceRun(ctx, run, ownerID); err != nil {
				if errors.Is(err, store.ErrVersionConflict) {
					log.Warn("Operation claim was reclaimed; outcome not recorded", maintenanceLogAttrs(key, "run_id", runID, "status", run.Status)...)
				} else {
					log.Error("Failed to update run record", maintenanceLogAttrs(key, "run_id", runID, "error", err)...)
				}
			}
		})
	}()
}

// markRunRestarting writes system.pending_update for boot reconciliation,
// then records run as "restarting" with the log so far and the update's
// from/to/strategy. It runs as the before-restart hook, so a failure of
// either write aborts the restart (the runner then fails the run).
func (s *Server) markRunRestarting(ctx context.Context, run *store.MaintenanceOperationRun, buf *runLogBuffer, p maintenance.PendingRestart) error {
	return s.markRunRestartingWithResult(ctx, run, buf, p, nil)
}

func (s *Server) markRunRestartingWithResult(ctx context.Context, run *store.MaintenanceOperationRun, buf *runLogBuffer, p maintenance.PendingRestart, reported map[string]any) error {
	result := map[string]interface{}{}
	if run.Result != "" {
		_ = json.Unmarshal([]byte(run.Result), &result)
	}
	for k, v := range reported {
		if k == rebuildpreflight.ErrorKey {
			continue
		}
		result[k] = v
	}
	result["from"] = p.From
	result["to"] = p.To
	result["strategy"] = p.Strategy
	if p.Snapshot != "" {
		result["snapshot"] = p.Snapshot
	}
	if p.Commit != "" {
		result["commit"] = p.Commit
	}
	resultJSON, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("encode run result: %w", err)
	}

	// pending_update is written first: a page that finds the run
	// "restarting" can then always find the pending update naming it.
	pending := PendingUpdate{
		RunID:    run.ID,
		From:     p.From,
		To:       p.To,
		Snapshot: p.Snapshot,
		Strategy: p.Strategy,
		At:       time.Now().UTC().Format(time.RFC3339),
		Channel:  p.Channel,
		Pin:      p.Pin,
		SetBy:    run.StartedBy,
		Mode:     p.Mode,
		Commit:   p.Commit,
	}
	if err := s.writeHubSettingJSON(ctx, HubSettingSectionPendingUpdate, pending); err != nil {
		return fmt.Errorf("record pending update: %w", err)
	}

	prevStatus, prevResult, prevLog := run.Status, run.Result, run.Log
	run.Status = store.MaintenanceStatusRestarting
	run.Result = string(resultJSON)
	run.Log = buf.String()
	if err := s.store.MarkMaintenanceRunRestarting(ctx, run, run.ClaimedByInstance); err != nil {
		run.Status, run.Result, run.Log = prevStatus, prevResult, prevLog
		// No restart follows, so the pending update must not survive, even
		// when ctx (the hook's) is what failed the write.
		s.clearPendingUpdateAfterFailure(ctx, run.ID)
		if errors.Is(err, store.ErrVersionConflict) {
			s.maintenanceLog.Warn("Operation claim was reclaimed; restart aborted",
				maintenanceLogAttrs(run.OperationKey, "run_id", run.ID)...)
		}
		return fmt.Errorf("record run as restarting: %w", err)
	}
	// For the boot-failure guard (best-effort; the restart goes ahead).
	s.writeUpdateStateBeforeRestart(run.ID, p)
	// system.update_available is deliberately left alone: the update is not
	// confirmed until the new binary boots (boot reconciliation clears it on
	// "verified"), and a restart that fails and rolls back must keep the
	// banner an admin retries from.
	return nil
}

// clearPendingUpdateAfterFailure clears the pending update naming runID
// after a failure, on a cleanup context (maintenanceCleanupContext), so a
// cancelled or expired ctx cannot leave a stale pending_update behind.
func (s *Server) clearPendingUpdateAfterFailure(ctx context.Context, runID string) {
	cctx, cancel := maintenanceCleanupContext(ctx)
	defer cancel()
	s.clearPendingUpdateFor(cctx, runID)
}

// runLogBuffer is a mutex-guarded log buffer. It implements only Write (not
// io.ReaderFrom), so a child process started by an executor can keep writing
// to it while the runner reads it.
type runLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *runLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *runLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// maintenanceClaimReaperHandler returns the recurring singleton scheduler
// callback that reaps stalled maintenance operations and runs whose owning hub
// instance is no longer live.
func (s *Server) maintenanceClaimReaperHandler() func(ctx context.Context) {
	return func(ctx context.Context) {
		s.reapStaleMaintenanceClaims(ctx)
	}
}

// reapStaleMaintenanceClaims sweeps running maintenance operations and runs,
// aborting those whose owning hub instance is no longer live (missing,
// stopped, or stale past hubInstanceStaleAfter) while skipping claims owned by
// live hub instances. Called at server startup and by the periodic
// maintenance-claim-reaper singleton.
func (s *Server) reapStaleMaintenanceClaims(ctx context.Context) {
	res, err := s.store.AbortRunningMaintenanceOps(ctx, s.InstanceID(), hubInstanceStaleAfter)
	if err != nil {
		slog.Warn("Failed to abort stalled maintenance operations", "error", err)
		return
	}
	if res.Runs > 0 || res.Migrations > 0 {
		slog.Info("Aborted stalled maintenance operations",
			"runs", res.Runs, "migrations", res.Migrations)
	}
	if res.SkippedRuns > 0 || res.SkippedMigrations > 0 {
		slog.Info("Skipped running maintenance operations owned by live hub instances",
			"skipped_runs", res.SkippedRuns,
			"skipped_migrations", res.SkippedMigrations,
			"live_owners", res.LiveOwners)
	}
}
