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

package ruleengine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"runtime/debug"
	"strconv"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
)

// MaxBatchQuestionsCeiling is the shared engine-wide upper bound on the total
// number of questions sent in a single batched dialect request (A2.1 §8.2, §9.2).
// Adapter declarations and per-configuration limits are clamped to this ceiling.
const MaxBatchQuestionsCeiling = 32

// ErrBatchTooLarge is returned pre-flight (strictly BEFORE any provider I/O)
// by BatchDialect.EvaluateBatch when a merged request exceeds dialect byte,
// token, or request limits. The engine splits the batch deterministically in
// scheduler order and retries the smaller halves without charging the budget
// tracker for the rejected pre-flight check.
//
// Dialect obligation (C2): ErrBatchTooLarge MUST only be returned before any
// outbound provider call is issued. Returning ErrBatchTooLarge after I/O is a
// contract violation.
var ErrBatchTooLarge = errors.New("ruleengine: batch request too large")

// BatchCapability declares static multi-step batching limits for a BatchDialect
// (A2 §2). A nil BatchCapability on Capabilities disables batching for that
// dialect (single-call/group path only).
type BatchCapability struct {
	MaxQuestions     int // max Σ questions per request; <= 0 disables batching
	MaxRequestBytes  int // optional merged request byte bound; 0 = dialect default
	MaxRequestTokens int // optional merged request token bound; 0 = dialect pre-flight
}

// BatchDialect is an optional extension of Dialect for IO dialects that can
// evaluate multiple compatible reached PendingSteps in one provider request
// (A2 §2, A2.1 §9).
type BatchDialect interface {
	Dialect
	// BatchCompatKey returns an opaque key over every spec-bound field that must
	// match for two Compiled specs to share one request (resolved instance, model,
	// request options, selected-input set, choice sets, timeout, preamble, schema),
	// computed on the resolved instance. Empty means this Compiled is never batched
	// (including when resolution is non-deterministic or unattested).
	BatchCompatKey(c Compiled) string
	// Questions reports how many questions c contributes to a batched request.
	// A value <= 0 means c is never batched.
	Questions(c Compiled) int
	// QuestionLimit reports the maximum batch-union question count permitted for
	// c's resolved configuration, computed from the pre-dispatch attestation key
	// (adapter + adapter version + configured model/alias + request-shaping options).
	// A value <= 0 means the resolved configuration is unattested / ineligible and
	// c is never batched (C1).
	QuestionLimit(c Compiled) int
	// EvaluateBatch evaluates req.Items in a single provider request.
	//
	// Contract obligations:
	//   - Pre-flight size rejection (C2): ErrBatchTooLarge MUST be returned before
	//     any provider call is made.
	//   - Per-item classification (A2.1 §9 item 7a refined): len(res.Items) MUST
	//     equal len(req.Items) in the same order. Each item's AnsweredIDs MUST be
	//     set-equal to its engine-assigned req.Items[i].QuestionIDs. The dialect
	//     demuxes and classifies each item using its own spec and returns the
	//     singleton-identical outcome: Decision on success, or Err for uncertain
	//     or per-item failure.
	//   - Attribution (A2 §4 D4/S3, C3): usage/cost is recorded once on the leader
	//     (first item) and cleared on non-leaders; distinct batch items carry their
	//     own evaluation identity (cache_hit=false, no source_eval_id); same-GroupKey
	//     secondaries retain existing clone semantics.
	//   - Request-level failure (A2 §5, B(i)): returning a non-nil top-level error
	//     fails every member of the batch atomically with that singleton reason.
	//     The engine attaches the returned error read-only to each member's
	//     StepOutcome.Err; callers must not mutate shared error values.
	EvaluateBatch(ctx context.Context, req BatchRequest, budget Budget) (BatchResult, error)
}

// BatchItem is one distinct compiled-spec item within a BatchRequest.
type BatchItem struct {
	Compiled    Compiled
	Input       Input    // leader's Input (own Payload/RuleID; key-covered fields equal across items)
	QuestionIDs []string // engine-assigned request-local IDs ("q1".."qN")
}

// BatchRequest is the merged request passed to BatchDialect.EvaluateBatch.
type BatchRequest struct {
	Items        []BatchItem
	AttributedTo Input // first item's leader Input for provider call attribution
}

// BatchItemResult carries the dialect's singleton-identical classification
// outcome for one item in a BatchRequest (A2.1 §9 item 7a refined).
type BatchItemResult struct {
	QuestionIDs []string // optional echo of request-local IDs expected for this item
	AnsweredIDs []string // actual request-local IDs answered by the provider for this item
	Decision    Decision // singleton-identical Decision when Err == nil
	Err         error    // singleton-identical error (UncertainError/FailedError/etc.) when non-nil
}

// BatchResult is the response returned by BatchDialect.EvaluateBatch.
type BatchResult struct {
	Items      []BatchItemResult // len == len(req.Items), in req.Items order
	Provenance *TraceProvenance  // request-level typed operational metadata (nil if none)
}

// BatchSummary records content-free identity and counts for one executed batch.
// Used both in BatchReport and as the value of StepOutcome.Provenance["batch"].
// Size counts total member steps in the batch (including collapsed same-GroupKey
// secondaries).
type BatchSummary struct {
	ID        string `json:"id"`
	Size      int    `json:"size"`
	Questions int    `json:"questions"`
}

// Closed set of operational outcome tokens for BatchReportEntry.Outcome (A2 §7, O-7).
const (
	BatchOutcomeOK                = "ok"
	BatchOutcomeFailed            = "failed"
	BatchOutcomeMalformedResponse = "malformed_response"
	BatchOutcomeCanceled          = "canceled"
	BatchOutcomeBudget            = "budget"
)

// AllBatchOutcomes returns the closed set of valid BatchReportEntry.Outcome tokens.
func AllBatchOutcomes() []string {
	return []string{
		BatchOutcomeOK,
		BatchOutcomeFailed,
		BatchOutcomeMalformedResponse,
		BatchOutcomeCanceled,
		BatchOutcomeBudget,
	}
}

