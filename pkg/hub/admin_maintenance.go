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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/maintenance"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/rebuildpreflight"
	"github.com/GoogleCloudPlatform/scion/pkg/preflight"
	scionruntime "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
)

// maintenanceLogAttrs returns common slog attributes for maintenance operation logging.
func maintenanceLogAttrs(key string, extra ...any) []any {
	attrs := []any{"operation_key", key}
	return append(attrs, extra...)
}

// handleAdminMaintenanceOps handles routes under /api/v1/admin/maintenance/operations.
// Authorization: enforced by routeGuard via hub.maintenance.execute permission.
func (s *Server) handleAdminMaintenanceOps(w http.ResponseWriter, r *http.Request) {
	user := GetUserIdentityFromContext(r.Context())

	// Extract sub-path: /api/v1/admin/maintenance/operations/{key}[/run|/runs|/runs/{runId}]
	subPath := strings.TrimPrefix(r.URL.Path, "/api/v1/admin/maintenance/operations")
	subPath = strings.TrimPrefix(subPath, "/")

	if subPath == "" {
		if r.Method != http.MethodGet {
			MethodNotAllowed(w, http.MethodGet)
			return
		}
		s.listMaintenanceOperations(w, r)
		return
	}

	// Parse: {key}, {key}/run, {key}/runs, {key}/runs/{runId}
	parts := strings.SplitN(subPath, "/", 3)
	key := parts[0]

	// An operation of an experiment that is off does not exist.
	if !s.maintenanceOperationAvailable(key) {
		writeError(w, http.StatusNotFound, ErrCodeNotFound, "Operation not found", nil)
		return
	}

	if len(parts) == 1 {
		if r.Method != http.MethodGet {
			MethodNotAllowed(w, http.MethodGet)
			return
		}
		s.getMaintenanceOperation(w, r, key)
		return
	}

	action := parts[1]

	switch action {
	case "run":
		if r.Method != http.MethodPost {
			MethodNotAllowed(w, http.MethodPost)
			return
		}
		s.executeOperation(w, r, key, user)
	case "runs":
		if r.Method != http.MethodGet {
			MethodNotAllowed(w, http.MethodGet)
			return
		}
		if len(parts) == 3 && parts[2] != "" {
			s.getOperationRun(w, r, parts[2])
		} else {
			s.listOperationRuns(w, r, key)
		}
	default:
		writeError(w, http.StatusNotFound, ErrCodeNotFound, "Not found", nil)
	}
}

// handleAdminMaintenanceMigrations handles routes under /api/v1/admin/maintenance/migrations/.
// Supports POST /api/v1/admin/maintenance/migrations/{key}/run to execute a migration.
// Authorization: enforced by routeGuard via hub.maintenance.execute permission.
func (s *Server) handleAdminMaintenanceMigrations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	user := GetUserIdentityFromContext(r.Context())

	// Extract sub-path: /api/v1/admin/maintenance/migrations/{key}/run
	subPath := strings.TrimPrefix(r.URL.Path, "/api/v1/admin/maintenance/migrations/")
	parts := strings.SplitN(subPath, "/", 2)
	if len(parts) < 2 || parts[1] != "run" || parts[0] == "" {
		writeError(w, http.StatusNotFound, ErrCodeNotFound, "Not found", nil)
		return
	}

	key := parts[0]

	s.executeMigration(w, r, key, user)
}

// executeMigration starts execution of a migration by key.
func (s *Server) executeMigration(w http.ResponseWriter, r *http.Request, key string, user UserIdentity) {
	ctx := r.Context()
	log := s.maintenanceLog

	log.Debug("Execute migration requested", maintenanceLogAttrs(key, "user", user.Email())...)

	if !s.maintenanceOperationAvailable(key) {
		log.Debug("Migration not available", maintenanceLogAttrs(key)...)
		writeError(w, http.StatusNotFound, ErrCodeNotFound, "Migration not found", nil)
		return
	}

	// Look up the migration.
	op, err := s.store.GetMaintenanceOperation(ctx, key)
	if err != nil {
		if err == store.ErrNotFound {
			log.Debug("Migration not found", maintenanceLogAttrs(key)...)
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "Migration not found", nil)
			return
		}
		log.Error("Failed to get migration from store", maintenanceLogAttrs(key, "error", err)...)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to get migration", nil)
		return
	}

	// Verify this is a migration, not a routine operation.
	if op.Category != store.MaintenanceCategoryMigration {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "This operation is not a migration; use the operations endpoint", nil)
		return
	}

	// Prevent re-running completed migrations, except the idempotent ones in
	// rerunnableMigrations. There is no CLI flag that re-runs a completed
	// migration through this endpoint; the message must not claim one exists.
	if op.Status == store.MaintenanceStatusCompleted && !rerunnableMigrations[key] {
		writeError(w, http.StatusConflict, ErrCodeConflict, "Migration already completed", nil)
		return
	}

	// Prevent running if already in progress.
	if op.Status == store.MaintenanceStatusRunning {
		writeError(w, http.StatusConflict, ErrCodeConflict, "Migration is already running", nil)
		return
	}

	// Parse request body for params. dryRun is honored in every form a
	// caller is likely to send; one that cannot be read is rejected rather
	// than silently starting a real run (ptone/scion#1976).
	params, err := parseMigrationRunRequest(r)
	if err != nil {
		if apierr.IsMaxBytesError(err) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum size", nil)
			return
		}
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, err.Error(), nil)
		return
	}

	// A dry run of a completed (rerunnable) migration is rejected: its
	// outcome would overwrite the completed record (a dry run resets the
	// operation to pending, and a failed one marks it failed), and a real
	// re-run is idempotent and reports its own count.
	if op.Status == store.MaintenanceStatusCompleted && params["dryRun"] == "true" {
		writeError(w, http.StatusConflict, ErrCodeConflict, "Migration already completed; a re-run is idempotent, so run it without dryRun", nil)
		return
	}

	// Resolve the executor for this migration key.
	executor, err := s.resolveMaintenanceExecutor(key)
	if err != nil {
		log.Error("Failed to resolve migration executor", maintenanceLogAttrs(key, "error", err)...)
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, err.Error(), nil)
		return
	}

	// Mark the migration as running atomically so concurrent requests cannot
	// both pass the status checks above and launch duplicate migration runs.
	now := time.Now()
	ownerID := s.InstanceID()
	allowRerunCompleted := rerunnableMigrations[key] && params["dryRun"] != "true"
	if err := s.store.ClaimMaintenanceOperationRunning(ctx, key, user.Email(), ownerID, now, allowRerunCompleted); err != nil {
		if errors.Is(err, store.ErrVersionConflict) {
			msg := "Migration is already running"
			if cur, gerr := s.store.GetMaintenanceOperation(ctx, key); gerr == nil && cur.Status == store.MaintenanceStatusCompleted {
				if params["dryRun"] == "true" && rerunnableMigrations[key] {
					msg = "Migration already completed; a re-run is idempotent, so run it without dryRun"
				} else {
					msg = "Migration already completed"
				}
			}
			writeError(w, http.StatusConflict, ErrCodeConflict, msg, nil)
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "Migration not found", nil)
			return
		}
		log.Error("Failed to update migration status", maintenanceLogAttrs(key, "error", err)...)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to update migration status", nil)
		return
	}
	op.Status = store.MaintenanceStatusRunning
	op.StartedAt = &now
	op.StartedBy = user.Email()
	op.ClaimedByInstance = ownerID

	log.Info("Migration started", maintenanceLogAttrs(key, "user", user.Email())...)

	// Execute asynchronously.
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Error("Migration executor panicked", maintenanceLogAttrs(key, "panic_type", fmt.Sprintf("%T", r))...)
				finishedAt := time.Now()
				op.CompletedAt = &finishedAt
				op.Status = store.MaintenanceStatusFailed
				result := map[string]interface{}{
					"error": "executor panic",
				}
				resultJSON, _ := json.Marshal(result)
				op.Result = string(resultJSON)
				if err := s.store.FinishMaintenanceOperation(context.Background(), op, ownerID); err != nil {
					if errors.Is(err, store.ErrVersionConflict) {
						log.Warn("Migration claim was reclaimed; outcome not recorded", maintenanceLogAttrs(key, "status", op.Status)...)
					} else {
						log.Error("Failed to update migration after panic", maintenanceLogAttrs(key, "error", err)...)
					}
				}
			}
		}()

		var buf bytes.Buffer
		execErr := executor.Run(context.Background(), &buf, params)

		finishedAt := time.Now()
		op.CompletedAt = &finishedAt

		if execErr != nil {
			op.Status = store.MaintenanceStatusFailed
			result := map[string]interface{}{
				"error": execErr.Error(),
				"log":   buf.String(),
			}
			resultJSON, _ := json.Marshal(result)
			op.Result = string(resultJSON)
			log.Error("Migration failed", maintenanceLogAttrs(key, "error", execErr)...)
			log.Debug("Migration failure log output", maintenanceLogAttrs(key, "log", buf.String())...)
		} else {
			op.Status = store.MaintenanceStatusCompleted
			result := map[string]interface{}{
				"log": buf.String(),
			}
			if params["dryRun"] == "true" {
				// Dry runs don't actually complete the migration — reset to pending.
				op.Status = store.MaintenanceStatusPending
				op.CompletedAt = nil
				result["dryRun"] = true
			}
			resultJSON, _ := json.Marshal(result)
			op.Result = string(resultJSON)
			log.Info("Migration completed", maintenanceLogAttrs(key, "status", op.Status)...)
		}

		if err := s.store.FinishMaintenanceOperation(context.Background(), op, ownerID); err != nil {
			if errors.Is(err, store.ErrVersionConflict) {
				log.Warn("Migration claim was reclaimed; outcome not recorded", maintenanceLogAttrs(key, "status", op.Status)...)
			} else {
				log.Error("Failed to update migration record", maintenanceLogAttrs(key, "error", err)...)
			}
		}
	}()

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status": "running",
	})
}

