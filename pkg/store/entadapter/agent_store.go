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

package entadapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/agentcredential"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/agenthold"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/agentreincarnation"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/predicate"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/project"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/quotaagentorigin"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/runattribution"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/runtimebroker"
	"github.com/GoogleCloudPlatform/scion/pkg/lifecycleevents"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/agentsort"
)

// defaultAgentListLimit and maxAgentListLimit mirror the pagination bounds of
// the legacy SQLite agent store so listing behavior is identical across
// backends.
const (
	defaultAgentListLimit = 500
	maxAgentListLimit     = 500
)

// AgentStore implements the store.AgentStore sub-interface using the Ent ORM.
//
// It supersedes the former raw-SQL store implementation and is designed for
// multi-replica Postgres deployments:
//   - UpdateAgent guards writes with a state_version compare-and-swap so
//     concurrent updates surface store.ErrVersionConflict rather than silently
//     clobbering each other.
//   - The read-modify-write hot paths (UpdateAgentStatus, MarkStaleAgentsOffline,
//     MarkStalledAgents) run inside a transaction and take row locks via
//     SELECT ... FOR UPDATE (a no-op on SQLite, enforced on Postgres).
//   - Soft-deleted agents (deleted_at IS NOT NULL) are excluded from default
//     listings via an Ent predicate.
type AgentStore struct {
	client *ent.Client
	inTx   bool // true when client wraps an ambient WithTx transaction

	// afterRunIDRead, when set (tests only), runs between SetAgentRunID's
	// read and its swap, to simulate a concurrent writer.
	afterRunIDRead func(agentID string)

	// beforeRunAttributionInsert, when set (tests only), runs inside the
	// run-ID transaction right before inserting run_attribution so tests can
	// inject a failure and verify the run_id swap and credential roll back.
	beforeRunAttributionInsert func(ctx context.Context, runID string) error

	// storeNow, when set (tests only), overrides the store clock read by
	// run-ID writes (setAgentRunIDOnce, swapAgentRunID) so tests can simulate
	// skew between the Hub process clock and the store clock.
	storeNow func(ctx context.Context) (time.Time, error)

	// commitStartClaimTx, when set (tests only), wraps ltx.tx.Commit() in
	// withLockedAgent so tests can inject a commit failure (on every commit or
	// on a specific commit in a multi-tx loop) and verify the transaction rolls
	// back without reporting success.
	commitStartClaimTx func(commit func() error) error

	// lifecycle is the agent-write observer slot, shared with the
	// transactional copies of this store; entTx is the ambient transaction
	// when there is one (lifecycle_outbox_store.go).
	lifecycle *lifecycleObserverSlot
	// runAttribution is the optional atomic run_attribution writer config,
	// shared with transactional copies of this store (usage_ledger_store.go).
	// Nil when tokenomics.usage_ledger is off.
	runAttribution *runAttributionConfigSlot
	// trajectoryCapture is the optional Hub state reader used to stamp
	// capture_policy and notice_version on new run_attribution rows. Shared
	// with UsageLedgerStore and transactional copies of this store.
	trajectoryCapture *trajectoryCaptureStateSlot
	entTx             *ent.Tx
}

// NewAgentStore creates a new Ent-backed AgentStore.
func NewAgentStore(client *ent.Client) *AgentStore {
	return &AgentStore{
		client:            client,
		lifecycle:         newLifecycleObserverSlot(),
		runAttribution:    newRunAttributionConfigSlot(),
		trajectoryCapture: newTrajectoryCaptureStateSlot(),
	}
}

// usesRowLocks reports whether the backend supports SELECT ... FOR UPDATE.
// SELECT ... FOR UPDATE is only emitted on Postgres; the SQLite driver
// rejects the clause outright, so it must be elided there. The dialect is
// read from the driver (a construction-time property) with no query, so it
// cannot be lost to a failed or cancelled probe and never contends for a
// connection -- the same idiom as BrokerSettingStore.usesRowLocks.
func (s *AgentStore) usesRowLocks() bool {
	return s.client.Driver().Dialect() == dialect.Postgres
}

// Compile-time assertion that AgentStore satisfies the store.AgentStore
// sub-interface.
var _ store.AgentStore = (*AgentStore)(nil)

// entAgentToStore converts an Ent Agent entity into a store.Agent model.
func entAgentToStore(a *ent.Agent) *store.Agent {
	sa := &store.Agent{
		ID:                  a.ID.String(),
		Slug:                a.Slug,
		Name:                a.Name,
		Template:            a.Template,
		HarnessConfig:       a.HarnessConfig,
		ProjectID:           a.ProjectID.String(),
		Labels:              a.Labels,
		Annotations:         a.Annotations,
		Phase:               a.Phase,
		Activity:            a.Activity,
		ToolName:            a.ToolName,
		ConnectionState:     a.ConnectionState,
		ContainerStatus:     a.ContainerStatus,
		ExitCode:            a.ExitCode,
		ExitReason:          a.ExitReason,
		RuntimeState:        a.RuntimeState,
		StalledFromActivity: a.StalledFromActivity,
		StallReason:         copyStringPtr(a.StallReason),
		SessionConfirmedAt:  copyTimePtr(a.SessionConfirmedAt),
		SuspendReason:       derefString(a.SuspendReason),
		SuspendPolicy:       string(a.SuspendPolicy),
		CurrentTurns:        a.CurrentTurns,
		CurrentModelCalls:   a.CurrentModelCalls,
		Image:               a.Image,
		Detached:            a.Detached,
		Runtime:             a.Runtime,
		RuntimeBrokerID:     a.RuntimeBrokerID,
		WebPTYEnabled:       a.WebPtyEnabled,
		ExposedPorts:        a.ExposedPorts,
		TaskSummary:         a.TaskSummary,
		Message:             a.Message,
		Created:             a.Created,
		Updated:             a.Updated,
		MessageMode:         string(a.MessageMode),
		Ancestry:            a.Ancestry,
		StateVersion:        a.StateVersion,
		Generation:          a.Generation,
		ReincarnationState:  a.ReincarnationState,
		LaunchAsyncOptIn:    a.LaunchAsyncOptIn,
		LaunchID:            a.LaunchID,
		LaunchRunID:         a.LaunchRunID,
		LaunchState:         a.LaunchState,
		LaunchEndReason:     a.LaunchEndReason,
		LaunchKind:          a.LaunchKind,
		LaunchOwner:         a.LaunchOwner,
		LaunchSeq:           a.LaunchSeq,
		LaunchStep:          a.LaunchStep,
		LaunchError:         a.LaunchError,
		LaunchCause:         a.LaunchCause,
		LaunchPriorPhase:    a.LaunchPriorPhase,
		LaunchRevokeOnFail:  a.LaunchRevokeOnFail,
		LaunchResumePhase:   a.LaunchResumePhase,
		RunID:               a.RunID,
		PreviousRunIDs:      append([]string(nil), a.PreviousRunIds...),
		WorkspacePlacement:  a.WorkspacePlacement,
		ReportedImageDigest: derefString(a.ReportedImageDigest),
		DeletionState:       a.DeletionState,
		DeletionClaim:       a.DeletionClaim,
		DeletionCode:        a.DeletionCode,
		DeletionError:       a.DeletionError,
		DeletionPrior:       a.DeletionPrior,
		DeletionRequest:     a.DeletionRequest,
		DeletionRetryCount:  a.DeletionRetryCount,
	}
	if a.ReportedRuntime != nil {
		rr := *a.ReportedRuntime
		if len(a.ReportedRuntime.Capabilities) > 0 {
			rr.Capabilities = append([]string(nil), a.ReportedRuntime.Capabilities...)
		}
		sa.ReportedRuntime = &rr
	}
	if len(a.StartupWarnings) > 0 {
		sa.StartupWarnings = append([]string(nil), a.StartupWarnings...)
	}
	if a.RunIDUpdatedAt != nil {
		t := *a.RunIDUpdatedAt
		sa.RunIDUpdatedAt = &t
	}
	sa.SSHHostKey = a.SSHHostKey
	sa.SSHHostKeyRunID = a.SSHHostKeyRunID
	sa.Fixture = fixtureProvenanceFromColumns(a.FixtureRootID, a.FixtureIssuerID)
	sa.PinnedRuntimeBrokerID = derefString(a.PinnedRuntimeBrokerID)
	sa.PinnedRuntimeTargetID = derefString(a.PinnedRuntimeTargetID)
	sa.PinnedRuntimeTargetType = a.PinnedRuntimeTargetType
	if a.SoftDeleteOpID != nil {
		sa.SoftDeleteOpID = *a.SoftDeleteOpID
	}
	sa.DeletionLeaseAt = copyTimePtr(a.DeletionLeaseAt)
	sa.DeletionStartedAt = copyTimePtr(a.DeletionStartedAt)
	sa.DeletionFailedAt = copyTimePtr(a.DeletionFailedAt)
	sa.DeletionNextRetryAt = copyTimePtr(a.DeletionNextRetryAt)
	if a.LaunchDeadline != nil {
		sa.LaunchDeadline = *a.LaunchDeadline
	}
	if a.LaunchLastReportAt != nil {
		sa.LaunchLastReportAt = *a.LaunchLastReportAt
	}
	if a.RunIntent != nil {
		sa.RunIntent = store.RunIntent(*a.RunIntent)
	}
	if a.RunIntentAt != nil {
		t := *a.RunIntentAt
		sa.RunIntentAt = &t
	}
	sa.RunIntentMarkedAt = copyTimePtr(a.RunIntentMarkedAt)
	if a.StartClaimID != nil {
		sa.StartClaimID = *a.StartClaimID
	}
	sa.StartClaimKind = store.StartClaimKind(a.StartClaimKind)
	sa.StartClaimState = store.StartClaimState(a.StartClaimState)
	sa.StartClaimOwner = a.StartClaimOwner
	sa.StartClaimTarget = a.StartClaimTarget
	sa.StartClaimAt = copyTimePtr(a.StartClaimAt)
	sa.StartClaimLeaseUntil = copyTimePtr(a.StartClaimLeaseUntil)
	sa.StartClaimUnconfirmedAt = copyTimePtr(a.StartClaimUnconfirmedAt)
	sa.StartClaimHoldUntil = copyTimePtr(a.StartClaimHoldUntil)
	sa.StartClaimLaunchID = a.StartClaimLaunchID
	if a.ReincarnationUpdatedAt != nil {
		t := *a.ReincarnationUpdatedAt
		sa.ReincarnationUpdatedAt = &t
	}
	if a.CreatedBy != nil {
		sa.CreatedBy = a.CreatedBy.String()
	}
	if a.OwnerID != nil {
		sa.OwnerID = a.OwnerID.String()
	}
	if a.LastSeen != nil {
		sa.LastSeen = *a.LastSeen
	}
	if a.ActivitySince != nil {
		since := *a.ActivitySince
		sa.ActivitySince = &since
	}
	if a.LastActivityEvent != nil {
		sa.LastActivityEvent = *a.LastActivityEvent
	}
	sa.LastLiveProcessAt = copyTimePtr(a.LastLiveProcessAt)
	sa.LastLiveWorkAt = copyTimePtr(a.LastLiveWorkAt)
	sa.LastDeliveryAt = copyTimePtr(a.LastDeliveryAt)
	sa.LastAttachedAt = copyTimePtr(a.LastAttachedAt)
	sa.IdleSuspendClaimUntil = copyTimePtr(a.IdleSuspendClaimUntil)
	sa.AutoSuspendClaimReason = derefString(a.AutoSuspendClaimReason)
	if a.StartedAt != nil {
		sa.StartedAt = *a.StartedAt
	}
	if a.DeletedAt != nil {
		sa.DeletedAt = *a.DeletedAt
	}
	if a.AppliedConfig != "" {
		cfg, err := parseAppliedConfig(a.AppliedConfig)
		if err != nil {
			// Logged rather than returned: entAgentToStore has no error path and
			// is called from list queries, so failing here would make one corrupt
			// row break the listing for every agent beside it. The sanitised
			// config is still used; the error says what was dropped.
			slog.Error("agent store: applied_config could not be used as stored",
				"agent_id", sa.ID, "error", err)
		}
		sa.AppliedConfig = cfg
	}
	sa.EffectiveConfig = parseEffectiveConfig(sa.ID, a.EffectiveConfig)
	if a.PendingConfig != nil {
		pending, err := store.UnmarshalPendingConfigFromStorage(*a.PendingConfig)
		if err != nil {
			// Logged rather than returned, as for applied_config above: one
			// corrupt row must not break a listing. The agent reads as having
			// no pending edits.
			slog.Error("agent store: pending_config could not be used as stored; ignoring it",
				"agent_id", sa.ID, "error", err)
		}
		sa.PendingConfig = pending
	}
	return sa
}

// validGCPMetadataMode reports whether mode is one the layers below the Hub
// know how to act on.
func validGCPMetadataMode(mode string) bool {
	switch mode {
	case store.GCPMetadataModeAssign, store.GCPMetadataModeBlock, store.GCPMetadataModePassthrough:
		return true
	default:
		return false
	}
}

// parseAppliedConfig decodes a stored applied_config and strips anything the
// rest of the system cannot safely act on. It returns the config to use — which
// may be nil, or non-nil with a field removed — together with an error
// describing what was discarded, so the caller can log it.
//
// Both failure modes used to be silent. The unmarshal error was dropped by an
// `err == nil` guard, so a corrupt row became a nil AppliedConfig that is
// indistinguishable from an agent that never had one. And a config that parsed
// but carried an unusable GCPIdentity.MetadataMode was passed through verbatim.
//
// The mode check exists because an empty MetadataMode on a non-nil GCPIdentity
// is worse than no GCPIdentity at all: it asserts that a GCP identity decision
// was made while naming no decision, and there is no safe default to read from
// it. Dropping just that field lets the agent fall back to the runtime default
// the broker applies when no mode is supplied ("block" on every runtime except
// Kubernetes, "passthrough" on Kubernetes), while keeping the rest of
// the applied config — image, template, harness — which is unrelated and
// probably fine. Discarding the whole config over one bad field would turn a
// metadata-mode problem into an agent-wide one.
func parseAppliedConfig(raw string) (*store.AgentAppliedConfig, error) {
	var cfg store.AgentAppliedConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return nil, fmt.Errorf("applied_config is not valid JSON, ignoring it entirely: %w", err)
	}
	// The recorded native Cloud Run decision is read only by the exact-key
	// reader, as SQL reads it; the struct decode matches keys in any case.
	cfg.NativeCloudRun = rowNativeCloudRun(raw)
	if cfg.GCPIdentity != nil && !validGCPMetadataMode(cfg.GCPIdentity.MetadataMode) {
		bad := cfg.GCPIdentity.MetadataMode
		cfg.GCPIdentity = nil
		return &cfg, fmt.Errorf(
			"applied_config has GCP metadata mode %q, which is not one of %q/%q/%q; "+
				"dropping the GCP identity so the agent falls back to the runtime default",
			bad, store.GCPMetadataModeAssign, store.GCPMetadataModeBlock, store.GCPMetadataModePassthrough)
	}
	return &cfg, nil
}

// CreateAgent creates a new agent record.
func (s *AgentStore) CreateAgent(ctx context.Context, a *store.Agent) (err error) {
	// With an observer installed outside a transaction, write through a
	// copy of s on a new transaction (rolled back unless committed below),
	// so the row and its lifecycle rows commit together; the same idiom as
	// DeleteAgent.
	obs := s.lifecycle.load()
	ambient := s.entTx
	client, tx, done, err := s.lifecycleWriteTx(ctx, obs)
	if err != nil {
		return err
	}
	defer done()
	defer markOwnTxErr(&err, tx, ambient)
	if tx != ambient {
		s = &AgentStore{client: client, inTx: true, afterRunIDRead: s.afterRunIDRead, lifecycle: s.lifecycle, entTx: tx}
	}
	uid, err := parseUUID(a.ID)
	if err != nil {
		return err
	}
	projectUID, err := parseUUID(a.ProjectID)
	if err != nil {
		return err
	}

	now := time.Now()
	a.Created = now
	a.Updated = now
	a.StateVersion = 1
	// A freshly created agent is always generation 1, regardless of what the
	// caller's struct happened to carry (e.g. a zero value).
	a.Generation = 1

	fixtureRoot, fixtureIssuer, err := fixtureStampColumns(a.Fixture)
	if err != nil {
		return err
	}

	create := s.client.Agent.Create().
		SetID(uid).
		SetNillableFixtureRootID(fixtureRoot).
		SetNillableFixtureIssuerID(fixtureIssuer).
		SetSlug(a.Slug).
		SetName(a.Name).
		SetTemplate(a.Template).
		SetProjectID(projectUID).
		SetPhase(a.Phase).
		SetActivity(a.Activity).
		SetToolName(a.ToolName).
		SetConnectionState(a.ConnectionState).
		SetContainerStatus(a.ContainerStatus).
		SetRuntimeState(a.RuntimeState).
		SetStalledFromActivity(a.StalledFromActivity).
		SetNillableSuspendReason(nillableString(a.SuspendReason)).
		SetCurrentTurns(a.CurrentTurns).
		SetCurrentModelCalls(a.CurrentModelCalls).
		SetImage(a.Image).
		SetDetached(a.Detached).
		SetRuntime(a.Runtime).
		SetRuntimeBrokerID(a.RuntimeBrokerID).
		SetWebPtyEnabled(a.WebPTYEnabled).
		SetExposedPorts(utcExposedPorts(a.ExposedPorts)).
		SetTaskSummary(a.TaskSummary).
		SetMessage(a.Message).
		SetCreated(now).
		SetUpdated(now).
		SetStateVersion(a.StateVersion).
		SetGeneration(a.Generation).
		// The async-launch client opt-in (design §3.2) is the one
		// launch_* field CreateAgent sets — the rest start at their column
		// defaults ("", false, 0) because a freshly created agent has no
		// launch yet. Every other launch_* column is written only by
		// BeginLaunch/MarkLaunchAccepted/EndLaunch(WithCode)/
		// ApplyLaunchReport/RunLaunchReaperTick (§3.3).
		SetLaunchAsyncOptIn(a.LaunchAsyncOptIn)
	stampActivitySince(create.Mutation(), "", "", time.Now())

	if a.MessageMode != "" {
		create.SetMessageMode(agent.MessageMode(a.MessageMode))
	}
	if a.SuspendPolicy != "" {
		if !store.IsValidSuspendPolicy(a.SuspendPolicy) {
			return fmt.Errorf("%w: invalid suspend_policy %q", store.ErrInvalidInput, a.SuspendPolicy)
		}
		create.SetSuspendPolicy(agent.SuspendPolicy(a.SuspendPolicy))
	} else {
		a.SuspendPolicy = store.SuspendPolicyAuto
	}
	// Pinned placement (flat Runtime Brokers) is written at create, in the
	// same transaction as the row, and afterwards only by
	// SetAgentPinnedRuntimeTarget.
	if a.PinnedRuntimeTargetID != "" {
		if a.PinnedRuntimeBrokerID == "" || a.PinnedRuntimeBrokerID != a.RuntimeBrokerID {
			return fmt.Errorf("%w: pin must name the agent's Runtime Broker", store.ErrInvalidPinnedPlacement)
		}
		create.SetPinnedRuntimeBrokerID(a.PinnedRuntimeBrokerID).
			SetPinnedRuntimeTargetID(a.PinnedRuntimeTargetID).
			SetPinnedRuntimeTargetType(a.PinnedRuntimeTargetType)
	}
	if a.Labels != nil {
		create.SetLabels(a.Labels)
	}
	if a.Annotations != nil {
		create.SetAnnotations(a.Annotations)
	}
	if len(a.Ancestry) > 0 {
		// Principal IDs are stored in canonical UUID form so lookups by ID
		// (the delegation descendant walk, ancestry filters) match them.
		a.Ancestry = canonicalPrincipalIDs(a.Ancestry)
		create.SetAncestry(a.Ancestry)
	}
	// A new row has no recorded native Cloud Run decision: only
	// SetAgentNativeCloudRun records one (appliedConfigForWrite).
	if a.AppliedConfig != nil {
		a.AppliedConfig.NativeCloudRun = false
	}
	if cfg := marshalAppliedConfigNative(a.AppliedConfig, false); cfg != "" {
		create.SetAppliedConfig(cfg)
	}
	pending, err := store.MarshalPendingConfigForStorage(a.PendingConfig)
	if err != nil {
		return fmt.Errorf("encode pending config: %w", err)
	}
	if pending != "" {
		create.SetPendingConfig(pending)
	}
	// Always set, never leave NULL, even when harnessConfigOf returns "" (no
	// harness configured). NULL is reserved to mean "never written by a
	// binary that knows this column exists" — see
	// CompositeStore.ReconcileHarnessConfigColumn's doc for why that
	// distinction is what makes the reconcile query converge
	// (ptone/scion#2146).
	create.SetHarnessConfig(harnessConfigOf(a.AppliedConfig))
	if !a.LastSeen.IsZero() {
		create.SetLastSeen(a.LastSeen)
	}
	if !a.LastActivityEvent.IsZero() {
		create.SetLastActivityEvent(a.LastActivityEvent)
	}
	if !a.StartedAt.IsZero() {
		create.SetStartedAt(a.StartedAt)
	}
	if !a.DeletedAt.IsZero() {
		create.SetDeletedAt(a.DeletedAt)
	}
	if a.CreatedBy != "" {
		createdByUID, err := parseUUID(a.CreatedBy)
		if err != nil {
			return err
		}
		create.SetCreatedBy(createdByUID)
	}
	if a.OwnerID != "" {
		ownerUID, err := parseUUID(a.OwnerID)
		if err != nil {
			return err
		}
		create.SetOwnerID(ownerUID)
	}

	created, err := create.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if err := observeAgentWrite(ctx, obs, s.client, s.entTx, store.AgentWrite{
		Op: store.AgentWriteCreate, After: entAgentToStore(created), Now: now,
	}); err != nil {
		return err
	}

	if err := commitLifecycleWriteTx(tx, ambient); err != nil {
		return err
	}
	a.Created = created.Created
	a.Updated = created.Updated
	return nil
}

// CreateAgentWithQuotaOrigin atomically validates the locked parent creator
// row and its run attribution, creates the child agent record, and inserts
// the immutable quota_agent_origins row in a single database transaction.
func (s *AgentStore) CreateAgentWithQuotaOrigin(ctx context.Context, a *store.Agent, originReq *store.AgentQuotaOriginRequest) (err error) {
	if a == nil || originReq == nil || originReq.ParentAgentID == "" {
		return store.ErrInvalidParentOrigin
	}
	parentUID, err := parseUUID(originReq.ParentAgentID)
	if err != nil {
		return fmt.Errorf("%w: invalid parent_agent_id: %v", store.ErrInvalidParentOrigin, err)
	}
	childUID, err := parseUUID(a.ID)
	if err != nil {
		return fmt.Errorf("%w: invalid child agent id: %v", store.ErrInvalidParentOrigin, err)
	}
	if childUID == parentUID {
		return fmt.Errorf("%w: child agent cannot be its own parent", store.ErrInvalidParentOrigin)
	}

	ambient := s.entTx
	var client *ent.Client
	var tx *ent.Tx
	if s.inTx {
		client = s.client
		tx = s.entTx
	} else {
		tx, err = s.client.Tx(ctx)
		if err != nil {
			return markTransient(fmt.Errorf("begin transaction: %w", err))
		}
		defer func() { _ = tx.Rollback() }()
		defer markOwnTxErr(&err, tx, ambient)
		client = tx.Client()
	}

	// Lock the parent creator row so a concurrent restart/delete cannot race
	// the presented run or credential binding.
	parentQ := client.Agent.Query().
		Where(agent.IDEQ(parentUID))
	if s.usesRowLocks() {
		parentQ = parentQ.ForUpdate()
	}
	parentRow, err := parentQ.
		Select(agent.FieldID, agent.FieldRunID, agent.FieldDeletedAt).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return fmt.Errorf("%w: parent agent not found", store.ErrStaleParentRun)
		}
		return mapError(err)
	}
	if parentRow.DeletedAt != nil {
		return fmt.Errorf("%w: parent agent is deleted", store.ErrStaleParentRun)
	}

	var verifiedRunID string
	if originReq.PresentedRunID != "" {
		if parentRow.RunID == "" || parentRow.RunID != originReq.PresentedRunID {
			return fmt.Errorf("%w: presented run %q does not match parent active run", store.ErrStaleParentRun, originReq.PresentedRunID)
		}
		verifiedRunID = originReq.PresentedRunID
	} else {
		if originReq.PresentedCredentialID == "" || parentRow.RunID == "" {
			return fmt.Errorf("%w: credential lacks run claim and authoritative current-run binding", store.ErrStaleParentRun)
		}
		credQ := client.AgentCredential.Query().
			Where(agentcredential.AgentIDEQ(parentUID.String()))
		if credUID, parseErr := uuid.Parse(originReq.PresentedCredentialID); parseErr == nil {
			credQ = credQ.Where(agentcredential.Or(
				agentcredential.IDEQ(credUID),
				agentcredential.TokenJtiHashEQ(originReq.PresentedCredentialID),
			))
		} else {
			credQ = credQ.Where(agentcredential.TokenJtiHashEQ(originReq.PresentedCredentialID))
		}
		credRow, credErr := credQ.Only(ctx)
		if credErr != nil {
			if ent.IsNotFound(credErr) {
				return fmt.Errorf("%w: presented credential not found for parent agent", store.ErrStaleParentRun)
			}
			return mapError(credErr)
		}
		nowUTC, nowErr := dbNowFromDriver(ctx, client.Driver(), client.Driver().Dialect())
		if nowErr != nil {
			return nowErr
		}
		if credRow.RevokedAt != nil || !credRow.ExpiresAt.After(nowUTC) {
			return fmt.Errorf("%w: presented credential is revoked or expired", store.ErrStaleParentRun)
		}
		if credRow.RunID == "" || credRow.RunID != parentRow.RunID {
			return fmt.Errorf("%w: presented credential is not bound to parent active run", store.ErrStaleParentRun)
		}
		verifiedRunID = parentRow.RunID
	}

	// Authoritatively resolve inherited billing_user_id from the parent run's
	// immutable run_attribution row inside the same transaction. A missing or
	// failed lookup is always an error, never an implicit null.
	runAttrRow, err := client.RunAttribution.Query().
		Where(runattribution.IDEQ(verifiedRunID)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return fmt.Errorf("%w: parent run attribution missing for run %q", store.ErrStaleParentRun, verifiedRunID)
		}
		return mapError(err)
	}
	if runAttrRow.AgentID != parentUID.String() {
		return fmt.Errorf("%w: parent run attribution belongs to a different agent", store.ErrStaleParentRun)
	}

	var inheritedUID *uuid.UUID
	if runAttrRow.BillingUserID != nil && *runAttrRow.BillingUserID != "" {
		uid, parseErr := uuid.Parse(*runAttrRow.BillingUserID)
		if parseErr != nil {
			return fmt.Errorf("%w: invalid parent billing_user_id %q: %v", store.ErrInvalidParentOrigin, *runAttrRow.BillingUserID, parseErr)
		}
		inheritedUID = &uid
	}

	txStore := &AgentStore{
		client:            client,
		inTx:              true,
		afterRunIDRead:    s.afterRunIDRead,
		lifecycle:         s.lifecycle,
		runAttribution:    s.runAttribution,
		trajectoryCapture: s.trajectoryCapture,
		entTx:             tx,
	}
	if err := txStore.CreateAgent(ctx, a); err != nil {
		return err
	}

	originNow := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := client.QuotaAgentOrigin.Create().
		SetID(childUID).
		SetParentAgentID(parentUID).
		SetParentRunID(verifiedRunID).
		SetNillableInheritedUserID(inheritedUID).
		SetCreatedAt(originNow).
		Save(ctx); err != nil {
		return mapError(err)
	}

	if tx != ambient {
		if err := tx.Commit(); err != nil {
			return markTransient(fmt.Errorf("commit transaction: %w", err))
		}
	}
	return nil
}