// BatchReportEntry carries per-batch operational metadata for hub metrics
// (A2 §7, O-7) without altering BatchSummary's frozen 3-key provenance shape.
// Dialect is the registered dialect name (never a provider or model name).
// Outcome is always one of the closed BatchOutcome* constants.
type BatchReportEntry struct {
	Summary BatchSummary
	Dialect string
	Outcome string
}

// BatchReport summarizes all batched requests executed by one EvaluateBatch call.
// Batches is retained for compatibility; Entries is the superset with dialect
// and closed outcome tokens.
type BatchReport struct {
	Batches []BatchSummary
	Entries []BatchReportEntry
}

type plannedUnitKind int

const (
	unitSingleton plannedUnitKind = iota
	unitGroup
	unitBatch
)

type plannedItem struct {
	leader    *PendingStep
	members   []*PendingStep // non-leader steps sharing leader.groupKey (may be nil)
	questions int
}

type plannedUnit struct {
	kind       plannedUnitKind
	items      []plannedItem
	dialect    BatchDialect
	caps       Capabilities
	ioDomain   Domain
	compatKey  string
	effectiveN int
}

// planBatches partitions a round's reached pending steps into singletons,
// same-GroupKey groups, and multi-item batches deterministically in scheduler
// order before any I/O (A2 §3, A2.1 §9.3).
func (e *Engine) planBatches(pending []*PendingStep) []plannedUnit {
	if len(pending) == 0 {
		return nil
	}

	batchingOn := e.isBatchingEnabled()

	// Phase 1: Collapse same-GroupKey steps in order of first appearance,
	// keeping invalid/non-live/duplicate steps as singletons so EvaluatePending
	// preserves exact invalid_completion semantics.
	type rawCluster struct {
		leader     *PendingStep
		members    []*PendingStep
		forceGroup bool // true when A1 rule-8 group incompatibility must fail via EvaluateGroup
	}
	var clusters []*rawCluster
	byGroupKey := make(map[string]*rawCluster)
	seenSteps := make(map[*PendingStep]struct{}, len(pending))
	seenRuns := make(map[*ChainRun]struct{}, len(pending))

	for _, p := range pending {
		if p == nil || p.run == nil || p.run.engine != e {
			clusters = append(clusters, &rawCluster{leader: p})
			continue
		}
		if _, dup := seenSteps[p]; dup {
			clusters = append(clusters, &rawCluster{leader: p})
			continue
		}
		seenSteps[p] = struct{}{}
		if !p.isLive() {
			clusters = append(clusters, &rawCluster{leader: p})
			continue
		}
		if _, dupRun := seenRuns[p.run]; dupRun {
			clusters = append(clusters, &rawCluster{leader: p})
			continue
		}
		seenRuns[p.run] = struct{}{}

		if p.groupKey != "" {
			if existing, ok := byGroupKey[p.groupKey]; ok {
				existing.members = append(existing.members, p)
				continue
			}
			c := &rawCluster{leader: p}
			byGroupKey[p.groupKey] = c
			clusters = append(clusters, c)
			continue
		}
		clusters = append(clusters, &rawCluster{leader: p})
	}

	// Validate same-GroupKey clusters against A1 rule 8: any incompatible cluster
	// is routed directly to EvaluateGroup so it fails closed with incompatible_group.
	for _, c := range clusters {
		if len(c.members) == 0 {
			continue
		}
		if !groupClusterCompatible(c.leader, c.members) {
			c.forceGroup = true
		}
	}

	// Phase 2: Partition batch-eligible clusters into compatibility buckets
	// while preserving scheduler order (slice of buckets, never map iteration).
	type bucket struct {
		consumer    string
		dialectName string
		dialect     BatchDialect
		caps        Capabilities
		ioDomain    Domain
		admittedKey string
		compatKey   string
		effectiveN  int
		items       []plannedItem
		firstOrder  int
	}

	type orderedEntry struct {
		order int
		unit  *plannedUnit // non-nil for non-batchable singleton/group
		bIdx  int          // >= 0 for first appearance of a bucket
	}

	var buckets []*bucket
	var entries []orderedEntry

	emitNonBatch := func(order int, c *rawCluster) {
		kind := unitSingleton
		if len(c.members) > 0 {
			kind = unitGroup
		}
		u := &plannedUnit{
			kind: kind,
			items: []plannedItem{{
				leader:  c.leader,
				members: c.members,
			}},
		}
		entries = append(entries, orderedEntry{order: order, unit: u, bIdx: -1})
	}

	// Audit L-1: bound cumulative batch-planning time per round so a slow or
	// wedged instance store cannot stall delivery across N distinct specs.
	// Once exceeded (or if a cluster's IO context is already done), remaining
	// clusters fail safe to singleton/group without further planning I/O.
	const maxBatchPlanBudget = 250 * time.Millisecond
	planDeadline := time.Now().Add(maxBatchPlanBudget)

	for idx, c := range clusters {
		p := c.leader
		if !batchingOn || c.forceGroup || p == nil || p.run == nil || p.run.engine != e || !p.isLive() {
			emitNonBatch(idx, c)
			continue
		}
		// A2 §3.3, §10.9: a step without AdmittedInputKey (or unhashable additions) is never batched.
		if p.input.AdmittedInputKey == "" || !p.admittedInputValid {
			emitNonBatch(idx, c)
			continue
		}
		p.run.mu.Lock()
		ioCtx := p.run.domains.IO.Ctx
		p.run.mu.Unlock()
		if time.Now().After(planDeadline) || (ioCtx != nil && ioCtx.Err() != nil) {
			emitNonBatch(idx, c)
			continue
		}
		dial, err := e.resolveDialect(p.compiled.Consumer(), p.compiled.Dialect())
		if err != nil {
			emitNonBatch(idx, c)
			continue
		}
		bd, ok := dial.(BatchDialect)
		if !ok {
			emitNonBatch(idx, c)
			continue
		}
		caps := dial.Declares()
		if caps.Batch == nil || caps.Batch.MaxQuestions <= 0 {
			emitNonBatch(idx, c)
			continue
		}
		compatKey := bd.BatchCompatKey(p.compiled)
		if compatKey == "" {
			emitNonBatch(idx, c)
			continue
		}
		qLimit := bd.QuestionLimit(p.compiled)
		if qLimit <= 0 {
			emitNonBatch(idx, c)
			continue
		}
		effectiveN := min(MaxBatchQuestionsCeiling, caps.Batch.MaxQuestions, qLimit)
		if effectiveN <= 0 {
			emitNonBatch(idx, c)
			continue
		}
		qCount := bd.Questions(p.compiled)
		if qCount <= 0 || qCount > effectiveN {
			// Single item exceeds effective cap (or reports <= 0): never split inside a spec.
			emitNonBatch(idx, c)
			continue
		}

		p.run.mu.Lock()
		ioDom := p.run.domains.IO
		p.run.mu.Unlock()

		item := plannedItem{
			leader:    p,
			members:   c.members,
			questions: qCount,
		}

		consumer := p.compiled.Consumer()
		matched := -1
		for bi, b := range buckets {
			if b.consumer == consumer &&
				b.dialectName == p.dialect &&
				b.admittedKey == p.admittedInputHash &&
				b.compatKey == compatKey &&
				b.effectiveN == effectiveN &&
				sameIODomain(b.ioDomain, ioDom) {
				matched = bi
				break
			}
		}
		if matched >= 0 {
			buckets[matched].items = append(buckets[matched].items, item)
		} else {
			bi := len(buckets)
			buckets = append(buckets, &bucket{
				consumer:    consumer,
				dialectName: p.dialect,
				dialect:     bd,
				caps:        caps,
				ioDomain:    ioDom,
				admittedKey: p.admittedInputHash,
				compatKey:   compatKey,
				effectiveN:  effectiveN,
				items:       []plannedItem{item},
				firstOrder:  idx,
			})
			entries = append(entries, orderedEntry{order: idx, bIdx: bi})
		}
	}

	// Phase 3: Emit units in deterministic scheduler order, packing each bucket
	// greedily with intact items up to effectiveN. Any 1-item chunk downgrades
	// to singleton/group so EvaluateBatch is only invoked for >= 2 items.
	var units []plannedUnit
	for _, ent := range entries {
		if ent.unit != nil {
			units = append(units, *ent.unit)
			continue
		}
		b := buckets[ent.bIdx]
		var cur []plannedItem
		curQ := 0
		flush := func() {
			if len(cur) == 0 {
				return
			}
			if len(cur) == 1 {
				kind := unitSingleton
				if len(cur[0].members) > 0 {
					kind = unitGroup
				}
				units = append(units, plannedUnit{
					kind:  kind,
					items: cur,
				})
			} else {
				units = append(units, plannedUnit{
					kind:       unitBatch,
					items:      cur,
					dialect:    b.dialect,
					caps:       b.caps,
					ioDomain:   b.ioDomain,
					compatKey:  b.compatKey,
					effectiveN: b.effectiveN,
				})
			}
			cur = nil
			curQ = 0
		}
		for _, it := range b.items {
			if len(cur) > 0 && curQ+it.questions > b.effectiveN {
				flush()
			}
			cur = append(cur, it)
			curQ += it.questions
		}
		flush()
	}

	return units
}