// parseMigrationRunRequest reads the parameters of a migration run request.
// The documented form is {"params": {"dryRun": true, ...}}, but a dry run is
// also accepted as a top-level "dryRun" body field, as the dryRun query
// parameter, and with a string value ("true"/"false"). Before this, any form
// other than a boolean under "params" was dropped and a REAL run started, so
// a malformed body or an unreadable dryRun value is now a 400 instead.
func parseMigrationRunRequest(r *http.Request) (map[string]string, error) {
	var body map[string]interface{}
	if r.Body != nil {
		defer func() { _ = r.Body.Close() }()
		r.Body = http.MaxBytesReader(nil, r.Body, apierr.DefaultMaxJSONBodyBytes)
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("invalid request body: %w", err)
		}
	}
	params := parseMigrationParams(body)
	delete(params, "dryRun")

	dryRun := false
	apply := func(where string, v interface{}) error {
		var b bool
		switch val := v.(type) {
		case bool:
			b = val
		case string:
			parsed, err := strconv.ParseBool(strings.TrimSpace(val))
			if err != nil {
				return fmt.Errorf("%s must be a boolean, got %q", where, val)
			}
			b = parsed
		default:
			return fmt.Errorf("%s must be a boolean", where)
		}
		dryRun = dryRun || b
		return nil
	}
	if q := r.URL.Query(); q.Has("dryRun") {
		if err := apply("dryRun query parameter", q.Get("dryRun")); err != nil {
			return nil, err
		}
	}
	if v, ok := body["dryRun"]; ok {
		if err := apply("dryRun", v); err != nil {
			return nil, err
		}
	}
	if raw, ok := body["params"]; ok {
		m, isMap := raw.(map[string]interface{})
		if !isMap {
			return nil, fmt.Errorf("params must be an object")
		}
		if v, ok := m["dryRun"]; ok {
			if err := apply("params.dryRun", v); err != nil {
				return nil, err
			}
		}
	}
	if dryRun {
		params["dryRun"] = "true"
	}
	return params, nil
}