// GetAgentQuotaOrigin returns the immutable quota_agent_origins record for
// childAgentID, or store.ErrNotFound when no origin row exists.
func (s *AgentStore) GetAgentQuotaOrigin(ctx context.Context, childAgentID string) (*store.AgentQuotaOrigin, error) {
	uid, err := parseGetID(childAgentID)
	if err != nil {
		return nil, err
	}
	row, err := s.client.QuotaAgentOrigin.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	var inherited *string
	if row.InheritedUserID != nil {
		str := row.InheritedUserID.String()
		inherited = &str
	}
	return &store.AgentQuotaOrigin{
		ChildAgentID:    row.ID.String(),
		ParentAgentID:   row.ParentAgentID.String(),
		ParentRunID:     row.ParentRunID,
		InheritedUserID: inherited,
		CreatedAt:       row.CreatedAt.UTC().Truncate(time.Microsecond),
	}, nil
}

// GetAgent retrieves an agent by ID.
func (s *AgentStore) GetAgent(ctx context.Context, id string) (*store.Agent, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}
	a, err := s.client.Agent.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	sa := entAgentToStore(a)
	if err := s.populateIdleSuspendClaimActive(ctx, sa); err != nil {
		return nil, err
	}
	return sa, nil
}

// GetAgentRunState implements store.AgentStore.GetAgentRunState: one
// primary-key read of run_id and deleted_at.
func (s *AgentStore) GetAgentRunState(ctx context.Context, id string) (store.AgentRunState, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return store.AgentRunState{}, err
	}
	row, err := s.client.Agent.Query().
		Where(agent.IDEQ(uid)).
		Select(agent.FieldRunID, agent.FieldDeletedAt).
		Only(ctx)
	if err != nil {
		return store.AgentRunState{}, mapError(err)
	}
	rs := store.AgentRunState{RunID: row.RunID}
	if row.DeletedAt != nil {
		rs.DeletedAt = *row.DeletedAt
	}
	return rs, nil
}

// GetAgentBySlug retrieves an agent by its slug within a project.
func (s *AgentStore) GetAgentBySlug(ctx context.Context, projectID, slug string) (*store.Agent, error) {
	projectUID, err := parseUUID(projectID)
	if err != nil {
		return nil, err
	}
	a, err := s.client.Agent.Query().
		Where(agent.ProjectIDEQ(projectUID), agent.SlugEQ(slug), agent.DeletedAtIsNil()).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	sa := entAgentToStore(a)
	if err := s.populateIdleSuspendClaimActive(ctx, sa); err != nil {
		return nil, err
	}
	return sa, nil
}

// GetAgentsByIDs retrieves agents by a list of IDs.
// Returns only agents that exist; missing IDs are silently skipped.
func (s *AgentStore) GetAgentsByIDs(ctx context.Context, ids []string) (map[string]*store.Agent, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	uuids := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		uid, err := parseUUID(id)
		if err != nil {
			continue // skip invalid UUIDs
		}
		uuids = append(uuids, uid)
	}

	if len(uuids) == 0 {
		return nil, nil
	}

	agents, err := s.client.Agent.Query().
		Where(agent.IDIn(uuids...), agent.DeletedAtIsNil()).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	result := make(map[string]*store.Agent, len(agents))
	for _, a := range agents {
		sa := entAgentToStore(a)
		result[sa.ID] = sa
	}

	return result, nil
}

// SetAgentSoftDeleteOpID sets soft_delete_op_id, or clears it when opID is
// empty. It is the column's only writer; it neither checks nor bumps
// state_version.
func (s *AgentStore) SetAgentSoftDeleteOpID(ctx context.Context, agentID, opID string) error {
	uid, err := parseUUID(agentID)
	if err != nil {
		return err
	}
	update := s.client.Agent.UpdateOneID(uid)
	if opID == "" {
		update.ClearSoftDeleteOpID()
	} else {
		update.SetSoftDeleteOpID(opID)
	}
	if err := update.Exec(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// SetAgentSuspendPolicy sets suspend_policy to "auto" or "never" if it differs
// from the stored value, reporting whether the row actually transitioned. It is
// the single-purpose post-create writer for the column and neither checks nor
// bumps state_version. Refuses soft-deleted rows (deleted_at IS NULL).
//
// Using a conditional UPDATE (WHERE id = ? AND deleted_at IS NULL AND
// suspend_policy <> ?) makes the transition check atomic under Postgres
// READ COMMITTED: concurrent writers serialize on the row lock and Postgres
// re-evaluates the WHERE predicate against the committed row, so concurrent
// opposite PATCHes cannot lose an audit record and concurrent identical PATCHes
// cannot double-audit.
func (s *AgentStore) SetAgentSuspendPolicy(ctx context.Context, agentID, policy string) (bool, error) {
	if !store.IsValidSuspendPolicy(policy) {
		return false, fmt.Errorf("%w: invalid suspend policy %q", store.ErrInvalidInput, policy)
	}
	uid, err := parseUUID(agentID)
	if err != nil {
		return false, err
	}
	n, err := s.client.Agent.Update().
		Where(
			agent.IDEQ(uid),
			agent.DeletedAtIsNil(),
			agent.SuspendPolicyNEQ(agent.SuspendPolicy(policy)),
		).
		SetSuspendPolicy(agent.SuspendPolicy(policy)).
		Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	if n > 0 {
		return true, nil
	}
	exists, err := s.client.Agent.Query().
		Where(agent.IDEQ(uid), agent.DeletedAtIsNil()).
		Exist(ctx)
	if err != nil {
		return false, mapError(err)
	}
	if !exists {
		return false, store.ErrNotFound
	}
	return false, nil
}

// notUnderCaptureHold matches rows not under a P6.2 trajectory capture custody
// hold (the SQL negation of store.Agent.IsUnderCaptureHold), using explicit
// NULL-safe predicates so SQLite and Postgres evaluate identically.
func notUnderCaptureHold() predicate.Agent {
	return agent.Or(
		agent.DeletionStateIsNil(),
		agent.And(
			agent.DeletionStateNEQ(store.DeletionStateHeld),
			agent.Or(
				agent.DeletionStateNEQ(store.DeletionStateDeleting),
				agent.DeletionCodeIsNil(),
				agent.DeletionCodeNEQ(store.DeletionCodeCapturePending),
			),
		),
	)
}

// CountRunningNeverSuspendAgents returns counts of non-deleted, non-held
// running agents with suspend_policy = "never", grouped by project and runtime
// broker.
func (s *AgentStore) CountRunningNeverSuspendAgents(ctx context.Context) ([]store.RunningNeverSuspendCount, error) {
	var rows []struct {
		ProjectID       uuid.UUID `json:"project_id"`
		RuntimeBrokerID *string   `json:"runtime_broker_id"`
		Count           int64     `json:"count"`
	}
	err := s.client.Agent.Query().
		Where(
			agent.DeletedAtIsNil(),
			notUnderCaptureHold(),
			agent.SuspendPolicyEQ(agent.SuspendPolicyNever),
			agent.PhaseEQ(string(state.PhaseRunning)),
		).
		GroupBy(agent.FieldProjectID, agent.FieldRuntimeBrokerID).
		Aggregate(ent.Count()).
		Scan(ctx, &rows)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]store.RunningNeverSuspendCount, 0, len(rows))
	for _, r := range rows {
		brokerID := ""
		if r.RuntimeBrokerID != nil {
			brokerID = *r.RuntimeBrokerID
		}
		out = append(out, store.RunningNeverSuspendCount{
			ProjectID:       r.ProjectID.String(),
			RuntimeBrokerID: brokerID,
			Count:           r.Count,
		})
	}
	return out, nil
}

// CountNeverSuspendAgentsInProject returns the number of non-deleted, non-held
// agents (in any phase) in projectID with suspend_policy = "never".
func (s *AgentStore) CountNeverSuspendAgentsInProject(ctx context.Context, projectID string) (int64, error) {
	pid, err := parseUUID(projectID)
	if err != nil {
		return 0, err
	}
	n, err := s.client.Agent.Query().
		Where(
			agent.ProjectIDEQ(pid),
			agent.DeletedAtIsNil(),
			notUnderCaptureHold(),
			agent.SuspendPolicyEQ(agent.SuspendPolicyNever),
		).
		Count(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	return int64(n), nil
}

// CountNeverSuspendAgents returns the total number of non-deleted, non-held
// agents (in any phase) across all projects with suspend_policy = "never".
func (s *AgentStore) CountNeverSuspendAgents(ctx context.Context) (int64, error) {
	n, err := s.client.Agent.Query().
		Where(
			agent.DeletedAtIsNil(),
			notUnderCaptureHold(),
			agent.SuspendPolicyEQ(agent.SuspendPolicyNever),
		).
		Count(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	return int64(n), nil
}

// ListNeverSuspendAgents returns a narrow summary (id, project_id, created_by,
// created) of every non-deleted, non-held agent (in any phase) with
// suspend_policy = "never".
func (s *AgentStore) ListNeverSuspendAgents(ctx context.Context) ([]store.NeverSuspendAgentSummary, error) {
	var rows []struct {
		ID        uuid.UUID  `json:"id"`
		ProjectID uuid.UUID  `json:"project_id"`
		CreatedBy *uuid.UUID `json:"created_by"`
		Created   time.Time  `json:"created"`
	}
	err := s.client.Agent.Query().
		Where(
			agent.DeletedAtIsNil(),
			notUnderCaptureHold(),
			agent.SuspendPolicyEQ(agent.SuspendPolicyNever),
		).
		Order(ent.Asc(agent.FieldCreated), ent.Asc(agent.FieldID)).
		Select(agent.FieldID, agent.FieldProjectID, agent.FieldCreatedBy, agent.FieldCreated).
		Scan(ctx, &rows)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]store.NeverSuspendAgentSummary, 0, len(rows))
	for _, r := range rows {
		createdBy := ""
		if r.CreatedBy != nil {
			createdBy = r.CreatedBy.String()
		}
		out = append(out, store.NeverSuspendAgentSummary{
			ID:        r.ID.String(),
			ProjectID: r.ProjectID.String(),
			CreatedBy: createdBy,
			Created:   r.Created,
		})
	}
	return out, nil
}

// UpdateAgent updates an existing agent's config, identity, metadata, and
// reincarnation fields using optimistic locking on state_version.
// Runtime status columns (phase, activity, tool_name, connection_state,
// container_status, runtime_state, stalled_from_activity, exit_code,
// exit_reason, message, last_activity_event, activity_since), launch_* columns,
// immutable lineage fields (created_at, created_by, project_id, ancestry), and
// sciontool-owned counters (current_turns, current_model_calls, started_at)
// are left untouched; runtime status writes go through UpdateAgentStatus.
func (s *AgentStore) UpdateAgent(ctx context.Context, a *store.Agent) error {
	uid, err := parseUUID(a.ID)
	if err != nil {
		return err
	}

	now := time.Now()
	expectedVersion := a.StateVersion
	newVersion := expectedVersion + 1

	if obs := s.lifecycle.load(); obs != nil {
		// WP1 design 5.2 (N11): while an observer is installed, take the
		// transactional route so the observer sees the locked before row and
		// runs in the write's transaction.
		if err := s.updateAgentObserved(ctx, obs, uid, a, expectedVersion, newVersion, now); err != nil {
			return err
		}
		a.Updated = now
		a.StateVersion = newVersion
		return nil
	}

	update, err := buildAgentUpdate(ctx, s.client.Agent, uid, a, expectedVersion, newVersion, now, false)
	if err != nil {
		return err
	}
	affected, err := update.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if affected == 0 {
		return agentUpdateConflictError(ctx, s.client.Agent, uid, expectedVersion)
	}
	a.Updated = now
	a.StateVersion = newVersion
	return nil
}

// updateAgentObserved is UpdateAgent while a lifecycle observer is
// installed: one transaction (or the caller's, when s runs in one) with a
// locked read of the before row, the same CAS as the untransacted path,
// a read of the after row and the observer. A CAS miss returns
// ErrNotFound / ErrVersionConflict and observes nothing.
func (s *AgentStore) updateAgentObserved(ctx context.Context, obs store.AgentWriteObserver, uid uuid.UUID, a *store.Agent, expectedVersion, newVersion int64, now time.Time) (err error) {
	client, tx, done, err := s.lifecycleWriteTx(ctx, obs)
	if err != nil {
		return err
	}
	defer done()
	defer markOwnTxErr(&err, tx, s.entTx)
	before, err := lifecycleBeforeRow(ctx, client, obs, uid)
	if err != nil {
		return err
	}
	update, err := buildAgentUpdate(ctx, client.Agent, uid, a, expectedVersion, newVersion, now, s.usesRowLocks())
	if err != nil {
		return err
	}
	affected, err := update.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if affected == 0 {
		return agentUpdateConflictError(ctx, client.Agent, uid, expectedVersion)
	}
	if before != nil {
		after, err := lifecycleAfterRow(ctx, client, uid)
		if err != nil {
			return err
		}
		if err := observeAgentWrite(ctx, obs, client, tx, store.AgentWrite{
			Op: store.AgentWriteUpdate, Before: before, After: after, Now: now,
		}); err != nil {
			return err
		}
	}
	return commitLifecycleWriteTx(tx, s.entTx)
}

// buildAgentUpdate constructs the CAS update statement for UpdateAgent's
// config, identity, metadata, and reincarnation columns. ac is either
// s.client.Agent or a tx-scoped client's Agent — both are *ent.AgentClient.
//
// Runtime status columns (phase, activity, tool_name, connection_state,
// container_status, runtime_state, stalled_from_activity, exit_code,
// exit_reason, message, last_activity_event, activity_since) are intentionally
// absent so a stale config/metadata write can never clobber concurrent
// UpdateAgentStatus updates (ptone/scion#9919).
//
// The applied_config document comes from appliedConfigForWrite: it keeps the
// row's recorded native Cloud Run decision whatever a.AppliedConfig says,
// and the write is conditional on the row still holding it (lock takes the
// row lock for that read inside the caller's transaction). a.AppliedConfig
// is updated to the row's value, so the caller's copy matches what is
// written.
func buildAgentUpdate(ctx context.Context, ac *ent.AgentClient, uid uuid.UUID, a *store.Agent, expectedVersion, newVersion int64, now time.Time, lock bool) (*ent.AgentUpdate, error) {
	appliedRaw, native, keepNative, prior, err := appliedConfigForWrite(ctx, ac, uid, a.AppliedConfig, lock)
	if err != nil {
		return nil, err
	}
	if a.AppliedConfig != nil {
		a.AppliedConfig.NativeCloudRun = native
	}
	preds := []predicate.Agent{
		agent.IDEQ(uid),
		agent.StateVersionEQ(expectedVersion),
		agent.DeletedAtIsNil(),
		keepNative,
	}
	update := ac.Update().
		Where(preds...).
		SetSlug(a.Slug).
		SetName(a.Name).
		SetTemplate(a.Template).
		SetImage(a.Image).
		SetDetached(a.Detached).
		SetRuntime(a.Runtime).
		SetRuntimeBrokerID(a.RuntimeBrokerID).
		SetWebPtyEnabled(a.WebPTYEnabled).
		SetTaskSummary(a.TaskSummary).
		SetUpdated(now).
		SetStateVersion(newVersion).
		SetGeneration(a.Generation).
		SetReincarnationState(a.ReincarnationState)
	if a.ReincarnationUpdatedAt != nil {
		update.SetReincarnationUpdatedAt(*a.ReincarnationUpdatedAt)
	}

	if a.MessageMode != "" {
		update.SetMessageMode(agent.MessageMode(a.MessageMode))
	}

	if a.Labels != nil {
		update.SetLabels(a.Labels)
	} else {
		update.ClearLabels()
	}
	if a.Annotations != nil {
		update.SetAnnotations(a.Annotations)
	} else {
		update.ClearAnnotations()
	}
	// Preserves the recorded native Cloud Run decision (appliedConfigForWrite).
	if appliedRaw != "" {
		update.SetAppliedConfig(appliedRaw)
	} else {
		update.ClearAppliedConfig()
	}
	if err := setPendingConfig(update.Mutation(), a.PendingConfig); err != nil {
		return nil, err
	}
	// Always set, never clear to NULL — see CreateAgent's identical comment
	// and ReconcileHarnessConfigColumn's doc (ptone/scion#2146).
	// For execution containers (HarnessConfig == "shell"), never clear or
	// overwrite the shell marker (for example after loading a row whose
	// applied_config failed to parse, or from a disagreeing broker report).
	hc := harnessConfigOf(a.AppliedConfig)
	if a.HarnessConfig == config.ShellHarnessConfigName {
		hc = a.HarnessConfig
	}
	update.SetHarnessConfig(hc)
	// Execution containers hold human CLI credentials (ptone/scion#8812 §3.4 S8):
	// changing or clearing owner_id of an execution container is refused at the
	// store choke point regardless of which handler or internal flow called
	// UpdateAgent.
	if prior != nil && (prior.HarnessConfig == config.ShellHarnessConfigName || a.HarnessConfig == config.ShellHarnessConfigName || harnessConfigOf(a.AppliedConfig) == config.ShellHarnessConfigName) {
		priorOwnerID := ""
		if prior.OwnerID != nil {
			priorOwnerID = prior.OwnerID.String()
		}
		if a.OwnerID != priorOwnerID {
			return nil, store.ErrShellAgentOwnerImmutable
		}
	}
	if a.OwnerID == "" {
		update.ClearOwnerID()
	} else {
		ownerUID, err := parseUUID(a.OwnerID)
		if err != nil {
			return nil, err
		}
		update.SetOwnerID(ownerUID)
	}

	return update, nil
}

// laterLaunchPhases returns the pre-running launch phases strictly ahead of
// phase in the launch progression (created -> provisioning -> cloning ->
// starting). UpdateAgentStatus preserves a row in any of those phases rather
// than rewinding it to an earlier pre-running phase (ptone/scion#10606 D4).
func laterLaunchPhases(phase string) []string {
	switch state.Phase(phase) {
	case state.PhaseCreated:
		return []string{
			string(state.PhaseProvisioning),
			string(state.PhaseCloning),
			string(state.PhaseStarting),
		}
	case state.PhaseProvisioning:
		return []string{
			string(state.PhaseCloning),
			string(state.PhaseStarting),
		}
	case state.PhaseCloning:
		return []string{
			string(state.PhaseStarting),
		}
	default:
		return nil
	}
}

// agentVersionAndDeletedAt is the projection agentUpdateConflictError and
// RestoreAgent read to disambiguate missing rows, version conflicts, and
// soft-deleted rows.
type agentVersionAndDeletedAt struct {
	StateVersion int64      `sql:"state_version"`
	DeletedAt    *time.Time `sql:"deleted_at"`
}

// agentUpdateConflictError distinguishes a missing or soft-deleted agent from
// a stale write so callers can retry conflicts, for a CAS update that matched
// zero rows. When state_version differs (including after a concurrent soft
// delete that bumped state_version), it returns store.ErrVersionConflict so
// callers that branch on ErrVersionConflict to detect delete-won continue to
// do so; when state_version matches on a soft-deleted row, it returns
// store.ErrNotFound.
func agentUpdateConflictError(ctx context.Context, ac *ent.AgentClient, uid uuid.UUID, expectedVersion int64) error {
	var rows []agentVersionAndDeletedAt
	err := ac.Query().
		Where(agent.IDEQ(uid)).
		Select(agent.FieldStateVersion, agent.FieldDeletedAt).
		Scan(ctx, &rows)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return store.ErrNotFound
	}
	if rows[0].StateVersion != expectedVersion {
		return store.ErrVersionConflict
	}
	if rows[0].DeletedAt != nil {
		return store.ErrNotFound
	}
	return store.ErrVersionConflict
}

// RestoreAgent clears deleted_at on a soft-deleted agent, compare-and-set on
// expectedVersion, and bumps state_version. It is the only post-create writer
// that clears deleted_at. When a lifecycle observer is installed, the write is
// observed in its own transaction (or the caller's), matching UpdateAgent and
// UpdateAgentConfig.
func (s *AgentStore) RestoreAgent(ctx context.Context, id string, expectedVersion int64) (int64, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return 0, err
	}
	now := time.Now()
	newVersion := expectedVersion + 1
	write := func(ac *ent.AgentClient) (int, error) {
		n, err := ac.Update().
			Where(agent.IDEQ(uid), agent.StateVersionEQ(expectedVersion), agent.DeletedAtNotNil()).
			ClearDeletedAt().
			SetStateVersion(newVersion).
			SetUpdated(now).
			Save(ctx)
		return n, mapError(err)
	}
	var affected int
	if obs := s.lifecycle.load(); obs != nil {
		affected, err = s.observedAgentWrite(ctx, obs, uid, store.AgentWriteUpdate, store.AgentWriteHints{},
			func(c *ent.Client) (int, error) { return write(c.Agent) })
	} else {
		affected, err = write(s.client.Agent)
	}
	if err != nil {
		return 0, err
	}
	if affected == 0 {
		var rows []agentVersionAndDeletedAt
		if err := s.client.Agent.Query().
			Where(agent.IDEQ(uid)).
			Select(agent.FieldStateVersion, agent.FieldDeletedAt).
			Scan(ctx, &rows); err != nil {
			return 0, err
		}
		if len(rows) == 0 {
			return 0, store.ErrNotFound
		}
		if rows[0].StateVersion != expectedVersion {
			return 0, store.ErrVersionConflict
		}
		return 0, store.ErrNotFound
	}
	return newVersion, nil
}

// DeleteAgent permanently removes an agent by ID (hard delete), also removing
// its own quota_agent_origins row (where child_agent_id == id) in the same
// transaction while leaving any child agents' origin rows (where
// parent_agent_id == id) intact.
func (s *AgentStore) DeleteAgent(ctx context.Context, id string) (err error) {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	obs := s.lifecycle.load()
	ambient := s.entTx
	var client *ent.Client
	var tx *ent.Tx
	if s.inTx {
		client = s.client
		tx = s.entTx
	} else {
		tx, err = s.client.Tx(ctx)
		if errors.Is(err, ent.ErrTxStarted) {
			client = s.client
			tx = s.entTx
		} else if err != nil {
			return markTransient(fmt.Errorf("begin transaction: %w", err))
		} else {
			defer func() { _ = tx.Rollback() }()
			defer markOwnTxErr(&err, tx, ambient)
			client = tx.Client()
		}
	}
	before, err := lifecycleBeforeRow(ctx, client, obs, uid)
	if err != nil {
		return err
	}
	err = client.Agent.DeleteOneID(uid).Exec(ctx)
	if err != nil {
		return mapError(err)
	}
	if _, err := client.QuotaAgentOrigin.Delete().
		Where(quotaagentorigin.IDEQ(uid)).
		Exec(ctx); err != nil {
		return mapError(err)
	}
	if before != nil {
		if err := observeAgentWrite(ctx, obs, client, tx, store.AgentWrite{
			Op: store.AgentWriteHardDelete, Before: before, Now: time.Now(),
		}); err != nil {
			return err
		}
	}
	return commitLifecycleWriteTx(tx, ambient)
}

// lockAgentRowsBatch bounds the IDs locked by one statement. Batches are
// taken in ascending ID order, so batching keeps the global lock order.
const lockAgentRowsBatch = 1000