func sameIODomain(a, b Domain) bool {
	return a.Budget.Tracker == b.Budget.Tracker &&
		a.Budget.MaxEvalTime == b.Budget.MaxEvalTime &&
		a.Budget.CostLimit == b.Budget.CostLimit &&
		sameContextIdentity(a.Ctx, b.Ctx)
}

func groupClusterCompatible(leader *PendingStep, members []*PendingStep) bool {
	if leader == nil || leader.run == nil || leader.groupKey == "" || !leader.admittedInputValid {
		return false
	}
	leader.run.mu.Lock()
	leaderIO := leader.run.domains.IO
	leader.run.mu.Unlock()
	for _, m := range members {
		if m == nil || m.run == nil || m.groupKey != leader.groupKey || !m.admittedInputValid {
			return false
		}
		if m.admittedInputHash != leader.admittedInputHash {
			return false
		}
		if !sameCompiledSemanticIdentity(m.compiled, leader.compiled) {
			return false
		}
		m.run.mu.Lock()
		mIO := m.run.domains.IO
		m.run.mu.Unlock()
		if !sameIODomain(leaderIO, mIO) {
			return false
		}
	}
	return true
}

// EvaluateBatch plans and executes a round's reached PendingSteps in the order
// provided by the caller (A2 §2–§6). Compatible steps are fused into whole-item
// batched dialect calls up to each bucket's effective union cap; non-batchable
// steps and 1-item chunks execute via EvaluateGroup / EvaluatePending with
// identical semantics.
//
// Distinct units execute concurrently (one goroutine per unit, waiting for all
// with no early abort) and return a deterministic BatchReport in unit-index
// order plus the lowest-unit-index non-nil error (O-5 Option b).
//
// Precondition: callers must not pass duplicate *PendingStep pointers in the
// same EvaluateBatch call; because distinct units execute concurrently, passing
// the same PendingStep twice can race on claim.
func (e *Engine) EvaluateBatch(pending []*PendingStep) (BatchReport, error) {
	if e == nil {
		return BatchReport{}, errors.New("ruleengine: nil Engine")
	}
	if len(pending) == 0 {
		return BatchReport{}, nil
	}

	units := e.planBatches(pending)
	if len(units) == 0 {
		return BatchReport{}, nil
	}

	var report BatchReport
	var firstErr error
	if len(units) == 1 {
		entries, err := e.executePlannedUnit(units[0])
		for _, entry := range entries {
			report.Batches = append(report.Batches, entry.Summary)
			report.Entries = append(report.Entries, entry)
		}
		return report, err
	}

	unitEntries := make([][]BatchReportEntry, len(units))
	unitErrs := make([]error, len(units))
	var wg sync.WaitGroup
	for idx, u := range units {
		idx, u := idx, u
		wg.Add(1)
		go func() {
			defer wg.Done()
			entries, err := e.executePlannedUnit(u)
			unitEntries[idx] = entries
			unitErrs[idx] = err
		}()
	}
	wg.Wait()

	for idx := range units {
		for _, entry := range unitEntries[idx] {
			report.Batches = append(report.Batches, entry.Summary)
			report.Entries = append(report.Entries, entry)
		}
		if unitErrs[idx] != nil && firstErr == nil {
			firstErr = unitErrs[idx]
		}
	}
	return report, firstErr
}