// resolveMaintenanceExecutor returns the executor for a given operation key.
func (s *Server) resolveMaintenanceExecutor(key string) (MaintenanceExecutor, error) {
	mc := s.config.MaintenanceConfig
	log := s.maintenanceLog

	switch key {
	case entadapter.SecretHubIDMigrationKey:
		backend := s.GetSecretBackend()
		if backend == nil {
			return nil, fmt.Errorf("no secret backend configured; cannot run secret migration")
		}
		return NewSecretMigrationExecutor(s.store, backend, s.cipher), nil
	case entadapter.TemplateBlobGCKey:
		return &TemplateBlobGCExecutor{srv: s}, nil
	case entadapter.PassthroughTranslationReviewKey:
		return &PassthroughTranslationReviewExecutor{srv: s}, nil
	case entadapter.ProjectStorageMigrateKey:
		return &ProjectStorageMigrateExecutor{srv: s}, nil
	case entadapter.ChatRetentionPreviewKey:
		return &ChatRetentionPreviewExecutor{srv: s}, nil
	case entadapter.ChatRetentionRunKey:
		return &ChatRetentionRunExecutor{srv: s}, nil
	case entadapter.DecisionRetentionPreviewKey:
		return &DecisionRetentionPreviewExecutor{srv: s}, nil
	case entadapter.DecisionRetentionRunKey:
		return &DecisionRetentionRunExecutor{srv: s}, nil
	case entadapter.NFSOrphanScanKey:
		return &NFSOrphanScanExecutor{srv: s}, nil
	case "pull-images":
		log.Debug("Resolved pull-images executor",
			"runtime_bin", mc.RuntimeBin, "registry", config.RedactImageRegistry(s.maintenanceImageRegistry()),
			"tag", mc.ImageTag, "harnesses", fmt.Sprint(mc.Harnesses))
		return NewPullImagesExecutor(PullImagesOptions{
			RuntimeBin: mc.RuntimeBin,
			Registry:   s.maintenanceImageRegistry(),
			Tag:        mc.ImageTag,
			Harnesses:  mc.Harnesses,
		}), nil
	case "rebuild-server":
		installer := s.updateInstaller()
		_, dbDialect := s.storeDB()
		dbDriver := "sqlite"
		if dbDialect == "postgres" || strings.HasPrefix(s.databaseDSN, "postgres://") || strings.HasPrefix(s.databaseDSN, "postgresql://") {
			dbDriver = "postgres"
		}
		log.Debug("Resolved rebuild-server executor",
			"repo_path", mc.RepoPath, "branch", mc.RepoBranch,
			"installer", installer.Name(), "service_name", mc.ServiceName)
		return NewRebuildServerExecutor(RebuildServerOptions{
			RepoPath:      mc.RepoPath,
			RepoBranch:    mc.RepoBranch,
			ServiceName:   mc.ServiceName,
			Installer:     installer,
			Releases:      s.updateReleaseSource(),
			Snapshotter:   s.updateSnapshotter(context.Background()),
			Store:         s.store,
			SettingsCheck: s.requiredSettingsCheck,
			ColocatedBrokerID: func(ctx context.Context) (string, bool, error) {
				st := s.waitForEmbeddedBroker(ctx)
				var regErr error
				if st.regErr != "" {
					regErr = errors.New(st.regErr)
				}
				return s.LegacyColocatedBrokerID(), !st.pending, regErr
			},
			DatabaseDSN:    s.databaseDSN,
			DatabaseDriver: dbDriver,
			ConfigPath:     s.config.ConfigPath,
			Audit:          s.auditLogger,
		}), nil
	case "rebuild-web":
		log.Debug("Resolved rebuild-web executor", "repo_path", mc.RepoPath, "branch", mc.RepoBranch)
		return NewRebuildWebExecutor(RebuildWebOptions{
			RepoPath:   mc.RepoPath,
			RepoBranch: mc.RepoBranch,
		}), nil
	case "rebuild-container-binaries":
		log.Debug("Resolved rebuild-container-binaries executor", "repo_path", mc.RepoPath)
		return NewRebuildContainerBinariesExecutor(mc.RepoPath), nil
	case "build-harness-config-image":
		if s.config.HA {
			return nil, fmt.Errorf("container image builds are disabled on HA hubs; harness-config images are built and pushed by operator CI/CD")
		}
		log.Debug("Resolved build-harness-config-image executor",
			"runtime_bin", mc.RuntimeBin, "registry", config.RedactImageRegistry(s.maintenanceImageRegistry()), "tag", mc.ImageTag)
		return NewBuildHarnessConfigImageExecutor(BuildHarnessConfigImageOptions{
			Store:      s.store,
			Storage:    s.GetStorage(),
			RuntimeBin: mc.RuntimeBin,
			Registry:   s.maintenanceImageRegistry(),
			Tag:        mc.ImageTag,
			ObjectPath: harnessConfigFileObjectPath,
		}), nil
	case "update-binary":
		installer := s.updateInstaller()
		log.Debug("Resolved update-binary executor",
			"installer", installer.Name(), "github_repo", mc.GitHubRepo)
		return NewBinaryUpdateExecutor(BinaryUpdateOptions{
			GitHubRepo:     mc.GitHubRepo,
			Installer:      installer,
			Releases:       s.updateReleaseSource(),
			Catalog:        s.updateReleaseCatalog(),
			Snapshotter:    s.updateSnapshotter(context.Background()),
			SettingsCheck:  s.requiredSettingsCheck,
			ConfigPath:     s.config.ConfigPath,
			PluginDir:      updatePluginDir(),
			DowngradeFloor: downgradeFloor,
		}), nil
	default:
		return nil, fmt.Errorf("no executor registered for operation %q", key)
	}
}

// requiredSettingsCheck lists the required settings the server config the
// hub was started with (ConfigPath) leaves unset, for the update
// operations' "Settings check" log section: warnings only.
func (s *Server) requiredSettingsCheck() []preflight.Finding {
	return preflight.LoadRequiredSettingsFindings(s.config.ConfigPath)
}