// LockAgentRows locks the existing rows among ids, in ascending ID order,
// with SELECT id FROM agents WHERE id IN (...) ORDER BY id FOR UPDATE on
// PostgreSQL. PostgreSQL locks rows in the order the sorted scan returns
// them, so every caller acquires shared rows in the same order. On SQLite the
// same SELECT runs without the locking clause.
func (s *AgentStore) LockAgentRows(ctx context.Context, ids []string) error {
	if !s.inTx {
		return fmt.Errorf("%w: LockAgentRows must be called inside WithTx", store.ErrInvalidInput)
	}
	uids, err := sortedUniqueUUIDs(ids)
	if err != nil {
		return err
	}
	if len(uids) == 0 {
		return nil
	}
	pg := s.client.Driver().Dialect() == dialect.Postgres
	for start := 0; start < len(uids); start += lockAgentRowsBatch {
		end := min(start+lockAgentRowsBatch, len(uids))
		q := s.client.Agent.Query().
			Where(agent.IDIn(uids[start:end]...)).
			Order(ent.Asc(agent.FieldID))
		if pg {
			q = q.ForUpdate()
		}
		if _, err := q.IDs(ctx); err != nil {
			return fmt.Errorf("lock agent rows: %w", mapError(err))
		}
	}
	return nil
}

// sortedUniqueUUIDs parses ids (ErrInvalidInput for a malformed one) and
// returns them de-duplicated in ascending byte order, which is PostgreSQL's
// uuid ordering.
func sortedUniqueUUIDs(ids []string) ([]uuid.UUID, error) {
	seen := make(map[uuid.UUID]struct{}, len(ids))
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		uid, err := parseUUID(id)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		out = append(out, uid)
	}
	sort.Slice(out, func(i, j int) bool { return bytes.Compare(out[i][:], out[j][:]) < 0 })
	return out, nil
}

// ListAgents returns agents matching the filter criteria. See the
// store.AgentStore interface doc for the legacy/sorted-mode split:
// opts.SortBy empty is the
// legacy path, unchanged; opts.SortBy set to "created" or "updated" is the
// real-SQL sorted-mode path the global endpoint's sorted mode uses directly.
func (s *AgentStore) ListAgents(ctx context.Context, filter store.AgentFilter, opts store.ListOptions) (*store.ListResult[store.Agent], error) {
	preds, err := s.agentFilterPredicates(ctx, filter)
	if err != nil {
		return nil, err
	}

	query := s.client.Agent.Query()
	if len(preds) > 0 {
		query.Where(preds...)
	}

	totalCount := 0
	if !opts.SkipTotalCount {
		var err error
		totalCount, err = query.Clone().Count(ctx)
		if err != nil {
			return nil, err
		}
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = defaultAgentListLimit
	}
	if limit > maxAgentListLimit {
		limit = maxAgentListLimit
	}

	if opts.SortBy == "" {
		// Legacy path: a request without sort is byte-identical to before
		// sorted mode existed, untouched by it.
		if opts.Cursor != "" {
			cursorCreated, cursorID, err := decodeListCursor(opts.Cursor, opts.CursorBinding)
			if err != nil {
				return nil, fmt.Errorf("invalid cursor: %w", err)
			}
			query.Where(agentBeforeCursor(cursorCreated, cursorID))
		}

		// Fetch one extra row to detect whether a further page exists.
		rows, err := query.
			Order(agent.ByCreated(entsql.OrderDesc()), agent.ByID(entsql.OrderDesc())).
			Limit(limit + 1).
			All(ctx)
		if err != nil {
			return nil, err
		}

		items := make([]store.Agent, 0, len(rows))
		for _, a := range rows {
			items = append(items, *entAgentToStore(a))
		}
		if err := s.populateListIdleSuspendClaimActive(ctx, items); err != nil {
			return nil, err
		}

		result := &store.ListResult[store.Agent]{TotalCount: totalCount}
		if len(items) > limit {
			result.Items = items[:limit]
			last := result.Items[len(result.Items)-1]
			result.NextCursor = encodeListCursor(last.Created, last.ID, opts.CursorBinding)
		} else {
			result.Items = items
		}
		return result, nil
	}

	// Sorted mode. Fail closed on an unrecognized
	// sort or dir, matching ListAgentMembers' own contract, rather than
	// letting agentSortOrder/agentAfterCursor silently fall back to a
	// default. The hub validates these before calling in; this is the store
	// API's own contract, independent of any one caller.
	if opts.SortBy != agentsort.Created && opts.SortBy != agentsort.Updated {
		return nil, fmt.Errorf("ListAgents: invalid sort %q: %w", opts.SortBy, store.ErrInvalidInput)
	}
	if opts.SortDir != agentsort.Asc && opts.SortDir != agentsort.Desc {
		return nil, fmt.Errorf("ListAgents: invalid dir %q: %w", opts.SortDir, store.ErrInvalidInput)
	}
	// A legacy opaque cursor has no meaning in sorted mode. Reject it rather
	// than ignore it, so a caller that passes one (alone or alongside
	// SortCursor) gets an error instead of a silently different page.
	if opts.Cursor != "" {
		return nil, fmt.Errorf("ListAgents: legacy cursor is not valid in sorted mode: %w", store.ErrInvalidCursor)
	}
	if opts.SortCursor != nil {
		query.Where(agentAfterCursor(opts.SortBy, opts.SortDir, *opts.SortCursor))
	}

	// Fetch one extra row to detect whether a further page exists, exactly
	// like the legacy path above: the store's existing limit+1
	// probe says whether more rows exist.
	rows, err := query.
		Order(agentSortOrder(opts.SortBy, opts.SortDir)).
		Limit(limit + 1).
		All(ctx)
	if err != nil {
		return nil, err
	}

	items := make([]store.Agent, 0, len(rows))
	for _, a := range rows {
		items = append(items, *entAgentToStore(a))
	}
	if err := s.populateListIdleSuspendClaimActive(ctx, items); err != nil {
		return nil, err
	}

	result := &store.ListResult[store.Agent]{TotalCount: totalCount}
	if len(items) > limit {
		result.Items = items[:limit]
		last := result.Items[len(result.Items)-1]
		lastRow := agentsort.KeyFor(opts.SortBy, last.ID, last.Created, last.Updated, last.LastActivityEvent)
		result.NextCursor = store.EncodeAgentCursor(opts.SortBy, opts.SortDir, lastRow.K, lastRow.Created, last.ID, opts.CursorBinding)
	} else {
		result.Items = items
	}
	return result, nil
}

// CountAgentsByPhaseIDs returns the id and phase of every agent matching
// filter, via a narrow SELECT id, phase with no decision made: it backs
// the global endpoint's sorted-mode "stats"
// population. Unlike ListAgentMembers it has no candidate ceiling: the
// global endpoint's stats population is the same SQL scope predicate that
// already authorizes the request, with no per-row read filter.
func (s *AgentStore) CountAgentsByPhaseIDs(ctx context.Context, filter store.AgentFilter) ([]store.IDPhase, error) {
	preds, err := s.agentFilterPredicates(ctx, filter)
	if err != nil {
		return nil, err
	}
	query := s.client.Agent.Query()
	if len(preds) > 0 {
		query.Where(preds...)
	}
	rows, err := query.Select(agent.FieldID, agent.FieldPhase).All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]store.IDPhase, len(rows))
	for i, a := range rows {
		out[i] = store.IDPhase{ID: a.ID.String(), Phase: a.Phase}
	}
	return out, nil
}

// CountAgents returns the number of agents matching filter, using the exact
// predicate ListAgents applies for its own total count (agentFilterPredicates),
// with no row loaded. It backs the sorted-mode candidate ceiling pre-check:
// a cheap COUNT before any member row is read, so a candidate pool above the
// ceiling costs no more than one query.
func (s *AgentStore) CountAgents(ctx context.Context, filter store.AgentFilter) (int, error) {
	preds, err := s.agentFilterPredicates(ctx, filter)
	if err != nil {
		return 0, err
	}
	query := s.client.Agent.Query()
	if len(preds) > 0 {
		query.Where(preds...)
	}
	return query.Count(ctx)
}

// agentMemberSelectFields is the exact SQL column list ListAgentMembers
// selects: precisely the fields agentResource (pkg/hub/authz_capabilities.go)
// reads (ID, OwnerID, ProjectID, Labels, Ancestry), plus Phase, Created,
// Updated and LastActivityEvent for positioning (pkg/store/agentsort) and
// stats. This list, not a separately maintained one, is the projection's
// definition: widening agentResource's inputs without adding the new field
// here is exactly what the non-waivable equality gate is meant to catch.
// That gate -- a reflection-filled store.Agent written and read back through
// the real ListAgentMembers and GetAgentsByIDs, compared via
// reflect.DeepEqual(memberResource(m), agentResource(full)) -- lives in
// pkg/hub (TestListProjectAgentsSorted_MemberProjectionEquality,
// agent_sorted_project_list_reflection_test.go), not in this package:
// agentResource and memberResource are only visible from package hub.
// TestListAgentMembers_ProjectionEqualsFullRow in this package is a
// narrower, store-only check that the narrow SELECT's columns agree with a
// full-row read; it is not itself reflection-filled and cannot substitute
// for the hub-level gate.
var agentMemberSelectFields = []string{
	agent.FieldID,
	agent.FieldOwnerID,
	agent.FieldProjectID,
	agent.FieldLabels,
	agent.FieldAncestry,
	agent.FieldPhase,
	agent.FieldCreated,
	agent.FieldUpdated,
	agent.FieldLastActivityEvent,
}

// entAgentToMember converts a partial *ent.Agent — one hydrated only from
// agentMemberSelectFields — into a store.AgentMember. Unlike entAgentToStore,
// it never reads a field outside that list, so a row fetched via the narrow
// SELECT below can never appear to carry a value (e.g. an AppliedConfig)
// that was simply never selected.
func entAgentToMember(a *ent.Agent) store.AgentMember {
	m := store.AgentMember{
		ID:        a.ID.String(),
		ProjectID: a.ProjectID.String(),
		Labels:    a.Labels,
		Ancestry:  a.Ancestry,
		Phase:     a.Phase,
		Created:   a.Created,
		Updated:   a.Updated,
	}
	if a.OwnerID != nil {
		m.OwnerID = a.OwnerID.String()
	}
	if a.LastActivityEvent != nil {
		m.LastActivityEvent = *a.LastActivityEvent
	}
	return m
}

// ListAgentMembers returns up to max agents matching filter, projected down
// to the narrow AgentMember shape and ordered per the sorted-mode total
// order for (sort, dir).
//
// The SQL SELECT list is exactly agentMemberSelectFields — no wide column
// (AppliedConfig in particular) is ever read off the wire for a candidate
// row — which is what keeps a 2,000-row candidate scan cheap enough for the
// server's request WriteTimeout, not just what the member/full equality
// gate requires.
//
// The candidate set is bounded by the caller's ceiling check to at most a
// couple thousand rows, so this fetches every matching row up to max (with
// no ORDER BY at the SQL level — order does not matter for a candidate pool
// this small, and comparing every row afterward with agentsort.SortRows
// keeps exactly one implementation of the tie-break rules instead of asking
// each dialect to reproduce it) and sorts them in Go.
func (s *AgentStore) ListAgentMembers(ctx context.Context, filter store.AgentFilter, sortKey, dir string, max int) ([]store.AgentMember, error) {
	// Fail closed on an unrecognized sort or dir (unknown values return
	// ErrInvalidInput), rather than letting
	// agentsort.KeyFor/Less silently fall back to a default ordering. The
	// hub handler already validates these before calling in; this is the
	// store API's own contract, independent of any one caller.
	if sortKey != agentsort.Created && sortKey != agentsort.Updated {
		return nil, fmt.Errorf("ListAgentMembers: invalid sort %q: %w", sortKey, store.ErrInvalidInput)
	}
	if dir != agentsort.Asc && dir != agentsort.Desc {
		return nil, fmt.Errorf("ListAgentMembers: invalid dir %q: %w", dir, store.ErrInvalidInput)
	}

	preds, err := s.agentFilterPredicates(ctx, filter)
	if err != nil {
		return nil, err
	}
	query := s.client.Agent.Query()
	if len(preds) > 0 {
		query.Where(preds...)
	}
	if max <= 0 {
		max = defaultAgentListLimit
	}
	rows, err := query.Select(agentMemberSelectFields...).Limit(max).All(ctx)
	if err != nil {
		return nil, err
	}

	members := make([]store.AgentMember, 0, len(rows))
	rowsForSort := make([]agentsort.Row, 0, len(rows))
	for _, a := range rows {
		m := entAgentToMember(a)
		members = append(members, m)
		rowsForSort = append(rowsForSort, agentsort.KeyFor(sortKey, m.ID, m.Created, m.Updated, m.LastActivityEvent))
	}

	// Sort members using the same permutation computed over rowsForSort, by
	// sorting a slice of indices rather than re-deriving keys mid-sort.
	idx := make([]int, len(members))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(i, j int) bool {
		return agentsort.Less(dir, rowsForSort[idx[i]], rowsForSort[idx[j]])
	})
	ordered := make([]store.AgentMember, len(members))
	for i, j := range idx {
		ordered[i] = members[j]
	}
	return ordered, nil
}

// ListAgentsWithStaleNonTerminalReincarnationState is the agent-state
// backstop for the replica-safe reincarnation sweep (design §3.4 Amendment
// A6.6): an agent left claimed with no matching non-terminal
// AgentReincarnation record (for ListStaleNonTerminalAgentReincarnations to
// find — e.g. the claim landed but CreateAgentReincarnation never did, or the
// record was deleted) still gets reset once it looks stale.
//
// Staleness is judged on reincarnation_updated_at, NOT `updated`: every
// broker heartbeat's UpdateAgentStatus bumps `updated` for any agent whose
// container the broker still reports (including a stopped one — heartbeat
// lists via `docker ps -a`), which would otherwise keep an orphaned claim
// looking fresh forever. reincarnation_updated_at is bumped only by
// reincarnation-owned writes (the claim, each worker step, every terminal
// write), so it is a clock only this feature moves. A nil
// reincarnation_updated_at (a row from before this column existed, or one
// set non-terminal by anything else) is treated as immediately eligible —
// there is no better signal, and leaving it un-resettable would be worse.
//
// The "no non-terminal record" half of the backstop's contract is checked
// here explicitly, per agent, rather than relied upon as an ordering
// property of the caller's two loops: an agent that still has one is left
// for the record-side sweep (ListStaleNonTerminalAgentReincarnations,
// followed by sweepFailStaleRecord's agent-state-aware restore decision) to
// own instead.
func (s *AgentStore) ListAgentsWithStaleNonTerminalReincarnationState(ctx context.Context, olderThan time.Time) ([]*store.Agent, error) {
	nonTerminal := []string{
		store.ReincarnationStateStopping,
		store.ReincarnationStateProvisioning,
		store.ReincarnationStateStarting,
		store.ReincarnationStatePending,
	}
	rows, err := s.client.Agent.Query().
		Where(
			agent.DeletedAtIsNil(),
			agent.ReincarnationStateIn(nonTerminal...),
			agent.Or(
				agent.ReincarnationUpdatedAtIsNil(),
				agent.ReincarnationUpdatedAtLT(olderThan),
			),
		).
		All(ctx)
	if err != nil {
		return nil, err
	}

	recNonTerminal := make([]agentreincarnation.State, 0, len(store.AgentReincarnationNonTerminalStates))
	for _, st := range store.AgentReincarnationNonTerminalStates {
		recNonTerminal = append(recNonTerminal, agentreincarnation.State(st))
	}

	out := make([]*store.Agent, 0, len(rows))
	for _, a := range rows {
		hasBlockingRecord, err := s.client.AgentReincarnation.Query().
			Where(
				agentreincarnation.AgentIDEQ(a.ID.String()),
				agentreincarnation.Or(
					agentreincarnation.StateIn(recNonTerminal...),
					agentreincarnation.And(
						agentreincarnation.StateEQ(agentreincarnation.StateCompleted),
						agentreincarnation.ToGenerationGT(a.Generation),
						agentreincarnation.Or(
							agentreincarnation.CompletedAtGTE(olderThan),
							agentreincarnation.And(
								agentreincarnation.CompletedAtIsNil(),
								agentreincarnation.UpdatedAtGTE(olderThan),
							),
						),
					),
				),
			).
			Exist(ctx)
		if err != nil {
			return nil, err
		}
		if hasBlockingRecord {
			continue
		}
		out = append(out, entAgentToStore(a))
	}
	return out, nil
}

// agentBeforeCursor returns a predicate for keyset pagination after the given cursor.
func agentBeforeCursor(cursorCreated time.Time, cursorID uuid.UUID) predicate.Agent {
	return keysetBeforeCursor(agent.FieldCreated, agent.FieldID, cursorCreated, cursorID)
}

// populateListIdleSuspendClaimActive populates IdleSuspendClaimActive against
// a single store-clock read when at least one listed row carries a non-nil
// IdleSuspendClaimUntil. Common-case listings without idle claims incur zero
// extra queries.
func (s *AgentStore) populateListIdleSuspendClaimActive(ctx context.Context, items []store.Agent) error {
	needClock := false
	for i := range items {
		if items[i].IdleSuspendClaimUntil != nil {
			needClock = true
			break
		}
	}
	if !needClock {
		return nil
	}
	now, err := s.driverStoreNow(ctx)
	if err != nil {
		return err
	}
	now = claimTime(now)
	extended := s.idleSuspendExtended()
	for i := range items {
		if items[i].IdleSuspendClaimUntil != nil {
			items[i].SetIdleSuspendFlags(now, extended)
		}
	}
	return nil
}

// agentFilterPredicates translates a store.AgentFilter into Ent predicates,
// preserving the exact OR/AND composition of the legacy SQLite query.
func (s *AgentStore) agentFilterPredicates(ctx context.Context, filter store.AgentFilter) ([]predicate.Agent, error) {
	var preds []predicate.Agent

	switch {
	case len(filter.MemberOrOwnerProjectIDs) > 0:
		// (project_id IN (...) OR owner_id = OwnerID)
		projectUIDs := parseUUIDList(filter.MemberOrOwnerProjectIDs)
		var orParts []predicate.Agent
		if len(projectUIDs) > 0 {
			orParts = append(orParts, agent.ProjectIDIn(projectUIDs...))
		}
		if filter.OwnerID != "" {
			ownerUID, err := parseUUID(filter.OwnerID)
			if err != nil {
				return nil, err
			}
			orParts = append(orParts, agent.OwnerIDEQ(ownerUID))
		}
		if len(orParts) > 0 {
			preds = append(preds, agent.Or(orParts...))
		}
	case len(filter.MemberProjectIDs) > 0:
		projectUIDs := parseUUIDList(filter.MemberProjectIDs)
		preds = append(preds, agent.ProjectIDIn(projectUIDs...))
	case filter.OwnerID != "":
		ownerUID, err := parseUUID(filter.OwnerID)
		if err != nil {
			return nil, err
		}
		preds = append(preds, agent.OwnerIDEQ(ownerUID))
	}

	if filter.ExcludeOwnerID != "" {
		excludeUID, err := parseUUID(filter.ExcludeOwnerID)
		if err != nil {
			return nil, err
		}
		preds = append(preds, agent.OwnerIDNEQ(excludeUID))
	}
	if filter.ProjectID != "" {
		projectUID, err := parseUUID(filter.ProjectID)
		if err != nil {
			return nil, err
		}
		preds = append(preds, agent.ProjectIDEQ(projectUID))
	}
	if filter.RuntimeBrokerID != "" {
		preds = append(preds, agent.RuntimeBrokerIDEQ(filter.RuntimeBrokerID))
	}
	switch {
	case filter.Phase != "" && filter.OrRunIntent != "":
		if filter.OrActiveIdleClaim {
			now, err := s.driverStoreNow(ctx)
			if err != nil {
				return nil, err
			}
			// An idle suspend still in progress after its lease expired
			// (store.Agent.SetIdleSuspendFlags) counts too: a user stop-all
			// must clear it, or recovery would convert the row it just
			// stopped.
			inProgress := []predicate.Agent{agent.IdleSuspendClaimUntilGT(claimTime(now))}
			if s.idleSuspendExtended() {
				inProgress = append(inProgress, agent.And(
					agent.RunIntentEQ(string(store.RunIntentStopped)),
					agent.PhaseIn(string(state.PhaseRunning), string(state.PhaseStopping), string(state.PhaseStopped), string(state.PhaseError)),
				))
			}
			preds = append(preds, agent.Or(
				agent.PhaseEQ(filter.Phase),
				agent.RunIntentEQ(filter.OrRunIntent),
				agent.And(
					agent.IdleSuspendClaimUntilNotNil(),
					agent.Or(inProgress...),
				),
			))
		} else {
			preds = append(preds, agent.Or(
				agent.PhaseEQ(filter.Phase),
				agent.RunIntentEQ(filter.OrRunIntent),
			))
		}
	case filter.Phase != "":
		preds = append(preds, agent.PhaseEQ(filter.Phase))
	case filter.OrRunIntent != "":
		preds = append(preds, agent.RunIntentEQ(filter.OrRunIntent))
	}
	if filter.Activity != "" {
		preds = append(preds, agent.ActivityEQ(filter.Activity))
	}
	if filter.AncestorID != "" {
		preds = append(preds, ancestryContains(filter.AncestorID))
	}
	if filter.CreatedBy != "" {
		createdByUID, err := parseUUID(filter.CreatedBy)
		if err != nil {
			return nil, err
		}
		preds = append(preds, agent.CreatedByEQ(createdByUID))
	}
	for k, v := range filter.Labels {
		preds = append(preds, labelContains(k, v))
	}
	for _, k := range filter.LabelKeys {
		preds = append(preds, labelHasKey(k))
	}

	// RequestedOwnerID is always ANDed, independent of the OwnerID/
	// MemberOrOwnerProjectIDs OR-based Mine/Shared classification above
	// (ptone/scion#2146 — see the field doc in pkg/store/store.go).
	if filter.RequestedOwnerID != "" {
		requestedOwnerUID, err := parseUUID(filter.RequestedOwnerID)
		if err != nil {
			return nil, err
		}
		preds = append(preds, agent.OwnerIDEQ(requestedOwnerUID))
	}

	if filter.HarnessConfig != "" {
		preds = append(preds, agent.HarnessConfigEQ(filter.HarnessConfig))
	}
	if filter.GCPServiceAccountID != "" {
		preds = append(preds, appliedGCPServiceAccountIDEQ(filter.GCPServiceAccountID))
	}

	// IDs: narrowing-only restriction to a specific agent ID set (e.g. a CLI
	// --ancestors relationship query). Fail-closed like AuthorizedProjectIDs:
	// nil means no restriction, empty non-nil means no agents match.
	if filter.IDs != nil {
		if len(filter.IDs) == 0 {
			preds = append(preds, agent.IDEQ(uuid.Nil))
		} else {
			idUUIDs := parseUUIDList(filter.IDs)
			if len(idUUIDs) > 0 {
				preds = append(preds, agent.IDIn(idUUIDs...))
			} else {
				preds = append(preds, agent.IDEQ(uuid.Nil))
			}
		}
	}

	// LineageRootID: the root agent plus all its descendants, as one OR
	// sub-predicate that is itself ANDed with everything else in preds
	// (ptone/scion#2146 — see the field doc in pkg/store/store.go).
	if filter.LineageRootID != "" {
		rootUID, err := parseUUID(filter.LineageRootID)
		if err != nil {
			return nil, err
		}
		preds = append(preds, agent.Or(agent.IDEQ(rootUID), ancestryContains(filter.LineageRootID)))
	}

	// AuthorizedProjectIDs: scope-aware authorization filter applied at the SQL
	// level so pagination and totals reflect only the authorized set.
	// Fail-closed: if all IDs fail UUID parsing, match nothing rather than
	// omitting the predicate (which would return all agents).
	if filter.AuthorizedProjectIDs != nil {
		if len(filter.AuthorizedProjectIDs) == 0 {
			// Empty authorized set: no agents visible.
			preds = append(preds, agent.ProjectIDEQ(uuid.Nil))
		} else {
			projectUIDs := parseUUIDList(filter.AuthorizedProjectIDs)
			if len(projectUIDs) > 0 {
				preds = append(preds, agent.ProjectIDIn(projectUIDs...))
			} else {
				// All IDs failed UUID parsing: fail closed — no agents visible.
				preds = append(preds, agent.ProjectIDEQ(uuid.Nil))
			}
		}
	}

	// RS2: ExcludedProjectIDs — exclude agents from specific projects when
	// project-scoped constraints block the list permission. Fail-closed:
	// malformed exclusion IDs are an authorization predicate error (they
	// represent constraint scope data that cannot be applied, which would
	// silently widen access if skipped).
	if len(filter.ExcludedProjectIDs) > 0 {
		excludeIDs, err := parseUUIDsStrict(filter.ExcludedProjectIDs)
		if err != nil {
			return nil, fmt.Errorf("invalid authorization predicate: ExcludedProjectIDs: %w", err)
		}
		preds = append(preds, agent.ProjectIDNotIn(excludeIDs...))
	}

	// Structured filter query terms (ANDed with all other predicates,
	// including AuthorizedProjectIDs and ExcludedProjectIDs).
	if filter.Query != nil {
		qPreds, err := agentQueryTermsPredicates(filter.Query)
		if err != nil {
			return nil, err
		}
		preds = append(preds, qPreds...)
	}

	// Exclude soft-deleted agents unless explicitly requested.
	if !filter.IncludeDeleted {
		preds = append(preds, agent.DeletedAtIsNil())
	}

	return preds, nil
}