func (e *Engine) executePlannedUnit(u plannedUnit) ([]BatchReportEntry, error) {
	switch u.kind {
	case unitSingleton:
		return nil, e.EvaluatePending(u.items[0].leader)
	case unitGroup:
		_, err := e.EvaluateGroup(u.items[0].leader, u.items[0].members)
		return nil, err
	case unitBatch:
		return e.executeBatchUnitEntries(u)
	default:
		return nil, nil
	}
}

// claimBatchStep atomically transitions p from Pending -> Dispatched under
// ChainRun.mu and registers p's interest-withdrawal callback on interest,
// returning the withdraw callback so executeBatchUnit can withdraw interest
// if this item is removed before I/O (Finding 4 ruling).
func claimBatchStep(p *PendingStep, interest *groupInterestCancel) (func(error), error) {
	if p == nil || p.run == nil {
		return nil, &FailedError{Reason: ReasonInvalidCompletion, Cause: errors.New("nil pending step")}
	}
	r := p.run
	r.mu.Lock()
	defer r.mu.Unlock()
	if p.consumed {
		return nil, &FailedError{Reason: ReasonInvalidCompletion, Cause: errors.New("completion token already used")}
	}
	if r.state != chainStatePending || r.pending != p {
		return nil, &FailedError{Reason: ReasonInvalidCompletion, Cause: errors.New("pending step not active for run")}
	}
	withdraw := interest.registerMember()
	p.consumed = true
	r.inflight = &inflightStep{
		step:   p,
		cancel: withdraw,
	}
	r.state = chainStateDispatched
	return withdraw, nil
}

func (e *Engine) executeBatchUnit(u plannedUnit) ([]BatchSummary, error) {
	entries, err := e.executeBatchUnitEntries(u)
	if len(entries) == 0 {
		return nil, err
	}
	summaries := make([]BatchSummary, len(entries))
	for i, entry := range entries {
		summaries[i] = entry.Summary
	}
	return summaries, err
}

func (e *Engine) executeBatchUnitEntries(u plannedUnit) ([]BatchReportEntry, error) {
	allSteps := flattenPlannedItems(u.items)
	inlineByStep := make(map[*PendingStep]context.Context, len(allSteps))
	for _, p := range allSteps {
		p.run.mu.Lock()
		inlineByStep[p] = p.run.domains.Inline.Ctx
		p.run.mu.Unlock()
	}

	// C1 & R-1: mint shared evalCtx and interest-withdrawal coordinator BEFORE
	// claiming any member, holding dispatcher interest across the claim loop.
	evalCtx, cancelCause := context.WithCancelCause(u.ioDomain.Ctx)
	interest := &groupInterestCancel{cancel: cancelCause}
	defer interest.release()
	releaseDispatcher := interest.registerMember()
	defer releaseDispatcher(context.Canceled)

	// Per-item claim loop (triggers-arch Finding 4 ruling): a pre-I/O claim
	// failure removes ONLY the failing item (leader + collapsed same-GroupKey
	// secondaries), leaving all other items untouched.
	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	type claimedEntry struct {
		item      plannedItem
		withdraws []func(error)
	}
	claimedItems := make([]claimedEntry, 0, len(u.items))

	for _, it := range u.items {
		itemSteps := make([]*PendingStep, 0, 1+len(it.members))
		itemSteps = append(itemSteps, it.leader)
		itemSteps = append(itemSteps, it.members...)

		var claimedSteps []*PendingStep
		var itemWithdraws []func(error)
		failedIdx := -1
		var claimErr error

		for idx, p := range itemSteps {
			w, err := claimBatchStep(p, interest)
			if err != nil {
				failedIdx = idx
				claimErr = err
				break
			}
			claimedSteps = append(claimedSteps, p)
			itemWithdraws = append(itemWithdraws, w)
		}

		if failedIdx >= 0 {
			recordErr(claimErr)
			failStep := itemSteps[failedIdx]
			failStep.run.failInvalidCompletion(failStep, claimErr)

			// For a group item (leader + collapsed secondaries), already-claimed
			// and remaining live steps of THIS item fail with incompatible_group
			// (mirroring EvaluateGroup chain.go:1284-1298); singleton items only
			// have the single failing step which already got failInvalidCompletion.
			for j, c := range claimedSteps {
				c.run.completePending(c, StepOutcome{
					Index:   c.index,
					Dialect: c.dialect,
					Kind:    c.kind,
					Class:   StepClassFailed,
					Reason:  ReasonIncompatibleGroup,
					Domain:  DomainIO,
					Err:     claimErr,
				}, nil, nil)
				itemWithdraws[j](context.Canceled)
			}
			for _, rem := range itemSteps[failedIdx+1:] {
				if rem.claimForCompletion() == nil {
					rem.run.completePending(rem, StepOutcome{
						Index:   rem.index,
						Dialect: rem.dialect,
						Kind:    rem.kind,
						Class:   StepClassFailed,
						Reason:  ReasonIncompatibleGroup,
						Domain:  DomainIO,
						Err:     &FailedError{Reason: ReasonIncompatibleGroup, Cause: claimErr},
					}, nil, nil)
				}
			}
			continue
		}
		claimedItems = append(claimedItems, claimedEntry{item: it, withdraws: itemWithdraws})
	}

	if len(claimedItems) == 0 {
		releaseDispatcher(context.Canceled)
		return nil, firstErr
	}

	// Per-item dialect re-admission check before I/O (Finding 4 ruling):
	// an admission failure fails ONLY that item with its admission reason and
	// withdraws its interest, leaving surviving items untouched.
	survivingItems := make([]plannedItem, 0, len(claimedItems))
	for _, ce := range claimedItems {
		itemSteps := make([]*PendingStep, 0, 1+len(ce.item.members))
		itemSteps = append(itemSteps, ce.item.leader)
		itemSteps = append(itemSteps, ce.item.members...)

		var admErr error
		for _, p := range itemSteps {
			if _, err := e.resolveDialect(p.compiled.Consumer(), p.compiled.Dialect()); err != nil {
				admErr = err
				break
			}
		}
		if admErr != nil {
			reason := classifyErrorReason(admErr, StepClassFailed, Capabilities{})
			for j, m := range itemSteps {
				m.run.completePending(m, StepOutcome{
					Index:   m.index,
					Dialect: m.dialect,
					Kind:    m.kind,
					Class:   StepClassFailed,
					Reason:  reason,
					Domain:  DomainIO,
					Err:     admErr,
				}, nil, nil)
				ce.withdraws[j](context.Canceled)
			}
			continue
		}

		// L-2: prune items whose steps are all already canceled before dispatch
		// via the per-item removal path (canceled, Elapsed 0, interest withdrawn,
		// NO provenance.batch) so canceled items never consume wire questions.
		itemAllCanceled := true
		for _, m := range itemSteps {
			if ic := inlineByStep[m]; ic == nil || ic.Err() == nil {
				itemAllCanceled = false
				break
			}
		}
		if itemAllCanceled {
			for j, m := range itemSteps {
				m.run.completePending(m, StepOutcome{
					Index:   m.index,
					Dialect: m.dialect,
					Kind:    m.kind,
					Class:   StepClassCanceled,
					Reason:  celengine.ReasonCanceled,
					Domain:  DomainIO,
					Err:     &FailedError{Reason: celengine.ReasonCanceled, Cause: inlineByStep[m].Err()},
				}, nil, nil)
				ce.withdraws[j](context.Canceled)
			}
			continue
		}
		survivingItems = append(survivingItems, ce.item)
	}

	// All surviving members are claimed and admitted; release dispatcher interest
	// and wire the all-inline-canceled cascade over surviving members only.
	releaseDispatcher(context.Canceled)
	if len(survivingItems) == 0 {
		return nil, firstErr
	}

	survivingSteps := flattenPlannedItems(survivingItems)
	survivingInlineCtxs := make([]context.Context, len(survivingSteps))
	for i, p := range survivingSteps {
		survivingInlineCtxs[i] = inlineByStep[p]
	}
	runCtx, stopCascade := cascadeAllCanceledContext(evalCtx, survivingInlineCtxs)
	defer stopCascade()

	return e.runClaimedBatchChunk(runCtx, u, survivingItems, inlineByStep), firstErr
}