// executeOperation starts execution of a routine operation by key.
func (s *Server) executeOperation(w http.ResponseWriter, r *http.Request, key string, user UserIdentity) {
	ctx := r.Context()
	log := s.maintenanceLog

	log.Debug("Execute operation requested", maintenanceLogAttrs(key, "user", user.Email())...)

	// Look up the operation.
	op, err := s.store.GetMaintenanceOperation(ctx, key)
	if err != nil {
		if err == store.ErrNotFound {
			log.Debug("Operation not found", maintenanceLogAttrs(key)...)
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "Operation not found", nil)
			return
		}
		log.Error("Failed to get operation from store", maintenanceLogAttrs(key, "error", err)...)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to get operation", nil)
		return
	}

	// Verify this is a routine operation, not a migration.
	if op.Category != store.MaintenanceCategoryOperation {
		log.Debug("Rejected: operation is a migration", maintenanceLogAttrs(key, "category", op.Category)...)
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "This is a migration; use the migrations endpoint", nil)
		return
	}

	if key == "build-harness-config-image" && s.config.HA {
		log.Debug("Rejected: container image builds are disabled on HA hubs", maintenanceLogAttrs(key)...)
		writeError(w, http.StatusForbidden, ErrCodeForbidden, "Container image builds are disabled on HA hubs; harness-config images are built and pushed by operator CI/CD.", nil)
		return
	}

	// Reject the request if this operation already has a run in flight.
	//
	// Routine operations do not track running state on the operation record
	// (unlike migrations, which use op.Status), so the guard is based on the
	// most recent MaintenanceOperationRun instead. A database read is
	// sufficient here, and is preferable to an in-process mutex:
	//   - It survives a hub restart and works across multiple hub processes,
	//     whereas a mutex would be lost on restart and scoped to one process.
	//   - Stale "running" runs left behind when their owning hub instance is
	//     gone are reset to "failed" by AbortRunningMaintenanceOps() (at hub
	//     start and periodically by the maintenance-claim-reaper), so the guard
	//     cannot wedge an operation permanently.
	// Operations that install the hub binary (update-binary, rebuild-server)
	// form one exclusive group: a run of either blocks both. This is a fast
	// early check; createExclusiveMaintenanceRun repeats it atomically (for
	// this process) right before creating the run.
	if blocking, err := s.maintenanceGroupInFlight(ctx, key); err != nil {
		log.Error("Failed to list recent runs", maintenanceLogAttrs(key, "error", err)...)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to check for running operations", nil)
		return
	} else if blocking != nil {
		log.Debug("Rejected: operation already running",
			maintenanceLogAttrs(key, "run_id", blocking.ID, "blocking_key", blocking.OperationKey, "user", user.Email())...)
		writeMaintenanceInFlight(w, key, blocking)
		return
	}

	// Parse request body for params.
	var body map[string]interface{}
	if r.Body != nil {
		defer func() { _ = r.Body.Close() }()
		r.Body = http.MaxBytesReader(w, r.Body, apierr.DefaultMaxJSONBodyBytes)
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && apierr.IsMaxBytesError(err) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum size", nil)
			return
		}
	}
	// Check the request as sent, before the parameter parser trims or
	// drops anything (for example the branch of a Rebuild from git, or
	// force/rerunOf on rebuild-server).
	forceReq, rej := rebuildpreflight.CheckRunRequest(key, body)
	if rej != nil {
		log.Debug("Rejected: invalid run request",
			maintenanceLogAttrs(key, "status", rej.Status, "reason", rej.Message, "user", user.Email())...)
		code := ErrCodeInvalidRequest
		if rej.Status == http.StatusConflict {
			code = ErrCodeConflict
		}
		writeError(w, rej.Status, code, rej.Message, nil)
		return
	}
	params := parseMigrationParams(body) // reuse same param parser

	// Operations with a parameter allowlist refuse anything else, whatever
	// its JSON type, before a run is created.
	if allowed, ok := operationParamAllowlist[key]; ok {
		if err := maintenance.CheckAllowedParams(rawRequestParams(body), allowed); err != nil {
			writeMaintenanceRequestError(w, err)
			return
		}
	}
	if stringParamOperations[key] {
		if err := checkStringParams(body); err != nil {
			writeMaintenanceRequestError(w, err)
			return
		}
	}

	// Build a typed ForceGrant when force="true" & rerunOf were requested
	// (design 3.1 steps 2-5, S1, S2, R1).
	var grant *rebuildpreflight.ForceGrant
	if forceReq.RerunOf != "" {
		targetRun, err := s.store.GetMaintenanceRun(ctx, forceReq.RerunOf)
		var targetView rebuildpreflight.RunView
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				targetView = rebuildpreflight.RunView{Exists: false}
			} else {
				log.Error("Failed to get rerunOf run", maintenanceLogAttrs(key, "rerun_of", forceReq.RerunOf, "error", err)...)
				writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to look up target run", nil)
				return
			}
		} else {
			targetView = rebuildpreflight.ParseRunView(true, targetRun.ID, targetRun.OperationKey, targetRun.Status, targetRun.Result)
		}

		latestRuns, err := s.store.ListMaintenanceRuns(ctx, key, 1)
		if err != nil {
			log.Error("Failed to list latest run for force check", maintenanceLogAttrs(key, "error", err)...)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to check latest run", nil)
			return
		}
		var latestID string
		if len(latestRuns) > 0 {
			latestID = latestRuns[0].ID
		}
		if rej := rebuildpreflight.CheckRerunTarget(targetView, latestID); rej != nil {
			code := ErrCodeInvalidRequest
			if rej.Status == http.StatusConflict {
				code = ErrCodeConflict
			}
			writeError(w, rej.Status, code, rej.Message, nil)
			return
		}
		var grantRej *rebuildpreflight.Reject
		grant, grantRej = rebuildpreflight.NewGrant(targetView, user.ID(), user.Email())
		if grantRej != nil {
			code := ErrCodeInvalidRequest
			if grantRej.Status == http.StatusConflict {
				code = ErrCodeConflict
			}
			writeError(w, grantRej.Status, code, grantRej.Message, nil)
			return
		}
	}

	// Resolve the executor.
	executor, err := s.resolveMaintenanceExecutor(key)
	if err != nil {
		log.Error("Failed to resolve executor", maintenanceLogAttrs(key, "error", err)...)
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, err.Error(), nil)
		return
	}

	if v, ok := executor.(maintenance.ParamValidator); ok {
		if err := v.ValidateParams(params); err != nil {
			log.Debug("Rejected: invalid parameters", maintenanceLogAttrs(key, "error", err)...)
			writeMaintenanceRequestError(w, err)
			return
		}
	}

	// Executors that record who started them get the caller's user ID.
	if a, ok := executor.(maintenanceActorSetter); ok {
		a.setMaintenanceActor(user.ID())
	}

	// Checks that need a release lookup (cross-channel order, the floor of
	// a preview or stable target, the confirmation of an older target) are
	// answered here too, so the 409 downgrade_requires_confirmation and its
	// risk list reach the caller instead of a failed run. A lookup that
	// fails is not a refusal: the run repeats every check.
	if c, ok := executor.(maintenance.TargetChecker); ok {
		checkCtx, cancel := context.WithTimeout(ctx, maintenanceTargetCheckTimeout)
		err := c.CheckTarget(checkCtx, params)
		cancel()
		if _, refused := maintenance.IsRequestError(err); refused {
			log.Debug("Rejected: target refused", maintenanceLogAttrs(key, "error", err)...)
			writeMaintenanceRequestError(w, err)
			return
		} else if err != nil {
			log.Warn("Could not check the target before the run; the run checks it again",
				maintenanceLogAttrs(key, "error", err)...)
		}
	}

	// Create a run record.
	runID := api.NewUUID()
	now := time.Now()
	run := &store.MaintenanceOperationRun{
		ID:                runID,
		OperationKey:      key,
		Status:            store.MaintenanceStatusRunning,
		StartedAt:         now,
		StartedBy:         user.Email(),
		ClaimedByInstance: s.InstanceID(),
	}
	// CN5-c: record rerunOf at creation time so F1/F13 banners hold even
	// before Write 1.
	if grant != nil {
		if enc, err := encodeRunResult(map[string]any{"rerunOf": grant.RerunOf}); err == nil {
			run.Result = enc
		}
	}

	buf := &runLogBuffer{}
	if rs, ok := executor.(interface{ SetMaintenanceRunID(string) }); ok {
		rs.SetMaintenanceRunID(runID)
	}
	checkpoint := s.makeMaintenanceCheckpoint(run, buf, grant)
	if err := wireMaintenanceExecutor(executor, grant, checkpoint); err != nil {
		log.Error("Failed to prepare executor", maintenanceLogAttrs(key, "error", err)...)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to prepare the operation", nil)
		return
	}

	if blocking, err := s.createExclusiveMaintenanceRun(ctx, run); errors.Is(err, errHubRestartPending) {
		log.Debug("Rejected: hub restart in progress", maintenanceLogAttrs(key, "user", user.Email())...)
		writeHubRestartPending(w, key)
		return
	} else if err != nil {
		log.Error("Failed to create run record", maintenanceLogAttrs(key, "error", err)...)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to create run record", nil)
		return
	} else if blocking != nil {
		writeMaintenanceInFlight(w, key, blocking)
		return
	}

	log.Info("Operation started", maintenanceLogAttrs(key, "run_id", runID, "user", user.Email())...)

	s.launchMaintenanceRunWithBuf(run, executor, params, buf)

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"runId":  runID,
		"status": "running",
	})
}

