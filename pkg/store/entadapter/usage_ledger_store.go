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
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/meterhealth"
	entproject "github.com/GoogleCloudPlatform/scion/pkg/ent/project"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/runattribution"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/user"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// defaultRunAttributionBackfillPageSize bounds each paged batch in
// BackfillActiveRunAttributions so large fleets do not load all agents into
// memory at once.
const defaultRunAttributionBackfillPageSize = 200

// runAttributionConfigSlot holds the active *store.RunAttributionConfig
// atomically so the Hub can toggle tokenomics.usage_ledger at runtime without
// restarting or locking the run-ID hot path. Shared with transactional copies
// of AgentStore via CompositeStore.newTxStore.
type runAttributionConfigSlot struct {
	v atomic.Pointer[store.RunAttributionConfig]
}

func newRunAttributionConfigSlot() *runAttributionConfigSlot {
	return &runAttributionConfigSlot{}
}

func (slot *runAttributionConfigSlot) load() *store.RunAttributionConfig {
	if slot == nil {
		return nil
	}
	return slot.v.Load()
}

func (slot *runAttributionConfigSlot) store(cfg *store.RunAttributionConfig) {
	if slot == nil {
		return
	}
	if cfg == nil {
		slot.v.Store(nil)
		return
	}
	cp := *cfg
	slot.v.Store(&cp)
}

// SetRunAttributionConfig installs (non-nil) or clears (nil) the atomic
// run_attribution writer configuration on AgentStore.
func (s *AgentStore) SetRunAttributionConfig(cfg *store.RunAttributionConfig) {
	s.runAttribution.store(cfg)
}

// RunAttributionConfigInstalled reports whether atomic run_attribution writes
// are currently active on AgentStore.
func (s *AgentStore) RunAttributionConfigInstalled() bool {
	return s.runAttribution.load() != nil
}

// trajectoryCaptureStateSlot holds the Hub-provided TrajectoryCaptureStateFunc
// atomically so AgentStore and UsageLedgerStore can stamp capture_policy and
// notice_version on newly created run_attribution rows without locking or
// querying the outer store pool inside a transaction.
type trajectoryCaptureStateSlot struct {
	v atomic.Pointer[store.TrajectoryCaptureStateFunc]
}

func newTrajectoryCaptureStateSlot() *trajectoryCaptureStateSlot {
	return &trajectoryCaptureStateSlot{}
}

func (slot *trajectoryCaptureStateSlot) load() store.TrajectoryCaptureStateFunc {
	if slot == nil {
		return nil
	}
	fn := slot.v.Load()
	if fn == nil {
		return nil
	}
	return *fn
}

func (slot *trajectoryCaptureStateSlot) store(fn store.TrajectoryCaptureStateFunc) {
	if slot == nil {
		return
	}
	if fn == nil {
		slot.v.Store(nil)
		return
	}
	cp := fn
	slot.v.Store(&cp)
}

// SetTrajectoryCaptureState installs (non-nil) or clears (nil) the Hub state
// reader used to stamp capture_policy and notice_version on new run_attribution
// rows. Shared between AgentStore and UsageLedgerStore on CompositeStore.
func (c *CompositeStore) SetTrajectoryCaptureState(fn store.TrajectoryCaptureStateFunc) {
	c.AgentStore.trajectoryCapture.store(fn)
}

// UsageLedgerStore implements store.UsageLedgerStore using the Ent ORM.
type UsageLedgerStore struct {
	client                 *ent.Client
	inTx                   bool
	hourlyCoverageRecorded *atomic.Bool
	trajectoryCapture      *trajectoryCaptureStateSlot
}

// NewUsageLedgerStore creates a new Ent-backed UsageLedgerStore.
func NewUsageLedgerStore(client *ent.Client) *UsageLedgerStore {
	return &UsageLedgerStore{
		client:                 client,
		hourlyCoverageRecorded: &atomic.Bool{},
		trajectoryCapture:      newTrajectoryCaptureStateSlot(),
	}
}

var _ store.UsageLedgerStore = (*UsageLedgerStore)(nil)
var _ store.UsageLedgerStore = (*CompositeStore)(nil)

func (s *UsageLedgerStore) usesRowLocks() bool {
	return s.client.Driver().Dialect() == dialect.Postgres
}

// EnsureRunAttribution implements store.UsageLedgerStore.EnsureRunAttribution.
// Returns created=true iff the INSERT ... ON CONFLICT (run_id) DO NOTHING
// statement actually inserted a new row (based on RowsAffected).
func (s *UsageLedgerStore) EnsureRunAttribution(ctx context.Context, attr *store.RunAttribution) (bool, error) {
	if attr == nil || attr.RunID == "" || attr.ProjectID == "" || attr.AgentID == "" {
		return false, fmt.Errorf("%w: run_id, project_id, and agent_id are required", store.ErrInvalidInput)
	}
	return insertRunAttributionOnConflictDoNothing(ctx, s.client, attr)
}