// agentQueryTermsPredicates translates validated store.QueryTerms into Ent
// predicates through an explicit field allowlist. Unknown fields return an
// error rather than becoming a no-op.
func agentQueryTermsPredicates(qt *store.QueryTerms) ([]predicate.Agent, error) {
	if qt == nil {
		return nil, nil
	}
	var preds []predicate.Agent

	for _, term := range qt.Terms {
		if len(term.Values) == 0 {
			continue
		}
		switch term.Field {
		case "phase":
			if term.Negate {
				preds = append(preds, agent.Or(agent.PhaseIsNil(), agent.PhaseNotIn(term.Values...)))
			} else {
				preds = append(preds, agent.PhaseIn(term.Values...))
			}
		case "activity":
			if term.Negate {
				preds = append(preds, agent.Or(agent.ActivityIsNil(), agent.ActivityNotIn(term.Values...)))
			} else {
				preds = append(preds, agent.ActivityIn(term.Values...))
			}
		case "project":
			uids, err := parseUUIDsStrict(term.Values)
			if err != nil {
				return nil, fmt.Errorf("agentQueryTermsPredicates: invalid project UUID: %w", store.ErrInvalidInput)
			}
			if term.Negate {
				preds = append(preds, agent.ProjectIDNotIn(uids...))
			} else {
				preds = append(preds, agent.ProjectIDIn(uids...))
			}
		case "harness":
			orParts := make([]predicate.Agent, 0, len(term.Values))
			for _, v := range term.Values {
				orParts = append(orParts, agent.HarnessConfigEqualFold(v))
			}
			var matchPred predicate.Agent
			if len(orParts) == 1 {
				matchPred = orParts[0]
			} else {
				matchPred = agent.Or(orParts...)
			}
			if term.Negate {
				preds = append(preds, agent.Or(agent.HarnessConfigIsNil(), agent.Not(matchPred)))
			} else {
				preds = append(preds, matchPred)
			}
		case "broker":
			if term.Negate {
				preds = append(preds, agent.Or(agent.RuntimeBrokerIDIsNil(), agent.RuntimeBrokerIDNotIn(term.Values...)))
			} else {
				preds = append(preds, agent.RuntimeBrokerIDIn(term.Values...))
			}
		case "template":
			orParts := make([]predicate.Agent, 0, len(term.Values))
			for _, v := range term.Values {
				orParts = append(orParts, agent.TemplateEqualFold(v))
			}
			var matchPred predicate.Agent
			if len(orParts) == 1 {
				matchPred = orParts[0]
			} else {
				matchPred = agent.Or(orParts...)
			}
			if term.Negate {
				preds = append(preds, agent.Or(agent.TemplateIsNil(), agent.Not(matchPred)))
			} else {
				preds = append(preds, matchPred)
			}
		case "owner":
			uids, err := parseUUIDsStrict(term.Values)
			if err != nil {
				return nil, fmt.Errorf("agentQueryTermsPredicates: invalid owner UUID: %w", store.ErrInvalidInput)
			}
			if term.Negate {
				preds = append(preds, agent.Or(agent.OwnerIDIsNil(), agent.OwnerIDNotIn(uids...)))
			} else {
				preds = append(preds, agent.OwnerIDIn(uids...))
			}
		case "suspendpolicy":
			policies := make([]agent.SuspendPolicy, 0, len(term.Values))
			for _, v := range term.Values {
				policies = append(policies, agent.SuspendPolicy(v))
			}
			if term.Negate {
				preds = append(preds, agent.SuspendPolicyNotIn(policies...))
			} else {
				preds = append(preds, agent.SuspendPolicyIn(policies...))
			}
		case "label":
			if term.Negate {
				// NOT (v1 OR v2 ...) == (NOT v1) AND (NOT v2) ...
				for _, v := range term.Values {
					p, err := agentLabelPredicate(v, term.Op, true)
					if err != nil {
						return nil, err
					}
					preds = append(preds, p)
				}
			} else {
				orParts := make([]predicate.Agent, 0, len(term.Values))
				for _, v := range term.Values {
					p, err := agentLabelPredicate(v, term.Op, false)
					if err != nil {
						return nil, err
					}
					orParts = append(orParts, p)
				}
				if len(orParts) == 1 {
					preds = append(preds, orParts[0])
				} else {
					preds = append(preds, agent.Or(orParts...))
				}
			}
		default:
			return nil, fmt.Errorf("agentQueryTermsPredicates: unsupported filter field %q: %w", term.Field, store.ErrInvalidInput)
		}
	}

	if qt.Text != "" {
		preds = append(preds, agent.Or(
			agent.NameContainsFold(qt.Text),
			agent.SlugContainsFold(qt.Text),
		))
	}

	for _, ex := range qt.ExcludeText {
		if ex == "" {
			continue
		}
		preds = append(preds, agent.Not(agent.Or(
			agent.NameContainsFold(ex),
			agent.SlugContainsFold(ex),
		)))
	}

	return preds, nil
}

func agentLabelPredicate(val string, op store.QueryOp, negate bool) (predicate.Agent, error) {
	switch op {
	case store.QueryOpHasKey:
		if negate {
			return labelNotHasKey(val), nil
		}
		return labelHasKey(val), nil
	case store.QueryOpLabelEq:
		k, v, ok := strings.Cut(val, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("agentLabelPredicate: invalid label_eq value %q: %w", val, store.ErrInvalidInput)
		}
		if negate {
			return labelNotContains(k, v), nil
		}
		return labelContains(k, v), nil
	case store.QueryOpEq, "":
		if k, v, ok := strings.Cut(val, "="); ok {
			if k == "" {
				return nil, fmt.Errorf("agentLabelPredicate: empty label key in %q: %w", val, store.ErrInvalidInput)
			}
			if negate {
				return labelNotContains(k, v), nil
			}
			return labelContains(k, v), nil
		}
		if negate {
			return labelNotHasKey(val), nil
		}
		return labelHasKey(val), nil
	default:
		return nil, fmt.Errorf("agentLabelPredicate: unsupported op %q: %w", op, store.ErrInvalidInput)
	}
}

// UpdateAgentStatus applies a partial, status-only update. It is the hottest
// agent write path, so it runs as a locked read-modify-write: the row is loaded
// with SELECT ... FOR UPDATE, the legacy sticky/transition rules are applied in
// Go, and the result is written back inside the same transaction. Unlike
// UpdateAgent it does not touch state_version (status churn is not a
// conflict-worthy mutation).
func (s *AgentStore) UpdateAgentStatus(ctx context.Context, id string, su store.AgentStatusUpdate) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}

	useLock := s.usesRowLocks()
	obs := s.lifecycle.load()

	var (
		txClient *ent.Client
		tx       *ent.Tx
		ownTx    bool
	)
	if s.inTx {
		txClient = s.client
		tx = s.entTx
	} else {
		var txErr error
		tx, txErr = s.client.Tx(ctx)
		if errors.Is(txErr, ent.ErrTxStarted) {
			txClient = s.client
			tx = s.entTx
		} else if txErr != nil {
			return txErr
		} else {
			txClient = tx.Client()
			ownTx = true
			defer func() { _ = tx.Rollback() }()
		}
	}
	commitTx := func() error {
		if !ownTx {
			return nil
		}
		return tx.Commit()
	}

	q := txClient.Agent.Query().Where(agent.IDEQ(uid))
	if useLock {
		q = q.ForUpdate()
	}
	current, err := q.Only(ctx)
	if err != nil {
		return mapError(err)
	}
	// observe runs the lifecycle observer for this write (every branch
	// that writes, the timestamps-only one included: design 5.2, r5 N3).
	hints := statusWriteHints(su)
	observe := func(now time.Time) error {
		if obs == nil {
			return nil
		}
		after, err := lifecycleAfterRow(ctx, txClient, uid)
		if err != nil {
			return err
		}
		return observeAgentWrite(ctx, obs, txClient, tx, store.AgentWrite{
			Op: store.AgentWriteStatus, Before: entAgentToStore(current), After: after, Now: now, Hints: hints,
		})
	}

	if su.IfPhase != "" && current.Phase != su.IfPhase {
		return store.ErrPhaseMismatch
	}
	if su.IfRunID != "" && current.RunID != su.IfRunID {
		return store.ErrRunChanged
	}
	if su.IfAutoWakeReason && (current.SuspendReason == nil || !state.SuspendReason(*current.SuspendReason).AutoWakes()) {
		return store.ErrPhaseMismatch
	}
	clearSuspendReasonForHold := false
	if su.IfNoStartClaim || su.IfNoActiveIdleClaim || su.IfIdleSuspendCommit != nil || su.IfIdleSuspendRecover != nil {
		if su.IfNoStartClaim && heldClaimError(current) != nil {
			return store.ErrClaimPredicate
		}
		if current.IdleSuspendClaimUntil != nil || su.IfIdleSuspendCommit != nil || su.IfIdleSuspendRecover != nil {
			storeClock, err := entTxStoreNow(ctx, tx, s.dialect() == dialect.Postgres)
			if err != nil {
				return err
			}
			idleActive := current.IdleSuspendClaimUntil != nil && storeClock.Before(*current.IdleSuspendClaimUntil)
			if (su.IfNoActiveIdleClaim || su.IfNoStartClaim) && idleActive {
				return store.ErrClaimPredicate
			}
			if su.IfIdleSuspendCommit != nil || su.IfIdleSuspendRecover != nil {
				if su.IfIdleSuspendCommit != nil && !checkIdleSuspendCommit(current, *su.IfIdleSuspendCommit, storeClock) {
					return store.ErrIdleSuspendPrecondition
				}
				if su.IfIdleSuspendRecover != nil && !checkIdleSuspendRecover(current, *su.IfIdleSuspendRecover, storeClock) {
					return store.ErrIdleSuspendPrecondition
				}
				// If a membership-loss hold took effect while the idle claim's
				// container stop was in flight, finish moving the row out of
				// running/stopping/stopped/error into suspended, but leave
				// suspend_reason NULL so the held agent never auto-wakes.
				held, herr := txClient.AgentHold.Query().
					Where(agenthold.AgentIDEQ(current.ID), agenthold.ClearedAtIsNil()).
					Exist(ctx)
				if herr != nil {
					return mapError(herr)
				}
				if held {
					su.SuspendReason = ""
					clearSuspendReasonForHold = true
				}
			}
		}
	}

	// The exit reason is a closed set: a value outside it is dropped here,
	// whatever the caller, before any rule reads it.
	if su.ExitReason != "" && !state.ExitReason(su.ExitReason).IsValid() {
		su.ExitReason = ""
	}
	// The terminal report guard must see a reported exit reason even if
	// the reason cannot overwrite an existing one below.
	reportedExit := su.ExitCode != nil || su.ExitReason != ""
	// A reason that says the platform ended the run (store.IsHaltEvidence)
	// is recorded only from the agent runtime's own report; any other write
	// carrying one has it dropped. The container-missing CAS sets its own.
	if su.ReportSource != store.StatusReportSourceRuntime && store.IsHaltEvidence(su.ExitReason) {
		su.ExitReason = ""
	}
	// The agent-reported signaled reason only fills an empty slot: a
	// recorded reason is never replaced by it (ptone/scion#5278).
	if su.ExitReason == string(state.ExitReasonSignaled) && current.ExitReason != "" {
		su.ExitReason = ""
	}

	now := time.Now()

	// statusOwned is false once a guard below has taken the agent's status
	// fields away from this report; live work then must not un-stall it.
	statusOwned := true
	// Keep the original omission distinct from a phase dropped by a guard.
	// Only an activity-only report may recover a stopped run.
	activityOnly := su.Phase == ""

	// Guard 0c, enforced inside the transaction (design ptone/scion#2483
	// §2.1 Guards, P6.2 H3): while a delete holds a live lease, while the row
	// is held awaiting trajectory capture harvest, or once the row is
	// soft-deleted, a status report must not move phase, activity or the
	// exit fields — a report read before the delete claim cannot land after
	// it. The handler applies the same guard (guardAgentPhaseTransition);
	// this repeats it on the locked row. A start's own write (StartWrite)
	// is held by the start-block rule instead, which also covers a
	// finalizing row whose lease expired.
	// DeletionHoldsRow is a superset of DeletionActive || IsUnderCaptureHold.
	sa := entAgentToStore(current)
	deleteHolds := sa.DeletionActive(now) || sa.IsUnderCaptureHold()
	if su.StartWrite || su.SkipContainerStatusIfDeleteHeld {
		deleteHolds = sa.DeletionHoldsRow(now)
	}
	if current.DeletedAt != nil || deleteHolds {
		statusOwned = false
		su.Phase = ""
		su.Activity = ""
		su.ExitCode = nil
		su.ExitReason = ""
		su.Message = ""
		su.ClearExit = false
		su.ClearMessageIf = ""
		su.ClearTerminalRemnants = false
		su.ClearActivity = false
		if su.SkipContainerStatusIfDeleteHeld {
			su.ContainerStatus = ""
		}
	}

	if su.IfNotTerminalPhase && store.IsTerminalPhase(current.Phase) {
		statusOwned = false
		su.Phase = ""
		su.Activity = ""
		su.ExitCode = nil
		su.ExitReason = ""
		su.Message = ""
		su.ClearExit = false
		su.ClearMessageIf = ""
		su.ClearTerminalRemnants = false
		su.ClearActivity = false
	}

	// Pre-running launch phase monotonicity (ptone/scion#10606 D4): a non-restore
	// status write naming an earlier pre-running launch phase than the locked row
	// (e.g. provisioning arriving after starting/cloning) keeps the later phase.
	if !su.Restore && su.Phase != "" && slices.Contains(laterLaunchPhases(su.Phase), current.Phase) {
		su.Phase = ""
	}

	// The reincarnation guard (the hub's Guard 0b), repeated on the locked
	// row for a status report (GuardReincarnation): a reincarnation that
	// started after the hub read the agent owns Phase/Activity/ExitCode/
	// ExitReason/Message, so the report must not move them. The other
	// fields (ContainerStatus, heartbeat, ...) still apply, as in the hub.
	if su.GuardReincarnation && store.ReincarnationInFlight(current.ReincarnationState) {
		statusOwned = false
		su.Phase = ""
		su.Activity = ""
		su.ExitCode = nil
		su.ExitReason = ""
		su.Message = ""
		su.ClearActivity = false
	}

	// Only a hub rollback (Restore) may write phase halted directly; any
	// other update naming it has the phase dropped (ptone/scion#4853).
	if su.Phase == string(state.PhaseHalted) && !su.Restore {
		su.Phase = ""
	}

	// Run check: a report from a run other than the row's current one
	// describes an older (or unknown) run and must not change the agent's
	// status. Only the last-seen and updated timestamps are written.
	if isAgentReport(su) && su.ReportRunID != "" && su.ReportRunID != current.RunID {
		if err := txClient.Agent.UpdateOneID(uid).SetUpdated(now).SetLastSeen(now).Exec(ctx); err != nil {
			return mapError(err)
		}
		if err := observe(now); err != nil {
			return err
		}
		if err := commitTx(); err != nil {
			return err
		}
		if su.Result != nil {
			sa := entAgentToStore(current)
			sa.SetIdleSuspendFlags(now, s.idleSuspendExtended())
			var claimReason state.SuspendReason
			if sa.IdleSuspendClaimActive {
				claimReason = sa.EffectiveAutoSuspendClaimReason()
			}
			var priorAgent *store.Agent
			if su.CapturePriorAgent {
				priorAgent = sa
			}
			*su.Result = store.AgentStatusResult{
				PriorPhase:             current.Phase,
				PriorActivity:          current.Activity,
				PriorAgent:             priorAgent,
				RunID:                  current.RunID,
				IdleSuspendClaimActive: sa.IdleSuspendClaimActive,
				AutoSuspendClaimReason: claimReason,
			}
		}
		return nil
	}

	// Restart window (epic ptone/scion#1956 item 5b), on the locked row:
	// while a restart has not yet recorded its new run, a report of the
	// current run (or of none) comes from the run being replaced, and a
	// run-less agent token belongs to no run of a row that has one. Either
	// way the status fields are dropped; the rest of the report applies.
	// The hub applies the same predicates first (store.RestartPreMint,
	// store.RunlessAgentTokenReport); this check is the authoritative one.
	if isAgentReport(su) {
		preMint := store.RestartPreMint(current.StartClaimID != nil && *current.StartClaimID != "",
			store.StartClaimKind(current.StartClaimKind), current.RunID, current.RunIDUpdatedAt, current.StartClaimAt)
		if (preMint && store.RestartPreMintReport(su, current.RunID)) || store.RunlessAgentTokenReport(su, current.RunIDUpdatedAt) {
			store.DropReportedStatus(&su)
			statusOwned = false
		}
	}

	if statusOwned && su.ReportSource == store.StatusReportSourceAgent && !su.Restore {
		if store.GuardTerminalSelfReport(sa, &su, reportedExit) {
			statusOwned = false
		} else {
			currentPhase, reportPhase := state.Phase(current.Phase), state.Phase(su.Phase)
			if currentPhase.IsActivePhase() && reportPhase.IsActivePhase() && reportPhase.Ordinal() < currentPhase.Ordinal() {
				su.Phase = ""
			}
			if su.Phase == "" && state.Activity(su.Activity).ImpliesRunning() &&
				currentPhase.IsActivePhase() && currentPhase != state.PhaseRunning {
				su.Phase = string(state.PhaseRunning)
			}
			if activityOnly {
				store.RecoverStoppedSelfReport(sa, &su)
			}
		}
	}

	// A requested stop may have landed after the heartbeat handler read
	// the agent. Classify the signal on the locked row as well.
	if statusOwned && isBrokerHeartbeat(su) &&
		(su.Phase == string(state.PhaseError) || su.Phase == string(state.PhaseStopped)) &&
		store.RequestedSignalStop(sa, su.ExitReason, su.ExitCode) {
		if current.Phase == string(state.PhaseError) {
			store.DropReportedStatus(&su)
			statusOwned = false
		} else {
			su.Phase = string(state.PhaseStopped)
			su.Activity = ""
			if current.ExitReason == "" {
				su.ExitReason = string(state.ExitReasonSignaled)
			} else {
				su.ExitReason = ""
			}
			su.Message = "Agent stopped"
		}
	}

	// The suspended and halted phases: sticky against reports, and the halt
	// rule itself. See haltedStickyDrop and evaluateHalt. Only a broker
	// heartbeat is evidence of how a run ended: the agent's own reports never
	// halt it and never change a halted row's exit reason.
	halting := false
	var haltedFrom string
	// A hub rollback (Restore) is never a report; the check documents that
	// a restore never halts.
	if isAgentReport(su) && !su.Restore {
		switch state.Phase(current.Phase) {
		case state.PhaseSuspended:
			// Suspended is sticky against agent and runtime reports on the
			// locked row (ptone/scion#8256), mirroring haltedStickyDrop
			// without the start-claim exception (suspend releases a
			// superseded start claim after recording phase=suspended, and
			// resume moves the row to starting before launching the new
			// container).
			//
			// Field decisions:
			//   - Phase: dropped, keeping phase=suspended so
			//     entc.ClearSuspendReasonHook never sees a phase change that
			//     would clear suspend_reason.
			//   - Activity: dropped (both terminal activities such as
			//     crashed/limits_exceeded and live/other activities), so any
			//     retained suspend activity (completed, idle, harness_error)
			//     is preserved, ToolName and StalledFromActivity remain
			//     empty, and LastActivityEvent is untouched.
			//   - ExitReason / ExitCode: dropped; the hub stopped the
			//     container intentionally to suspend it, so teardown signals
			//     or exit codes do not refine a suspension.
			//   - ContainerStatus: exited/stopped statuses apply to confirm
			//     teardown, while a live status ("running", "Up ...") is held
			//     unless run intent is running, matching
			//     heartbeatContainerStatusHeld (ptone/scion#3607).
			//   - Other harmless fields (ConnectionState, RuntimeState,
			//     TaskSummary, CurrentTurns, CurrentModelCalls, StartedAt,
			//     LiveWork timestamps, LastSeen, Updated) still apply,
			//     matching haltedStickyDrop and Guard 0. Generic shutdown
			//     messages ("Agent shutting down", "Agent stopped",
			//     "Session ended") are dropped when the suspended row
			//     already holds a non-generic pre-suspend message so late
			//     container teardown reports do not hide it.
			statusOwned = false
			su.Phase = ""
			su.Activity = ""
			su.ExitReason = ""
			su.ExitCode = nil
			if store.IsGenericShutdownMessage(su.Message) && !store.IsGenericShutdownMessage(current.Message) {
				su.Message = ""
			}
			if !runIntentRunning(current) && containerStatusIsLive(su.ContainerStatus) {
				su.ContainerStatus = ""
			}
		case state.PhaseHalted:
			if haltedStickyDrop(current, su) {
				statusOwned = false
				su.Phase = ""
				su.Activity = ""
				// Only a broker heartbeat's halt evidence may refine why
				// the run ended; any other reason or code is dropped, so a
				// halted row never reads as a plain crash or limits stop.
				if !isBrokerHeartbeat(su) || !store.IsHaltEvidence(su.ExitReason) {
					su.ExitReason = ""
					su.ExitCode = nil
				}
			}
		default:
			if isBrokerHeartbeat(su) {
				if strings.EqualFold(su.Phase, string(state.PhaseSuspended)) {
					sa := entAgentToStore(current)
					sa.SetIdleSuspendFlags(now, s.idleSuspendExtended())
					if sa.IdleSuspendClaimActive {
						// Guard the TOCTOU window where ClaimIdleSuspend landed
						// after handleBrokerHeartbeat read the row: while an
						// idle-suspend claim is unsettled, keep Phase="suspended"
						// reserved for the Hub's commit/recovery write and record
						// the runtime-halted pre-commit state as "stopped".
						su.Phase = string(state.PhaseStopped)
						if su.ContainerStatus == string(state.PhaseSuspended) {
							su.ContainerStatus = "stopped"
						}
					}
				}
				// The agent's own report applies as before, never as a halt.
				if ok, from := evaluateHalt(current, su); ok {
					halting = true
					haltedFrom = from
					su.Phase = string(state.PhaseHalted)
					su.Activity = ""
				}
			}
		}
	}

	upd := txClient.Agent.UpdateOneID(uid).
		SetUpdated(now)
	if !su.PreserveLastSeen {
		upd.SetLastSeen(now)
	}

	if su.Phase != "" {
		upd.SetPhase(su.Phase)
		if strings.EqualFold(su.Phase, string(state.PhaseSuspended)) {
			if su.SuspendReason != "" {
				upd.SetSuspendReason(su.SuspendReason)
			} else if clearSuspendReasonForHold {
				upd.ClearSuspendReason()
			}
		} else if strings.EqualFold(su.Phase, string(state.PhaseStarting)) {
			upd.SetStalledFromActivity("")
			upd.ClearStallReason()
			if current.Phase != string(state.PhaseSuspended) {
				upd.ClearSessionConfirmedAt()
			}
		}
	}

	// Guard against TOCTOU races on the locked row: if a concurrent
	// SessionStart or Harness ready already confirmed the session, or the row
	// has already moved out of initializing, drop a Hub-authored session-start
	// stall transition so it cannot overwrite the live session.
	if su.Activity == string(state.ActivityStalled) &&
		su.StalledFromActivity == string(state.ActivityInitializing) &&
		(current.SessionConfirmedAt != nil || current.Activity != string(state.ActivityInitializing)) {
		su.Activity = ""
		su.StalledFromActivity = ""
		su.StallReason = nil
		su.Message = ""
	}

	activityProvided := su.Activity != ""
	if activityProvided {
		// Preserve a terminal/sticky activity: once an agent is stopped with a
		// crashed/limits_exceeded activity, a non-terminal status report must
		// not overwrite it.
		sticky := current.Phase == "stopped" &&
			isTerminalActivity(current.Activity) &&
			!isTerminalActivity(su.Activity)
		if !sticky {
			upd.SetActivity(su.Activity)
		}
		// A Hub-authored Activity=stalled update (e.g. session_start_timeout)
		// writes its StalledFromActivity and StallReason directly; any other
		// activity report clears both stalled markers. A failed-start rollback
		// restoring priorActivity keeps LastActivityEvent.
		if su.Activity == string(state.ActivityStalled) {
			if su.StalledFromActivity != "" {
				upd.SetStalledFromActivity(su.StalledFromActivity)
			}
			if su.StallReason != nil && *su.StallReason != "" {
				upd.SetStallReason(*su.StallReason)
			} else {
				upd.ClearStallReason()
			}
		} else {
			upd.SetStalledFromActivity("")
			upd.ClearStallReason()
		}
		if su.Activity == string(state.ActivityInitializing) && !su.Restore {
			upd.ClearSessionConfirmedAt()
		}
		if !su.Restore {
			upd.SetLastActivityEvent(now)
		}
		upd.SetToolName(su.ToolName)
	} else if su.ClearActivity {
		upd.SetActivity("")
		upd.SetStalledFromActivity("")
		upd.ClearStallReason()
		upd.SetToolName("")
	} else if strings.EqualFold(su.Phase, string(state.PhaseSuspended)) {
		// Transitioning to suspended: preserve retained activities (completed,
		// idle, harness_error; computed from stalled_from_activity when stalled)
		// and clear any other activity, stall marker, and tool name. If a
		// container or runtime shutdown report already moved the row to stopped
		// or error and cleared or replaced current.Activity before the hub's
		// post-stop suspend write ran, restore su.RetainedActivity.
		retained := string(state.RetainedSuspendActivity(
			state.Activity(current.Activity),
			state.Activity(current.StalledFromActivity),
		))
		uncommittedSuspended := current.Phase == string(state.PhaseSuspended) &&
			(current.SuspendReason == nil || *current.SuspendReason == "")
		if retained == "" &&
			(current.Phase == string(state.PhaseStopped) || current.Phase == string(state.PhaseError) || uncommittedSuspended) &&
			(current.Activity == "" || isTerminalActivity(current.Activity)) &&
			su.RetainedActivity != "" {
			retained = string(state.RetainedSuspendActivity(state.Activity(su.RetainedActivity), ""))
		}
		upd.SetActivity(retained)
		upd.SetStalledFromActivity("")
		upd.ClearStallReason()
		upd.SetToolName("")
	} else if store.IsTerminalPhase(su.Phase) {
		// Transitioning to a terminal phase without an explicit activity: clear
		// any leftover live activity (e.g. a lingering "stalled" set by the
		// platform) so a stopped/crashed agent never displays a stale activity.
		// A terminal activity (crashed/limits_exceeded) carries information about
		// HOW the agent stopped and is preserved. On PhaseStopped, completed is
		// also retained (like PhaseSuspended) so a subsequent resume/restart
		// knows the prior run finished (ptone/scion#8900).
		if strings.EqualFold(su.Phase, string(state.PhaseStopped)) {
			retained := string(state.RetainedStopActivity(
				state.Activity(current.Activity),
				state.Activity(current.StalledFromActivity),
			))
			if retained != current.Activity || current.StalledFromActivity != "" || current.StallReason != nil || current.ToolName != "" {
				upd.SetActivity(retained)
				upd.SetStalledFromActivity("")
				upd.ClearStallReason()
				upd.SetToolName("")
			}
		} else if current.Activity != "" && !isTerminalActivity(current.Activity) {
			upd.SetActivity("")
			upd.SetStalledFromActivity("")
			upd.ClearStallReason()
			upd.SetToolName("")
		}
		upd.ClearSessionConfirmedAt()
	}
	if su.ClearSessionConfirmed {
		upd.ClearSessionConfirmedAt()
	} else if su.ConfirmSession {
		upd.SetSessionConfirmedAt(now.UTC().Truncate(time.Microsecond))
	}
	// Un-stall on live work (ptone/scion#7855): a stalled running agent
	// whose container reports stall-suppressing live work is demonstrably
	// active, so its activity before the stall comes back and the activity
	// timestamp is refreshed. This only restores stalled_from_activity; it
	// never writes any other activity (no idle or blocked; ptone/scion#7826).
	// Exception (ptone/scion#13099): do not un-stall an agent stalled during
	// initialization whose session was never confirmed — a stuck harness
	// process (e.g. auth screen) can still be alive in tmux without having
	// started a session.
	unstalled := false
	if su.LiveWork != nil && su.LiveWork.SuppressStall && su.LiveWork.Kind != store.LiveWorkKindBackground &&
		statusOwned && !activityProvided && !halting &&
		current.Activity == string(state.ActivityStalled) && current.Phase == string(state.PhaseRunning) &&
		(su.Phase == "" || su.Phase == string(state.PhaseRunning)) &&
		(current.StalledFromActivity != string(state.ActivityInitializing) || current.SessionConfirmedAt != nil) {
		upd.SetActivity(current.StalledFromActivity)
		upd.SetStalledFromActivity("")
		upd.ClearStallReason()
		upd.SetLastActivityEvent(now)
		unstalled = true
	}
	// A halt clears live and terminal activities (the exit reason says how the
	// run ended), but retains completed (including stalled-from-completed) so a
	// subsequent resume or restart knows the prior run finished
	// (ptone/scion#8900).
	if halting {
		retained := string(state.RetainedHaltActivity(
			state.Activity(current.Activity),
			state.Activity(current.StalledFromActivity),
		))
		upd.SetActivity(retained)
		upd.SetStalledFromActivity("")
		upd.ClearStallReason()
		upd.ClearSessionConfirmedAt()
		upd.SetToolName("")
	}

	// A (re)start — a transition from a terminal phase (stopped/error) to running
	// — clears terminal remnants from the prior stop/crash: the stale crash/stop
	// message and any leftover stalled marker. This is gated on the CURRENT phase
	// being terminal so routine running→running heartbeats (which carry their own
	// sticky-stalled rules in the broker handler) are left untouched. An explicit
	// message in the same update (su.Message != "") wins and is set below.
	// ClearTerminalRemnants applies the same clear whatever the current phase
	// (a lifecycle start's final write; see store.AgentStatusUpdate).
	if su.ClearTerminalRemnants || (su.Phase == "running" && store.IsTerminalPhase(current.Phase)) {
		if su.Message == "" {
			upd.SetMessage("")
		}
		upd.SetStalledFromActivity("")
		upd.ClearStallReason()
		if su.ExitCode == nil {
			upd.ClearExitCode()
		}
		upd.SetExitReason("")
	}
	// Leaving suspended (or stopped/halted with a retained completed activity)
	// for starting or running clears any retained activity before the new
	// container runs, without disturbing exit fields
	// (pinned by TestUpdateAgentStatus_ExitFieldsKeptOutsidePreRunningToRunning)
	// or a new container's activity posted during dispatch before
	// ClearTerminalRemnants runs.
	if (current.Phase == string(state.PhaseSuspended) ||
		((current.Phase == string(state.PhaseStopped) || current.Phase == string(state.PhaseHalted)) &&
			!isTerminalActivity(current.Activity))) &&
		(su.Phase == string(state.PhaseStarting) || su.Phase == string(state.PhaseRunning)) {
		if !activityProvided {
			upd.SetActivity("")
			upd.SetToolName("")
		}
		upd.SetStalledFromActivity("")
		upd.ClearStallReason()
	}

	// ClearExit covers the case the phase-transition clear above does not:
	// a lifecycle start/restart dispatched while the CURRENT phase is
	// already running (or anything else). A disruption reason can be
	// recorded on a still-running agent ahead of its pod actually stopping
	// (state.ExitReasonPreempted/ExitReasonEvicted), and that reason
	// describes the old pod, not the new generation a start/restart brings
	// up, so it must be cleared regardless of the current phase.
	// A provisional start or reincarnation can retain old exits until the
	// first running report; clear only after the guards accept that transition.
	if su.ClearExit || (current.Phase == string(state.PhaseStarting) && su.Phase == string(state.PhaseRunning)) {
		if su.ExitCode == nil {
			upd.ClearExitCode()
		}
		upd.SetExitReason("")
	}
	// Clear prior run's startup provenance, image digest, and startup warnings
	// when a non-StartWrite lifecycle update requests ClearExit or
	// ClearTerminalRemnants. Hub start/restart dispatches already clear these
	// atomically in SetAgentRunID before calling the broker, so post-dispatch
	// StartWrite updates preserve any digest/provenance/warnings reported by
	// the new run during dispatch.
	if (su.ClearExit || su.ClearTerminalRemnants) && !su.StartWrite {
		if su.ReportedRuntime == nil {
			upd.ClearReportedRuntime()
		}
		upd.ClearReportedImageDigest()
		if su.StartupWarnings == nil {
			upd.ClearStartupWarnings()
		}
	}

	// A move from a pre-running phase to running is the new run's first
	// running write: the exit code and exit reason describe the previous run,
	// so they are cleared, whichever path brings running (ptone/scion#5384).
	// The prior message and stalled marker are cleared here too when the row
	// has no live activity yet (empty or terminal), so a stale launch-failure
	// error from a prior run does not survive into later notifications
	// (ptone/scion#9889). If a live activity is already recorded on the
	// pre-running row (e.g. a DM wake whose starting write already cleared
	// prior remnants and whose new container posted its readiness status
	// during the wait), the message belongs to the new generation and is kept
	// (ptone/scion#2014). The provisional starting write keeps them, since a
	// rollback restores the prior stopped or error phase, which still needs
	// them. A running to running write keeps them too: a disruption reason can
	// be recorded on a live agent, and routine heartbeats must not wipe a live
	// status message. This reads the final phase, after every guard above.
	if su.Phase == string(state.PhaseRunning) && isPreRunningPhase(current.Phase) {
		upd.ClearExitCode()
		upd.SetExitReason("")
		if current.Activity == "" || isTerminalActivity(current.Activity) {
			if su.Message == "" {
				upd.SetMessage("")
			}
			if su.Activity != string(state.ActivityStalled) {
				upd.SetStalledFromActivity("")
				upd.ClearStallReason()
			}
		}
	}
	// A direct suspended -> running write also starts a new run; clear any
	// stale message from before suspension unless the update sets one or
	// restores a rollback (ptone/scion#9889).
	if su.Phase == string(state.PhaseRunning) && current.Phase == string(state.PhaseSuspended) && !su.Restore && su.Message == "" {
		upd.SetMessage("")
	}

	// Entering running from any non-running phase (e.g. waking from suspended
	// via starting, or a direct suspended/stopped -> running transition)
	// anchors LastActivityEvent at now so a stall sweep landing before the
	// container's first activity report does not inherit a stale
	// pre-suspension timestamp (ptone/scion#8304). Rollback restores
	// (su.Restore) and routine running -> running updates without activity
	// leave LastActivityEvent untouched.
	if !activityProvided && !su.Restore &&
		current.Phase != string(state.PhaseRunning) &&
		su.Phase == string(state.PhaseRunning) {
		upd.SetLastActivityEvent(now)
	}

	// A stored signaled reason describes the run that ended; it is cleared
	// when the agent next moves to starting or running, by any path (a
	// reincarnation, or a start whose started-status write failed). This
	// reads the final phase, after every guard above, so a write those
	// guards neutralised (a delete hold, a reincarnation in flight, another
	// run's report) never clears it. Only the reason is cleared.
	if current.ExitReason == string(state.ExitReasonSignaled) && su.ExitReason == "" &&
		(su.Phase == string(state.PhaseStarting) || su.Phase == string(state.PhaseRunning)) {
		upd.SetExitReason("")
	}

	// T1 async agent create (design t1-async-create-v11.md §3.3): a write of
	// phase=running always clears launch_error (T3) — once an agent has run,
	// it must never again match the incomplete-create predicate, whatever
	// happens to it later. If a launch is still active on this row, the same
	// write also ends it as running_observed, evaluated on the row this
	// method has already locked (not on the caller's struct, which may be
	// stale). No CASE SQL: both are plain Go conditionals on current.
	if su.Phase == "running" {
		upd.SetLaunchError("").SetLaunchCause("")
		if current.LaunchState == store.LaunchStateActive {
			upd.SetLaunchState(store.LaunchStateEnded)
			upd.SetLaunchEndReason(store.LaunchEndReasonRunningObserved)
		}
	}
	// Any hub-authored lifecycle write (stop, stop-all, suspend, restart, hold,
	// queued stop, limits stop, start) other than the idle-suspend commit
	// itself invalidates an in-flight idle-suspend claim so a concurrent idle
	// worker can never overwrite a user lifecycle action with suspended(idle).
	// Container and runtime reports (isAgentReport) always preserve the claim.
	containerStatusApplies := su.ContainerStatus != "" &&
		(su.ContainerStatusIf == nil || current.ContainerStatus == *su.ContainerStatusIf)

	if !isAgentReport(su) && su.IfIdleSuspendCommit == nil &&
		(su.Phase != "" || (containerStatusApplies && su.ContainerStatus == store.ContainerStatusStopQueued) || su.SuspendReason != "") {
		upd.ClearIdleSuspendClaimUntil()
		upd.ClearAutoSuspendClaimReason()
	}

	// A routine broker heartbeat that neither changes phase nor activity
	// (nor backfills an exit reason/code) on the locked row must not
	// overwrite agents.message with a stale detail.message the Hub already
	// cleared or replaced (ptone/scion#11061). AUTH_LOST notices are exempt
	// because the container cannot reach the Hub directly to report them.
	if statusOwned && isBrokerHeartbeat(su) && !su.Restore && su.Message != "" &&
		!strings.HasPrefix(su.Message, "AUTH_LOST:") {
		phaseChanged := su.Phase != "" && su.Phase != current.Phase
		activityChanged := su.Activity != "" && su.Activity != current.Activity
		exitBackfill := su.ExitReason != "" || su.ExitCode != nil
		if !phaseChanged && !activityChanged && !exitBackfill {
			su.Message = ""
		}
	}

	// While an auto-suspend claim is held on the row, generic container
	// shutdown reports ("Agent shutting down", "Agent stopped", "Session ended")
	// must not overwrite a meaningful pre-suspend status message (so both normal
	// commits and later sweep recovery keep the agent's reported reason).
	if isAgentReport(su) && !su.Restore && current.IdleSuspendClaimUntil != nil &&
		(su.Phase == string(state.PhaseStopping) || su.Phase == string(state.PhaseStopped)) &&
		store.IsGenericShutdownMessage(su.Message) && !store.IsGenericShutdownMessage(current.Message) {
		su.Message = ""
	}

	if su.Message != "" {
		upd.SetMessage(su.Message)
	} else if !su.Restore && !su.ClearTerminalRemnants &&
		strings.EqualFold(su.Phase, string(state.PhaseSuspended)) &&
		store.IsGenericShutdownMessage(current.Message) {
		if !store.IsGenericShutdownMessage(su.RetainedMessage) {
			upd.SetMessage(su.RetainedMessage)
		} else if current.Message != "" {
			upd.SetMessage("")
		}
	} else if su.ClearMessageIf != "" && current.Message == su.ClearMessageIf {
		upd.SetMessage("")
	} else if current.Message == state.StalledNoHookActivityHint &&
		((activityProvided && su.Activity != string(state.ActivityStalled)) ||
			unstalled ||
			halting ||
			store.IsTerminalPhase(su.Phase) ||
			(current.Phase == string(state.PhaseSuspended) && (su.Phase == string(state.PhaseStarting) || su.Phase == string(state.PhaseRunning)))) {
		upd.SetMessage("")
	}
	if su.ConnectionState != "" {
		upd.SetConnectionState(su.ConnectionState)
	}
	if su.ContainerStatus != "" {
		if containerStatusApplies {
			upd.SetContainerStatus(su.ContainerStatus)
		}
	} else if containerStatusOutlived(current.Phase, su.Phase, current.ContainerStatus) {
		upd.SetContainerStatus("")
	} else if su.StartWrite && su.Phase == string(state.PhaseRunning) && current.ContainerStatus == "created" {
		upd.SetContainerStatus("")
	}
	if su.ExitCode != nil {
		upd.SetExitCode(*su.ExitCode)
	}
	if su.ExitReason != "" {
		upd.SetExitReason(su.ExitReason)
	}
	if su.RuntimeState != "" {
		if su.RuntimeStateIf == nil || current.RuntimeState == *su.RuntimeStateIf {
			upd.SetRuntimeState(su.RuntimeState)
		}
	}
	if su.TaskSummary != "" {
		upd.SetTaskSummary(su.TaskSummary)
	}
	if su.CurrentTurns != nil {
		upd.SetCurrentTurns(*su.CurrentTurns)
	}
	if su.CurrentModelCalls != nil {
		upd.SetCurrentModelCalls(*su.CurrentModelCalls)
	}
	if su.StartedAt != "" {
		if t, ok := parseTimeString(su.StartedAt); ok {
			upd.SetStartedAt(t)
		}
	}
	// Startup provenance and warnings from sciontool's initial running status
	// report: written only when non-nil (heartbeats omit them and never
	// clobber) and only when statusOwned is true (stale runs, suspended/halted
	// stickiness, delete holds, and in-flight reincarnations never overwrite).
	if statusOwned && su.ReportedRuntime != nil {
		rr := *su.ReportedRuntime
		if len(su.ReportedRuntime.Capabilities) > 0 {
			rr.Capabilities = append([]string(nil), su.ReportedRuntime.Capabilities...)
		}
		upd.SetReportedRuntime(&rr)
	}
	if statusOwned && su.StartupWarnings != nil {
		if len(su.StartupWarnings) == 0 {
			upd.ClearStartupWarnings()
		} else {
			upd.SetStartupWarnings(append([]string(nil), su.StartupWarnings...))
		}
	}
	// Live work from the container's heartbeat (ptone/scion#7855,
	// ptone/scion#9751): Tier 1/2/attached/exec live work guards auto-suspend;
	// Tier 3 (BackgroundWork, or defensive LiveWork with kind "background")
	// guards auto-suspend only while within the runtime's
	// BackgroundLivenessCaps and never suppresses STALLED. Work with
	// SuppressStall also keeps the stall sweep off the agent (MarkStalledAgents).
	if su.LiveWork != nil {
		if su.LiveWork.Kind == store.LiveWorkKindBackground {
			if store.BackgroundLivenessAllowed(
				now, current.Runtime, su.BackgroundLivenessCaps,
				current.LastActivityEvent, current.LastLiveWorkAt, current.LastDeliveryAt, current.StartedAt,
			) {
				upd.SetLastLiveProcessAt(now)
			}
		} else {
			upd.SetLastLiveProcessAt(now)
			if su.LiveWork.SuppressStall {
				upd.SetLastLiveWorkAt(now)
			}
		}
	} else if su.BackgroundWork != nil {
		if store.BackgroundLivenessAllowed(
			now, current.Runtime, su.BackgroundLivenessCaps,
			current.LastActivityEvent, current.LastLiveWorkAt, current.LastDeliveryAt, current.StartedAt,
		) {
			upd.SetLastLiveProcessAt(now)
		}
	}

	stampActivitySince(upd.Mutation(), current.Phase, current.Activity, now)

	// Shell execution container attached-terminal guard (ptone/scion#8812 §3.3, AC2;
	// ptone/scion#10336): while a terminal client is attached, record last_attached_at
	// so idle-suspend measures IdleSuspendAfter from detach without refreshing
	// activity_since (which must stay pinned to when the activity period began so
	// per-period IDLE notification deduplication is preserved).
	// Scoped strictly to shell agents in running/idle so LLM-agent behavior is unchanged.
	if su.LiveWork != nil && su.LiveWork.Kind == "attached" && isShellEntAgent(current) {
		effPhase, ok := upd.Mutation().Phase()
		if !ok && !upd.Mutation().PhaseCleared() {
			effPhase = current.Phase
		}
		effActivity, ok := upd.Mutation().Activity()
		if !ok && !upd.Mutation().ActivityCleared() {
			effActivity = current.Activity
		}
		if effPhase == string(state.PhaseRunning) && strings.EqualFold(effActivity, string(state.ActivityIdle)) {
			upd.SetLastAttachedAt(now)
		}
	}

	if err := upd.Exec(ctx); err != nil {
		return mapError(err)
	}
	if err := observe(now); err != nil {
		return err
	}
	if err := commitTx(); err != nil {
		return err
	}
	if su.Result != nil {
		sa := entAgentToStore(current)
		sa.SetIdleSuspendFlags(now, s.idleSuspendExtended())
		claimActive := !upd.Mutation().IdleSuspendClaimUntilCleared() && sa.IdleSuspendClaimActive
		var claimReason state.SuspendReason
		if claimActive {
			claimReason = sa.EffectiveAutoSuspendClaimReason()
		}
		var priorAgent *store.Agent
		if su.CapturePriorAgent {
			priorAgent = sa
		}
		*su.Result = store.AgentStatusResult{
			Halted:                 halting,
			HaltedFrom:             haltedFrom,
			Unstalled:              unstalled,
			PriorPhase:             current.Phase,
			PriorActivity:          current.Activity,
			PriorAgent:             priorAgent,
			WrittenPhase:           su.Phase,
			RunID:                  current.RunID,
			IdleSuspendClaimActive: claimActive,
			AutoSuspendClaimReason: claimReason,
		}
	}
	return nil
}