// makeMaintenanceCheckpoint builds the checkpoint closure for a maintenance
// run (design 3.5, 4.2, Guard A):
//   - Write 1: persist the run's current Result and Log.
//   - On a forced override (forced == true, overrideApplied == false):
//   - Write 2 (Guard A): re-read the failed run; fail if forcedBy is
//     already set ("the failed run was forced meanwhile"); otherwise write
//     forcedBy = override verbatim + {runId} onto the failed run.
//   - Write 1b: set overrideApplied = true on the forced run and persist.
func (s *Server) makeMaintenanceCheckpoint(run *store.MaintenanceOperationRun, buf *runLogBuffer, grant *rebuildpreflight.ForceGrant) func(map[string]any) error {
	ownerID := run.ClaimedByInstance
	log := s.maintenanceLog
	return func(result map[string]any) error {
		ctx, cancel := context.WithTimeout(context.Background(), maintenanceCleanupTimeout)
		defer cancel()

		// Copy so we don't mutate the caller's map unexpectedly.
		cp := make(map[string]any, len(result))
		for k, v := range result {
			cp[k] = v
		}

		enc, err := encodeRunResult(cp)
		if err != nil {
			return fmt.Errorf("encode checkpoint result: %w", err)
		}
		run.Result = enc
		run.Log = buf.String()
		if err := s.store.UpdateRunningMaintenanceRun(ctx, run, ownerID); err != nil {
			if errors.Is(err, store.ErrVersionConflict) {
				log.Warn("Operation claim was reclaimed; checkpoint not recorded",
					maintenanceLogAttrs(run.OperationKey, "run_id", run.ID)...)
			}
			return fmt.Errorf("checkpoint write 1: %w", err)
		}

		// Forced override: perform Write 2 (Guard A) and Write 1b.
		forced, _ := cp["forced"].(bool)
		applied, hasApplied := cp["overrideApplied"].(bool)
		if grant != nil && forced && hasApplied && !applied {
			ov, ok := cp["override"].(*rebuildpreflight.Override)
			if !ok || ov == nil {
				return errors.New("internal: forced checkpoint missing override record")
			}
			failedRun, err := s.store.GetMaintenanceRun(ctx, grant.RerunOf)
			if err != nil {
				return fmt.Errorf("checkpoint write 2 read failed run: %w", err)
			}
			failedMap := map[string]any{}
			if failedRun.Result != "" {
				if err := json.Unmarshal([]byte(failedRun.Result), &failedMap); err != nil {
					return fmt.Errorf("checkpoint write 2 decode failed run result: %w", err)
				}
			}
			if failedMap["forcedBy"] != nil {
				return errors.New("the failed run was forced meanwhile")
			}
			failedMap["forcedBy"] = rebuildpreflight.ForcedByRecord(ov, run.ID)
			failedEnc, err := encodeRunResult(failedMap)
			if err != nil {
				return fmt.Errorf("checkpoint write 2 encode failed run result: %w", err)
			}
			failedRun.Result = failedEnc
			if err := s.store.UpdateMaintenanceRun(ctx, failedRun); err != nil {
				return fmt.Errorf("checkpoint write 2 update failed run: %w", err)
			}

			// Write 1b: mark overrideApplied: true on the forced run.
			cp["overrideApplied"] = true
			enc1b, err := encodeRunResult(cp)
			if err != nil {
				return fmt.Errorf("checkpoint write 1b encode: %w", err)
			}
			run.Result = enc1b
			run.Log = buf.String()
			if err := s.store.UpdateRunningMaintenanceRun(ctx, run, ownerID); err != nil {
				if errors.Is(err, store.ErrVersionConflict) {
					log.Warn("Operation claim was reclaimed; checkpoint 1b not recorded",
						maintenanceLogAttrs(run.OperationKey, "run_id", run.ID)...)
				}
				return fmt.Errorf("checkpoint write 1b update: %w", err)
			}
		}
		return nil
	}
}

// wireMaintenanceExecutor hands an executor what its run needs before Run:
// the force grant, only when the handler built one (an executor that cannot
// take it is an error, so a forced run never runs unforced), then the
// checkpoint, to an executor that takes one.
func wireMaintenanceExecutor(executor MaintenanceExecutor, grant *rebuildpreflight.ForceGrant, checkpoint func(map[string]any) error) error {
	if grant != nil {
		fg, ok := executor.(maintenance.ForceGrantee)
		if !ok {
			return fmt.Errorf("internal: the %T executor does not take a force grant", executor)
		}
		fg.SetForceGrant(grant)
	}
	if cp, ok := executor.(maintenance.Checkpointer); ok {
		cp.SetCheckpoint(checkpoint)
	}
	return nil
}

// reportedRunResult is the executor's RunResult, or nil when it does not
// report one.
func reportedRunResult(executor MaintenanceExecutor) map[string]any {
	if rr, ok := executor.(maintenance.ResultReporter); ok {
		return rr.RunResult()
	}
	return nil
}

// resultErrorKey marks a run Result the hub could not assemble in full.
const resultErrorKey = "resultError"

// panicRunResult is the Result of a run whose executor panicked. RunResult
// is called inside its own recover, so a panic there cannot crash the hub:
// the Result then keeps only the error, with resultError "internal", and
// the recovered value's Go type is returned for the caller to log.
func panicRunResult(executor MaintenanceExecutor, errText string) (result map[string]any, resultPanicType string) {
	defer func() {
		if r := recover(); r != nil {
			result = map[string]any{rebuildpreflight.ErrorKey: errText, resultErrorKey: "internal"}
			resultPanicType = fmt.Sprintf("%T", r)
		}
	}()
	return rebuildpreflight.MergeFinal(reportedRunResult(executor), errText), ""
}