func buildInsertRunAttributionQuery(dialectName string, attr *store.RunAttribution) (string, []any, error) {
	createdAt := attr.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	createdAt = createdAt.UTC().Truncate(time.Microsecond)

	var labelsVal any
	if len(attr.LabelsAtLaunch) > 0 {
		raw, err := json.Marshal(attr.LabelsAtLaunch)
		if err != nil {
			return "", nil, fmt.Errorf("marshal labels_at_launch: %w", err)
		}
		if dialectName == dialect.Postgres {
			labelsVal = entsql.ExprFunc(func(b *entsql.Builder) {
				b.Arg(string(raw)).WriteString("::jsonb")
			})
		} else {
			labelsVal = string(raw)
		}
	}

	query, args := entsql.Dialect(dialectName).
		Insert(runattribution.Table).
		Columns(
			runattribution.FieldID,
			runattribution.FieldLaunchID,
			runattribution.FieldGeneration,
			runattribution.FieldPriorRunID,
			runattribution.FieldHubID,
			runattribution.FieldProjectID,
			runattribution.FieldAgentID,
			runattribution.FieldAgentSlug,
			runattribution.FieldBrokerID,
			runattribution.FieldBillingUserID,
			runattribution.FieldOwnerID,
			runattribution.FieldCreatedBy,
			runattribution.FieldHarness,
			runattribution.FieldHarnessConfig,
			runattribution.FieldTemplate,
			runattribution.FieldHarnessConfigDigest,
			runattribution.FieldTemplateDigest,
			runattribution.FieldHarnessBuild,
			runattribution.FieldLabelsAtLaunch,
			runattribution.FieldMeteringWriterMode,
			runattribution.FieldUsageLiveSource,
			runattribution.FieldCapturePolicy,
			runattribution.FieldNoticeVersion,
			runattribution.FieldBackfillExisting,
			runattribution.FieldLegalHold,
			runattribution.FieldCreatedAt,
		).
		Values(
			attr.RunID,
			attr.LaunchID,
			attr.Generation,
			attr.PriorRunID,
			attr.HubID,
			attr.ProjectID,
			attr.AgentID,
			attr.AgentSlug,
			attr.BrokerID,
			attr.BillingUserID,
			attr.OwnerID,
			attr.CreatedBy,
			attr.Harness,
			attr.HarnessConfig,
			attr.Template,
			attr.HarnessConfigDigest,
			attr.TemplateDigest,
			attr.HarnessBuild,
			labelsVal,
			attr.MeteringWriterMode,
			attr.UsageLiveSource,
			attr.CapturePolicy,
			attr.NoticeVersion,
			attr.BackfillExisting,
			attr.LegalHold,
			createdAt,
		).
		OnConflict(
			entsql.ConflictColumns(runattribution.FieldID),
			entsql.DoNothing(),
		).
		Query()
	return query, args, nil
}

func insertRunAttributionOnConflictDoNothing(ctx context.Context, client *ent.Client, attr *store.RunAttribution) (bool, error) {
	drv := client.Driver()
	query, args, err := buildInsertRunAttributionQuery(drv.Dialect(), attr)
	if err != nil {
		return false, err
	}
	var res sql.Result
	if err := drv.Exec(ctx, query, args, &res); err != nil {
		return false, mapError(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, mapError(err)
	}
	return n > 0, nil
}

// GetRunAttribution implements store.UsageLedgerStore.GetRunAttribution.
func (s *UsageLedgerStore) GetRunAttribution(ctx context.Context, runID string) (*store.RunAttribution, error) {
	if runID == "" {
		return nil, store.ErrNotFound
	}
	row, err := s.client.RunAttribution.Query().
		Where(runattribution.IDEQ(runID)).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entRunAttributionToStore(row), nil
}

// ListRunAttributionsByAgent implements store.UsageLedgerStore.ListRunAttributionsByAgent.
func (s *UsageLedgerStore) ListRunAttributionsByAgent(ctx context.Context, agentID string, limit int) ([]*store.RunAttribution, error) {
	if agentID == "" {
		return nil, fmt.Errorf("%w: agent_id is required", store.ErrInvalidInput)
	}
	q := s.client.RunAttribution.Query().
		Where(runattribution.AgentIDEQ(agentID)).
		Order(ent.Desc(runattribution.FieldCreatedAt), ent.Desc(runattribution.FieldID))
	if limit > 0 {
		q = q.Limit(limit)
	}
	rows, err := q.All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.RunAttribution, len(rows))
	for i, r := range rows {
		out[i] = entRunAttributionToStore(r)
	}
	return out, nil
}

// FillRunAttributionDigests implements store.UsageLedgerStore.FillRunAttributionDigests.
// Each non-empty field in upd is evaluated independently and filled at most once
// (WHERE col IS NULL OR col = ”). An identical retry is a no-op. If one or more
// fields conflict with already-populated values, non-conflicting unset fields are
// still written and committed, conflicting fields are left unchanged, and a
// *store.RunAttributionDigestConflictError (wrapping store.ErrRunAttributionDigestConflict)
// is returned after commit.
func (s *UsageLedgerStore) FillRunAttributionDigests(ctx context.Context, runID string, upd store.RunAttributionDigestUpdate) error {
	if runID == "" {
		return store.ErrNotFound
	}
	run := func(client *ent.Client) ([]string, error) {
		q := client.RunAttribution.Query().Where(runattribution.IDEQ(runID))
		if s.usesRowLocks() {
			q = q.ForUpdate()
		}
		row, err := q.Only(ctx)
		if err != nil {
			return nil, mapError(err)
		}

		var conflictFields []string
		checkField := func(name string, existing, incoming *string) (shouldSet bool) {
			if incoming == nil || *incoming == "" {
				return false
			}
			if existing == nil || *existing == "" {
				return true
			}
			if *existing != *incoming {
				conflictFields = append(conflictFields, name)
			}
			return false
		}

		setHCD := checkField("harness_config_digest", row.HarnessConfigDigest, upd.HarnessConfigDigest)
		setTD := checkField("template_digest", row.TemplateDigest, upd.TemplateDigest)
		setHB := checkField("harness_build", row.HarnessBuild, upd.HarnessBuild)

		if setHCD || setTD || setHB {
			u := client.RunAttribution.Update().Where(runattribution.IDEQ(runID))
			if setHCD {
				u = u.Where(runattribution.Or(
					runattribution.HarnessConfigDigestIsNil(),
					runattribution.HarnessConfigDigestEQ(""),
				)).SetHarnessConfigDigest(*upd.HarnessConfigDigest)
			}
			if setTD {
				u = u.Where(runattribution.Or(
					runattribution.TemplateDigestIsNil(),
					runattribution.TemplateDigestEQ(""),
				)).SetTemplateDigest(*upd.TemplateDigest)
			}
			if setHB {
				u = u.Where(runattribution.Or(
					runattribution.HarnessBuildIsNil(),
					runattribution.HarnessBuildEQ(""),
				)).SetHarnessBuild(*upd.HarnessBuild)
			}
			if _, err := u.Save(ctx); err != nil {
				return nil, mapError(err)
			}
		}
		return conflictFields, nil
	}

	var (
		conflictFields []string
		err            error
	)
	if s.inTx {
		conflictFields, err = run(s.client)
		if err != nil {
			return err
		}
	} else {
		tx, txErr := s.client.Tx(ctx)
		if txErr != nil {
			return mapError(txErr)
		}
		defer func() { _ = tx.Rollback() }()
		conflictFields, err = run(tx.Client())
		if err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return mapError(err)
		}
	}

	if len(conflictFields) > 0 {
		slog.Warn("run_attribution: skipped conflicting resolved-config digest fields",
			"run_id", runID, "fields", conflictFields)
		return &store.RunAttributionDigestConflictError{
			RunID:  runID,
			Fields: conflictFields,
		}
	}
	return nil
}

