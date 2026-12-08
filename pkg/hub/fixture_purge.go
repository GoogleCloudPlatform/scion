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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// Test identity purge (ptone/scion#4240, Phase 3b).
//
// DELETE /api/v1/test-identities/{id}?purge=true and the expiry reaper
// (test_identity_reaper.go) remove a hub test identity together with what it
// created, directly or through its agents: every agent, schedule, group and
// project whose creation-time provenance stamp (fixture_provenance.go) has
// fixture_root_id == the identity. The identity ID is the only input. The
// targets come from the stamp alone, never from the request, from owner_id
// or from created_by, so a resource without the stamp is never touched; an
// agent the identity owns that carries no stamp is reported as unproven.
//
// Order: agents (deepest ancestry first, broker files removed, through the
// delete engine), then schedules and groups, then projects (kept when they
// have another owner or other resources: purgeFixtureProject), then the
// identity itself (the same cascade as the 2c delete). Each removal writes
// one mutation audit row whose summary carries provenance_basis, the stamp
// it relied on; the identity's row is test_identity_purge (request) or
// test_identity_expire (reaper), written in the identity delete's
// transaction. A delete that does not finish (in_doubt on the broker, a
// broker that is not reachable) is reported, the identity is kept, the purge
// is incomplete, and running it again finishes it. A purge with nothing left
// to do reports empty counts.

// Mutation audit types of the purge.
const (
	testIdentityPurgeMutation  = "test_identity_purge"
	testIdentityExpireMutation = "test_identity_expire"
	// fixturePurgeGroupDeleteMutation records a group the purge removed.
	fixturePurgeGroupDeleteMutation = "group_delete"
)

// Executor kinds recorded on the purge's audit rows.
const (
	fixturePurgeExecutorRequest = "system:test_identity_purge"
	fixturePurgeExecutorReaper  = "system:test_identity_reaper"
)

// fixturePurgeBasisName is provenance_basis.basis: the column the purge
// selected the resource by.
const fixturePurgeBasisName = "fixture_root_id"

// fixturePurgeListLimit bounds each kind of stamped resource one run
// handles; a run that hits it is incomplete and the next run continues.
const fixturePurgeListLimit = 1000

// fixturePurgeAgentWait bounds how long a run waits for one agent's delete
// engine before reporting the delete as still running. A variable so tests
// can shorten it.
var fixturePurgeAgentWait = 2 * deleteDispatchBudget

// fixturePurgeBasis is the provenance a purge delete relied on. It is the
// provenance_basis object in each per-resource audit summary.
type fixturePurgeBasis struct {
	RootID   string `json:"fixture_root_id"`
	IssuerID string `json:"fixture_issuer_id"`
	Basis    string `json:"basis"`
	// RunID is shared by every audit row of one purge run (also its
	// correlation ID when the request has none).
	RunID string `json:"purge_run_id"`
	// Trigger is test_identity_purge or test_identity_expire.
	Trigger string `json:"trigger"`
	// IssuanceID is set on the audit rows of grant rows removed by their
	// issuance stamp (admin kinds, test_admin_purge.go).
	IssuanceID string `json:"issuance_id,omitempty"`
}

// errFixturePurgeNoBasis refuses a purge audit row without a complete
// provenance basis, which rolls back the delete it records.
var errFixturePurgeNoBasis = errors.New("test identity purge: audit row without a provenance basis")

// stampFixturePurgeAudit writes b into record.ProvenanceBasis (the
// mutation_audits.provenance_basis column, Phase 3c). Every delete of the
// test identity purge (3b), the purge of admin kinds (A3) and the issuer
// cleanup (3c) calls it on its audit row before writing it in the delete's
// transaction; a basis without its root, selecting column or run is
// refused with errFixturePurgeNoBasis, so the delete is not made.
func stampFixturePurgeAudit(record *store.MutationAuditRecord, b fixturePurgeBasis) error {
	if b.RootID == "" || b.Basis == "" || b.RunID == "" {
		return errFixturePurgeNoBasis
	}
	j, err := json.Marshal(b)
	if err != nil {
		return fmt.Errorf("render provenance basis: %w", err)
	}
	record.ProvenanceBasis = string(j)
	return nil
}

// fixturePurgeAuditFault, when non-nil, is consulted before every purge
// audit row is written inside its delete's transaction
// (writeFixturePurgeAuditTx); a non-nil result fails the write. It is nil
// in production and set only by tests, which show that a failed audit
// write aborts that resource's delete.
var fixturePurgeAuditFault func(record *store.MutationAuditRecord) error

// writeFixturePurgeAuditTx stamps record with b (stampFixturePurgeAudit)
// and writes it with tx. It is called inside the delete's transaction, so
// any failure rolls that delete back.
func writeFixturePurgeAuditTx(ctx context.Context, tx store.Store, record *store.MutationAuditRecord, b fixturePurgeBasis) error {
	if err := stampFixturePurgeAudit(record, b); err != nil {
		return err
	}
	if f := fixturePurgeAuditFault; f != nil {
		if err := f(record); err != nil {
			return err
		}
	}
	return tx.CreateMutationAudit(ctx, record)
}