// encodeRunResult is a run Result as stored: "" for none, else its JSON. A
// Result that cannot be encoded keeps only its error, with resultError
// "internal", and the encoding error is returned for the caller to log.
func encodeRunResult(result map[string]any) (string, error) {
	if result == nil {
		return "", nil
	}
	b, err := json.Marshal(result)
	if err != nil {
		fallback := map[string]any{resultErrorKey: "internal"}
		if errText, ok := result[rebuildpreflight.ErrorKey].(string); ok {
			fallback[rebuildpreflight.ErrorKey] = errText
		}
		// The fallback holds only strings, so it always encodes.
		b, _ = json.Marshal(fallback)
	}
	return string(b), err
}

// listOperationRuns returns the run history for a given operation key.
func (s *Server) listOperationRuns(w http.ResponseWriter, r *http.Request, key string) {
	// Verify operation exists.
	if _, err := s.store.GetMaintenanceOperation(r.Context(), key); err != nil {
		if err == store.ErrNotFound {
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "Operation not found", nil)
			return
		}
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to get operation", nil)
		return
	}

	limit := 20
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := fmt.Sscanf(v, "%d", &limit); n != 1 || err != nil || limit < 1 {
			limit = 20
		}
		if limit > 100 {
			limit = 100
		}
	}

	runs, err := s.store.ListMaintenanceRuns(r.Context(), key, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to list runs", nil)
		return
	}

	var resp []maintenanceRunResponse
	for _, run := range runs {
		resp = append(resp, toMaintenanceRunResponse(run))
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"runs": resp,
	})
}

// getOperationRun returns a single run by ID.
func (s *Server) getOperationRun(w http.ResponseWriter, r *http.Request, runID string) {
	run, err := s.store.GetMaintenanceRun(r.Context(), runID)
	if err != nil {
		if err == store.ErrNotFound {
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "Run not found", nil)
			return
		}
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to get run", nil)
		return
	}

	resp := toMaintenanceRunResponse(*run)
	writeJSON(w, http.StatusOK, resp)
}

// listMaintenanceOperations returns all operations grouped by category.
func (s *Server) listMaintenanceOperations(w http.ResponseWriter, r *http.Request) {
	ops, err := s.store.ListMaintenanceOperations(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to list maintenance operations", nil)
		return
	}

	var migrations []maintenanceOperationResponse
	var operations []maintenanceOperationWithLastRunResponse

	devBinaries := os.Getenv("SCION_DEV_BINARIES") != ""
	for _, op := range ops {
		if op.Key == "rebuild-container-binaries" && !devBinaries {
			continue
		}
		if !s.maintenanceOperationAvailable(op.Key) {
			continue
		}
		if op.Category == store.MaintenanceCategoryMigration {
			migrations = append(migrations, s.toMaintenanceOperationResponse(op))
		} else {
			resp := maintenanceOperationWithLastRunResponse{
				maintenanceOperationResponse: s.toMaintenanceOperationResponse(op),
			}

			// Fetch the most recent run for this operation.
			runs, err := s.store.ListMaintenanceRuns(r.Context(), op.Key, 1)
			if err == nil && len(runs) > 0 {
				lastRun := toMaintenanceRunResponse(runs[0])
				resp.LastRun = &lastRun
			}

			operations = append(operations, resp)
		}
	}

	resp := map[string]interface{}{
		"migrations": migrations,
		"operations": operations,
	}
	if st := s.unitDriftStatus(r.Context()); st != nil {
		resp["unitStatus"] = st
	}
	writeJSON(w, http.StatusOK, resp)
}

// unitDriftStatus returns the stored result of the last systemd unit check
// (see RebuildServerExecutor), decoded and re-encoded through its type, or
// nil when there is none or it cannot be read or decoded.
func (s *Server) unitDriftStatus(ctx context.Context) *UnitDriftStatus {
	log := logging.Subsystem("hub.maintenance")
	setting, err := s.store.GetHubSetting(ctx, HubSettingSectionUnitDrift)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			log.Warn("Failed to read the systemd unit status", "error", err)
		}
		return nil
	}
	var st UnitDriftStatus
	if err := json.Unmarshal(setting.Value, &st); err != nil {
		log.Debug("Ignoring an unreadable systemd unit status", "error", err)
		return nil
	}
	if st.Status != "match" && st.Status != "drift" {
		log.Debug("Ignoring a systemd unit status with an unknown status", "status", st.Status)
		return nil
	}
	return &st
}

// getMaintenanceOperation returns a single operation by key.
func (s *Server) getMaintenanceOperation(w http.ResponseWriter, r *http.Request, key string) {
	op, err := s.store.GetMaintenanceOperation(r.Context(), key)
	if err != nil {
		if err == store.ErrNotFound {
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "Operation not found", nil)
			return
		}
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to get operation", nil)
		return
	}

	writeJSON(w, http.StatusOK, s.toMaintenanceOperationResponse(*op))
}

// Response types for maintenance operations API.

type maintenanceOperationResponse struct {
	ID          string      `json:"id"`
	Key         string      `json:"key"`
	Title       string      `json:"title"`
	Description string      `json:"description"`
	Category    string      `json:"category"`
	Status      string      `json:"status"`
	Applicable  bool        `json:"applicable"`
	CreatedAt   interface{} `json:"createdAt"`
	StartedAt   interface{} `json:"startedAt"`
	CompletedAt interface{} `json:"completedAt"`
	StartedBy   interface{} `json:"startedBy"`
	Result      interface{} `json:"result"`
}

// maintenanceOperationApplicable reports whether operation key applies to this
// hub's configured environment. Operations whose prerequisites are not
// configured remain registered and callable via API (where their executors
// report the missing prerequisite), while the /admin/maintenance UI hides
// cards marked applicable=false.
func (s *Server) maintenanceOperationApplicable(key string) bool {
	switch key {
	case entadapter.SecretHubIDMigrationKey:
		_, ok := s.GetSecretBackend().(*secret.GCPBackend)
		return ok
	case entadapter.ProjectStorageMigrateKey:
		return s.workspaceBackendShared()
	case entadapter.PassthroughTranslationReviewKey:
		return s.saAssignCheckModeValue() == SAAssignCheckEnforce
	case "build-harness-config-image":
		return !s.config.HA
	case "pull-images":
		if s.maintenanceImageRegistry() == "" {
			return false
		}
		s.mu.RLock()
		runtimeBin := s.config.MaintenanceConfig.RuntimeBin
		s.mu.RUnlock()
		if runtimeBin == "" {
			runtimeBin = scionruntime.DetectContainerRuntime()
		}
		return runtimeBin != ""
	default:
		return true
	}
}

type maintenanceOperationWithLastRunResponse struct {
	maintenanceOperationResponse
	LastRun *maintenanceRunResponse `json:"lastRun"`
}