// SetRunAttributionHarnessBuildIfUnset implements
// store.UsageLedgerStore.SetRunAttributionHarnessBuildIfUnset using a single
// conditional UPDATE that is safe across concurrent replicas.
func (s *UsageLedgerStore) SetRunAttributionHarnessBuildIfUnset(ctx context.Context, runID, harnessBuild string) error {
	if runID == "" || harnessBuild == "" {
		return nil
	}
	_, err := s.client.RunAttribution.Update().
		Where(
			runattribution.IDEQ(runID),
			runattribution.Or(
				runattribution.HarnessBuildIsNil(),
				runattribution.HarnessBuildEQ(""),
			),
		).
		SetHarnessBuild(harnessBuild).
		Save(ctx)
	return mapError(err)
}

// ResolveBillingUserID implements store.UsageLedgerStore.ResolveBillingUserID.
func (s *UsageLedgerStore) ResolveBillingUserID(ctx context.Context, ownerID, createdBy string, ancestry []string) (*string, error) {
	return resolveBillingUserIDTx(ctx, s.client, ownerID, createdBy, ancestry)
}

// resolveBillingUserIDTx resolves billing_user_id in priority order
// (Tokenomics design §3.2):
//  1. ownerID if it resolves to a User row;
//  2. first element of ancestry (from index 0) that resolves to a User row;
//  3. createdBy if it resolves to a User row;
//  4. nil (SQL NULL) for principal-less agents.
func resolveBillingUserIDTx(ctx context.Context, client *ent.Client, ownerID, createdBy string, ancestry []string) (*string, error) {
	// Collect ordered unique candidate UUIDs so we can check all of them in a
	// single SELECT id FROM users WHERE id IN (...).
	ordered := make([]uuid.UUID, 0, 2+len(ancestry))
	seen := make(map[uuid.UUID]struct{}, 2+len(ancestry))
	addCandidate := func(raw string) {
		if raw == "" {
			return
		}
		uid, err := uuid.Parse(raw)
		if err != nil {
			return
		}
		if _, dup := seen[uid]; dup {
			return
		}
		seen[uid] = struct{}{}
		ordered = append(ordered, uid)
	}

	addCandidate(ownerID)
	for _, a := range ancestry {
		addCandidate(a)
	}
	addCandidate(createdBy)

	if len(ordered) == 0 {
		return nil, nil
	}

	foundIDs, err := client.User.Query().
		Where(user.IDIn(ordered...)).
		IDs(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if len(foundIDs) == 0 {
		return nil, nil
	}
	foundSet := make(map[uuid.UUID]struct{}, len(foundIDs))
	for _, id := range foundIDs {
		foundSet[id] = struct{}{}
	}
	for _, cand := range ordered {
		if _, ok := foundSet[cand]; ok {
			res := cand.String()
			return &res, nil
		}
	}
	return nil, nil
}

// resolveRunAttributionCaptureFields resolves (capture_policy, notice_version)
// for a newly created run_attribution row inside client's active transaction.
// When trajectory capture is disabled (stateFn nil or enabled == false), both
// values are empty. When enabled, capture_policy is the effective policy for
// projectID ("full", "metadata_only", or "off"), and notice_version is stamped
// with telemetrycontract.TrajectoryNoticeVersion iff capture is effective
// (policy != "off").
func resolveRunAttributionCaptureFields(ctx context.Context, client *ent.Client, projectID uuid.UUID, stateFn store.TrajectoryCaptureStateFunc) (string, string) {
	if stateFn == nil {
		return "", ""
	}
	enabled, allowProjectOptOut := stateFn()
	if !enabled {
		return "", ""
	}
	var annotation string
	if allowProjectOptOut && projectID != uuid.Nil {
		proj, err := client.Project.Query().
			Where(entproject.IDEQ(projectID)).
			Select(entproject.FieldAnnotations).
			Only(ctx)
		if err != nil {
			// Never attest full/v1 when the project's capture policy could not
			// be read: a project annotated "off" or "metadata_only" must not
			// receive a permanent immutable "full"/"v1" row.
			return "", ""
		}
		if proj != nil && proj.Annotations != nil {
			annotation = proj.Annotations[telemetrycontract.TrajectoryCaptureProjectAnnotation]
		}
	}
	status := telemetrycontract.ResolveTrajectoryCapturePolicy(allowProjectOptOut, annotation)
	noticeVersion := ""
	if telemetrycontract.IsTrajectoryCaptureEffective(status.Policy) {
		noticeVersion = telemetrycontract.TrajectoryNoticeVersion
	}
	return status.Policy, noticeVersion
}

// buildRunAttributionFromAgentRow constructs the immutable run_attribution
// snapshot for runID from an Ent Agent row inside the caller's transaction.
// overrideLaunchID, when non-empty (e.g. from SettleLaunchedRun's fence),
// takes precedence over the row's launch_id match.
func buildRunAttributionFromAgentRow(ctx context.Context, client *ent.Client, row *ent.Agent, runID, priorRunID, hubID, overrideLaunchID string, captureState store.TrajectoryCaptureStateFunc) (*store.RunAttribution, error) {
	var ownerIDStr, createdByStr string
	var ownerIDPtr, createdByPtr *string
	if row.OwnerID != nil {
		ownerIDStr = row.OwnerID.String()
		ownerIDPtr = &ownerIDStr
	}
	if row.CreatedBy != nil {
		createdByStr = row.CreatedBy.String()
		createdByPtr = &createdByStr
	}

	var billingUserID *string
	originRow, originErr := client.QuotaAgentOrigin.Get(ctx, row.ID)
	if originErr == nil {
		// Immutable child origin takes precedence over mutable owner_id or
		// parent state; an explicit nil InheritedUserID (principal-less parent)
		// is preserved rather than falling back to owner/ancestry/createdBy.
		if originRow.InheritedUserID != nil {
			uidStr := originRow.InheritedUserID.String()
			billingUserID = &uidStr
		}
	} else if ent.IsNotFound(originErr) {
		var err error
		billingUserID, err = resolveBillingUserIDTx(ctx, client, ownerIDStr, createdByStr, row.Ancestry)
		if err != nil {
			return nil, err
		}
	} else {
		return nil, mapError(originErr)
	}

	harnessConfig := row.HarnessConfig
	var appliedCfg *store.AgentAppliedConfig
	if row.AppliedConfig != "" {
		if cfg, parseErr := parseAppliedConfig(row.AppliedConfig); parseErr == nil && cfg != nil {
			appliedCfg = cfg
			if harnessConfig == "" {
				harnessConfig = cfg.HarnessConfig
			}
		}
	}
	var effectiveCfg *store.AgentEffectiveConfig
	if row.EffectiveConfig != nil && *row.EffectiveConfig != "" {
		effectiveCfg = parseEffectiveConfig(row.ID.String(), row.EffectiveConfig)
	}
	harness := store.ResolveRunAttributionHarness(appliedCfg, effectiveCfg)

	launchID := overrideLaunchID
	if launchID == "" && row.LaunchRunID == runID && row.LaunchID != "" {
		launchID = row.LaunchID
	}

	gen := row.Generation
	if gen < 1 {
		gen = 1
	}

	capturePolicy, noticeVersion := resolveRunAttributionCaptureFields(ctx, client, row.ProjectID, captureState)

	return &store.RunAttribution{
		RunID:         runID,
		LaunchID:      launchID,
		Generation:    gen,
		PriorRunID:    priorRunID,
		HubID:         hubID,
		ProjectID:     row.ProjectID.String(),
		AgentID:       row.ID.String(),
		AgentSlug:     row.Slug,
		BrokerID:      row.RuntimeBrokerID,
		BillingUserID: billingUserID,
		OwnerID:       ownerIDPtr,
		CreatedBy:     createdByPtr,
		Harness:       harness,
		HarnessConfig: harnessConfig,
		Template:      row.Template,
		CapturePolicy: capturePolicy,
		NoticeVersion: noticeVersion,
		LabelsAtLaunch: func() map[string]string {
			if len(row.Labels) == 0 {
				return nil
			}
			cp := make(map[string]string, len(row.Labels))
			for k, v := range row.Labels {
				cp[k] = v
			}
			return cp
		}(),
		CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
	}, nil
}

// ensureRunAttributionForAgentTx reads the agent row in client's transaction
// and inserts an immutable run_attribution row for runID via ON CONFLICT DO NOTHING.
func ensureRunAttributionForAgentTx(ctx context.Context, client *ent.Client, uid uuid.UUID, runID, priorRunID, hubID, overrideLaunchID string, captureState store.TrajectoryCaptureStateFunc, beforeInsert func(ctx context.Context, runID string) error) error {
	if runID == "" {
		return nil
	}
	row, err := client.Agent.Query().
		Where(agent.IDEQ(uid)).
		Select(runAttributionAgentColumns...).
		Only(ctx)
	if err != nil {
		return mapError(err)
	}
	attr, err := buildRunAttributionFromAgentRow(ctx, client, row, runID, priorRunID, hubID, overrideLaunchID, captureState)
	if err != nil {
		return err
	}
	if beforeInsert != nil {
		if err := beforeInsert(ctx, runID); err != nil {
			return err
		}
	}
	_, err = insertRunAttributionOnConflictDoNothing(ctx, client, attr)
	return err
}

// runAttributionAgentColumns is the narrow column projection needed to build a
// run_attribution snapshot from an agents row.
var runAttributionAgentColumns = []string{
	agent.FieldID,
	agent.FieldProjectID,
	agent.FieldSlug,
	agent.FieldRunID,
	agent.FieldLaunchID,
	agent.FieldLaunchRunID,
	agent.FieldGeneration,
	agent.FieldRuntimeBrokerID,
	agent.FieldOwnerID,
	agent.FieldCreatedBy,
	agent.FieldAncestry,
	agent.FieldHarnessConfig,
	agent.FieldTemplate,
	agent.FieldLabels,
	agent.FieldAppliedConfig,
	agent.FieldEffectiveConfig,
}

// fillRunAttributionLaunchIDTx fills launch_id once on run_attribution when
// BeginLaunch / BeginStartLaunch binds launch_run_id to a minted run.
func fillRunAttributionLaunchIDTx(ctx context.Context, client *ent.Client, runID, launchID string) error {
	if runID == "" || launchID == "" {
		return nil
	}
	_, err := client.RunAttribution.Update().
		Where(runattribution.IDEQ(runID), runattribution.LaunchIDEQ("")).
		SetLaunchID(launchID).
		Save(ctx)
	return mapError(err)
}

// fillRunAttributionUsageLiveSourcesTx stamps run_attribution.usage_live_source
// fill-once (WHERE usage_live_source = ” OR usage_live_source IS NULL) for each
// distinct run_id present in newly inserted non-legacy Track 1 usage events,
// iterating run_ids in canonical sorted order.
//
// First-wins semantics: if usage_live_source is already populated with a
// different value (or if the same batch contains events with conflicting live
// sources for the same run_id), the first value is preserved and a warning is
// logged without overwriting.
func fillRunAttributionUsageLiveSourcesTx(ctx context.Context, client *ent.Client, events []*store.UsageEvent) error {
	if len(events) == 0 {
		return nil
	}

	type runLiveSourceCandidates struct {
		first     string
		conflicts []string
	}
	byRun := make(map[string]*runLiveSourceCandidates)
	legacyRuns := make(map[string]struct{})
	for _, ev := range events {
		if ev == nil || ev.RunID == "" {
			continue
		}
		src := strings.TrimSpace(ev.UsageSource)
		if src == "" {
			continue
		}
		if src == store.UsageSourceLegacySessionMetrics {
			legacyRuns[ev.RunID] = struct{}{}
			continue
		}
		cand, ok := byRun[ev.RunID]
		if !ok {
			byRun[ev.RunID] = &runLiveSourceCandidates{first: src}
			continue
		}
		if src != cand.first && !slices.Contains(cand.conflicts, src) {
			cand.conflicts = append(cand.conflicts, src)
		}
	}
	if len(legacyRuns) > 0 {
		legacyRunIDs := make([]string, 0, len(legacyRuns))
		for runID := range legacyRuns {
			legacyRunIDs = append(legacyRunIDs, runID)
		}
		sort.Strings(legacyRunIDs)
		if _, err := client.RunAttribution.Update().
			Where(
				runattribution.IDIn(legacyRunIDs...),
				runattribution.HasLegacyUsageEQ(false),
			).
			SetHasLegacyUsage(true).
			Save(ctx); err != nil {
			return mapError(err)
		}
	}
	if len(byRun) == 0 {
		return nil
	}

	runIDs := make([]string, 0, len(byRun))
	for runID := range byRun {
		runIDs = append(runIDs, runID)
	}
	sort.Strings(runIDs)

	rows, err := client.RunAttribution.Query().
		Where(runattribution.IDIn(runIDs...)).
		Select(runattribution.FieldID, runattribution.FieldUsageLiveSource).
		All(ctx)
	if err != nil {
		return mapError(err)
	}
	existingByRun := make(map[string]string, len(rows))
	hasRow := make(map[string]bool, len(rows))
	for _, row := range rows {
		existingByRun[row.ID] = row.UsageLiveSource
		hasRow[row.ID] = true
	}

	for _, runID := range runIDs {
		if !hasRow[runID] {
			continue
		}
		cand := byRun[runID]
		existing := existingByRun[runID]

		if existing == "" {
			n, err := client.RunAttribution.Update().
				Where(
					runattribution.IDEQ(runID),
					runattribution.Or(
						runattribution.UsageLiveSourceEQ(""),
						runattribution.UsageLiveSourceIsNil(),
					),
				).
				SetUsageLiveSource(cand.first).
				Save(ctx)
			if err != nil {
				return mapError(err)
			}
			if n > 0 {
				existing = cand.first
			} else {
				// Another concurrent transaction won the fill-once race;
				// re-read the winning value so we can log a warning if our
				// candidate conflicts with it.
				row, err := client.RunAttribution.Query().
					Where(runattribution.IDEQ(runID)).
					Select(runattribution.FieldUsageLiveSource).
					Only(ctx)
				if err != nil {
					if ent.IsNotFound(err) {
						continue
					}
					return mapError(err)
				}
				existing = row.UsageLiveSource
			}
		}

		if existing != "" && existing != cand.first {
			slog.Warn("run_attribution: ignoring conflicting usage_live_source update",
				"run_id", runID, "existing", existing, "incoming", cand.first)
		}
		for _, conflict := range cand.conflicts {
			if existing != "" && existing != conflict {
				slog.Warn("run_attribution: ignoring conflicting usage_live_source update",
					"run_id", runID, "existing", existing, "incoming", conflict)
			}
		}
	}
	return nil
}

// runAttributionNotExists filters agents to those whose current run_id does
// not yet have a row in run_attribution (dialect-uniform SQLite & Postgres).
func runAttributionNotExists(sel *entsql.Selector) {
	ra := entsql.Table(runattribution.Table)
	sub := entsql.Dialect(sel.Dialect()).
		Select(ra.C(runattribution.FieldID)).
		From(ra).
		Where(entsql.ColumnsEQ(ra.C(runattribution.FieldID), sel.C(agent.FieldRunID)))
	sel.Where(entsql.NotExists(sub))
}

// BackfillActiveRunAttributions implements store.UsageLedgerStore.BackfillActiveRunAttributions.
// Pages through non-deleted agents with a non-empty run_id that have no
// run_attribution row yet (NOT EXISTS filter, narrow column projection),
// inserting missing rows via INSERT ... ON CONFLICT (run_id) DO NOTHING.
// Continues past per-agent errors (logging each and returning an aggregated
// error at the end so the caller retries on the next reconcile).
func (s *UsageLedgerStore) BackfillActiveRunAttributions(ctx context.Context, hubID string) (int, error) {
	return s.backfillActiveRunAttributionsPaged(ctx, hubID, defaultRunAttributionBackfillPageSize)
}

// BackfillRunAttributionLegacyUsage implements store.UsageLedgerStore.BackfillRunAttributionLegacyUsage.
// Idempotently backfills pre-upgrade run_attribution source columns from
// retained usage_events:
//  1. Sets has_legacy_usage=true where legacy_session_metrics events exist.
//  2. Stamps usage_live_source from the earliest non-legacy usage_events row
//     where usage_live_source is empty (never overwriting an already-stamped
//     value).
//
// Ensures measurement_status probes remain accurate immediately on upgrade and
// after 7d usage_events sweeps.
func (s *UsageLedgerStore) BackfillRunAttributionLegacyUsage(ctx context.Context) (int64, error) {
	const legacyQuery = `
UPDATE run_attribution
SET has_legacy_usage = ?
WHERE has_legacy_usage = ?
  AND EXISTS (
	SELECT 1 FROM usage_events ue
	WHERE ue.run_id = run_attribution.run_id
	  AND ue.agent_id = run_attribution.agent_id
	  AND ue.usage_source = ?
  )`
	const liveSourceQuery = `
UPDATE run_attribution
SET usage_live_source = (
	SELECT ue.usage_source
	FROM usage_events ue
	WHERE ue.run_id = run_attribution.run_id
	  AND ue.agent_id = run_attribution.agent_id
	  AND ue.usage_source <> ''
	  AND ue.usage_source <> ?
	ORDER BY ue.received_at ASC, ue.event_id ASC
	LIMIT 1
)
WHERE (usage_live_source IS NULL OR usage_live_source = '')
  AND EXISTS (
	SELECT 1 FROM usage_events ue
	WHERE ue.run_id = run_attribution.run_id
	  AND ue.agent_id = run_attribution.agent_id
	  AND ue.usage_source <> ''
	  AND ue.usage_source <> ?
  )`
	run := func(client *ent.Client) (int64, error) {
		drv := client.Driver()
		dialectName := drv.Dialect()

		var resLegacy sql.Result
		if err := drv.Exec(ctx, usageRebindSQL(dialectName, legacyQuery), []any{true, false, store.UsageSourceLegacySessionMetrics}, &resLegacy); err != nil {
			return 0, mapError(err)
		}
		nLegacy, err := resLegacy.RowsAffected()
		if err != nil {
			return 0, mapError(err)
		}

		var resLive sql.Result
		if err := drv.Exec(ctx, usageRebindSQL(dialectName, liveSourceQuery), []any{store.UsageSourceLegacySessionMetrics, store.UsageSourceLegacySessionMetrics}, &resLive); err != nil {
			return 0, mapError(err)
		}
		nLive, err := resLive.RowsAffected()
		if err != nil {
			return 0, mapError(err)
		}
		return nLegacy + nLive, nil
	}
	if s.inTx {
		return run(s.client)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return 0, mapError(err)
	}
	defer func() { _ = tx.Rollback() }()
	n, err := run(tx.Client())
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, mapError(err)
	}
	return n, nil
}