// fixturePurgeBasisKey is the context key of the basis. It is unexported
// and set only by purgeTestIdentity.
type fixturePurgeBasisKey struct{}

func withFixturePurgeBasis(ctx context.Context, b fixturePurgeBasis) context.Context {
	return context.WithValue(ctx, fixturePurgeBasisKey{}, b)
}

// fixturePurgeBasisFor returns the purge basis on ctx when the resource's
// own stamp names the same root, and nil otherwise (an ordinary delete, or
// a resource the purge did not select by its stamp).
func fixturePurgeBasisFor(ctx context.Context, stamp store.FixtureProvenance) *fixturePurgeBasis {
	b, ok := ctx.Value(fixturePurgeBasisKey{}).(fixturePurgeBasis)
	if !ok || b.RootID == "" || stamp.RootID != b.RootID {
		return nil
	}
	return &b
}

// TestIdentityPurgeCounts counts what one purge run removed.
type TestIdentityPurgeCounts struct {
	Agents           int `json:"agents"`
	Schedules        int `json:"schedules"`
	Triggers         int `json:"triggers"`
	WebhookEndpoints int `json:"webhookEndpoints"`
	Groups           int `json:"groups"`
	Projects         int `json:"projects"`
	// Grants counts the grant rows removed by their issuance stamp
	// (admin kinds only).
	Grants int `json:"grants,omitempty"`
}

// TestIdentityPurgeItem is one resource the purge did not remove.
type TestIdentityPurgeItem struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	ProjectID string `json:"projectId,omitempty"`
	// Status is in_doubt, failed, deleting, broker_unavailable, pending,
	// unproven or removed (see the report fields).
	Status string `json:"status"`
	// Reason is the delete failure code or a short reason.
	Reason string `json:"reason,omitempty"`
}

// TestIdentityPurgeKeptProject is a stamped project the purge kept.
type TestIdentityPurgeKeptProject struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
	// BindingsRemoved is the number of the identity's own role bindings
	// removed from the project; Ownerless is true when that left the
	// project without an owner binding.
	BindingsRemoved int  `json:"bindingsRemoved"`
	Ownerless       bool `json:"ownerless,omitempty"`
}

// TestIdentityPurgeReport is the result of a purge run.
type TestIdentityPurgeReport struct {
	IdentityID string `json:"identityId"`
	// Complete is true when nothing stamped with the identity is left to
	// remove (kept projects aside) and the identity is gone.
	Complete bool `json:"complete"`
	// IdentityDeleted is true when this run deleted the identity's row.
	IdentityDeleted bool                    `json:"identityDeleted"`
	Deleted         TestIdentityPurgeCounts `json:"deleted"`
	// NotDone lists stamped resources whose removal did not finish in
	// this run; running the purge again retries them.
	NotDone []TestIdentityPurgeItem `json:"notDone,omitempty"`
	// Unproven lists agents tied to the identity by owner, creator or
	// ancestry that do not carry its stamp. The purge never removes them;
	// they need a real administrator.
	Unproven []TestIdentityPurgeItem `json:"unproven,omitempty"`
	// UnprovenTruncated is true when more unproven agents exist than
	// Unproven lists.
	UnprovenTruncated bool `json:"unprovenTruncated,omitempty"`
	// FilesRetained lists agents this run removed whose broker files or
	// branch may still exist (Status removed). Reason files_retained,
	// branch_retained or files_and_branch_retained: the delete finished
	// under an earlier request that kept them. Reason retention_unknown:
	// the agent was already soft-deleted, or its earlier request is no
	// longer recorded, so the hub cannot tell what that delete kept. They
	// count as deleted and do not make the purge incomplete.
	FilesRetained []TestIdentityPurgeItem `json:"filesRetained,omitempty"`
	// KeptProjects lists stamped projects kept because of another owner or
	// other resources.
	KeptProjects []TestIdentityPurgeKeptProject `json:"keptProjects,omitempty"`
	// IdentityKeptReason says why the identity row was not deleted.
	IdentityKeptReason string `json:"identityKeptReason,omitempty"`
	// IdentityKeptDetails carries the blocking agents or projects.
	IdentityKeptDetails any `json:"identityKeptDetails,omitempty"`
	// Truncated is true when more stamped resources exist than one run
	// handles.
	Truncated bool `json:"truncated,omitempty"`
	// KeptGrants lists issuance-stamped grant rows the purge kept: a
	// custom role a binding without the stamp still names (admin kinds).
	KeptGrants []TestIdentityPurgeItem `json:"keptGrants,omitempty"`
	// Residue is the residue report of an admin-kind identity, computed
	// before anything was removed (test_admin_residue.go).
	Residue *TestAdminResidueReport `json:"residue,omitempty"`
}