type maintenanceRunResponse struct {
	ID           string      `json:"id"`
	OperationKey string      `json:"operationKey,omitempty"`
	Status       string      `json:"status"`
	StartedAt    interface{} `json:"startedAt"`
	CompletedAt  interface{} `json:"completedAt"`
	StartedBy    interface{} `json:"startedBy"`
	Result       interface{} `json:"result"`
	Log          interface{} `json:"log,omitempty"`
}

func (s *Server) toMaintenanceOperationResponse(op store.MaintenanceOperation) maintenanceOperationResponse {
	resp := maintenanceOperationResponse{
		ID:          op.ID,
		Key:         op.Key,
		Title:       op.Title,
		Description: op.Description,
		Category:    op.Category,
		Status:      op.Status,
		Applicable:  s.maintenanceOperationApplicable(op.Key),
		CreatedAt:   op.CreatedAt,
	}
	if op.StartedAt != nil {
		resp.StartedAt = op.StartedAt
	}
	if op.CompletedAt != nil {
		resp.CompletedAt = op.CompletedAt
	}
	if op.StartedBy != "" {
		resp.StartedBy = op.StartedBy
	}
	if op.Result != "" {
		resp.Result = op.Result
	}
	return resp
}

func toMaintenanceRunResponse(run store.MaintenanceOperationRun) maintenanceRunResponse {
	resp := maintenanceRunResponse{
		ID:           run.ID,
		OperationKey: run.OperationKey,
		Status:       run.Status,
		StartedAt:    run.StartedAt,
	}
	if run.CompletedAt != nil {
		resp.CompletedAt = run.CompletedAt
	}
	if run.StartedBy != "" {
		resp.StartedBy = run.StartedBy
	}
	if run.Result != "" {
		resp.Result = run.Result
	}
	if run.Log != "" {
		resp.Log = run.Log
	}
	return resp
}

// handleCheckForUpdates handles POST /api/v1/admin/maintenance/check-updates.
// The optional query parameter mode=release|git picks the checker (the
// update card's mode toggle asks for the panel it shows); without it the
// deployment tier does:
//   - release ("binary" tier): checks the effective channel's latest
//     release in the release catalog (refreshed, within the catalog's
//     throttle)
//   - git (otherwise): checks the maintenance repo for upstream commits
//     via origin fetch
//
// Authorization: enforced by routeGuard via hub.maintenance.execute permission.
func (s *Server) handleCheckForUpdates(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	mc := s.config.MaintenanceConfig

	checkRelease := mc.DeploymentTier == "binary"
	switch mode := r.URL.Query().Get("mode"); mode {
	case "":
	case UpdateModeRelease:
		checkRelease = true
	case UpdateModeGit:
		checkRelease = false
	default:
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			fmt.Sprintf("invalid mode %q: expected %q or %q", mode, UpdateModeRelease, UpdateModeGit), nil)
		return
	}

	switch {
	case checkRelease:
		sel, err := s.readReleaseSelection(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to read the release selection", nil)
			return
		}
		channel, _ := effectiveReleaseChannel(mc, version.Version, sel)
		opts := maintenance.ReleaseCheckOptions{
			CurrentVersion: version.Version,
			Channel:        channel,
			Repo:           mc.GitHubRepo,
			Catalog:        s.updateReleaseCatalog(),
			Refresh:        true,
			Releases:       s.updateReleaseSource(),
		}
		if t, err := time.Parse(time.RFC3339, version.BuildTime); err == nil {
			opts.CurrentBuildTime = t
		}
		result, err := maintenance.CheckForReleaseUpdates(r.Context(), opts)
		if err != nil {
			// The error is the catalog's fetch error; it goes to the log,
			// and the answer says what failed, as the releases endpoint does.
			s.maintenanceLog.Warn("Release update check failed", "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to check for release updates: the release list could not be fetched from GitHub; try again later", nil)
			return
		}
		writeJSON(w, http.StatusOK, result)

	default:
		// Source tier: existing git-based check.
		if mc.RepoPath == "" {
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
				"No maintenance repository path configured; set SCION_MAINTENANCE_REPO_PATH (or workspace_path in settings)", nil)
			return
		}

		result, err := CheckForUpdates(r.Context(), maintenance.UpdateCheckOptions{
			RepoPath:      mc.RepoPath,
			Branch:        mc.RepoBranch,
			RunningCommit: version.GetCommit(),
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to check for updates: "+err.Error(), nil)
			return
		}

		// Wrap the existing result with a tier discriminator.
		resp := map[string]interface{}{
			"tier":             "source",
			"update_available": result.UpdateAvailable,
			"current_commit":   result.CurrentCommit,
			"compared":         result.Compared,
			"latest_commit":    result.LatestCommit,
			"current_branch":   result.CurrentBranch,
			"tracking_ref":     result.TrackingRef,
			"commits_behind":   result.CommitsBehind,
		}
		if len(result.NewCommits) > 0 {
			resp["new_commits"] = result.NewCommits
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

// handleGetUpdateAvailable handles GET /api/v1/admin/maintenance/update-available.
// It returns the stored system.update_available hub setting, or a null/empty
// response if no update notification is stored. This allows the admin UI to
// show an "update available" banner without performing a live check.
//
// Authorization: enforced by routeGuard via hub.maintenance.execute permission.
func (s *Server) handleGetUpdateAvailable(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	setting, err := s.store.GetHubSetting(r.Context(), HubSettingSectionUpdateAvailable)
	if err != nil {
		if err == store.ErrNotFound {
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"update_available": false,
			})
			return
		}
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Failed to read update_available setting", nil)
		return
	}

	// Return the stored update info with update_available=true wrapper.
	var info UpdateAvailableInfo
	if err := json.Unmarshal(setting.Value, &info); err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Failed to parse update_available setting", nil)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"update_available": true,
		"update":           info,
	})
}

// handleDismissUpdateAvailable handles DELETE /api/v1/admin/maintenance/update-available.
// It clears the stored update notification so the admin UI banner is dismissed.
//
// Authorization: enforced by routeGuard via hub.maintenance.execute permission.
func (s *Server) handleDismissUpdateAvailable(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		MethodNotAllowed(w, http.MethodDelete)
		return
	}

	if err := s.store.DeleteHubSetting(r.Context(), HubSettingSectionUpdateAvailable); err != nil && err != store.ErrNotFound {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Failed to clear update_available setting", nil)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"update_available": false,
	})
}

// handleUpdateAvailable dispatches GET and DELETE to the appropriate handler.
func (s *Server) handleUpdateAvailable(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.handleGetUpdateAvailable(w, r)
	case http.MethodDelete:
		s.handleDismissUpdateAvailable(w, r)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodDelete)
	}
}