// statusWriteHints are the lifecycle facts of a status write (WP1 design
// 2.4a K and E): a stop record (IfRunID), a broker heartbeat, a start
// path's own write, a report and the run it names, a rollback.
func statusWriteHints(su store.AgentStatusUpdate) store.AgentWriteHints {
	h := store.AgentWriteHints{
		StartWrite:  su.StartWrite,
		AgentReport: isAgentReport(su),
		ReportRunID: su.ReportRunID,
		Restore:     su.Restore,
	}
	switch {
	case su.IfRunID != "":
		h.Kind = store.WriteKindStopRecord
	case isBrokerHeartbeat(su):
		h.Kind = store.WriteKindStatusHeartbeat
	}
	return h
}

// isAgentReport reports whether su is a status report about the agent's
// run (ReportSource set by the broker heartbeat handler or the agent's
// status endpoint). Reports are subject to the run check and to
// suspended's and halted's stickiness; of them, only a runtime report can
// halt (isBrokerHeartbeat). Hub-internal writers (stop recordings, the
// launch reaper, the failed launch report, the delete engine,
// reincarnation, the start path) leave ReportSource empty.
func isAgentReport(su store.AgentStatusUpdate) bool {
	return su.ReportSource != ""
}

// runIntentRunning reports whether the locked row's run_intent is running.
func runIntentRunning(a *ent.Agent) bool {
	return a.RunIntent != nil && store.RunIntent(*a.RunIntent) == store.RunIntentRunning
}

// containerStatusIsLive reports whether cs describes a confirmed live
// container ("running" or "Up ..."), matching heartbeatContainerStatusHeld
// in pkg/hub.
func containerStatusIsLive(cs string) bool {
	s := strings.ToLower(cs)
	return strings.HasPrefix(s, "up") || s == "running"
}

// isPreRunningPhase reports whether phase is one a run passes through
// before it first reaches running.
func isPreRunningPhase(phase string) bool {
	switch state.Phase(phase) {
	case state.PhaseCreated, state.PhaseProvisioning, state.PhaseCloning, state.PhaseStarting:
		return true
	}
	return false
}

// isBrokerHeartbeat reports whether su is a broker heartbeat: the agent
// runtime's own view of the container. sciontool's heartbeat goes through
// the agent's status endpoint (source agent), so it is not one. Only a
// broker heartbeat (and the container-missing CAS) can halt an agent or
// refine a halted agent's exit reason.
func isBrokerHeartbeat(su store.AgentStatusUpdate) bool {
	return su.ReportSource == store.StatusReportSourceRuntime
}

// containerStatusOutlived reports whether a phase write that carries no
// container status must clear the stored one: the phase moves between at
// rest and live, so the stored status describes the container before the
// change (a "running" left on a stopped agent, a "stopped" on a starting
// one) and would contradict the phase in the agent list
// (ptone/scion#3607). A stop queued while the broker was offline keeps its
// stop_queued status; the hub retires it.
func containerStatusOutlived(currentPhase, newPhase, currentStatus string) bool {
	if newPhase == "" || newPhase == currentPhase || currentStatus == "" ||
		currentStatus == store.ContainerStatusStopQueued {
		return false
	}
	return store.PhaseAtRest(newPhase) != store.PhaseAtRest(currentPhase)
}

// startClaimHeld reports whether a start claim (of any kind, live or
// unconfirmed) is recorded on the row.
func startClaimHeld(a *ent.Agent) bool {
	return a.StartClaimID != nil && *a.StartClaimID != ""
}

// haltedStickyDrop reports whether a status report on a halted row must
// have its phase and activity dropped. A halted row leaves halted only by
// a hub lifecycle write (start, stop), with one exception: the agent's own
// report of a non-terminal phase (starting or running) while a start claim
// is held, which is the new run of a start whose outcome was in doubt. A
// heartbeat never moves a halted row, whatever its phase. The other fields
// (exit reason refinement, message, container status, ...) still apply.
func haltedStickyDrop(current *ent.Agent, su store.AgentStatusUpdate) bool {
	if su.ReportSource == store.StatusReportSourceAgent && startClaimHeld(current) {
		switch state.Phase(su.Phase) {
		case state.PhaseStarting, state.PhaseRunning:
			return false
		}
	}
	return true
}

// evaluateHalt applies the halt rule to a broker heartbeat on the locked
// row: it reports whether the write is stored as phase halted instead, and
// the phase the write would otherwise have stored when that differs from
// the row's current phase (haltedFrom; "" otherwise). It reads only values
// the agent runtime or the hub set: the report's own reason and exit code,
// and row fields no agent report can write (run intent, start claim,
// runtime, and a halt-evidence reason, which only a runtime write stores).
//
// All of these must hold: the run is meant to be running (run intent
// running), no start claim is held, no reincarnation is in flight, the
// agent's recorded runtime is one whose evidence is trusted
// (RuntimeHaltEligible), and the report carries a halt-evidence reason
// (store.IsHaltEvidence). Then either:
//
//   - the row is not terminal and the report moves it to stopped or error;
//     or
//   - the row is already stopped or error with no halt-evidence reason
//     recorded, and the report (with no phase, or a stopped/error phase)
//     brings one: a later report of the same run saying why it ended. Such
//     an upgrade is blocked when the report itself carries exit code 0 (the
//     runtime saw a clean exit), unless the row's reason is the
//     agent-reported signaled: the agent stopped after a termination
//     signal, so the clean exit is the graceful end of a disruption. The
//     signaled reason is never evidence by itself.
func evaluateHalt(current *ent.Agent, su store.AgentStatusUpdate) (bool, string) {
	if current.RunIntent == nil || store.RunIntent(*current.RunIntent) != store.RunIntentRunning {
		return false, ""
	}
	if startClaimHeld(current) || store.ReincarnationInFlight(current.ReincarnationState) {
		return false, ""
	}
	if !store.RuntimeHaltEligible(current.Runtime) || !store.IsHaltEvidence(su.ExitReason) {
		return false, ""
	}
	curPhase := state.Phase(current.Phase)
	newPhase := state.Phase(su.Phase)
	switch {
	case !store.IsTerminalPhase(current.Phase) && curPhase != state.PhaseSuspended:
		if newPhase != state.PhaseStopped && newPhase != state.PhaseError {
			return false, ""
		}
	case curPhase == state.PhaseStopped || curPhase == state.PhaseError:
		if newPhase != "" && newPhase != state.PhaseStopped && newPhase != state.PhaseError {
			return false, ""
		}
		if store.IsHaltEvidence(current.ExitReason) {
			return false, ""
		}
		if su.ExitCode != nil && *su.ExitCode == 0 && current.ExitReason != string(state.ExitReasonSignaled) {
			return false, ""
		}
		if newPhase == "" {
			newPhase = curPhase
		}
	default:
		return false, ""
	}
	if string(newPhase) != current.Phase {
		return true, string(newPhase)
	}
	return true, ""
}