func (s *UsageLedgerStore) backfillActiveRunAttributionsPaged(ctx context.Context, hubID string, pageSize int) (int, error) {
	if pageSize <= 0 {
		pageSize = defaultRunAttributionBackfillPageSize
	}
	inserted := 0
	var lastID uuid.UUID
	hasCursor := false
	var rowErrs []error

	for {
		if err := ctx.Err(); err != nil {
			return inserted, err
		}
		q := s.client.Agent.Query().
			Where(
				agent.DeletedAtIsNil(),
				agent.RunIDNEQ(""),
				runAttributionNotExists,
			).
			Select(runAttributionAgentColumns...).
			Order(ent.Asc(agent.FieldID)).
			Limit(pageSize)
		if hasCursor {
			q = q.Where(agent.IDGT(lastID))
		}
		rows, err := q.All(ctx)
		if err != nil {
			return inserted, mapError(err)
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			lastID = row.ID
			hasCursor = true
			if err := ctx.Err(); err != nil {
				return inserted, err
			}
			// Pass nil for captureState on backfill: runs already active when the
			// ledger is enabled predate the notice, so backfill must not attest
			// notice_version (or retroactively stamp live capture_policy).
			attr, err := buildRunAttributionFromAgentRow(ctx, s.client, row, row.RunID, "", hubID, "", nil)
			if err != nil {
				slog.Warn("run_attribution backfill: failed to build attribution for agent",
					"agent_id", row.ID.String(), "run_id", row.RunID, "error", err)
				rowErrs = append(rowErrs, fmt.Errorf("agent %s run %s: %w", row.ID, row.RunID, err))
				continue
			}
			created, err := insertRunAttributionOnConflictDoNothing(ctx, s.client, attr)
			if err != nil {
				slog.Warn("run_attribution backfill: failed to insert attribution for agent",
					"agent_id", row.ID.String(), "run_id", row.RunID, "error", err)
				rowErrs = append(rowErrs, fmt.Errorf("agent %s run %s: %w", row.ID, row.RunID, err))
				continue
			}
			if created {
				inserted++
			}
		}
		if len(rows) < pageSize {
			break
		}
	}
	return inserted, errors.Join(rowErrs...)
}