// handleAdminRestart handles POST /api/v1/admin/maintenance/restart.
//
// With a supported update installer the restart goes through it: the
// symlink layout exits the hub (SIGTERM to itself; systemd Restart=always
// starts it again), which is requested only after the response is written;
// sudo-install runs its allowed `sudo -n systemctl restart` rule. Where the
// installer is unsupported the previous behaviour is kept: `sudo -n systemctl
// restart --no-block <service>`, which works only where the hub user has
// such a sudo rule.
//
// Authorization: enforced by routeGuard via hub.maintenance.execute permission.
func (s *Server) handleAdminRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	user := GetUserIdentityFromContext(r.Context())
	log := s.maintenanceLog
	installer := s.updateInstaller()

	// Restart Hub is part of the hub-binary exclusive group: it is refused
	// while an update or rebuild is running (a restart between an update's
	// Activate and its before-restart hook would boot the new binary with
	// no pending update), and once reserved it refuses new update and
	// rebuild runs until this process exits. A run that is already
	// "restarting" does not block (see reserveHubRestart).
	blocking, stamp, err := s.reserveHubRestart(r.Context())
	if err != nil {
		log.Error("Failed to check for in-flight maintenance runs", "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to check for running operations", nil)
		return
	}
	if blocking != nil {
		log.Info("Hub restart refused: an update or rebuild is in flight",
			"user", user.Email(), "run_id", blocking.ID, "operation_key", blocking.OperationKey, "status", blocking.Status)
		writeError(w, http.StatusConflict, ErrCodeConflict,
			fmt.Sprintf("Cannot restart the hub while %s is in progress (run %s, %s); wait for it to finish",
				blocking.OperationKey, blocking.ID, blocking.Status),
			map[string]interface{}{
				"runId":        blocking.ID,
				"operationKey": blocking.OperationKey,
				"status":       blocking.Status,
			})
		return
	}

	switch installer.Name() {
	case maintenance.StrategySymlink:
		log.Info("Hub restart requested via admin API", "user", user.Email(), "installer", installer.Name())
		writeRestartAccepted(w)
		// The restart signals this process; it is sent once the response
		// is on the wire. A graceful shutdown would let it finish anyway,
		// but nothing depends on that.
		// The request may be gone by then; keep its values only.
		restartCtx := context.WithoutCancel(r.Context())
		go func() {
			time.Sleep(adminRestartSignalDelay)
			ctx, cancel := context.WithTimeout(restartCtx, adminRestartTimeout)
			defer cancel()
			if err := installer.Restart(ctx); err != nil {
				s.releaseHubRestart(stamp)
				log.Error("Failed to restart the hub", "error", err, "installer", installer.Name())
			}
		}()
		return
	case maintenance.StrategySudoInstall:
		log.Info("Hub restart requested via admin API", "user", user.Email(), "installer", installer.Name())
		// With the --no-block rule systemd only queues the restart. With
		// the plain rule the installer watches the systemctl child briefly:
		// a normal non-zero exit is a failure (500), while a child killed
		// by the unit's stop, or still running, means the restart is under
		// way. In both cases the response is written before the hub stops,
		// or the graceful shutdown lets it finish.
		// A client that disconnects must not abort (or, through the
		// watcher's ctx.Done case, misreport) the restart: detach from the
		// request's cancellation, bounded on its own.
		restartCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), adminRestartTimeout)
		defer cancel()
		if err := installer.Restart(restartCtx); err != nil {
			s.releaseHubRestart(stamp)
			log.Error("Failed to initiate hub restart", "error", err, "user", user.Email(), "installer", installer.Name())
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to initiate restart", nil)
			return
		}
		writeRestartAccepted(w)
		return
	}

	serviceName := s.config.MaintenanceConfig.ServiceName
	if serviceName == "" {
		serviceName = "scion-hub"
	}
	log.Info("Hub restart requested via admin API", "user", user.Email(), "service", serviceName,
		"installer", installer.Name())

	// Use --no-block so systemd schedules the restart asynchronously.
	// Without it, "systemctl restart" waits for the service to fully
	// stop and restart — but this process IS the service, creating a
	// deadlock.  With --no-block, systemd returns immediately, cmd.Run()
	// completes, and we can send the response before the process is
	// killed.
	// Detach from request cancellation (as with StrategySudoInstall) so a
	// client disconnect does not abort a queued restart, while bounding the
	// command with adminRestartTimeout and passing -n so sudo never prompts.
	restartCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), s.effectiveLegacyRestartTimeout())
	defer cancel()
	if stderr, err := s.runLegacyRestart(restartCtx, serviceName); err != nil {
		if restartCtx.Err() == nil && maintenance.IsStopSignalExit(err) {
			log.Info("Hub restart command terminated by stop signal; restart is under way", "service", serviceName, "user", user.Email())
			writeRestartAccepted(w)
			return
		}
		s.releaseHubRestart(stamp)
		attrs := []any{"user", user.Email()}
		if stderr != "" {
			attrs = append(attrs, "stderr", stderr)
		}
		if restartCtx.Err() != nil {
			attrs = append([]any{"error", restartCtx.Err(), "cause", err}, attrs...)
		} else {
			attrs = append([]any{"error", err}, attrs...)
		}
		log.Error("Failed to initiate hub restart", attrs...)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Failed to initiate restart", nil)
		return
	}

	writeRestartAccepted(w)
}

// adminRestartSignalDelay is how long Restart Hub waits after writing its
// response before the symlink installer signals the hub.
const adminRestartSignalDelay = 250 * time.Millisecond

// adminRestartTimeout bounds the installer's Restart for Restart Hub.
const adminRestartTimeout = 30 * time.Second

// legacyRestartMaxStderrBytes caps stderr captured from the legacy restart
// sudo command so a noisy subprocess cannot bloat memory or logs.
const legacyRestartMaxStderrBytes = 1024

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if rem := b.max - b.buf.Len(); rem > 0 {
		if len(p) > rem {
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (s *Server) runLegacyRestart(ctx context.Context, serviceName string) (string, error) {
	if s.legacyRestartRunner != nil {
		return "", s.legacyRestartRunner(ctx, "sudo", "-n", "systemctl", "restart", "--no-block", serviceName)
	}
	cmd := exec.CommandContext(ctx, "sudo", "-n", "systemctl", "restart", "--no-block", serviceName)
	stderr := &limitedBuffer{max: legacyRestartMaxStderrBytes}
	cmd.Stderr = stderr
	err := cmd.Run()
	return strings.TrimSpace(stderr.buf.String()), err
}

func (s *Server) effectiveLegacyRestartTimeout() time.Duration {
	if s.legacyRestartTimeout > 0 {
		return s.legacyRestartTimeout
	}
	return adminRestartTimeout
}

// writeRestartAccepted writes the Restart Hub response and flushes it.
func writeRestartAccepted(w http.ResponseWriter) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "restarting",
		"message": "Hub restart initiated",
	})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}