func (e *Engine) runClaimedBatchChunk(
	evalCtx context.Context,
	u plannedUnit,
	items []plannedItem,
	inlineByStep map[*PendingStep]context.Context,
) []BatchReportEntry {
	chunkSteps := flattenPlannedItems(items)

	// Cancel-at-barrier checks (0 calls).
	if ctxErr := u.ioDomain.Ctx.Err(); ctxErr != nil {
		completeChunkCanceled(chunkSteps, ctxErr)
		return nil
	}
	allInlineCanceled := true
	var firstInlineErr error
	for _, p := range chunkSteps {
		if ic := inlineByStep[p]; ic == nil || ic.Err() == nil {
			allInlineCanceled = false
			break
		} else if firstInlineErr == nil {
			firstInlineErr = ic.Err()
		}
	}
	if allInlineCanceled {
		completeChunkCanceled(chunkSteps, firstInlineErr)
		return nil
	}

	// Exhausted IO tracker at dispatch -> budget, 0 calls.
	if u.ioDomain.Budget.Tracker != nil && u.ioDomain.Budget.Tracker.Exhausted() {
		for _, p := range chunkSteps {
			p.run.completePending(p, StepOutcome{
				Index:   p.index,
				Dialect: p.dialect,
				Kind:    p.kind,
				Class:   StepClassBudget,
				Reason:  ReasonBudgetExhausted,
				Domain:  DomainIO,
				Err:     ErrBudgetExhausted,
			}, nil, nil)
		}
		return nil
	}

	// Single-item half (e.g. after ErrBatchTooLarge split) runs via single-call path.
	if len(items) == 1 {
		e.executeClaimedSingleItem(evalCtx, u, items[0], inlineByStep)
		return nil
	}

	// Assign request-local IDs "q1".."qN" in scheduler order.
	batchItems := make([]BatchItem, len(items))
	qSeq := 0
	for i, it := range items {
		qIDs := make([]string, it.questions)
		for j := 0; j < it.questions; j++ {
			qSeq++
			qIDs[j] = "q" + strconv.Itoa(qSeq)
		}
		batchItems[i] = BatchItem{
			Compiled:    it.leader.compiled,
			Input:       it.leader.input,
			QuestionIDs: qIDs,
		}
	}
	totalQuestions := qSeq
	req := BatchRequest{
		Items:        batchItems,
		AttributedTo: items[0].leader.input,
	}

	res, elapsed, evalErr := e.evaluateBatchCoreSafe(evalCtx, u.dialect, u.caps, req, u.ioDomain.Budget)

	// Pre-flight ErrBatchTooLarge splits deterministically without charging tracker (A2 §3.7, C2).
	if errors.Is(evalErr, ErrBatchTooLarge) {
		mid := len(items) / 2
		left := e.runClaimedBatchChunk(evalCtx, u, items[:mid], inlineByStep)
		right := e.runClaimedBatchChunk(evalCtx, u, items[mid:], inlineByStep)
		return append(left, right...)
	}

	batchID := fmt.Sprintf("bat-%d", e.batchSeq.Add(1))
	summary := BatchSummary{
		ID:        batchID,
		Size:      len(chunkSteps),
		Questions: totalQuestions,
	}
	dialectName := u.dialect.Name()

	// Request-level failure: fail EVERY member atomically with the exact singleton
	// reason (A2 §5, B(i): evalErr is shared read-only across members).
	if evalErr != nil {
		reqProv := filterValidProvenance(provenanceFields(res.Provenance), u.caps)
		e.completeChunkAtomicFailure(items, inlineByStep, u.caps, summary, reqProv, elapsed, evalErr)
		return []BatchReportEntry{{
			Summary: summary,
			Dialect: dialectName,
			Outcome: classifyBatchOutcome(evalErr),
		}}
	}

	// Structural & key-set guard (A2 §5 D1, A2.1 §9 item 7a refined): checked
	// before ANY step completes; any violation fails EVERY member as malformed_response.
	if guardErr := validateBatchResult(req, res, totalQuestions); guardErr != nil {
		malErr := &FailedError{Reason: ReasonMalformedResponse, Cause: guardErr}
		reqProv := filterValidProvenance(provenanceFields(res.Provenance), u.caps)
		e.completeChunkAtomicFailure(items, inlineByStep, u.caps, summary, reqProv, elapsed, malErr)
		return []BatchReportEntry{{
			Summary: summary,
			Dialect: dialectName,
			Outcome: BatchOutcomeMalformedResponse,
		}}
	}

	// Demux per item and distribute to leaders + collapsed same-GroupKey secondaries.
	reqProv := filterValidProvenance(provenanceFields(res.Provenance), u.caps)
	chargedAttributed := false

	for i, it := range items {
		itemRes := res.Items[i]
		groupID := ""
		if len(it.members) > 0 {
			groupID = fmt.Sprintf("grp-%d", e.groupSeq.Add(1))
		}

		leaderOut := classifyDecisionToOutcome(
			it.leader.index,
			it.leader.dialect,
			it.leader.kind,
			DomainIO,
			groupID,
			u.caps,
			itemRes.Decision,
			elapsed,
			itemRes.Err,
		)
		leaderOut.GroupElapsed = elapsed
		leaderOut.Provenance = mergeBatchProvenance(reqProv, leaderOut.Provenance, summary)

		itemSteps := make([]*PendingStep, 0, 1+len(it.members))
		itemSteps = append(itemSteps, it.leader)
		itemSteps = append(itemSteps, it.members...)

		for _, m := range itemSteps {
			if ic := inlineByStep[m]; ic != nil && ic.Err() != nil {
				m.run.completePending(m, StepOutcome{
					Index:        m.index,
					Dialect:      m.dialect,
					Kind:         m.kind,
					Class:        StepClassCanceled,
					Reason:       celengine.ReasonCanceled,
					Elapsed:      0,
					GroupElapsed: 0,
					GroupID:      groupID,
					Domain:       DomainIO,
					Provenance:   map[string]any{ProvenanceKeyBatch: summary},
					Err:          &FailedError{Reason: celengine.ReasonCanceled, Cause: ic.Err()},
				}, nil, nil)
				continue
			}
			out := cloneStepOutcome(leaderOut)
			out.Index = m.index
			if !chargedAttributed {
				out.Elapsed = elapsed
			} else {
				out.Elapsed = 0
			}
			var detail any
			if m.kind == KindJudgment && out.Class == StepClassPass {
				detail = copyJudgmentDetail(itemRes.Decision.Detail, u.caps.CopyDetail)
			}
			if m.run.completePending(m, out, detail, u.caps.CopyDetail) && !chargedAttributed {
				chargedAttributed = true
			}
		}
	}

	outcome := BatchOutcomeOK
	if allItemsAttributedRequestFailure(res.Items) {
		outcome = classifyBatchOutcome(res.Items[0].Err)
	}
	return []BatchReportEntry{{
		Summary: summary,
		Dialect: dialectName,
		Outcome: outcome,
	}}
}