// upsertMeterHealthTx performs a race-safe monotonic upsert of meter_health
// inside IngestUsageBatch's transaction. The Hub is the sole authority on
// sequence gaps and contiguity: (existingMax, maxSeq] minus
// (receivedSeqs ∪ rejectedSeqs) is added to missing_ranges, rejectedSeqs are
// tracked separately in rejected_ranges/rejected_count so Hub-rejected events
// are never misclassified as lost data gaps, and last_contiguous_seq advances
// strictly through accounted (received or rejected) sequences.
//
// Returns the merged (supportedSignals, schemaDriftDetected) state for this
// (agent_id, run_id, producer_epoch) so scope-counter accounting in the same
// transaction can evaluate companion token-metering state without an extra query.
func (s *UsageLedgerStore) upsertMeterHealthTx(
	ctx context.Context,
	client *ent.Client,
	mh *store.MeterHealth,
	anomalousDelta int64,
	receivedSeqs []int64,
	rejectedSeqs []int64,
) ([]string, bool, error) {
	lastReceipt := mh.LastReceiptAt
	if lastReceipt.IsZero() {
		lastReceipt = time.Now()
	}
	lastReceipt = lastReceipt.UTC().Truncate(time.Microsecond)
	var lastSourceActivity *time.Time
	if mh.LastSourceActivityAt != nil {
		t := mh.LastSourceActivityAt.UTC().Truncate(time.Microsecond)
		lastSourceActivity = &t
	}
	finalState := mh.FinalState
	if finalState == "" {
		finalState = store.MeterHealthFinalStateOpen
	}
	now := time.Now().UTC().Truncate(time.Microsecond)

	queryExisting := func() (*ent.MeterHealth, error) {
		q := client.MeterHealth.Query().Where(
			meterhealth.AgentIDEQ(mh.AgentID),
			meterhealth.RunIDEQ(mh.RunID),
			meterhealth.ProducerEpochEQ(mh.ProducerEpoch),
		)
		if s.usesRowLocks() {
			q = q.ForUpdate()
		}
		row, err := q.Only(ctx)
		if err != nil && !ent.IsNotFound(err) {
			return nil, mapError(err)
		}
		return row, nil
	}

	existing, err := queryExisting()
	if err != nil {
		return nil, false, err
	}

	if existing == nil {
		initContig, initMax, initMissing, initRejCount, initRejRanges, missingCoalesced, rejectedCoalesced := advanceIngestSeqState(
			0, 0, nil, 0, nil, mh.MaxSeqSeen, receivedSeqs, rejectedSeqs,
		)
		if missingCoalesced {
			slog.Warn("meter_health: missing_ranges exceeded cap; conservatively coalesced adjacent gaps",
				"agent_id", mh.AgentID, "run_id", mh.RunID, "producer_epoch", mh.ProducerEpoch,
				"cap", maxMeterHealthMissingRanges, "max_seq_seen", initMax)
		}
		if rejectedCoalesced {
			slog.Warn("meter_health: rejected_ranges exceeded cap; coalesced adjacent ranges",
				"agent_id", mh.AgentID, "run_id", mh.RunID, "producer_epoch", mh.ProducerEpoch,
				"cap", maxMeterHealthMissingRanges, "max_seq_seen", initMax)
		}
		newID := uuid.New()
		b := client.MeterHealth.Create().
			SetID(newID).
			SetAgentID(mh.AgentID).
			SetRunID(mh.RunID).
			SetProducerEpoch(mh.ProducerEpoch).
			SetLastReceiptAt(lastReceipt).
			SetLastContiguousSeq(initContig).
			SetMaxSeqSeen(initMax).
			SetRejectedCount(initRejCount).
			SetNillableLastSourceActivityAt(lastSourceActivity).
			SetAnomalousCount(anomalousDelta).
			SetSchemaDriftDetected(mh.SchemaDriftDetected).
			SetRelocatedUndelivered(mh.RelocatedUndelivered).
			SetRelocatedHubCount(mh.RelocatedHubCount).
			SetFinalState(finalState).
			SetUpdatedAt(now)
		if len(initMissing) > 0 {
			b = b.SetMissingRanges(initMissing)
		}
		if len(initRejRanges) > 0 {
			b = b.SetRejectedRanges(initRejRanges)
		}
		if len(mh.SupportedSignals) > 0 {
			b = b.SetSupportedSignals(mh.SupportedSignals)
		}
		if err := client.MeterHealth.CreateBulk(b).
			OnConflictColumns(meterhealth.FieldAgentID, meterhealth.FieldRunID, meterhealth.FieldProducerEpoch).
			DoNothing().
			Exec(ctx); err != nil {
			return nil, false, mapError(err)
		}

		// Check whether our insert won the first-insert race. If another
		// concurrent writer inserted first, row.ID != newID and we fall
		// through to the read-modify-write merge path so no sequence advance
		// or anomaly count is silently lost (P1.1 review O6).
		row, err := queryExisting()
		if err != nil {
			return nil, false, err
		}
		if row == nil || row.ID == newID {
			return mh.SupportedSignals, mh.SchemaDriftDetected, nil
		}
		existing = row
	}

	nextReceipt := existing.LastReceiptAt.UTC()
	if lastReceipt.After(nextReceipt) {
		nextReceipt = lastReceipt
	}
	nextContig, nextMax, nextMissing, nextRejCount, nextRejRanges, missingCoalesced, rejectedCoalesced := advanceIngestSeqState(
		existing.LastContiguousSeq, existing.MaxSeqSeen, existing.MissingRanges,
		existing.RejectedCount, existing.RejectedRanges,
		mh.MaxSeqSeen, receivedSeqs, rejectedSeqs,
	)
	if missingCoalesced {
		slog.Warn("meter_health: missing_ranges exceeded cap; conservatively coalesced adjacent gaps",
			"agent_id", mh.AgentID, "run_id", mh.RunID, "producer_epoch", mh.ProducerEpoch,
			"cap", maxMeterHealthMissingRanges, "max_seq_seen", nextMax)
	}
	if rejectedCoalesced {
		slog.Warn("meter_health: rejected_ranges exceeded cap; coalesced adjacent ranges",
			"agent_id", mh.AgentID, "run_id", mh.RunID, "producer_epoch", mh.ProducerEpoch,
			"cap", maxMeterHealthMissingRanges, "max_seq_seen", nextMax)
	}

	nextAnomalous := existing.AnomalousCount + anomalousDelta
	nextDrift := existing.SchemaDriftDetected || mh.SchemaDriftDetected
	nextFinal := existing.FinalState
	if nextFinal == store.MeterHealthFinalStateOpen &&
		(finalState == store.MeterHealthFinalStateFinal || finalState == store.MeterHealthFinalStateIncomplete) {
		nextFinal = finalState
	}

	effectiveSignals := existing.SupportedSignals
	if len(mh.SupportedSignals) > 0 {
		effectiveSignals = mh.SupportedSignals
	}

	u := client.MeterHealth.UpdateOneID(existing.ID).
		SetLastReceiptAt(nextReceipt).
		SetLastContiguousSeq(nextContig).
		SetMaxSeqSeen(nextMax).
		SetRejectedCount(nextRejCount).
		SetAnomalousCount(nextAnomalous).
		SetSchemaDriftDetected(nextDrift).
		SetRelocatedUndelivered(mh.RelocatedUndelivered).
		SetRelocatedHubCount(mh.RelocatedHubCount).
		SetFinalState(nextFinal).
		SetUpdatedAt(now)

	if lastSourceActivity != nil {
		if existing.LastSourceActivityAt == nil || lastSourceActivity.After(existing.LastSourceActivityAt.UTC()) {
			u = u.SetLastSourceActivityAt(*lastSourceActivity)
		}
	}
	if len(mh.SupportedSignals) > 0 {
		u = u.SetSupportedSignals(mh.SupportedSignals)
	}
	if nextMissing != nil {
		u = u.SetMissingRanges(nextMissing)
	} else if len(existing.MissingRanges) > 0 {
		u = u.SetMissingRanges([]store.SeqRange{})
	}
	if nextRejRanges != nil {
		u = u.SetRejectedRanges(nextRejRanges)
	}

	_, err = u.Save(ctx)
	if err != nil {
		return nil, false, mapError(err)
	}
	return effectiveSignals, nextDrift, nil
}