// emptyTestIdentityPurgeReport is the answer when nothing is selected: an
// already-purged identity, an ID that is not a test identity, or one the
// caller may not purge. They are indistinguishable.
func emptyTestIdentityPurgeReport(id string) *TestIdentityPurgeReport {
	return &TestIdentityPurgeReport{IdentityID: id, Complete: true}
}

// fixturePurgeRun is one purge of one test identity.
type fixturePurgeRun struct {
	rootID   string
	issuerID string
	// user is the identity's row, nil when it is already gone (only its
	// stamped leftovers are removed then).
	user *store.User
	// trigger is testIdentityPurgeMutation or testIdentityExpireMutation.
	trigger string
	// executor is fixturePurgeExecutorRequest or fixturePurgeExecutorReaper.
	executor string
	// requestedBy is recorded as the agent deletes' requester.
	requestedBy string
	// actor attributes the identity-level audit row.
	actor AuditActor
	// issuanceID is the issuance of an admin-kind identity: its stamped
	// grants are removed first (purgeTestAdminGrants). Empty for the
	// member tier.
	issuanceID string
	// runID, when set, is the run ID every audit row of this purge shares
	// (provenance_basis.purge_run_id and the correlation ID): the issuer
	// cleanup (3c) sets it to its own run, so the purges of all the
	// identities one cleanup reaches share one correlation ID. Empty: the
	// request ID, or a new ID.
	runID string
	// basisTrigger, when set, replaces trigger as provenance_basis.trigger
	// (test_identity_cleanup for the issuer cleanup); the identity-level
	// row keeps trigger as its mutation type.
	basisTrigger string
}

// purgeTestIdentity runs one purge and returns its report. A returned
// error is a store failure that stopped the run; the report is still the
// partial one.
func (s *Server) purgeTestIdentity(ctx context.Context, run fixturePurgeRun) (*TestIdentityPurgeReport, error) {
	report, err := s.purgeTestIdentityRun(ctx, run)
	// An admin-kind identity's purge run is written to the test admin
	// audit sink (admin tier A3), whatever its outcome.
	s.emitTestAdminPurge(ctx, run, report)
	return report, err
}