// SetAgentAnnotation implements store.AgentStore.SetAgentAnnotation. The
// annotations are read and written back in one transaction (with a row lock
// where the dialect has one), so two narrow writes of different keys do not
// drop each other.
func (s *AgentStore) SetAgentAnnotation(ctx context.Context, agentID, key, value string) error {
	uid, err := parseUUID(agentID)
	if err != nil {
		return err
	}
	useLock := s.usesRowLocks()
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	q := tx.Agent.Query().Where(agent.IDEQ(uid), agent.DeletedAtIsNil())
	if useLock {
		q = q.ForUpdate()
	}
	current, err := q.Only(ctx)
	if err != nil {
		return mapError(err)
	}
	annotations := make(map[string]string, len(current.Annotations)+1)
	for k, v := range current.Annotations {
		annotations[k] = v
	}
	if value == "" {
		if _, ok := annotations[key]; !ok {
			return tx.Commit()
		}
		delete(annotations, key)
	} else {
		annotations[key] = value
	}
	upd := tx.Agent.UpdateOneID(uid)
	if len(annotations) == 0 {
		upd.ClearAnnotations()
	} else {
		upd.SetAnnotations(annotations)
	}
	if err := upd.Exec(ctx); err != nil {
		return mapError(err)
	}
	return tx.Commit()
}

// SetAgentWorkspacePlacement implements store.AgentStore.SetAgentWorkspacePlacement.
func (s *AgentStore) SetAgentWorkspacePlacement(ctx context.Context, agentID, placement string) error {
	uid, err := parseUUID(agentID)
	if err != nil {
		return err
	}
	// A soft-deleted row is not written (ErrNotFound, which callers
	// tolerate): a late start report must not resurrect state on it.
	affected, err := s.client.Agent.Update().
		Where(agent.IDEQ(uid), agent.DeletedAtIsNil()).
		SetWorkspacePlacement(placement).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if affected == 0 {
		return store.ErrNotFound
	}
	return nil
}

// SetAgentReportedImageDigest implements store.AgentStore.SetAgentReportedImageDigest.
func (s *AgentStore) SetAgentReportedImageDigest(ctx context.Context, agentID, runID, digest string) error {
	uid, err := parseUUID(agentID)
	if err != nil {
		return err
	}
	preds := []predicate.Agent{agent.IDEQ(uid), agent.DeletedAtIsNil()}
	if runID != "" {
		preds = append(preds, agent.RunIDEQ(runID))
	}
	upd := s.client.Agent.Update().Where(preds...)
	if digest == "" {
		upd.ClearReportedImageDigest()
	} else {
		upd.SetReportedImageDigest(digest)
	}
	affected, err := upd.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if affected == 0 {
		return store.ErrNotFound
	}
	return nil
}

// UpdateAgentConfig implements store.AgentStore.UpdateAgentConfig. With a
// lifecycle observer installed, the write is observed in its own
// transaction (or the caller's), like UpdateAgent: a change to a snapshot
// field (applied_config) gives metadata_changed, never configured (the
// write carries no config-resolution mark), and a pending_config-only
// change gives no event (it is not a snapshot field). A compare-and-set
// that matches no row writes nothing and observes nothing.
func (s *AgentStore) UpdateAgentConfig(ctx context.Context, agentID string, expectedVersion int64, applied *store.AgentAppliedConfig, pending *store.AgentPendingConfig) (int64, error) {
	uid, err := parseUUID(agentID)
	if err != nil {
		return 0, err
	}
	newVersion := expectedVersion + 1
	write := func(ac *ent.AgentClient) (int, error) {
		// Preserves the recorded native Cloud Run decision: the document
		// carries the row's value and the write applies only while the row
		// still holds it (appliedConfigForWrite).
		appliedRaw, native, keepNative, _, err := appliedConfigForWrite(ctx, ac, uid, applied, s.usesRowLocks())
		if err != nil {
			return 0, err
		}
		if applied != nil {
			applied.NativeCloudRun = native
		}
		update := ac.Update().
			Where(agent.IDEQ(uid), agent.StateVersionEQ(expectedVersion), agent.DeletedAtIsNil(), keepNative).
			SetStateVersion(newVersion).
			SetUpdated(time.Now())
		if applied != nil {
			// Always set, never NULL: see buildAgentUpdate. When applied is
			// nil, leave harness_config untouched for all agents so
			// pending-config clears on a row whose applied_config failed to
			// parse do not erase an existing harness_config (including the
			// shell marker).
			update.SetHarnessConfig(harnessConfigOf(applied))
		}
		if appliedRaw != "" {
			update.SetAppliedConfig(appliedRaw)
		} else {
			update.ClearAppliedConfig()
		}
		if err := setPendingConfig(update.Mutation(), pending); err != nil {
			return 0, err
		}
		n, err := update.Save(ctx)
		return n, mapError(err)
	}
	var affected int
	if obs := s.lifecycle.load(); obs != nil {
		// Never config resolution, whatever the caller's context carries:
		// a held edit is a requested value (metadata_changed, never
		// configured; WP1 upmerge-2 ruling A).
		octx := lifecycleevents.WithoutResolution(ctx)
		affected, err = s.observedAgentWrite(octx, obs, uid, store.AgentWriteUpdate, store.AgentWriteHints{},
			func(c *ent.Client) (int, error) { return write(c.Agent) })
	} else {
		affected, err = write(s.client.Agent)
	}
	if err != nil {
		return 0, err
	}
	if affected == 0 {
		row, err := s.client.Agent.Get(ctx, uid)
		if err != nil {
			return 0, mapError(err)
		}
		if row.DeletedAt != nil {
			return 0, store.ErrNotFound
		}
		return 0, store.ErrVersionConflict
	}
	return newVersion, nil
}

// UpdateAgentAppliedConfigMaintenance writes only applied_config (and its
// harness_config shadow) for maintenance migrations, compare-and-set on
// expectedVersion, bumping state_version. Unlike UpdateAgent and
// UpdateAgentConfig, it has no deleted_at IS NULL predicate so maintenance
// sweeps scanning soft-deleted rows can rewrite persisted config while leaving
// deleted_at, last_seen, phase, status, and pending_config untouched.
func (s *AgentStore) UpdateAgentAppliedConfigMaintenance(ctx context.Context, agentID string, expectedVersion int64, applied *store.AgentAppliedConfig) (int64, error) {
	uid, err := parseUUID(agentID)
	if err != nil {
		return 0, err
	}
	newVersion := expectedVersion + 1
	write := func(ac *ent.AgentClient) (int, error) {
		appliedRaw, native, keepNative, prior, err := appliedConfigForWrite(ctx, ac, uid, applied, s.usesRowLocks())
		if err != nil {
			return 0, err
		}
		if applied != nil {
			applied.NativeCloudRun = native
		}
		update := ac.Update().
			Where(agent.IDEQ(uid), agent.StateVersionEQ(expectedVersion), keepNative).
			SetStateVersion(newVersion).
			SetUpdated(time.Now())
		if applied != nil {
			hc := harnessConfigOf(applied)
			if prior != nil && prior.HarnessConfig == config.ShellHarnessConfigName {
				hc = prior.HarnessConfig
			}
			update.SetHarnessConfig(hc)
		}
		if appliedRaw != "" {
			update.SetAppliedConfig(appliedRaw)
		} else {
			update.ClearAppliedConfig()
		}
		n, err := update.Save(ctx)
		return n, mapError(err)
	}
	var affected int
	if obs := s.lifecycle.load(); obs != nil {
		octx := lifecycleevents.WithoutResolution(ctx)
		affected, err = s.observedAgentWrite(octx, obs, uid, store.AgentWriteUpdate, store.AgentWriteHints{},
			func(c *ent.Client) (int, error) { return write(c.Agent) })
	} else {
		affected, err = write(s.client.Agent)
	}
	if err != nil {
		return 0, err
	}
	if affected == 0 {
		exists, err := s.client.Agent.Query().Where(agent.IDEQ(uid)).Exist(ctx)
		if err != nil {
			return 0, mapError(err)
		}
		if !exists {
			return 0, store.ErrNotFound
		}
		return 0, store.ErrVersionConflict
	}
	return newVersion, nil
}

// FailSoftDeletedAgentReincarnation marks reincarnation_state="failed" (and,
// when applied is non-nil, restores applied_config and its harness_config
// shadow; when moveRestore is non-nil, restores the source broker assignment
// and optional runtime/placement) on a soft-deleted agent row,
// compare-and-set on expectedVersion. Matches only rows with deleted_at IS NOT
// NULL and never touches deleted_at, last_seen, phase, status, or
// pending_config.
func (s *AgentStore) FailSoftDeletedAgentReincarnation(ctx context.Context, agentID string, expectedVersion int64, applied *store.AgentAppliedConfig, now time.Time, moveRestore *store.MoveRestore) (int64, error) {
	uid, err := parseUUID(agentID)
	if err != nil {
		return 0, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	newVersion := expectedVersion + 1
	write := func(ac *ent.AgentClient) (int, error) {
		update := ac.Update().
			Where(agent.IDEQ(uid), agent.StateVersionEQ(expectedVersion), agent.DeletedAtNotNil()).
			SetReincarnationState(store.ReincarnationStateFailed).
			SetReincarnationUpdatedAt(now).
			SetStateVersion(newVersion).
			SetUpdated(time.Now())
		if moveRestore != nil {
			if moveRestore.RuntimeBrokerID != "" {
				update.SetRuntimeBrokerID(moveRestore.RuntimeBrokerID)
			}
			if moveRestore.Runtime != nil {
				update.SetRuntime(*moveRestore.Runtime)
			}
			if moveRestore.WorkspacePlacement != "" {
				update.SetWorkspacePlacement(moveRestore.WorkspacePlacement)
			}
			if moveRestore.RestorePin {
				if moveRestore.PinnedPlacement.RuntimeTargetID != "" {
					pinnedBrokerID := moveRestore.PinnedPlacement.RuntimeBrokerID
					if pinnedBrokerID == "" {
						pinnedBrokerID = moveRestore.RuntimeBrokerID
					}
					update.SetPinnedRuntimeBrokerID(pinnedBrokerID).
						SetPinnedRuntimeTargetID(moveRestore.PinnedPlacement.RuntimeTargetID).
						SetPinnedRuntimeTargetType(moveRestore.PinnedPlacement.RuntimeTargetType)
				} else {
					update.ClearPinnedRuntimeBrokerID().
						ClearPinnedRuntimeTargetID().
						SetPinnedRuntimeTargetType("")
				}
			}
		}
		if applied != nil {
			appliedRaw, native, keepNative, prior, err := appliedConfigForWrite(ctx, ac, uid, applied, s.usesRowLocks())
			if err != nil {
				return 0, err
			}
			applied.NativeCloudRun = native
			update.Where(keepNative)
			hc := harnessConfigOf(applied)
			if prior != nil && prior.HarnessConfig == config.ShellHarnessConfigName {
				hc = prior.HarnessConfig
			}
			update.SetHarnessConfig(hc)
			if appliedRaw != "" {
				update.SetAppliedConfig(appliedRaw)
			} else {
				update.ClearAppliedConfig()
			}
		}
		n, err := update.Save(ctx)
		return n, mapError(err)
	}
	var affected int
	if obs := s.lifecycle.load(); obs != nil {
		octx := lifecycleevents.WithoutResolution(ctx)
		affected, err = s.observedAgentWrite(octx, obs, uid, store.AgentWriteUpdate, store.AgentWriteHints{},
			func(c *ent.Client) (int, error) { return write(c.Agent) })
	} else {
		affected, err = write(s.client.Agent)
	}
	if err != nil {
		return 0, err
	}
	if affected == 0 {
		var rows []agentVersionAndDeletedAt
		if err := s.client.Agent.Query().
			Where(agent.IDEQ(uid)).
			Select(agent.FieldStateVersion, agent.FieldDeletedAt).
			Scan(ctx, &rows); err != nil {
			return 0, err
		}
		if len(rows) == 0 || rows[0].DeletedAt == nil {
			return 0, store.ErrNotFound
		}
		if rows[0].StateVersion != expectedVersion {
			return 0, store.ErrVersionConflict
		}
		return 0, store.ErrVersionConflict
	}
	return newVersion, nil
}

// setPendingConfig sets the pending_config column of an agent update to
// pending's storage encoding, or clears it to NULL when pending holds no
// edit.
func setPendingConfig(m *ent.AgentMutation, pending *store.AgentPendingConfig) error {
	raw, err := store.MarshalPendingConfigForStorage(pending)
	if err != nil {
		return fmt.Errorf("encode pending config: %w", err)
	}
	if raw == "" {
		m.ClearPendingConfig()
	} else {
		m.SetPendingConfig(raw)
	}
	return nil
}

// UpdateAgentExposedPorts applies a partial exposed-port update without using
// the whole-record optimistic-lock path. Port registration must not race with
// high-frequency status writes.
func (s *AgentStore) UpdateAgentExposedPorts(ctx context.Context, id string, ports []store.ExposedPort) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}

	affected, err := s.client.Agent.Update().
		Where(agent.IDEQ(uid)).
		SetExposedPorts(utcExposedPorts(ports)).
		SetUpdated(time.Now()).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if affected == 0 {
		return store.ErrNotFound
	}
	return nil
}

// utcExposedPorts returns a copy of ports with every ExposedAt converted to
// UTC. agents.exposed_ports is a JSON column, so the field-level UTC mutation
// hook cannot reach the embedded times; normalising here covers every writer.
// The caller's slice is not modified. A nil slice stays nil.
func utcExposedPorts(ports []store.ExposedPort) []store.ExposedPort {
	if ports == nil {
		return nil
	}
	out := make([]store.ExposedPort, len(ports))
	for i, p := range ports {
		p.ExposedAt = p.ExposedAt.UTC()
		out[i] = p
	}
	return out
}

// staleOfflineExcluded lists the terminal/sticky activities that must not be
// overwritten when sweeping stale agents to "offline".
var staleOfflineExcluded = []string{"completed", "limits_exceeded", "blocked", "idle", "offline"}

// MarkStaleAgentsOffline marks running agents whose last heartbeat predates
// threshold as offline, returning the updated records for event publishing.
func (s *AgentStore) MarkStaleAgentsOffline(ctx context.Context, threshold time.Time) ([]store.Agent, error) {
	useLock := s.usesRowLocks()

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now()

	q := tx.Agent.Query().Where(
		agent.LastSeenNotNil(),
		agent.LastSeenLT(threshold),
		agent.PhaseEQ("running"),
		agent.ActivityNotIn(staleOfflineExcluded...),
	)
	if useLock {
		q = q.ForUpdate()
	}
	candidates, err := q.All(ctx)
	if err != nil {
		return nil, err
	}

	updated := make([]store.Agent, 0, len(candidates))
	for _, a := range candidates {
		priorActivity := a.Activity
		upd := tx.Agent.UpdateOneID(a.ID).
			SetActivity("offline").
			SetUpdated(now)
		stampActivitySince(upd.Mutation(), a.Phase, a.Activity, now)
		if err := upd.Exec(ctx); err != nil {
			return nil, err
		}
		a.Activity = "offline"
		a.ActivitySince = &now
		a.Updated = now
		sa := entAgentToStore(a)
		sa.PriorActivity = priorActivity
		updated = append(updated, *sa)
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return updated, nil
}

// containerMissingStatus is the container_status recorded by
// MarkAgentContainerMissing.
const containerMissingStatus = "missing"

// containerMissingKeptExitReasons are the exit reasons, more specific than
// container_missing, that MarkAgentContainerMissing keeps (together with the
// stored message and exit code) when the agent already has one: the runtime
// broker recorded why the container went away before it disappeared.
// An OOM kill is kept too: the container was killed for exceeding its memory
// limit, which says more than that it later went missing.
var containerMissingKeptExitReasons = []string{
	string(state.ExitReasonPreempted),
	string(state.ExitReasonEvicted),
	string(state.ExitReasonOOMKilled),
}

// MarkAgentContainerMissing implements store.AgentStore. See the interface
// documentation for the guard conditions.
//
// Every guard is part of the UPDATE's WHERE clause (a compare-and-set), not
// a separate read: the row changes only if it still matches at write time,
// so a concurrent delete, start, stop, reassignment or heartbeat always wins
// without relying on a row lock. Two such UPDATEs run in one transaction:
// the first matches only a row whose exit reason is one to keep and leaves
// the reason, message and exit code alone; the second, run only when the
// first changed nothing, matches every other row and records
// container_missing.
func (s *AgentStore) MarkAgentContainerMissing(ctx context.Context, id, brokerID string, cutoff time.Time, haltRuntime, message string) (*store.Agent, error) {
	return s.markAgentContainerMissing(ctx, id, brokerID, cutoff, haltRuntime, message)
}

// MarkAgentContainerMissingIfUnchanged implements store.AgentStore: it is
// MarkAgentContainerMissing with the state_version, run_id and start claim
// checks added to the same conditional UPDATEs.
func (s *AgentStore) MarkAgentContainerMissingIfUnchanged(ctx context.Context, id, brokerID string, cutoff time.Time, pre store.ContainerMissingPrecondition, message string) (*store.Agent, error) {
	runID := agent.RunIDEQ(pre.RunID)
	if pre.RunID == "" {
		runID = agent.Or(agent.RunIDIsNil(), agent.RunIDEQ(""))
	}
	// No runtime is passed: the exec path never halts (its precondition
	// carries no runtime inventory to trust).
	return s.markAgentContainerMissing(ctx, id, brokerID, cutoff, "", message,
		// The exec agent_not_found path concludes only for an agent that
		// was running; the heartbeat reconcile also settles stopping.
		agent.PhaseEQ(string(state.PhaseRunning)),
		agent.StateVersionEQ(pre.StateVersion),
		runID,
		agent.StartClaimIDIsNil(),
	)
}

// markAgentContainerMissing is the shared body of MarkAgentContainerMissing
// and MarkAgentContainerMissingIfUnchanged; extra predicates are added to
// every conditional UPDATE.
//
// When haltRuntime is one whose evidence the halt rule trusts
// (store.RuntimeHaltEligible), two halted UPDATEs run first, crossed with
// the kept-reason split: they also require run intent running and no start
// claim, and store phase halted instead of error (ptone/scion#4853). Only
// when they change nothing do the error UPDATEs run.
func (s *AgentStore) markAgentContainerMissing(ctx context.Context, id, brokerID string, cutoff time.Time, haltRuntime, message string, extra ...predicate.Agent) (*store.Agent, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return nil, err
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	obs := s.lifecycle.load()
	// The full before row, locked, for the lifecycle observer (design 2.8:
	// the predicate-only updates below read only the after row).
	before, err := lifecycleBeforeRow(ctx, tx.Client(), obs, uid)
	if err != nil {
		return nil, err
	}

	guards := func(phase state.Phase, reason predicate.Agent) *ent.AgentUpdate {
		u := tx.Agent.Update().
			Where(
				agent.IDEQ(uid),
				agent.DeletedAtIsNil(),
				agent.RuntimeBrokerIDEQ(brokerID),
				// stopping: the container's own shutdown report arrived
				// but its final stopped report never did (ptone/scion#2669).
				agent.PhaseIn(string(state.PhaseRunning), string(state.PhaseStopping)),
				agent.Or(
					agent.ReincarnationStateIsNil(),
					agent.ReincarnationStateIn(store.ReincarnationStateNone, store.ReincarnationStateFailed),
				),
				agent.Or(agent.LastSeenIsNil(), agent.LastSeenLT(cutoff)),
				// A delete in progress or held awaiting trajectory capture
				// harvest owns the phase (design ptone/scion#2483 §2.1 Guards,
				// ptone/scion#10610); expired leases included, since teardown
				// may already have run. A failed (rolled-back) delete does not
				// block this write.
				agent.Or(
					agent.DeletionStateIsNil(),
					agent.DeletionStateNotIn(store.DeletionStateDeleting, store.DeletionStateFinalizing, store.DeletionStateHeld),
				),
				reason,
			).
			Where(extra...)
		if phase == state.PhaseHalted {
			// The halt rule's conditions: the run is meant to be running,
			// and no start claim is held.
			u = u.Where(
				agent.RunIntentEQ(string(store.RunIntentRunning)),
				agent.StartClaimIDIsNil(),
			)
		}
		return u.
			SetPhase(string(phase)).
			SetActivity("").
			SetStalledFromActivity("").
			ClearStallReason().
			ClearSessionConfirmedAt().
			SetToolName("").
			SetContainerStatus(containerMissingStatus)
	}
	keptReason := agent.ExitReasonIn(containerMissingKeptExitReasons...)
	otherReason := func() predicate.Agent {
		return agent.Or(
			agent.ExitReasonIsNil(),
			agent.ExitReasonNotIn(containerMissingKeptExitReasons...),
		)
	}

	phases := []state.Phase{state.PhaseError}
	if store.RuntimeHaltEligible(haltRuntime) {
		phases = []state.Phase{state.PhaseHalted, state.PhaseError}
	}
	var n int
	for _, phase := range phases {
		n, err = guards(phase, keptReason).Save(ctx)
		if err != nil {
			return nil, mapError(err)
		}
		if n == 0 {
			n, err = guards(phase, otherReason()).
				ClearExitCode().
				SetExitReason(string(state.ExitReasonContainerMissing)).
				SetMessage(message).
				Save(ctx)
			if err != nil {
				return nil, mapError(err)
			}
		}
		if n > 0 {
			break
		}
	}
	if n == 0 {
		return nil, nil
	}
	updated, err := tx.Agent.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	if before != nil {
		if err := observeAgentWrite(ctx, obs, tx.Client(), tx, store.AgentWrite{
			Op: store.AgentWriteContainerMissing, Before: before, After: entAgentToStore(updated), Now: time.Now(),
		}); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return entAgentToStore(updated), nil
}

// clearRuntimeTargetHook, when set by a test, runs inside each
// ClearAgentRuntimeTarget attempt between the read and the conditional write,
// with the attempt's transaction, so the test can change the row and make the
// write miss.
var clearRuntimeTargetHook func(ctx context.Context, tx *ent.Tx, id uuid.UUID)

// setRuntimeTargetHook, when set by a test, runs inside the
// SetAgentRuntimeTarget transaction after the read and its checks, just
// before the conditional write, so a test can change the row in between.
var setRuntimeTargetHook func(ctx context.Context, tx *ent.Tx, id uuid.UUID)

// clearRuntimeTargetAttempts bounds ClearAgentRuntimeTarget's re-read and
// retry loop.
const clearRuntimeTargetAttempts = 5

// ClearAgentRuntimeTarget implements store.AgentStore. See the interface for
// the contract.
//
// Each attempt reads and conditionally writes inside one transaction, with
// the row locked (SELECT ... FOR UPDATE) where the dialect supports it, so a
// concurrent writer cannot slip in between. The write is additionally
// conditional on the stored applied config and state_version being
// unchanged; if it still misses, the row is re-read and the clear retried, up
// to clearRuntimeTargetAttempts times, after which an error is returned.
func (s *AgentStore) ClearAgentRuntimeTarget(ctx context.Context, id string, recordPending bool) (bool, int64, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return false, 0, err
	}
	useLock := s.usesRowLocks()
	for i := 0; i < clearRuntimeTargetAttempts; i++ {
		res, err := s.clearRuntimeTargetOnce(ctx, uid, id, useLock, recordPending)
		if err != nil {
			return false, 0, err
		}
		if res.done {
			return res.cleared, res.newVersion, nil
		}
	}
	return false, 0, fmt.Errorf("clear runtime target for agent %s: agent changed concurrently %d times", id, clearRuntimeTargetAttempts)
}

// runtimeTargetKeys are the applied-config JSON keys ClearAgentRuntimeTarget
// removes.
var runtimeTargetKeys = []string{"runtimeTarget", "runtimeTargetCandidate"}

// runtimeTargetPendingKey is the applied-config JSON key of
// AgentAppliedConfig.RuntimeTargetPending.
const runtimeTargetPendingKey = "runtimeTargetPending"

// rawJSONString returns the string value stored under key in raw, or "" when
// the key is absent or not a JSON string.
func rawJSONString(raw map[string]json.RawMessage, key string) string {
	var v string
	if msg, ok := raw[key]; ok {
		_ = json.Unmarshal(msg, &v)
	}
	return v
}

// clearRuntimeTargetResult is the outcome of one ClearAgentRuntimeTarget
// attempt. done is false only when the conditional write matched no row
// because the agent changed after it was read.
type clearRuntimeTargetResult struct {
	done       bool
	cleared    bool
	newVersion int64
}

// clearRuntimeTargetOnce is one ClearAgentRuntimeTarget attempt.
func (s *AgentStore) clearRuntimeTargetOnce(ctx context.Context, uid uuid.UUID, id string, useLock, recordPending bool) (clearRuntimeTargetResult, error) {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return clearRuntimeTargetResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	q := tx.Agent.Query().Where(agent.IDEQ(uid), agent.DeletedAtIsNil())
	if useLock {
		q = q.ForUpdate()
	}
	row, err := q.Select(agent.FieldAppliedConfig, agent.FieldStateVersion).Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return clearRuntimeTargetResult{done: true}, nil
		}
		return clearRuntimeTargetResult{}, mapError(err)
	}
	if row.AppliedConfig == "" {
		return clearRuntimeTargetResult{done: true}, nil
	}
	// Edit the raw JSON object rather than round-tripping it through
	// store.AgentAppliedConfig, so every other stored key is kept exactly
	// as written.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(row.AppliedConfig), &raw); err != nil {
		return clearRuntimeTargetResult{}, fmt.Errorf("clear runtime target for agent %s: %w", id, err)
	}
	if raw == nil { // the stored value was the JSON literal null
		return clearRuntimeTargetResult{done: true}, nil
	}
	// With recordPending, the pending target is the target being removed,
	// else the pending target an earlier clear left, else
	// store.RuntimeTargetPendingDefault.
	pendingChanged := false
	if recordPending {
		previousPending := rawJSONString(raw, runtimeTargetPendingKey)
		pending := rawJSONString(raw, "runtimeTarget")
		if pending == "" {
			pending = previousPending
		}
		if pending == "" {
			pending = store.RuntimeTargetPendingDefault
		}
		if pending != previousPending {
			enc, err := json.Marshal(pending)
			if err != nil {
				return clearRuntimeTargetResult{}, err
			}
			raw[runtimeTargetPendingKey] = enc
			pendingChanged = true
		}
	}
	found := false
	for _, k := range runtimeTargetKeys {
		if _, ok := raw[k]; ok {
			delete(raw, k)
			found = true
		}
	}
	if !found && !pendingChanged {
		return clearRuntimeTargetResult{done: true}, nil
	}
	cleared, err := json.Marshal(raw)
	if err != nil {
		return clearRuntimeTargetResult{}, err
	}
	if clearRuntimeTargetHook != nil {
		clearRuntimeTargetHook(ctx, tx, uid)
	}
	// Only removing a target bumps state_version; recording the pending
	// target alone does not, so a start of an agent with no target yet
	// causes no version conflict.
	newVersion := row.StateVersion
	if found {
		newVersion++
	}
	n, err := tx.Agent.Update().
		Where(
			agent.IDEQ(uid),
			agent.DeletedAtIsNil(),
			agent.AppliedConfigEQ(row.AppliedConfig),
			agent.StateVersionEQ(row.StateVersion),
		).
		SetAppliedConfig(string(cleared)).
		SetStateVersion(newVersion).
		Save(ctx)
	if err != nil {
		return clearRuntimeTargetResult{}, mapError(err)
	}
	if n == 0 {
		return clearRuntimeTargetResult{}, nil
	}
	if err := tx.Commit(); err != nil {
		return clearRuntimeTargetResult{}, err
	}
	return clearRuntimeTargetResult{done: true, cleared: found, newVersion: newVersion}, nil
}