func allItemsAttributedRequestFailure(items []BatchItemResult) bool {
	if len(items) == 0 {
		return false
	}
	for _, it := range items {
		if it.Err == nil || len(it.AnsweredIDs) != 0 {
			return false
		}
	}
	return true
}

func classifyBatchOutcome(err error) string {
	if err == nil {
		return BatchOutcomeOK
	}
	if errors.Is(err, ErrBudgetExhausted) {
		return BatchOutcomeBudget
	}
	if errors.Is(err, context.Canceled) {
		return BatchOutcomeCanceled
	}
	var fe *FailedError
	if errors.As(err, &fe) {
		switch fe.Reason {
		case ReasonBudgetExhausted:
			return BatchOutcomeBudget
		case celengine.ReasonCanceled:
			return BatchOutcomeCanceled
		case ReasonMalformedResponse:
			return BatchOutcomeMalformedResponse
		}
	}
	return BatchOutcomeFailed
}

func (e *Engine) executeClaimedSingleItem(
	evalCtx context.Context,
	u plannedUnit,
	it plannedItem,
	inlineByStep map[*PendingStep]context.Context,
) {
	groupID := ""
	if len(it.members) > 0 {
		groupID = fmt.Sprintf("grp-%d", e.groupSeq.Add(1))
	}
	dec, elapsed, evalErr := e.evaluateCoreSafe(evalCtx, it.leader.compiled, it.leader.input, u.ioDomain.Budget)
	leaderOut := classifyDecisionToOutcome(it.leader.index, it.leader.dialect, it.leader.kind, DomainIO, groupID, u.caps, dec, elapsed, evalErr)
	if len(it.members) > 0 {
		leaderOut.GroupElapsed = elapsed
	}

	itemSteps := make([]*PendingStep, 0, 1+len(it.members))
	itemSteps = append(itemSteps, it.leader)
	itemSteps = append(itemSteps, it.members...)

	chargedAttributed := false
	for _, m := range itemSteps {
		if ic := inlineByStep[m]; ic != nil && ic.Err() != nil {
			m.run.completePending(m, StepOutcome{
				Index:   m.index,
				Dialect: m.dialect,
				Kind:    m.kind,
				Class:   StepClassCanceled,
				Reason:  celengine.ReasonCanceled,
				GroupID: groupID,
				Domain:  DomainIO,
				Err:     &FailedError{Reason: celengine.ReasonCanceled, Cause: ic.Err()},
			}, nil, nil)
			continue
		}
		out := cloneStepOutcome(leaderOut)
		out.Index = m.index
		if !chargedAttributed {
			out.Elapsed = elapsed
		} else {
			out.Elapsed = 0
		}
		var detail any
		if m.kind == KindJudgment && out.Class == StepClassPass {
			detail = copyJudgmentDetail(dec.Detail, u.caps.CopyDetail)
		}
		if m.run.completePending(m, out, detail, u.caps.CopyDetail) && !chargedAttributed {
			chargedAttributed = true
		}
	}
}