// purgeTestIdentityRun is one purge run; see purgeTestIdentity.
func (s *Server) purgeTestIdentityRun(ctx context.Context, run fixturePurgeRun) (*TestIdentityPurgeReport, error) {
	report := &TestIdentityPurgeReport{IdentityID: run.rootID}
	runID := run.runID
	if runID == "" {
		runID = logging.RequestIDFromContext(ctx)
	}
	if runID == "" {
		runID = api.NewUUID()
	}
	trigger := run.trigger
	if run.basisTrigger != "" {
		trigger = run.basisTrigger
	}
	basis := fixturePurgeBasis{
		RootID:   run.rootID,
		IssuerID: run.issuerID,
		Basis:    fixturePurgeBasisName,
		RunID:    runID,
		Trigger:  trigger,
	}
	ctx = withFixturePurgeBasis(ctx, basis)
	ctx = ContextWithExecutor(ctx, ExecutorContext{Kind: run.executor, ID: "test_identity:" + run.rootID})
	if run.actor.CorrelationID == "" || run.runID != "" {
		run.actor.CorrelationID = runID
	}
	run.actor.ExecutorKind, run.actor.ExecutorID = run.executor, "test_identity:"+run.rootID

	// 0. Admin kinds: the residue report, before anything is removed,
	// then every grant stamped with the issuance.
	if run.issuanceID != "" {
		residue, err := s.testAdminResidue(ctx, run.rootID, run.issuanceID)
		if err != nil {
			return report, fmt.Errorf("residue report: %w", err)
		}
		report.Residue = residue
		s.emitTestAdminResidueWarning(ctx, residue)
		if err := s.purgeTestAdminGrants(ctx, run, basis, report); err != nil {
			return report, err
		}
	}

	set, err := s.store.ListFixtureRootedResources(ctx, run.rootID, fixturePurgeListLimit)
	if err != nil {
		return report, fmt.Errorf("list stamped resources: %w", err)
	}
	report.Truncated = report.Truncated || set.Truncated

	// 1. Agents, deepest ancestry first, so a sub-agent goes before the
	// agent that created it. A scheduled child has no ancestry.
	agents := append([]store.Agent(nil), set.Agents...)
	sort.SliceStable(agents, func(i, j int) bool {
		if len(agents[i].Ancestry) != len(agents[j].Ancestry) {
			return len(agents[i].Ancestry) > len(agents[j].Ancestry)
		}
		return agents[i].ID < agents[j].ID
	})
	for i := range agents {
		a := &agents[i]
		if a.Fixture.RootID != run.rootID {
			continue
		}
		deleted, item := s.purgeFixtureAgent(ctx, a, run.requestedBy, &report.FilesRetained)
		if deleted {
			report.Deleted.Agents++
		} else if item != nil {
			report.NotDone = append(report.NotDone, *item)
		}
	}

	// 2. Schedules.
	for i := range set.Schedules {
		sc := &set.Schedules[i]
		deleted, err := s.purgeFixtureSchedule(ctx, sc, basis)
		if err != nil {
			slog.ErrorContext(ctx, "test identity purge: schedule delete failed", "schedule_id", sc.ID, "error", err)
			report.NotDone = append(report.NotDone, TestIdentityPurgeItem{Type: "schedule", ID: sc.ID, ProjectID: sc.ProjectID, Status: "failed", Reason: "store_error"})
			continue
		}
		if deleted {
			report.Deleted.Schedules++
		}
	}

	// 2b. Triggers.
	for i := range set.Triggers {
		tr := &set.Triggers[i]
		deleted, err := s.purgeFixtureTrigger(ctx, tr, basis)
		if err != nil {
			slog.ErrorContext(ctx, "test identity purge: trigger delete failed", "trigger_id", tr.ID, "error", err)
			report.NotDone = append(report.NotDone, TestIdentityPurgeItem{Type: "trigger", ID: tr.ID, ProjectID: tr.ProjectID, Status: "failed", Reason: "store_error"})
			continue
		}
		if deleted {
			report.Deleted.Triggers++
		}
	}

	// 2c. Webhook endpoints, after stamped triggers so stamped triggers are
	// already deleted and any remaining unstamped triggers attached to a
	// stamped endpoint are paused as source_deleted while the endpoint's
	// hub-scoped SecretTypeInternal rows are removed atomically.
	for i := range set.WebhookEndpoints {
		ep := &set.WebhookEndpoints[i]
		deleted, err := s.purgeFixtureWebhookEndpoint(ctx, ep, basis)
		if err != nil {
			slog.ErrorContext(ctx, "test identity purge: webhook endpoint delete failed", "endpoint_id", ep.ID, "error", err)
			report.NotDone = append(report.NotDone, TestIdentityPurgeItem{Type: "webhook_endpoint", ID: ep.ID, ProjectID: ep.ProjectID, Status: "failed", Reason: "store_error"})
			continue
		}
		if deleted {
			report.Deleted.WebhookEndpoints++
		}
	}

	// 3. Groups, before any project decision: every stamped group except a
	// project's own agents and members groups (those are created with
	// their project and go, or stay, with it in step 4). A group of the
	// identity's that holds a role on one of its projects is gone before
	// step 4 reads that project's owners, so it can never keep the project.
	for i := range set.Groups {
		g := &set.Groups[i]
		if isProjectImplicitGroup(g) {
			continue
		}
		deleted, err := s.purgeFixtureGroup(ctx, g, basis)
		if err != nil {
			slog.ErrorContext(ctx, "test identity purge: group delete failed", "group_id", g.ID, "error", err)
			report.NotDone = append(report.NotDone, TestIdentityPurgeItem{Type: "group", ID: g.ID, ProjectID: g.ProjectID, Status: "failed", Reason: "store_error"})
			continue
		}
		if deleted {
			report.Deleted.Groups++
		}
	}

	// 4. Projects.
	for i := range set.Projects {
		p := &set.Projects[i]
		if p.Fixture.RootID != run.rootID {
			continue
		}
		s.purgeFixtureProjectStep(ctx, p, basis, report)
	}

	// 5. Agents tied to the identity without its stamp: never removed,
	// always reported.
	unproven, unprovenTruncated, err := s.unprovenFixtureAgents(ctx, run.rootID)
	if err != nil {
		return report, fmt.Errorf("list unproven agents: %w", err)
	}
	report.Unproven = unproven
	report.UnprovenTruncated = unprovenTruncated

	// 6. The identity.
	if run.user == nil {
		report.Complete = len(report.NotDone) == 0 && !report.Truncated && len(report.Unproven) == 0
		return report, nil
	}
	if len(report.NotDone) > 0 || report.Truncated {
		report.IdentityKeptReason = "resources_not_done"
		return report, nil
	}
	if err := s.purgeFixtureUser(ctx, run, basis, report); err != nil {
		return report, err
	}
	report.Complete = report.IdentityDeleted
	return report, nil
}