// appliedConfigUnchanged matches a row whose applied_config is still the
// value read; an empty read also matches a NULL column.
func appliedConfigUnchanged(read string) predicate.Agent {
	if read == "" {
		return agent.Or(agent.AppliedConfigIsNil(), agent.AppliedConfigEQ(""))
	}
	return agent.AppliedConfigEQ(read)
}

// SetAgentRuntimeTarget implements store.AgentStore. See the interface for
// the contract.
//
// The read and the conditional write run in one transaction, with the row
// locked where the dialect supports it. The write is conditional on
// state_version and the stored applied config being unchanged, and edits
// only the target keys (and drops the pending target when a target is
// recorded) in the raw JSON, so concurrent status writes
// (which do not touch applied_config) are never undone.
func (s *AgentStore) SetAgentRuntimeTarget(ctx context.Context, id string, expectedVersion int64, target, candidate string) (bool, error) {
	uid, err := parseUUID(id)
	if err != nil {
		return false, err
	}
	useLock := s.usesRowLocks()
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	q := tx.Agent.Query().Where(agent.IDEQ(uid), agent.DeletedAtIsNil())
	if useLock {
		q = q.ForUpdate()
	}
	row, err := q.Select(agent.FieldAppliedConfig, agent.FieldStateVersion).Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return false, nil
		}
		return false, mapError(err)
	}
	if row.StateVersion != expectedVersion {
		return false, nil
	}
	raw := map[string]json.RawMessage{}
	if row.AppliedConfig != "" {
		if err := json.Unmarshal([]byte(row.AppliedConfig), &raw); err != nil {
			return false, fmt.Errorf("set runtime target for agent %s: %w", id, err)
		}
		if raw == nil { // the stored value was the JSON literal null
			raw = map[string]json.RawMessage{}
		}
	}
	for key, value := range map[string]string{"runtimeTarget": target, "runtimeTargetCandidate": candidate} {
		if value == "" {
			delete(raw, key)
			continue
		}
		enc, err := json.Marshal(value)
		if err != nil {
			return false, err
		}
		raw[key] = enc
	}
	if target != "" {
		// A recorded target supersedes the pending one (ptone/scion#7251).
		delete(raw, runtimeTargetPendingKey)
	}
	updated, err := json.Marshal(raw)
	if err != nil {
		return false, err
	}
	if setRuntimeTargetHook != nil {
		setRuntimeTargetHook(ctx, tx, uid)
	}
	n, err := tx.Agent.Update().
		Where(
			agent.IDEQ(uid),
			agent.DeletedAtIsNil(),
			agent.StateVersionEQ(expectedVersion),
			appliedConfigUnchanged(row.AppliedConfig),
		).
		SetAppliedConfig(string(updated)).
		Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	if n == 0 {
		return false, nil
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// setAgentNativeCloudRunAttempts bounds the retries of SetAgentNativeCloudRun
// when the applied config changes between its read and its write.
const setAgentNativeCloudRunAttempts = 5

// SetAgentNativeCloudRun implements store.AgentStore. See the interface for
// the contract. It edits only the nativeCloudRun key in the raw applied
// config JSON, conditional on the stored applied config being the same as
// when it was read (with the row locked where the dialect supports it).
func (s *AgentStore) SetAgentNativeCloudRun(ctx context.Context, id string, native bool) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	for attempt := 0; attempt < setAgentNativeCloudRunAttempts; attempt++ {
		done, err := s.setAgentNativeCloudRunOnce(ctx, uid, id, native)
		if err != nil || done {
			return err
		}
	}
	return fmt.Errorf("set native Cloud Run flag for agent %s: applied config kept changing", id)
}

func (s *AgentStore) setAgentNativeCloudRunOnce(ctx context.Context, uid uuid.UUID, id string, native bool) (bool, error) {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	q := tx.Agent.Query().Where(agent.IDEQ(uid), agent.DeletedAtIsNil())
	if s.usesRowLocks() {
		q = q.ForUpdate()
	}
	row, err := q.Select(agent.FieldAppliedConfig).Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return false, store.ErrNotFound
		}
		return false, mapError(err)
	}
	raw := map[string]json.RawMessage{}
	if row.AppliedConfig != "" {
		if err := json.Unmarshal([]byte(row.AppliedConfig), &raw); err != nil {
			return false, fmt.Errorf("set native Cloud Run flag for agent %s: %w", id, err)
		}
		if raw == nil { // the stored value was the JSON literal null
			raw = map[string]json.RawMessage{}
		}
	}
	// Already as asked: recorded means the key holds the boolean true
	// (rowNativeCloudRun); not recorded means the key is absent.
	_, present := raw[nativeCloudRunKey]
	recorded := bytes.Equal(bytes.TrimSpace(raw[nativeCloudRunKey]), []byte("true"))
	if (native && recorded) || (!native && !present) {
		return true, nil
	}
	if native {
		raw[nativeCloudRunKey] = json.RawMessage("true")
	} else {
		delete(raw, nativeCloudRunKey)
	}
	updated, err := json.Marshal(raw)
	if err != nil {
		return false, err
	}
	n, err := tx.Agent.Update().
		Where(
			agent.IDEQ(uid),
			agent.DeletedAtIsNil(),
			appliedConfigUnchanged(row.AppliedConfig),
		).
		SetAppliedConfig(string(updated)).
		Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	if n == 0 {
		return false, nil
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// stalledExcluded lists the activities that disqualify a running agent from
// being marked "stalled" (terminal, already-stalled, or intentionally waiting).
// harness_error is excluded too: the harness already reported why it is not
// making progress, and that reason must not be replaced by a stall. It is
// not in staleOfflineExcluded: when heartbeats stop, offline is the truth.
var stalledExcluded = []string{"completed", "limits_exceeded", "blocked", "idle", "stalled", "offline", "waiting_for_input", string(state.ActivityHarnessError), string(state.ActivityQuotaExhausted), string(state.ActivityDegenerateOutput)}

// MarkStalledAgents marks running agents whose last activity event predates
// the applicable cutoff (cutoffs.Thinking for activity "thinking",
// cutoffs.Activity for every other included activity) while their heartbeat is
// still recent (>= heartbeatRecency) as stalled, preserving the prior activity
// in stalled_from_activity. An agent whose container reported stall-suppressing
// live work since the applicable cutoff is left alone (ptone/scion#7855): a
// long tool call or a background job doing CPU work is not a hang.
func (s *AgentStore) MarkStalledAgents(ctx context.Context, cutoffs store.StallCutoffs, heartbeatRecency time.Time) ([]store.Agent, error) {
	useLock := s.usesRowLocks()

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now()

	q := tx.Agent.Query().Where(
		agent.LastActivityEventNotNil(),
		agent.LastSeenNotNil(),
		agent.LastSeenGTE(heartbeatRecency),
		agent.PhaseEQ("running"),
		agent.ActivityNotIn(stalledExcluded...),
		agent.Or(
			agent.And(
				agent.ActivityNEQ(string(state.ActivityThinking)),
				agent.LastActivityEventLT(cutoffs.Activity),
				agent.Or(agent.LastLiveWorkAtIsNil(), agent.LastLiveWorkAtLT(cutoffs.Activity)),
			),
			agent.And(
				agent.ActivityEQ(string(state.ActivityThinking)),
				agent.LastActivityEventLT(cutoffs.Thinking),
				agent.Or(agent.LastLiveWorkAtIsNil(), agent.LastLiveWorkAtLT(cutoffs.Thinking)),
			),
		),
	)
	if useLock {
		q = q.ForUpdate()
	}
	candidates, err := q.All(ctx)
	if err != nil {
		return nil, err
	}

	obs := s.lifecycle.load()
	updated := make([]store.Agent, 0, len(candidates))
	for _, a := range candidates {
		var before *store.Agent
		if obs != nil {
			before = entAgentToStore(a)
		}
		prevActivity := a.Activity
		noHookSinceStart := stalledWithoutHookSinceStart(a)
		upd := tx.Agent.UpdateOneID(a.ID).
			SetStalledFromActivity(prevActivity).
			SetActivity("stalled").
			SetUpdated(now)
		if noHookSinceStart {
			upd.SetMessage(state.StalledNoHookActivityHint)
		}
		stampActivitySince(upd.Mutation(), a.Phase, prevActivity, now)
		if err := upd.Exec(ctx); err != nil {
			return nil, err
		}
		a.StalledFromActivity = prevActivity
		a.Activity = "stalled"
		if noHookSinceStart {
			a.Message = state.StalledNoHookActivityHint
		}
		a.ActivitySince = &now
		a.Updated = now
		after := entAgentToStore(a)
		if obs != nil {
			if err := observeAgentWrite(ctx, obs, tx.Client(), tx, store.AgentWrite{
				Op:     store.AgentWriteStatus,
				Before: before,
				After:  after,
				Now:    now,
			}); err != nil {
				return nil, err
			}
		}
		updated = append(updated, *after)
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return updated, nil
}

// startupActivityTimestampSlack bounds |last_activity_event - started_at| when
// started_at was formatted at RFC3339 second resolution by the container while
// last_activity_event was stamped at nanosecond resolution by the Hub in the
// same start status update.
const startupActivityTimestampSlack = 2 * time.Second

// stalledWithoutHookSinceStart reports whether candidate row a is stalling
// without having reported any harness hook event since start (ptone/scion#4556).
//
// At startup, sciontool init reports initializing/"Agent started" (setting
// started_at) and watchHarnessReady transitions to working with either
// "Harness started" (settle mode) or "Harness readiness not confirmed by
// deadline; assuming ready" (hook-mode timeout when no ready hook fired).
// Every harness hook event updates activity and/or replaces message (e.g.
// "Session started", "Processing", "Executing: ...", "Ready"), so an agent
// still at initializing, at working with one of those init-only startup
// messages, or at working with an empty message whose last_activity_event
// has not moved past started_at has never reported a hook event since start.
func stalledWithoutHookSinceStart(a *ent.Agent) bool {
	if a.CurrentTurns > 0 || a.CurrentModelCalls > 0 {
		return false
	}
	switch state.Activity(a.Activity) {
	case state.ActivityInitializing:
		return true
	case state.ActivityWorking:
		if state.IsPreHookStartupMessage(a.Message) {
			return true
		}
		if a.Message == "" && a.StartedAt != nil && a.LastActivityEvent != nil {
			diff := a.LastActivityEvent.Sub(*a.StartedAt)
			if diff < 0 {
				diff = -diff
			}
			return diff <= startupActivityTimestampSlack
		}
		return false
	default:
		return false
	}
}

// entTxStoreNow reads the store clock inside an *ent.Tx, following storeNow
// (launch_store.go): Postgres executes "SELECT now()" on tx's connection so
// preconditions compare against the database transaction's clock; SQLite
// (single-process) uses time.Now().
func entTxStoreNow(ctx context.Context, tx *ent.Tx, isPostgres bool) (time.Time, error) {
	if !isPostgres {
		return time.Now(), nil
	}
	var rows entsql.Rows
	if err := tx.Client().Driver().Query(ctx, "SELECT now()", []any{}, &rows); err != nil {
		return time.Time{}, fmt.Errorf("agent store: SELECT now(): %w", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return time.Time{}, fmt.Errorf("agent store: SELECT now(): %w", err)
		}
		return time.Time{}, fmt.Errorf("agent store: SELECT now(): no row")
	}
	var now time.Time
	if err := rows.Scan(&now); err != nil {
		return time.Time{}, fmt.Errorf("agent store: SELECT now(): %w", err)
	}
	return now, nil
}

// ListIdleSuspendCandidates implements store.AgentStore.
func (s *AgentStore) ListIdleSuspendCandidates(ctx context.Context, cutoff, heartbeatRecency, liveWorkCutoff, backoffCutoff time.Time, after *store.IdleSuspendCursor, limit int, excludeNeverSuspend bool) ([]store.Agent, error) {
	q := s.client.Agent.Query().Where(
		agent.DeletedAtIsNil(),
		agent.PhaseEQ(string(state.PhaseRunning)),
		agent.ActivityIn(state.SuspendEligibleActivities()...),
		agent.ActivitySinceNotNil(),
		agent.ActivitySinceLT(cutoff.UTC()),
		agent.LastSeenNotNil(),
		agent.LastSeenGTE(heartbeatRecency.UTC()),
		agent.Or(
			agent.LastLiveProcessAtIsNil(),
			agent.LastLiveProcessAtLT(liveWorkCutoff.UTC()),
		),
		agent.Or(
			agent.LastDeliveryAtIsNil(),
			agent.LastDeliveryAtLT(cutoff.UTC()),
		),
		agent.Or(
			agent.LastAttachedAtIsNil(),
			agent.LastAttachedAtLT(cutoff.UTC()),
		),
	)
	if excludeNeverSuspend {
		q = q.Where(agent.SuspendPolicyNEQ(agent.SuspendPolicyNever))
	}
	if !backoffCutoff.IsZero() {
		q = q.Where(agent.Or(
			agent.IdleSuspendClaimUntilIsNil(),
			agent.IdleSuspendClaimUntilLT(backoffCutoff.UTC()),
		))
	}
	if after != nil {
		afterUID, err := parseUUID(after.ID)
		if err != nil {
			return nil, err
		}
		ts := after.ActivitySince.UTC()
		q = q.Where(agent.Or(
			agent.ActivitySinceGT(ts),
			agent.And(
				agent.ActivitySinceEQ(ts),
				agent.IDGT(afterUID),
			),
		))
	}
	q = q.Order(
		ent.Asc(agent.FieldActivitySince),
		ent.Asc(agent.FieldID),
	)
	if limit > 0 {
		q = q.Limit(limit)
	}
	rows, err := q.All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]store.Agent, len(rows))
	for i, a := range rows {
		out[i] = *entAgentToStore(a)
	}
	return out, nil
}

// --- helpers ---

// isTerminalActivity reports whether the activity is a terminal/sticky state
// that a non-terminal status report must not overwrite on a stopped agent.
func isTerminalActivity(activity string) bool {
	return strings.EqualFold(activity, "crashed") || strings.EqualFold(activity, "limits_exceeded")
}

// marshalAppliedConfig serializes the applied-config document to JSON text,
// returning "" for a nil config so the column is left empty.
//
// This is the DB-persistence path, not a response surface: it deliberately
// bypasses AgentAppliedConfig's own MarshalJSON (which hides Env unless
// ResponseView has been called -- see pkg/store/models.go) via a local alias
// type, so every field including Env round-trips to the column exactly as
// held in memory. The response-side gate only ever applies to what an HTTP
// handler serializes back to a caller, never to what gets written to the DB.
func marshalAppliedConfig(cfg *store.AgentAppliedConfig) string {
	if cfg == nil {
		return ""
	}
	type rawAppliedConfig store.AgentAppliedConfig
	data, err := json.Marshal((*rawAppliedConfig)(cfg))
	if err != nil {
		return ""
	}
	return string(data)
}

// harnessConfigOf extracts the top-level harness-config name from cfg, or ""
// if cfg is nil or has none set. This is the single value CreateAgent and
// UpdateAgent write into the harness_config shadow column (see its doc in
// pkg/ent/schema/agent.go) — kept as its own function so both call sites
// derive it identically and cannot drift (ptone/scion#2146). Both call
// sites write this value UNCONDITIONALLY, including "", rather than
// skipping the write or clearing the column to NULL when it's empty — NULL
// is reserved to mean "never written by a binary that knows this column
// exists".
func harnessConfigOf(cfg *store.AgentAppliedConfig) string {
	if cfg == nil {
		return ""
	}
	return cfg.HarnessConfig
}

// isShellEntAgent reports whether the stored ent.Agent uses the reserved
// built-in "shell" harness config.
//
// The indexed harness_config shadow column (populated unconditionally from
// AppliedConfig.HarnessConfig via harnessConfigOf on CreateAgent and
// UpdateAgent) is the authoritative store-level source, matching
// pkg/hub.isShellAgent without raw-decoding applied_config JSON.
func isShellEntAgent(a *ent.Agent) bool {
	return a != nil && a.HarnessConfig == config.ShellHarnessConfigName
}

// parseTimeString parses a status update's started_at string, accepting the
// RFC3339 forms the legacy store persisted. It reports false when the value is
// unparseable so the caller leaves the field unchanged.
func parseTimeString(s string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// parseUUIDList parses a list of string UUIDs, silently skipping any that are
// malformed (mirroring the lenient handling of the legacy IN (...) filters).
func parseUUIDList(ids []string) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if uid, err := uuid.Parse(id); err == nil {
			out = append(out, uid)
		}
	}
	return out
}

// FindOrphanedAgents returns non-terminal agents whose RuntimeBrokerID
// references a broker that is offline or does not exist. Agents assigned to
// currentBrokerID are excluded so that a running multi-broker setup does not
// have its agents reassigned.
func (s *AgentStore) FindOrphanedAgents(ctx context.Context, currentBrokerID string) ([]*store.Agent, error) {
	parsedID, parseErr := uuid.Parse(currentBrokerID)
	if parseErr != nil {
		return nil, fmt.Errorf("invalid currentBrokerID %q: %w", currentBrokerID, parseErr)
	}

	// A flat Runtime Broker never adopts orphans.
	if flat, err := s.isFlatRuntimeBroker(ctx, parsedID); err != nil {
		return nil, err
	} else if flat {
		return nil, nil
	}

	// Collect IDs of all online brokers (excluding the current one, which may
	// not be stamped online yet during startup).
	onlineBrokers, err := s.client.RuntimeBroker.Query().
		Where(
			runtimebroker.StatusEQ(store.BrokerStatusOnline),
			runtimebroker.IDNEQ(parsedID),
		).
		Select(runtimebroker.FieldID).
		All(ctx)
	if err != nil {
		return nil, err
	}

	// Build the set of broker IDs whose agents must NOT be touched:
	// the current broker + every online remote broker.
	excludeIDs := make([]string, 0, len(onlineBrokers)+1)
	excludeIDs = append(excludeIDs, currentBrokerID)
	for _, b := range onlineBrokers {
		excludeIDs = append(excludeIDs, b.ID.String())
	}
	// Agents on flat Runtime Brokers are never orphan candidates. The IDs
	// are collected in Go (runtime_brokers.id is a UUID column and
	// agents.runtime_broker_id a string). A missing broker row counts as
	// legacy, so agents of a deleted legacy Runtime Broker stay eligible.
	flatIDs, err := s.flatRuntimeBrokerIDs(ctx)
	if err != nil {
		return nil, err
	}
	excludeIDs = append(excludeIDs, flatIDs...)

	// Terminal phases: agents in these states should not be reassigned.
	terminalPhases := []string{"stopped", "error", "halted"}

	rows, err := s.client.Agent.Query().
		Where(
			agent.RuntimeBrokerIDNotIn(excludeIDs...),
			agent.RuntimeBrokerIDNEQ(""),        // Must have a broker assignment
			agent.PhaseNotIn(terminalPhases...), // Not in a terminal state
			agent.DeletedAtIsNil(),              // Not soft-deleted
			agent.PinnedRuntimeBrokerIDIsNil(),  // Never move a pinned agent
		).
		All(ctx)
	if err != nil {
		return nil, err
	}

	agents := make([]*store.Agent, 0, len(rows))
	for _, a := range rows {
		sa := entAgentToStore(a)
		agents = append(agents, sa)
	}
	return agents, nil
}

// ReassignAgentsToBroker bulk-updates the RuntimeBrokerID of the given agents
// to the specified broker ID. Returns the number of agents actually updated.
func (s *AgentStore) ReassignAgentsToBroker(ctx context.Context, agents []*store.Agent, brokerID string) (int, error) {
	if len(agents) == 0 {
		return 0, nil
	}

	ids := make([]uuid.UUID, 0, len(agents))
	for _, a := range agents {
		uid, err := uuid.Parse(a.ID)
		if err != nil {
			continue
		}
		ids = append(ids, uid)
	}
	if len(ids) == 0 {
		return 0, nil
	}

	// Agents are never bulk-moved onto a flat Runtime Broker.
	if destUID, err := uuid.Parse(brokerID); err == nil {
		flat, err := s.isFlatRuntimeBroker(ctx, destUID)
		if err != nil {
			return 0, err
		}
		if flat {
			return 0, store.ErrFlatRuntimeBrokerReassign
		}
	}

	affected, err := s.client.Agent.Update().
		Where(agent.IDIn(ids...), agent.PinnedRuntimeBrokerIDIsNil()).
		SetRuntimeBrokerID(brokerID).
		Save(ctx)
	if err != nil {
		return 0, err
	}
	return affected, nil
}

// ReassignProjectBroker updates projects whose DefaultRuntimeBrokerID matches
// oldBrokerID to point to newBrokerID. It applies the same multi-broker safety
// guard as FindOrphanedAgents: the old broker must be offline or missing — if
// it is still online, no projects are updated (it's a legitimate remote
// broker). Returns the number of projects updated.
func (s *AgentStore) ReassignProjectBroker(ctx context.Context, oldBrokerID, newBrokerID string) (int, error) {
	if oldBrokerID == newBrokerID {
		return 0, nil
	}

	// A project default is never repointed to or from a flat Runtime
	// Broker. A missing row counts as legacy.
	for _, id := range []string{oldBrokerID, newBrokerID} {
		uid, err := uuid.Parse(id)
		if err != nil {
			continue
		}
		flat, err := s.isFlatRuntimeBroker(ctx, uid)
		if err != nil {
			return 0, err
		}
		if flat {
			return 0, nil
		}
	}

	// Safety guard: check if the old broker is still online. If so, it is a
	// legitimate remote broker and its projects must not be touched.
	oldUID, err := uuid.Parse(oldBrokerID)
	if err != nil {
		return 0, fmt.Errorf("invalid oldBrokerID %q: %w", oldBrokerID, err)
	}

	oldBroker, err := s.client.RuntimeBroker.Query().
		Where(runtimebroker.IDEQ(oldUID)).
		Select(runtimebroker.FieldStatus).
		Only(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return 0, err
	}
	if err == nil && oldBroker.Status == store.BrokerStatusOnline {
		// Old broker is still online — do not reassign its projects.
		return 0, nil
	}

	affected, err := s.client.Project.Update().
		Where(project.DefaultRuntimeBrokerIDEQ(oldBrokerID)).
		SetDefaultRuntimeBrokerID(newBrokerID).
		Save(ctx)
	if err != nil {
		return 0, err
	}
	return affected, nil
}