func (e *Engine) completeChunkAtomicFailure(
	items []plannedItem,
	inlineByStep map[*PendingStep]context.Context,
	caps Capabilities,
	summary BatchSummary,
	reqProv map[string]any,
	elapsed time.Duration,
	evalErr error,
) {
	chargedAttributed := false
	for _, it := range items {
		groupID := ""
		if len(it.members) > 0 {
			groupID = fmt.Sprintf("grp-%d", e.groupSeq.Add(1))
		}
		itemSteps := make([]*PendingStep, 0, 1+len(it.members))
		itemSteps = append(itemSteps, it.leader)
		itemSteps = append(itemSteps, it.members...)

		for _, m := range itemSteps {
			if ic := inlineByStep[m]; ic != nil && ic.Err() != nil {
				m.run.completePending(m, StepOutcome{
					Index:        m.index,
					Dialect:      m.dialect,
					Kind:         m.kind,
					Class:        StepClassCanceled,
					Reason:       celengine.ReasonCanceled,
					Elapsed:      0,
					GroupElapsed: 0,
					GroupID:      groupID,
					Domain:       DomainIO,
					Provenance:   map[string]any{ProvenanceKeyBatch: summary},
					Err:          &FailedError{Reason: celengine.ReasonCanceled, Cause: ic.Err()},
				}, nil, nil)
				continue
			}
			out := classifyDecisionToOutcome(m.index, m.dialect, m.kind, DomainIO, groupID, caps, Decision{}, elapsed, evalErr)
			out.GroupElapsed = elapsed
			out.Provenance = mergeBatchProvenance(reqProv, nil, summary)
			if !chargedAttributed {
				out.Elapsed = elapsed
			} else {
				out.Elapsed = 0
			}
			if m.run.completePending(m, out, nil, nil) && !chargedAttributed {
				chargedAttributed = true
			}
		}
	}
}

func completeChunkCanceled(steps []*PendingStep, cause error) {
	for _, p := range steps {
		p.run.completePending(p, StepOutcome{
			Index:   p.index,
			Dialect: p.dialect,
			Kind:    p.kind,
			Class:   StepClassCanceled,
			Reason:  celengine.ReasonCanceled,
			Domain:  DomainIO,
			Err:     &FailedError{Reason: celengine.ReasonCanceled, Cause: cause},
		}, nil, nil)
	}
}

func (e *Engine) evaluateBatchCoreSafe(
	ctx context.Context,
	bd BatchDialect,
	caps Capabilities,
	req BatchRequest,
	budget Budget,
) (res BatchResult, elapsed time.Duration, err error) {
	nowFn := budget.nowFn()
	start := nowFn()
	defer func() {
		if rec := recover(); rec != nil {
			elapsed = max(nowFn().Sub(start), time.Duration(0))
			if budget.Tracker != nil {
				budget.Tracker.Charge(elapsed)
			}
			slog.Error("ruleengine: batch dialect panic recovered",
				"dialect", bd.Name(),
				"panic", fmt.Sprint(rec),
				"stack", string(debug.Stack()),
			)
			res = BatchResult{}
			err = &FailedError{
				Reason: ReasonEvalFailed,
				Cause:  errDialectPanic,
			}
		}
	}()
	return e.evaluateBatchCore(ctx, bd, caps, req, budget)
}

func (e *Engine) evaluateBatchCore(
	ctx context.Context,
	bd BatchDialect,
	caps Capabilities,
	req BatchRequest,
	budget Budget,
) (BatchResult, time.Duration, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return BatchResult{}, 0, &FailedError{Reason: celengine.ReasonCanceled, Cause: err}
	}
	if budget.Tracker != nil && budget.Tracker.Exhausted() {
		return BatchResult{}, 0, ErrBudgetExhausted
	}

	evalTimeout := caps.MaxEvalTime
	boundFromTracker := false
	if budget.MaxEvalTime > 0 && (evalTimeout == 0 || budget.MaxEvalTime < evalTimeout) {
		evalTimeout = budget.MaxEvalTime
	}
	if budget.Tracker != nil {
		rem := budget.Tracker.Remaining()
		if rem <= 0 {
			return BatchResult{}, 0, ErrBudgetExhausted
		}
		if evalTimeout == 0 || rem < evalTimeout {
			evalTimeout = rem
			boundFromTracker = true
		}
	}

	effBudget := budget
	if evalTimeout > 0 {
		effBudget.MaxEvalTime = evalTimeout
	}

	nowFn := budget.nowFn()
	start := nowFn()

	evalCtx := ctx
	var cancel context.CancelFunc
	if evalTimeout > 0 {
		cause := errDialectEvalTimeout
		if boundFromTracker {
			cause = errTrackerTimeout
		}
		evalCtx, cancel = context.WithTimeoutCause(ctx, evalTimeout, cause)
		defer cancel()
	}

	if err := ctx.Err(); err != nil {
		return BatchResult{}, 0, &FailedError{Reason: celengine.ReasonCanceled, Cause: err}
	}

	res, err := bd.EvaluateBatch(evalCtx, req, effBudget)
	elapsed := max(nowFn().Sub(start), time.Duration(0))

	// Pre-flight ErrBatchTooLarge: zero I/O occurred, so do not charge tracker
	// unless caller context is already done.
	if errors.Is(err, ErrBatchTooLarge) {
		if callerErr := ctx.Err(); callerErr != nil {
			return BatchResult{}, 0, &FailedError{Reason: celengine.ReasonCanceled, Cause: callerErr}
		}
		return BatchResult{}, 0, ErrBatchTooLarge
	}

	if budget.Tracker != nil {
		budget.Tracker.Charge(elapsed)
	}

	if err != nil {
		if callerErr := ctx.Err(); callerErr != nil {
			return BatchResult{}, elapsed, &FailedError{
				Reason: celengine.ReasonCanceled,
				Cause:  errors.Join(callerErr, err),
			}
		}
		trackerDeadline := errors.Is(context.Cause(evalCtx), errTrackerTimeout) ||
			elapsed >= evalTimeout-EngineDeadlineMargin(evalTimeout)
		if boundFromTracker && trackerDeadline && isTimeoutOrCancelFailure(err) {
			budget.Tracker.Exhaust()
			return BatchResult{}, elapsed, fmt.Errorf("%w: %w", ErrBudgetExhausted, err)
		}
		if errors.Is(context.Cause(evalCtx), errDialectEvalTimeout) && isTimeoutOrCancelFailure(err) {
			return BatchResult{}, elapsed, &FailedError{
				Reason: celengine.ReasonTimeout,
				Cause:  errors.Join(&celengine.EvalError{Reason: celengine.ReasonTimeout}, err),
			}
		}
		return BatchResult{Provenance: res.Provenance}, elapsed, err
	}

	// Post-return late-success classification by bounding cause (mirrors evaluateCore).
	if callerErr := ctx.Err(); callerErr != nil {
		return BatchResult{}, elapsed, &FailedError{
			Reason: celengine.ReasonCanceled,
			Cause:  callerErr,
		}
	}
	if evalTimeout > 0 {
		cause := context.Cause(evalCtx)
		if boundFromTracker {
			if errors.Is(cause, errTrackerTimeout) || elapsed > evalTimeout+EngineDeadlineMargin(evalTimeout) {
				budget.Tracker.Exhaust()
				if cause == nil {
					cause = errTrackerTimeout
				}
				return BatchResult{}, elapsed, fmt.Errorf("%w: %w", ErrBudgetExhausted, cause)
			}
		} else if errors.Is(cause, errDialectEvalTimeout) || elapsed > evalTimeout+EngineDeadlineMargin(evalTimeout) {
			if cause == nil {
				cause = errDialectEvalTimeout
			}
			return BatchResult{}, elapsed, &FailedError{
				Reason: celengine.ReasonTimeout,
				Cause:  errors.Join(&celengine.EvalError{Reason: celengine.ReasonTimeout}, cause),
			}
		}
	}
	return res, elapsed, nil
}