// purgeFixtureAgent removes one stamped agent and reports whether this run
// deleted it; when it did not, item says why (nil when the agent was
// already gone). A live agent goes through the delete engine with broker
// files and branch removed and no soft-delete retention; a soft-deleted
// one, already torn down on its broker, has its row removed. A removed agent
// whose broker files an earlier delete request kept is appended to
// filesRetained.
func (s *Server) purgeFixtureAgent(ctx context.Context, listed *store.Agent, requestedBy string, filesRetained *[]TestIdentityPurgeItem) (bool, *TestIdentityPurgeItem) {
	notDone := func(status, reason string) (bool, *TestIdentityPurgeItem) {
		return false, &TestIdentityPurgeItem{Type: "agent", ID: listed.ID, ProjectID: listed.ProjectID, Status: status, Reason: reason}
	}
	a, err := s.store.GetAgent(ctx, listed.ID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return notDone("failed", "store_error")
	}
	if a.Fixture.RootID != listed.Fixture.RootID {
		// The stamp is immutable; a differing read is not this agent.
		return notDone("failed", "stamp_mismatch")
	}

	if !a.DeletedAt.IsZero() {
		// Soft-deleted: remove the row, only while it is still
		// soft-deleted (a restore in between wins).
		return s.purgeFixtureTombstoneUnknown(ctx, a, filesRetained, notDone)
	}

	if deletionActive(a) {
		return notDone("deleting", "")
	}
	finalizing := a.DeletionState == store.DeletionStateFinalizing
	if !isManagedAgentRuntime(a.Runtime) && !deleteSkipsBrokerCheck(a) && !finalizing && !s.brokerReachable(ctx, a) {
		return notDone("broker_unavailable", "")
	}
	plan, err := s.claimAgentDeletion(ctx, a.ID, agentDeleteParams{
		deleteFiles:  true,
		removeBranch: true,
		hard:         true,
		requestedBy:  requestedBy,
	})
	if _, refused := placementRefusalOf(err); refused {
		// The claim's placement pre-check refused the agent: its saved
		// placement is inconsistent, and nothing was written.
		return notDone("failed", "placement_conflict")
	}
	if err != nil {
		return notDone("failed", "store_error")
	}
	if plan == nil {
		// Not claimed: another delete holds the row or just finished. A
		// soft tombstone it left behind is removed here.
		row, gerr := s.store.GetAgent(ctx, a.ID)
		if errors.Is(gerr, store.ErrNotFound) {
			return false, nil
		}
		if gerr == nil && !row.DeletedAt.IsZero() {
			return s.purgeFixtureTombstoneUnknown(ctx, a, filesRetained, notDone)
		}
		return notDone("deleting", "")
	}
	s.events.PublishAgentStatus(ctx, plan.snapshot)
	done := s.runAgentDeletion(ctx, plan)
	timer := time.NewTimer(fixturePurgeAgentWait)
	defer timer.Stop()
	select {
	case out := <-done:
		switch out.kind {
		case deletionOutcomeDeleted:
			// A finalizing re-claim keeps the request its teardown ran
			// under, even a soft one (ptone/scion#4183), so the run may
			// have left a soft tombstone: remove it too. The agent counts
			// as removed only once its row is gone.
			deleted, item := s.purgeFixtureLeftover(ctx, listed, notDone)
			if deleted && plan.skipDispatch {
				if kept := fixturePurgeFilesRetained(listed, plan); kept != nil {
					*filesRetained = append(*filesRetained, *kept)
				}
			}
			return deleted, item
		case deletionOutcomeFailed:
			status := "failed"
			if out.code == store.DeletionCodeInDoubt {
				status = store.DeletionCodeInDoubt
			}
			return notDone(status, out.code)
		default:
			return notDone("deleting", "")
		}
	case <-timer.C:
		return notDone("deleting", "")
	}
}

// purgeFixtureLeftover re-reads a stamped agent after its delete engine
// reported deleted and reports whether its row is gone. A soft tombstone
// still stamped with the same root is hard-finalized in this run; a row
// that is live again (restored) is not done.
func (s *Server) purgeFixtureLeftover(ctx context.Context, listed *store.Agent, notDone func(status, reason string) (bool, *TestIdentityPurgeItem)) (bool, *TestIdentityPurgeItem) {
	row, err := s.store.GetAgent(ctx, listed.ID)
	if errors.Is(err, store.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return notDone("failed", "store_error")
	}
	if row.Fixture.RootID != listed.Fixture.RootID {
		return notDone("failed", "stamp_mismatch")
	}
	if row.DeletedAt.IsZero() {
		return notDone("pending", "changed_concurrently")
	}
	return s.purgeFixtureTombstone(ctx, row.ID, notDone)
}

// purgeFixtureTombstone removes a soft-deleted agent's row, only while it is
// still soft-deleted with no delete marker (a restore in between wins), and
// reports whether the row is gone.
func (s *Server) purgeFixtureTombstone(ctx context.Context, agentID string, notDone func(status, reason string) (bool, *TestIdentityPurgeItem)) (bool, *TestIdentityPurgeItem) {
	n, err := s.finalizeAgentDeletion(ctx, agentID,
		store.DeletionPredicate{States: []string{store.DeletionStateNone}, DeletedAtNotNull: true},
		store.DeletionFinalizeHard, store.DeletionFields{})
	if err != nil {
		slog.ErrorContext(ctx, "test identity purge: removing a soft-deleted agent failed", "agent_id", agentID, "error", err)
		return notDone("failed", store.DeletionCodeFinalizeFailed)
	}
	if n == 0 {
		if _, gerr := s.store.GetAgent(ctx, agentID); errors.Is(gerr, store.ErrNotFound) {
			return false, nil
		}
		return notDone("pending", "changed_concurrently")
	}
	return true, nil
}