// AggregateAgentHealth computes health-oriented counts via GROUP BY queries
// instead of loading full agent records:
//  1. COUNT(*) GROUP BY phase, activity → ByPhase, Total, Considered,
//     Errored and each problem group's true count
//  2. COUNT(*) GROUP BY runtime_broker_id, phase, activity → ByBroker
//  3. one capped SELECT per problem group for its references
//
// Nothing here reads activity "stalled": stalls are not a health signal.
func (s *AgentStore) AggregateAgentHealth(ctx context.Context) (*store.AgentHealthAggregate, error) {
	result := &store.AgentHealthAggregate{
		ByPhase:  make(map[string]int),
		ByBroker: make(map[string]store.AgentBrokerCounts),
	}

	// 1. Fleet-wide counts by phase and activity (non-deleted only).
	var stateCounts []struct {
		Phase    string `json:"phase"`
		Activity string `json:"activity"`
		Count    int    `json:"count"`
	}
	err := s.client.Agent.Query().
		Where(agent.DeletedAtIsNil()).
		GroupBy(agent.FieldPhase, agent.FieldActivity).
		Aggregate(ent.Count()).
		Scan(ctx, &stateCounts)
	if err != nil {
		return nil, fmt.Errorf("aggregate agent state counts: %w", err)
	}
	for _, sc := range stateCounts {
		result.ByPhase[sc.Phase] += sc.Count
		result.Total += sc.Count
		if sc.Phase == string(state.PhaseStopped) {
			continue
		}
		result.Considered += sc.Count
		// A halted agent needs attention like one in error: the platform
		// ended a run that should still be running.
		problemPhase := sc.Phase == string(state.PhaseError) || sc.Phase == string(state.PhaseHalted)
		if problemPhase || sc.Activity == string(state.ActivityCrashed) {
			result.Errored += sc.Count
		}
		if problemPhase {
			result.ErrorPhase.Count += sc.Count
		}
		switch sc.Activity {
		case string(state.ActivityCrashed):
			result.Crashed.Count += sc.Count
		case string(state.ActivityOffline):
			result.Offline.Count += sc.Count
		}
	}

	// 2. Per-broker running and needing-attention tallies.
	var brokerCounts []struct {
		BrokerID string `json:"runtime_broker_id"`
		Phase    string `json:"phase"`
		Activity string `json:"activity"`
		Count    int    `json:"count"`
	}
	err = s.client.Agent.Query().
		Where(agent.DeletedAtIsNil(), agent.RuntimeBrokerIDNEQ("")).
		GroupBy(agent.FieldRuntimeBrokerID, agent.FieldPhase, agent.FieldActivity).
		Aggregate(ent.Count()).
		Scan(ctx, &brokerCounts)
	if err != nil {
		return nil, fmt.Errorf("aggregate broker counts: %w", err)
	}
	for _, bc := range brokerCounts {
		if bc.BrokerID == "" {
			continue
		}
		entry := result.ByBroker[bc.BrokerID]
		if bc.Phase == string(state.PhaseRunning) {
			entry.Running += bc.Count
		}
		if agentNeedsAttention(bc.Phase, bc.Activity) {
			entry.Attention += bc.Count
		}
		result.ByBroker[bc.BrokerID] = entry
	}

	// 3. Capped references per problem group. Only query a group that has
	// members.
	notStopped := agent.Or(agent.PhaseNEQ(string(state.PhaseStopped)), agent.PhaseIsNil())
	groups := []struct {
		kind  string
		group *store.AgentProblemGroup
		where []predicate.Agent
	}{
		{"errored", &result.ErrorPhase, []predicate.Agent{agent.PhaseIn(string(state.PhaseError), string(state.PhaseHalted))}},
		{"crashed", &result.Crashed, []predicate.Agent{agent.ActivityEQ(string(state.ActivityCrashed)), notStopped}},
		{"offline", &result.Offline, []predicate.Agent{agent.ActivityEQ(string(state.ActivityOffline)), notStopped}},
	}
	for _, g := range groups {
		if g.group.Count == 0 {
			continue
		}
		refs, err := s.agentHealthRefs(ctx, g.where...)
		if err != nil {
			return nil, fmt.Errorf("query %s agents: %w", g.kind, err)
		}
		g.group.Refs = refs
	}

	return result, nil
}

// agentNeedsAttention reports whether an agent in this phase and activity
// needs an operator: phase error or halted, or activity crashed or offline
// outside phase stopped. Activity stalled never counts.
func agentNeedsAttention(phase, activity string) bool {
	if phase == string(state.PhaseError) || phase == string(state.PhaseHalted) {
		return true
	}
	if phase == string(state.PhaseStopped) {
		return false
	}
	return activity == string(state.ActivityCrashed) || activity == string(state.ActivityOffline)
}

// agentHealthRefs returns up to store.AgentHealthRefCap non-deleted agents
// matching where, most recently updated first (ID breaks ties so the list is
// stable across polls), reading only the reference columns.
func (s *AgentStore) agentHealthRefs(ctx context.Context, where ...predicate.Agent) ([]store.AgentHealthRef, error) {
	rows, err := s.client.Agent.Query().
		Where(append([]predicate.Agent{agent.DeletedAtIsNil()}, where...)...).
		Order(agent.ByUpdated(entsql.OrderDesc()), agent.ByID()).
		Select(agent.FieldID, agent.FieldName, agent.FieldProjectID, agent.FieldRuntimeBrokerID).
		Limit(store.AgentHealthRefCap).
		All(ctx)
	if err != nil {
		return nil, err
	}
	refs := make([]store.AgentHealthRef, 0, len(rows))
	for _, a := range rows {
		refs = append(refs, store.AgentHealthRef{
			ID:        a.ID.String(),
			Name:      a.Name,
			ProjectID: a.ProjectID.String(),
			BrokerID:  a.RuntimeBrokerID,
		})
	}
	return refs, nil
}

// setAgentRunIDAttempts bounds SetAgentRunID's read-then-swap loop. Each
// retry means another writer changed run_id between the read and the
// swap; a handful of retries absorbs any realistic contention.
const setAgentRunIDAttempts = 8

// SetAgentRunID implements store.AgentStore.SetAgentRunID. It reads the
// current value and swaps it under a compare-and-swap, retrying if another
// writer got in between, so the returned previous value is exactly the one
// this write replaced. The compare-and-swap needs no row lock, and so works
// the same on every dialect; a transaction is used only to create a
// credential together with the swap.
//
// The same write appends the replaced run to previous_run_ids
// (store.AppendPreviousRunID, ptone/scion#3097): until the new run settles,
// the replaced run's runtime entry may still exist, and a delete must name
// it too. The swap is keyed on run_id only, so a concurrent settle that
// cleared the list without changing run_id can see it rewritten with the
// runs it cleared; that costs a later delete an extra 404, never a missed
// run.
//
// The swap also requires that no delete holds the row (runIDWritable), and
// a row that a delete holds returns store.ErrDeleteInProgress. The delete
// claim is itself a single-row write, so the database orders the two: a
// claim that lands first refuses this write, and one that lands after it
// snapshots the new run ID (ptone/scion#2550 P1 round 3).
func (s *AgentStore) SetAgentRunID(ctx context.Context, agentID, runID string, cred *store.AgentCredential) (string, error) {
	uid, err := parseUUID(agentID)
	if err != nil {
		return "", err
	}
	for attempt := 0; attempt < setAgentRunIDAttempts; attempt++ {
		previous, written, err := s.setAgentRunIDOnce(ctx, uid, agentID, runID, cred)
		if err != nil {
			return "", err
		}
		if written {
			return previous, nil
		}
	}
	return "", fmt.Errorf("agent store: run_id for agent %s kept changing; giving up after %d attempts", agentID, setAgentRunIDAttempts)
}

// runIDStoreNow returns the store clock for stamping run_id_updated_at,
// matching the clock source used by start_claim_at (Postgres SELECT now(),
// SQLite wall clock) at claimTimeResolution so timestamps compare identically
// across both backends (ptone/scion#7271).
func (s *AgentStore) runIDStoreNow(ctx context.Context) (time.Time, error) {
	var (
		now time.Time
		err error
	)
	if s.storeNow != nil {
		now, err = s.storeNow(ctx)
	} else {
		now, err = s.driverStoreNow(ctx)
	}
	if err != nil {
		return time.Time{}, err
	}
	return claimTime(now), nil
}

// runIDStamp is store.RunIDStamp for row (which must have the start claim
// fields selected) at store time now. Callers pass any positive beyond skew
// to warnRunIDStampBeyondCap once the swap applies.
func runIDStamp(row *ent.Agent, now time.Time) (time.Time, time.Duration) {
	held := startClaimHeld(row)
	return store.RunIDStamp(now, held, store.StartClaimKind(row.StartClaimKind), row.StartClaimAt)
}

func warnRunIDStampBeyondCap(beyond time.Duration) {
	if beyond > 0 {
		slog.Warn("restart window: start claim time is ahead of the hub clock beyond the cap; using the hub clock",
			"skew_seconds", int64(beyond/time.Second))
	}
}

// setAgentRunIDOnce is one read-then-swap attempt of SetAgentRunID.
// written is false, with nothing recorded, when run_id changed between the
// read and the swap. The read is outside any transaction (the swap is a
// compare-and-swap on run_id); the swap and the creation of cred (when
// non-nil) commit together.
func (s *AgentStore) setAgentRunIDOnce(ctx context.Context, uid uuid.UUID, agentID, runID string, cred *store.AgentCredential) (previous string, written bool, err error) {
	row, err := s.client.Agent.Query().
		Where(agent.IDEQ(uid)).
		Select(agent.FieldRunID, agent.FieldPreviousRunIds, agent.FieldDeletedAt, agent.FieldDeletionState, agent.FieldDeletionLeaseAt,
			agent.FieldStartClaimID, agent.FieldStartClaimKind, agent.FieldStartClaimAt).
		Only(ctx)
	if err != nil {
		return "", false, mapError(err)
	}
	now := time.Now()
	if row.DeletedAt != nil || store.DeletionHoldsRow(row.DeletionState, row.DeletionLeaseAt, now) {
		return "", false, store.ErrDeleteInProgress
	}
	if s.afterRunIDRead != nil {
		s.afterRunIDRead(agentID)
	}
	prevList, dropped := store.AppendPreviousRunID(row.PreviousRunIds, row.RunID, runID)
	// The stamp is computed outside the swap; any beyond-the-cap warning is
	// logged only once the swap applies (n > 0) so retries do not repeat it.
	// Uses the store clock (same source as start_claim_at) so a Hub clock
	// ahead of the database clock cannot push run_id_updated_at past a
	// subsequent restart claim (ptone/scion#7271).
	var (
		stamp  time.Time
		beyond time.Duration
	)
	if runID != row.RunID {
		storeTime, err := s.runIDStoreNow(ctx)
		if err != nil {
			return "", false, err
		}
		stamp, beyond = runIDStamp(row, storeTime)
	}
	swap := func(c *ent.AgentClient) (int, error) {
		upd := c.Update().
			Where(agent.IDEQ(uid), agent.RunIDEQ(row.RunID), runIDWritable(now)).
			SetRunID(runID)
		if runID != row.RunID {
			upd = upd.SetRunIDUpdatedAt(stamp.UTC())
			if runID != "" {
				upd = upd.ClearReportedRuntime().ClearReportedImageDigest().ClearStartupWarnings()
			}
		}
		if len(prevList) > 0 {
			upd = upd.SetPreviousRunIds(prevList)
		} else {
			upd = upd.ClearPreviousRunIds()
		}
		return upd.Save(ctx)
	}
	runAttrCfg := s.runAttribution.load()
	priorRunID := row.RunID
	if runID == row.RunID {
		priorRunID = ""
	}
	var n int
	switch obs := s.lifecycle.load(); {
	case obs != nil:
		// Observed: the swap (and the credential + run_attribution) commit
		// together with the lifecycle cursor (design 2.4a step 0, run_mint).
		// Errors keep the unobserved path's classes (review r1 O5): a swap
		// error is returned as is; a credential failure, or any failure
		// after the credential was created (the observer, the commit), rolls
		// the credential back and wraps store.ErrCredentialNotRecorded.
		credCreated := false
		n, err = s.observedAgentWrite(ctx, obs, uid, store.AgentWriteRunID,
			store.AgentWriteHints{Kind: store.WriteKindRunMint}, func(c *ent.Client) (int, error) {
				n, err := swap(c.Agent)
				if err != nil || n == 0 {
					return n, mapError(err)
				}
				if runAttrCfg != nil {
					if err := ensureRunAttributionForAgentTx(ctx, c, uid, runID, priorRunID, runAttrCfg.HubID, "", s.trajectoryCapture.load(), s.beforeRunAttributionInsert); err != nil {
						return 0, err
					}
				}
				if cred == nil {
					return n, nil
				}
				cred.RunID = runID
				if err := createAgentCredential(ctx, c.AgentCredential, cred); err != nil {
					cred.ID = ""
					return 0, fmt.Errorf("%w: %w", store.ErrCredentialNotRecorded, err)
				}
				credCreated = true
				return n, nil
			})
		if err != nil {
			if credCreated && !errors.Is(err, store.ErrCredentialNotRecorded) {
				cred.ID = ""
				err = fmt.Errorf("%w: %w", store.ErrCredentialNotRecorded, err)
			}
			return "", false, err
		}
	case cred == nil && runAttrCfg == nil:
		n, err = swap(s.client.Agent)
		if err != nil {
			return "", false, mapError(err)
		}
	case cred == nil:
		// runAttrCfg != nil: commit the run_id swap and run_attribution row atomically.
		n, err = s.swapWithRunAttribution(ctx, swap, uid, runID, priorRunID, runAttrCfg.HubID, "")
		if err != nil {
			return "", false, err
		}
	default:
		n, err = s.swapWithCredential(ctx, swap, uid, runID, priorRunID, cred, runAttrCfg)
		if err != nil {
			return "", false, err
		}
	}
	if n == 0 {
		return "", false, nil
	}
	warnRunIDStampBeyondCap(beyond)
	if len(dropped) > 0 {
		slog.Warn("agent store: too many unsettled runs; no longer tracking the oldest",
			"agent_id", agentID, "dropped_run_ids", dropped, "cap", store.MaxPreviousRunIDs)
	}
	return row.RunID, true, nil
}

// swapWithRunAttribution runs swap and, when it updated the row, inserts the
// immutable run_attribution row for runID in the same transaction.
func (s *AgentStore) swapWithRunAttribution(ctx context.Context, swap func(*ent.AgentClient) (int, error), uid uuid.UUID, runID, priorRunID, hubID, overrideLaunchID string) (int, error) {
	if s.inTx {
		n, err := swap(s.client.Agent)
		if err != nil || n == 0 {
			return n, mapError(err)
		}
		if err := ensureRunAttributionForAgentTx(ctx, s.client, uid, runID, priorRunID, hubID, overrideLaunchID, s.trajectoryCapture.load(), s.beforeRunAttributionInsert); err != nil {
			return 0, err
		}
		return n, nil
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	n, err := swap(tx.Agent)
	if err != nil {
		_ = tx.Rollback()
		return 0, mapError(err)
	}
	if n == 0 {
		_ = tx.Rollback()
		return 0, nil
	}
	if err := ensureRunAttributionForAgentTx(ctx, tx.Client(), uid, runID, priorRunID, hubID, overrideLaunchID, s.trajectoryCapture.load(), s.beforeRunAttributionInsert); err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, mapError(err)
	}
	return n, nil
}

// swapWithCredential runs swap and, when it updated the row, creates cred
// (with RunID set to runID) and optional run_attribution in one transaction.
// On any failure, or when the swap matched no row, nothing is committed and
// cred.ID is left empty. A failure to create cred or to commit wraps
// store.ErrCredentialNotRecorded.
func (s *AgentStore) swapWithCredential(ctx context.Context, swap func(*ent.AgentClient) (int, error), uid uuid.UUID, runID, priorRunID string, cred *store.AgentCredential, runAttrCfg *store.RunAttributionConfig) (int, error) {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	n, err := swap(tx.Agent)
	if err != nil {
		_ = tx.Rollback()
		return 0, mapError(err)
	}
	if n == 0 {
		_ = tx.Rollback()
		return 0, nil
	}
	if runAttrCfg != nil {
		if err := ensureRunAttributionForAgentTx(ctx, tx.Client(), uid, runID, priorRunID, runAttrCfg.HubID, "", s.trajectoryCapture.load(), s.beforeRunAttributionInsert); err != nil {
			_ = tx.Rollback()
			return 0, err
		}
	}
	cred.RunID = runID
	if err := createAgentCredential(ctx, tx.AgentCredential, cred); err != nil {
		_ = tx.Rollback()
		cred.ID = ""
		return 0, fmt.Errorf("%w: %w", store.ErrCredentialNotRecorded, err)
	}
	if err := tx.Commit(); err != nil {
		cred.ID = ""
		return 0, fmt.Errorf("%w: %w", store.ErrCredentialNotRecorded, mapError(err))
	}
	return n, nil
}

// runIDWritable is store.DeletionHoldsRow negated, plus deleted_at IS NULL,
// as a predicate for SetAgentRunID's swap. TestRunIDWritable_MatchesGoPredicate
// keeps the two in step.
func runIDWritable(now time.Time) predicate.Agent {
	return agent.And(
		agent.DeletedAtIsNil(),
		agent.Or(
			agent.DeletionStateIsNil(),
			agent.DeletionStateNotIn(store.DeletionStateDeleting, store.DeletionStateFinalizing, store.DeletionStateHeld),
			agent.And(
				agent.DeletionStateEQ(store.DeletionStateDeleting),
				agent.Or(agent.DeletionLeaseAtIsNil(), agent.DeletionLeaseAtLTE(now)),
			),
		),
	)
}

// SetAgentSSHHostKey implements store.AgentStore.SetAgentSSHHostKey: one
// conditional write, applied only while run_id equals runID, no delete
// holds the row and no key is recorded for runID yet. When it writes
// nothing, a read of the row tells the outcomes apart.
func (s *AgentStore) SetAgentSSHHostKey(ctx context.Context, agentID, runID, publicKey string) (store.SSHHostKeyResult, error) {
	if runID == "" || publicKey == "" {
		return store.SSHHostKeyNotCurrentRun, nil
	}
	uid, err := parseUUID(agentID)
	if err != nil {
		return 0, err
	}
	n, err := s.client.Agent.Update().
		Where(
			agent.IDEQ(uid), agent.RunIDEQ(runID), runIDWritable(time.Now()),
			agent.Or(agent.SSHHostKeyRunIDIsNil(), agent.SSHHostKeyRunIDNEQ(runID)),
		).
		SetSSHHostKey(publicKey).
		SetSSHHostKeyRunID(runID).
		Save(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	if n > 0 {
		return store.SSHHostKeyWritten, nil
	}
	row, err := s.client.Agent.Query().Where(agent.IDEQ(uid), agent.DeletedAtIsNil()).Only(ctx)
	switch {
	case ent.IsNotFound(err):
		return store.SSHHostKeyNotCurrentRun, nil
	case err != nil:
		return 0, mapError(err)
	case row.RunID != runID || row.SSHHostKeyRunID != runID:
		// Another run, or a delete holds the row.
		return store.SSHHostKeyNotCurrentRun, nil
	case row.SSHHostKey == publicKey:
		return store.SSHHostKeyUnchanged, nil
	}
	return store.SSHHostKeyAlreadySet, nil
}

// CompareAndSwapAgentRunID implements store.AgentStore.CompareAndSwapAgentRunID.
// The swap also clears previous_run_ids: the run has settled.
func (s *AgentStore) CompareAndSwapAgentRunID(ctx context.Context, agentID, expectedRunID, newRunID string) (bool, error) {
	return s.swapAgentRunID(ctx, agentID, expectedRunID, newRunID, true, "",
		store.AgentWriteHints{Kind: store.WriteKindRunAdopt, AdoptionSource: store.AdoptionSourceCAS})
}

// RevertAgentRunID implements store.AgentStore.RevertAgentRunID: the same
// swap, leaving previous_run_ids as they are.
func (s *AgentStore) RevertAgentRunID(ctx context.Context, agentID, mintedRunID, previousRunID string) (bool, error) {
	return s.swapAgentRunID(ctx, agentID, mintedRunID, previousRunID, false, "",
		store.AgentWriteHints{Kind: store.WriteKindRunRevert})
}

// AdoptAgentRunID implements store.AgentStore.AdoptAgentRunID: the
// settling swap, refused while a delete holds the row or when run_id
// changed after unchangedSince (run_id_updated_at is checked in the same
// statement as the write). Its adoption_source is the context's
// (store.RunAdoptionSourceFrom): cas for the launch-report settle,
// heartbeat_adopt for the heartbeat adoption.
func (s *AgentStore) AdoptAgentRunID(ctx context.Context, agentID, expectedRunID, newRunID string, unchangedSince time.Time) (bool, error) {
	return s.swapAgentRunID(ctx, agentID, expectedRunID, newRunID, true, "",
		store.AgentWriteHints{Kind: store.WriteKindRunAdopt, AdoptionSource: store.RunAdoptionSourceFrom(ctx)},
		runIDWritable(time.Now()),
		agent.RunIDUpdatedAtNotNil(),
		agent.RunIDUpdatedAtLTE(unchangedSince.UTC()))
}

// SettleLaunchedRun implements store.AgentStore.SettleLaunchedRun:
// AdoptAgentRunID's swap with the launch, launch run, broker, generation
// and reincarnation state also checked in the same statement (WP1 slice 3b,
// ptone/scion#7200), so a newer run, launch, broker, generation or
// in-flight reincarnation that landed after the caller's read refuses it.
// An empty launch, run or broker never settles.
func (s *AgentStore) SettleLaunchedRun(ctx context.Context, agentID string, f store.LaunchSettleFence) (bool, error) {
	if f.LaunchID == "" || f.FromRunID == "" || f.ToRunID == "" || f.BrokerID == "" {
		return false, nil
	}
	return s.swapAgentRunID(ctx, agentID, f.FromRunID, f.ToRunID, true, f.LaunchID,
		store.AgentWriteHints{Kind: store.WriteKindRunAdopt, AdoptionSource: store.AdoptionSourceCAS},
		runIDWritable(time.Now()),
		agent.RunIDUpdatedAtNotNil(),
		agent.RunIDUpdatedAtLTE(f.UnchangedSince.UTC()),
		agent.LaunchIDEQ(f.LaunchID),
		agent.LaunchRunIDEQ(f.FromRunID),
		agent.RuntimeBrokerIDEQ(f.BrokerID),
		agent.GenerationEQ(f.Generation),
		agent.Or(
			agent.ReincarnationStateIsNil(),
			agent.ReincarnationStateIn(store.ReincarnationStateNone, store.ReincarnationStateFailed),
		))
}

// swapAgentRunID swaps run_id from expectedRunID to newRunID, under any
// extra predicates, and reports whether it did. A swap that changes the
// value also sets run_id_updated_at; a same-value swap (a settle) leaves it.
func (s *AgentStore) swapAgentRunID(ctx context.Context, agentID, expectedRunID, newRunID string, clearPrevious bool, launchID string, hints store.AgentWriteHints, extra ...predicate.Agent) (bool, error) {
	uid, err := parseUUID(agentID)
	if err != nil {
		return false, err
	}
	var (
		stamp  time.Time
		beyond time.Duration
	)
	if newRunID != expectedRunID {
		storeTime, err := s.runIDStoreNow(ctx)
		if err != nil {
			return false, err
		}
		// The restart claim, for the stamp (store.RunIDStamp). Read outside
		// the swap: a claim taken after this read uses the same store clock
		// as storeTime, so it is at or after the stamp and leaves that new
		// restart's window open, as it should be (ptone/scion#7271).
		claim, err := s.client.Agent.Query().Where(agent.IDEQ(uid)).
			Select(agent.FieldStartClaimID, agent.FieldStartClaimKind, agent.FieldStartClaimAt).Only(ctx)
		if err != nil && !ent.IsNotFound(err) {
			return false, mapError(err)
		}
		stamp = storeTime
		if claim != nil {
			stamp, beyond = runIDStamp(claim, storeTime)
		}
	}
	write := func(ac *ent.AgentClient) (int, error) {
		upd := ac.Update().
			Where(append([]predicate.Agent{agent.IDEQ(uid), agent.RunIDEQ(expectedRunID)}, extra...)...).
			SetRunID(newRunID)
		if newRunID != expectedRunID {
			upd = upd.SetRunIDUpdatedAt(stamp.UTC())
		}
		if clearPrevious {
			upd = upd.ClearPreviousRunIds()
		}
		n, err := upd.Save(ctx)
		return n, mapError(err)
	}
	runAttrCfg := s.runAttribution.load()
	// Same-value settles (newRunID == expectedRunID) keep the current run and
	// need no attribution write; reverts pass prior_run_id = "" so a restored
	// run never records the failed/reverted run as its prior.
	needAttribution := runAttrCfg != nil && newRunID != "" && newRunID != expectedRunID
	priorRunID := expectedRunID
	if hints.Kind == store.WriteKindRunRevert {
		priorRunID = ""
	}
	var n int
	switch obs := s.lifecycle.load(); {
	case obs != nil:
		n, err = s.observedAgentWrite(ctx, obs, uid, store.AgentWriteRunID, hints,
			func(c *ent.Client) (int, error) {
				n, err := write(c.Agent)
				if err != nil || n == 0 || !needAttribution {
					return n, err
				}
				if err := ensureRunAttributionForAgentTx(ctx, c, uid, newRunID, priorRunID, runAttrCfg.HubID, launchID, s.trajectoryCapture.load(), s.beforeRunAttributionInsert); err != nil {
					return 0, err
				}
				return n, nil
			})
	case needAttribution:
		n, err = s.swapWithRunAttribution(ctx, write, uid, newRunID, priorRunID, runAttrCfg.HubID, launchID)
	default:
		n, err = write(s.client.Agent)
	}
	if err != nil {
		return false, err
	}
	if n > 0 {
		warnRunIDStampBeyondCap(beyond)
	}
	return n > 0, nil
}