// validateBatchResult enforces the engine structural & key-set guard (A2 §5 D1,
// A2.1 §9 item 7a refined & addendum 4d):
//   - len(res.Items) == len(req.Items) is always enforced.
//   - All-items-failed pass-through (§9 addendum 4d, Part I (B)(ii)): when every
//     item has Err != nil and len(AnsweredIDs) == 0, per-item attributed request
//     failures pass through without re-labelling as malformed_response (any
//     populated QuestionIDs are still checked).
//   - Otherwise (any Err == nil or any non-empty AnsweredIDs), every item's
//     AnsweredIDs must be set-equal to req.Items[i].QuestionIDs and the union
//     must equal totalQuestions.
func validateBatchResult(req BatchRequest, res BatchResult, totalQuestions int) error {
	if len(res.Items) != len(req.Items) {
		return fmt.Errorf("batch result item count %d != request item count %d", len(res.Items), len(req.Items))
	}

	allFailedEmpty := len(res.Items) > 0
	for _, item := range res.Items {
		if item.Err == nil || len(item.AnsweredIDs) > 0 {
			allFailedEmpty = false
			break
		}
	}
	if allFailedEmpty {
		for i, reqItem := range req.Items {
			resItem := res.Items[i]
			if len(resItem.QuestionIDs) > 0 {
				expected := make(map[string]struct{}, len(reqItem.QuestionIDs))
				for _, qid := range reqItem.QuestionIDs {
					expected[qid] = struct{}{}
				}
				if err := checkExactIDSet(resItem.QuestionIDs, expected, i, "QuestionIDs"); err != nil {
					return err
				}
			}
		}
		return nil
	}

	seenUnion := make(map[string]struct{}, totalQuestions)
	for i, reqItem := range req.Items {
		resItem := res.Items[i]
		expected := make(map[string]struct{}, len(reqItem.QuestionIDs))
		for _, qid := range reqItem.QuestionIDs {
			expected[qid] = struct{}{}
		}
		if len(resItem.QuestionIDs) > 0 {
			if err := checkExactIDSet(resItem.QuestionIDs, expected, i, "QuestionIDs"); err != nil {
				return err
			}
		}
		if err := checkExactIDSet(resItem.AnsweredIDs, expected, i, "AnsweredIDs"); err != nil {
			return err
		}
		for _, aid := range resItem.AnsweredIDs {
			if _, dup := seenUnion[aid]; dup {
				return fmt.Errorf("batch item %d reuses answered question id %q across items", i, truncateGuardID(aid))
			}
			seenUnion[aid] = struct{}{}
		}
	}
	if len(seenUnion) != totalQuestions {
		return fmt.Errorf("batch union answered count %d != expected %d", len(seenUnion), totalQuestions)
	}
	return nil
}

func checkExactIDSet(got []string, expected map[string]struct{}, itemIdx int, label string) error {
	if len(got) != len(expected) {
		return fmt.Errorf("batch item %d %s count %d != expected %d", itemIdx, label, len(got), len(expected))
	}
	seen := make(map[string]struct{}, len(got))
	for _, id := range got {
		if _, ok := expected[id]; !ok {
			return fmt.Errorf("batch item %d %s contains unexpected id %q", itemIdx, label, truncateGuardID(id))
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("batch item %d %s contains duplicate id %q", itemIdx, label, truncateGuardID(id))
		}
		seen[id] = struct{}{}
	}
	return nil
}

// truncateGuardID sanitizes and bounds provider-supplied IDs embedded in guard
// error text to at most 64 printable ASCII bytes plus "..." (audit I-2).
func truncateGuardID(id string) string {
	const maxBytes = 64
	truncated := len(id) > maxBytes
	limit := len(id)
	if truncated {
		limit = maxBytes
	}
	buf := make([]byte, limit, limit+3)
	for i := 0; i < limit; i++ {
		b := id[i]
		if b < 0x20 || b > 0x7e {
			buf[i] = '?'
		} else {
			buf[i] = b
		}
	}
	if truncated {
		buf = append(buf, '.', '.', '.')
	}
	return string(buf)
}

func flattenPlannedItems(items []plannedItem) []*PendingStep {
	total := 0
	for _, it := range items {
		total += 1 + len(it.members)
	}
	out := make([]*PendingStep, 0, total)
	for _, it := range items {
		out = append(out, it.leader)
		out = append(out, it.members...)
	}
	return out
}

func provenanceFields(p *TraceProvenance) map[string]any {
	if p == nil {
		return nil
	}
	return p.Fields
}

func mergeBatchProvenance(reqProv, itemProv map[string]any, summary BatchSummary) map[string]any {
	out := make(map[string]any, len(reqProv)+len(itemProv)+1)
	maps.Copy(out, reqProv)
	maps.Copy(out, itemProv)
	out[ProvenanceKeyBatch] = summary
	return out
}