// GetMeterHealth implements store.UsageLedgerStore.GetMeterHealth.
func (s *UsageLedgerStore) GetMeterHealth(ctx context.Context, agentID, runID string) ([]*store.MeterHealth, error) {
	rows, err := s.client.MeterHealth.Query().
		Where(meterhealth.AgentIDEQ(agentID), meterhealth.RunIDEQ(runID)).
		Order(ent.Asc(meterhealth.FieldProducerEpoch)).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.MeterHealth, len(rows))
	for i, r := range rows {
		out[i] = entMeterHealthToStore(r)
	}
	return out, nil
}

func entRunAttributionToStore(r *ent.RunAttribution) *store.RunAttribution {
	out := &store.RunAttribution{
		RunID:               r.ID,
		LaunchID:            r.LaunchID,
		Generation:          r.Generation,
		PriorRunID:          r.PriorRunID,
		HubID:               r.HubID,
		ProjectID:           r.ProjectID,
		AgentID:             r.AgentID,
		AgentSlug:           r.AgentSlug,
		BrokerID:            r.BrokerID,
		BillingUserID:       copyStringPtr(r.BillingUserID),
		OwnerID:             copyStringPtr(r.OwnerID),
		CreatedBy:           copyStringPtr(r.CreatedBy),
		Harness:             r.Harness,
		HarnessConfig:       r.HarnessConfig,
		Template:            r.Template,
		HarnessConfigDigest: copyStringPtr(r.HarnessConfigDigest),
		TemplateDigest:      copyStringPtr(r.TemplateDigest),
		HarnessBuild:        copyStringPtr(r.HarnessBuild),
		MeteringWriterMode:  r.MeteringWriterMode,
		UsageLiveSource:     r.UsageLiveSource,
		CapturePolicy:       r.CapturePolicy,
		NoticeVersion:       r.NoticeVersion,
		BackfillExisting:    r.BackfillExisting,
		LegalHold:           r.LegalHold,
		CreatedAt:           r.CreatedAt.UTC(),
	}
	if len(r.LabelsAtLaunch) > 0 {
		out.LabelsAtLaunch = make(map[string]string, len(r.LabelsAtLaunch))
		for k, v := range r.LabelsAtLaunch {
			out.LabelsAtLaunch[k] = v
		}
	}
	return out
}