// purgeFixtureTombstoneUnknown removes a soft tombstone that this run's
// delete did not make (purgeFixtureTombstone) and, when removed, lists it
// as retention_unknown: the soft finish cleared the stored request, so
// what that delete kept is no longer recorded.
func (s *Server) purgeFixtureTombstoneUnknown(ctx context.Context, a *store.Agent, filesRetained *[]TestIdentityPurgeItem, notDone func(status, reason string) (bool, *TestIdentityPurgeItem)) (bool, *TestIdentityPurgeItem) {
	deleted, item := s.purgeFixtureTombstone(ctx, a.ID, notDone)
	if deleted {
		*filesRetained = append(*filesRetained, fixturePurgeRetainedItem(a, fixturePurgeRetentionUnknown))
	}
	return deleted, item
}

// fixturePurgeRetentionUnknown is the filesRetained reason when the hub
// cannot tell what an earlier delete of the agent kept.
const fixturePurgeRetentionUnknown = "retention_unknown"

func fixturePurgeRetainedItem(a *store.Agent, reason string) TestIdentityPurgeItem {
	return TestIdentityPurgeItem{Type: "agent", ID: a.ID, ProjectID: a.ProjectID, Status: "removed", Reason: reason}
}

// fixturePurgeFilesRetained returns the report item for a removed agent
// whose delete finished under an earlier request (a finalizing re-claim
// skips the dispatch) that did not delete its broker files or remove its
// branch, and nil when that request removed both. A request derived
// because none was stored (plan.fallback) says nothing about what the
// earlier teardown kept: retention_unknown.
func fixturePurgeFilesRetained(a *store.Agent, plan *agentDeletionPlan) *TestIdentityPurgeItem {
	req := plan.req
	var reason string
	switch {
	case plan.fallback:
		reason = fixturePurgeRetentionUnknown
	case !req.DeleteFiles && !req.RemoveBranch:
		reason = "files_and_branch_retained"
	case !req.DeleteFiles:
		reason = "files_retained"
	case !req.RemoveBranch:
		reason = "branch_retained"
	default:
		return nil
	}
	item := fixturePurgeRetainedItem(a, reason)
	return &item
}

// purgeFixtureSchedule removes one stamped schedule with its audit row.
func (s *Server) purgeFixtureSchedule(ctx context.Context, sc *store.Schedule, basis fixturePurgeBasis) (bool, error) {
	b := fixturePurgeBasisFor(ctx, sc.Fixture)
	if b == nil {
		return false, nil
	}
	record := newScheduleAudit(ctx, mutationTypeScheduleDelete, sc.ID)
	record.AfterSummary = fixturePurgeSummary(map[string]any{"project_id": sc.ProjectID, "name": sc.Name}, *b)
	record.CorrelationID = basis.RunID
	err := s.store.WithTx(ctx, func(tx store.Store) error {
		if err := tx.DeleteSchedule(ctx, sc.ID); err != nil {
			return err
		}
		return writeFixturePurgeAuditTx(ctx, tx, record, *b)
	})
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// purgeFixtureTrigger removes one stamped trigger with its audit row.
func (s *Server) purgeFixtureTrigger(ctx context.Context, tr *store.Trigger, basis fixturePurgeBasis) (bool, error) {
	b := fixturePurgeBasisFor(ctx, tr.Fixture)
	if b == nil {
		return false, nil
	}
	record := newTriggerAudit(ctx, mutationTypeTriggerDelete, tr.ID)
	record.AfterSummary = fixturePurgeSummary(map[string]any{"project_id": tr.ProjectID, "name": tr.Name}, *b)
	record.CorrelationID = basis.RunID
	err := s.store.WithTx(ctx, func(tx store.Store) error {
		if err := tx.DeleteTrigger(ctx, tr.ID, 0); err != nil {
			return err
		}
		return writeFixturePurgeAuditTx(ctx, tx, record, *b)
	})
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	s.invalidateTriggerRuleCache(tr.ProjectID, tr.ID, 0)
	return true, nil
}

// purgeFixtureWebhookEndpoint removes one stamped webhook endpoint along with
// its hub-scoped SecretTypeInternal HMAC secret rows, pausing any unstamped
// dependent triggers as source_deleted, and writes the provenance_basis audit
// row in the same transaction.
func (s *Server) purgeFixtureWebhookEndpoint(ctx context.Context, ep *store.WebhookEndpoint, basis fixturePurgeBasis) (bool, error) {
	b := fixturePurgeBasisFor(ctx, ep.Fixture)
	if b == nil {
		return false, nil
	}
	record := newWebhookEndpointAudit(ctx, mutationTypeWebhookEndpointDelete, ep.ID)
	record.CorrelationID = basis.RunID
	err := s.store.WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockTriggerQuota(ctx, ep.ProjectID); err != nil {
			return err
		}
		pausedTriggerIDs, deletedSecretKeys, err := tx.DeleteWebhookEndpoint(ctx, ep.ProjectID, ep.ID)
		if err != nil {
			return err
		}
		record.AfterSummary = fixturePurgeSummary(map[string]any{
			"project_id":           ep.ProjectID,
			"name":                 ep.Name,
			"paused_trigger_count": len(pausedTriggerIDs),
			"deleted_secret_count": len(deletedSecretKeys),
		}, *b)
		return writeFixturePurgeAuditTx(ctx, tx, record, *b)
	})
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// purgeFixtureGroup removes one stamped group with its audit row, then
// re-evaluates the project access of the users who were in it, as the
// group API's delete does.
func (s *Server) purgeFixtureGroup(ctx context.Context, g *store.Group, basis fixturePurgeBasis) (bool, error) {
	b := fixturePurgeBasisFor(ctx, g.Fixture)
	if b == nil {
		return false, nil
	}
	lossUsers, err := transitiveGroupMemberUsers(ctx, s.store, g.ID)
	if err != nil {
		return false, err
	}
	record := &store.MutationAuditRecord{
		MutationType:  fixturePurgeGroupDeleteMutation,
		TargetType:    "group",
		TargetID:      g.ID,
		BeforeSummary: marshalDeletionAuditJSON(map[string]string{"group_id": g.ID, "slug": g.Slug, "project_id": g.ProjectID}),
		AfterSummary:  fixturePurgeSummary(nil, *b),
		Timestamp:     time.Now(),
		CorrelationID: basis.RunID,
	}
	auditActorFromContext(ctx).ApplyActor(record)
	applyHubActorFallback(record)
	err = s.store.WithTx(ctx, func(tx store.Store) error {
		if err := tx.DeleteGroup(ctx, g.ID); err != nil {
			return err
		}
		return writeFixturePurgeAuditTx(ctx, tx, record, *b)
	})
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	s.enqueueGroupChangeLoss(ctx, lossUsers)
	s.publishConduitAuthzChanged(conduitAuthzMatch{})
	return true, nil
}

// purgeFixtureProjectStep removes or keeps one stamped project
// (purgeFixtureProject) and records the result in report. A removed
// project's external effects run after its transaction commits, as for
// the project API's delete.
func (s *Server) purgeFixtureProjectStep(ctx context.Context, p *store.Project, basis fixturePurgeBasis, report *TestIdentityPurgeReport) {
	if s.deletionService == nil {
		report.NotDone = append(report.NotDone, TestIdentityPurgeItem{Type: "project", ID: p.ID, Status: "failed", Reason: "deletion_service_unavailable"})
		return
	}
	effects := s.preEnumerateDeletionEffects(ctx, p.ID)
	out, err := s.deletionService.purgeFixtureProject(ctx, p.ID, basis)
	if err != nil {
		slog.ErrorContext(ctx, "test identity purge: project step failed", "project_id", p.ID, "error", err)
		report.NotDone = append(report.NotDone, TestIdentityPurgeItem{Type: "project", ID: p.ID, Status: "failed", Reason: "store_error"})
		return
	}
	switch {
	case out.Gone:
	case out.Deleted:
		report.Deleted.Projects++
		s.executePostDeletionEffects(ctx, p.ID, out.Project, effects)
	case out.Kept:
		report.KeptProjects = append(report.KeptProjects, TestIdentityPurgeKeptProject{
			ID: p.ID, Reason: out.KeptReason, BindingsRemoved: out.BindingsRemoved, Ownerless: out.Ownerless,
		})
		if out.BindingsRemoved > 0 {
			s.publishConduitAuthzChanged(conduitAuthzMatch{UserID: basis.RootID})
		}
	case out.Pending:
		report.NotDone = append(report.NotDone, TestIdentityPurgeItem{Type: "project", ID: p.ID, Status: "pending", Reason: fixtureProjectPendingAgents})
	}
}

// isProjectImplicitGroup reports whether g is a project's own agents or
// members group, which the hub creates with the project and which stays
// with a kept project.
func isProjectImplicitGroup(g *store.Group) bool {
	return g.GroupType == store.GroupTypeProjectAgents || store.IsProjectMembersGroup(g)
}

// unprovenAgentsLimit bounds the unproven agents one report lists.
const unprovenAgentsLimit = 200