func entMeterHealthToStore(r *ent.MeterHealth) *store.MeterHealth {
	out := &store.MeterHealth{
		ID:                   r.ID.String(),
		AgentID:              r.AgentID,
		RunID:                r.RunID,
		ProducerEpoch:        r.ProducerEpoch,
		LastReceiptAt:        r.LastReceiptAt.UTC(),
		LastContiguousSeq:    r.LastContiguousSeq,
		MaxSeqSeen:           r.MaxSeqSeen,
		MissingRanges:        append([]store.SeqRange(nil), r.MissingRanges...),
		RejectedCount:        r.RejectedCount,
		RejectedRanges:       append([]store.SeqRange(nil), r.RejectedRanges...),
		LastSourceActivityAt: copyTimePtr(r.LastSourceActivityAt),
		SupportedSignals:     append([]string(nil), r.SupportedSignals...),
		AnomalousCount:       r.AnomalousCount,
		SchemaDriftDetected:  r.SchemaDriftDetected,
		RelocatedUndelivered: r.RelocatedUndelivered,
		RelocatedHubCount:    r.RelocatedHubCount,
		FinalState:           r.FinalState,
		UpdatedAt:            r.UpdatedAt.UTC(),
	}
	return out
}

func copyStringPtr(s *string) *string {
	if s == nil {
		return nil
	}
	cp := *s
	return &cp
}