// unprovenFixtureAgents lists agents tied to rootID by owner, ancestry or
// creator (the links the user delete guard follows) whose stamp does not
// name rootID. They are reported, never removed. truncated is true when a
// link had more agents than one page holds.
func (s *Server) unprovenFixtureAgents(ctx context.Context, rootID string) (out []TestIdentityPurgeItem, truncated bool, err error) {
	seen := map[string]bool{}
	for _, filter := range []store.AgentFilter{
		{OwnerID: rootID, IncludeDeleted: true},
		{AncestorID: rootID, IncludeDeleted: true},
		{CreatedBy: rootID, IncludeDeleted: true},
	} {
		page, err := s.store.ListAgents(ctx, filter, store.ListOptions{Limit: unprovenAgentsLimit, SkipTotalCount: true})
		if err != nil {
			return nil, false, err
		}
		if page.NextCursor != "" || len(page.Items) >= unprovenAgentsLimit {
			truncated = true
		}
		for _, a := range page.Items {
			if seen[a.ID] || a.Fixture.RootID == rootID {
				continue
			}
			seen[a.ID] = true
			out = append(out, TestIdentityPurgeItem{Type: "agent", ID: a.ID, ProjectID: a.ProjectID, Status: "unproven", Reason: "no_fixture_stamp"})
		}
	}
	return out, truncated, nil
}

// purgeFixtureUser deletes the identity's row with the 2c cascade
// (deleteUserRowCascadeTx) and writes the identity-level audit row in the
// same transaction. A refusal by the cascade (agents still tied to the
// identity, or the last owner of an unstamped project) keeps the identity
// and is recorded in the report.
func (s *Server) purgeFixtureUser(ctx context.Context, run fixturePurgeRun, basis fixturePurgeBasis, report *TestIdentityPurgeReport) error {
	u := run.user
	now := s.testIdentities.clock()
	err := s.store.WithTx(ctx, func(tx store.Store) error {
		if err := deleteUserRowCascadeTx(ctx, tx, u.ID, s.membershipNow()); err != nil {
			return err
		}
		record := &store.MutationAuditRecord{
			MutationType:  run.trigger,
			TargetType:    testIdentityAuditTargetType,
			TargetID:      u.ID,
			BeforeSummary: testIdentityDeleteSummary(u),
			AfterSummary:  testIdentityPurgeSummary(report, run),
			Timestamp:     now,
		}
		run.actor.ApplyActor(record)
		applyHubActorFallback(record)
		if err := stampFixturePurgeAudit(record, basis); err != nil {
			return err
		}
		if f := fixturePurgeAuditFault; f != nil {
			if err := f(record); err != nil {
				return err
			}
		}
		if err := s.testIdentities.hooks.writeAudit(ctx, tx, record); err != nil {
			return fmt.Errorf("audit test identity purge: %w", err)
		}
		return nil
	})
	if err == nil {
		report.IdentityDeleted = true
		s.afterUserDeleted(ctx, u.ID)
		return nil
	}
	var lastOwnerErr *lastProjectOwnerDeleteError
	var blockedErr *userDeleteBlockedError
	var inProgressErr *userDeletionInProgressError
	switch {
	case errors.As(err, &inProgressErr):
		// A forced deletion of the identity is in progress; it removes
		// the identity when it completes.
		report.IdentityKeptReason = "deletion_in_progress"
		return nil
	case errors.Is(err, store.ErrNotFound):
		// Deleted concurrently: nothing is left to do.
		report.IdentityDeleted = false
		return nil
	case errors.As(err, &blockedErr):
		report.IdentityKeptReason = "owns_agents"
		report.IdentityKeptDetails = map[string]any{"agents": blockedErr.blockers.Agents, "edges": blockedErr.blockers.Edges}
		return nil
	case errors.As(err, &lastOwnerErr):
		report.IdentityKeptReason = "last_owner"
		report.IdentityKeptDetails = map[string]any{"projects": lastOwnerErr.projects}
		return nil
	case errors.Is(err, errUserRoleBindingsChanged):
		report.IdentityKeptReason = "bindings_changed"
		return nil
	}
	return err
}

// fixturePurgeSummary renders a per-resource audit summary: fields plus
// provenance_basis.
func fixturePurgeSummary(fields map[string]any, basis fixturePurgeBasis) string {
	m := map[string]any{}
	for k, v := range fields {
		m[k] = v
	}
	m["provenance_basis"] = basis
	b, err := json.Marshal(m)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// testIdentityPurgeSummary is the AfterSummary of the identity-level row.
func testIdentityPurgeSummary(report *TestIdentityPurgeReport, run fixturePurgeRun) string {
	b, _ := json.Marshal(struct {
		Deleted      TestIdentityPurgeCounts `json:"deleted"`
		KeptProjects int                     `json:"kept_projects"`
		IssuerID     string                  `json:"fixture_issuer_id"`
		Basis        string                  `json:"basis"`
		RunID        string                  `json:"purge_run_id"`
	}{report.Deleted, len(report.KeptProjects), run.issuerID, fixturePurgeBasisName, run.actor.CorrelationID})
	return string(b)
}
