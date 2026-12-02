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

package messagepolicy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
)

type canonicalAdmittedInputPayload struct {
	AllowlistRef  string                `json:"allowlist_ref"`
	ChoiceSets    []groupKeyStringSlice `json:"choice_sets,omitempty"`
	Consumer      string                `json:"consumer"`
	Dialect       string                `json:"dialect"`
	InputFields   []provider.InputField `json:"input_fields,omitempty"`
	MaxEvalTimeNs int64                 `json:"max_eval_time_ns"`
	Params        []groupKeyStringPair  `json:"params,omitempty"`
	ProjectID     string                `json:"project_id"`
}

// encodeAdmittedInputPayload serializes canonicalAdmittedInputPayload for
// AdmittedInputKey. Exposed as a package-level hook so internal tests can
// exercise the encode-error fail-closed path (triggers-arch D-A).
var encodeAdmittedInputPayload = func(payload canonicalAdmittedInputPayload) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// AdmittedInputKey computes the canonical SHA-256 identity key for
// ruleengine.Input.AdmittedInputKey on chain-native policies with judgment
// steps (SEC-S1-M1, P4+P5 §2.1).
//
// It covers consumer, dialect, projectID, AllowlistRef, MaxEvalTimeNs, and the
// full System One input (Fields, ChoiceSets, Params), while intentionally
// excluding RuleID, Revision, and ElementIndex so distinct policies in the same
// project with identical input coalesce in EvaluateGroup without hitting
// incompatible_group, and distinct projects never group together.
func AdmittedInputKey(req systemone.Request, cfg GroupKeyConfig) string {
	consumer := strings.TrimSpace(cfg.Consumer)
	if consumer == "" {
		consumer = ConsumerName
	}
	dialect := strings.TrimSpace(cfg.Dialect)
	if dialect == "" {
		dialect = systemone.DialectName
	}
	projectID := strings.TrimSpace(req.ProjectID)
	allowlistRef := strings.TrimSpace(cfg.AllowlistRef)
	if allowlistRef == "" {
		allowlistRef = projectID
	}

	fields := make([]provider.InputField, len(req.Input.Fields))
	copy(fields, req.Input.Fields)
	sort.Slice(fields, func(i, j int) bool {
		if fields[i].Name != fields[j].Name {
			return fields[i].Name < fields[j].Name
		}
		if fields[i].Kind != fields[j].Kind {
			return fields[i].Kind < fields[j].Kind
		}
		if fields[i].Trust != fields[j].Trust {
			return fields[i].Trust < fields[j].Trust
		}
		return fields[i].Value < fields[j].Value
	})

	var choiceSets []groupKeyStringSlice
	if len(req.Input.ChoiceSets) > 0 {
		keys := make([]string, 0, len(req.Input.ChoiceSets))
		for k := range req.Input.ChoiceSets {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		choiceSets = make([]groupKeyStringSlice, 0, len(keys))
		for _, k := range keys {
			choiceSets = append(choiceSets, groupKeyStringSlice{
				Key:    k,
				Values: req.Input.ChoiceSets[k],
			})
		}
	}

	var params []groupKeyStringPair
	if len(req.Input.Params) > 0 {
		keys := make([]string, 0, len(req.Input.Params))
		for k := range req.Input.Params {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		params = make([]groupKeyStringPair, 0, len(keys))
		for _, k := range keys {
			params = append(params, groupKeyStringPair{
				Key:   k,
				Value: req.Input.Params[k],
			})
		}
	}

	payload := canonicalAdmittedInputPayload{
		AllowlistRef:  allowlistRef,
		ChoiceSets:    choiceSets,
		Consumer:      consumer,
		Dialect:       dialect,
		InputFields:   fields,
		MaxEvalTimeNs: int64(cfg.MaxEvalTime),
		Params:        params,
		ProjectID:     projectID,
	}

	raw, err := encodeAdmittedInputPayload(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return "s1input:v1:" + hex.EncodeToString(sum[:])
}

// ChainPartitionPolicy describes one admitted chain-native policy submitted to
// the Phase A round scheduler for a single partition (origin, independent-copy,
// or one dependent copy unit).
type ChainPartitionPolicy struct {
	Index             int
	PolicyID          string
	PolicyName        string
	Revision          int64
	Steps             []ChainStepInput
	RejectReason      string
	RejectRemediation string
	Digest            string // precomputed chain_digest; computed if empty
}

// ChainPartitionResult holds the Classification and elapsed duration produced
// by RunChainPartition for one ChainPartitionPolicy.
type ChainPartitionResult struct {
	Index          int
	Classification Classification
	Elapsed        time.Duration
}

// chainRunBuildOptions configures the single shared ChainRun constructor used
// by both the gate/shadow round scheduler (RunChainPartition) and /test
// (EvaluateChainTestWithJudgments) so only compile mode, grouping, and
// synthetic test judgments differ (Review R1).
type chainRunBuildOptions struct {
	policyID           string
	revision           int64
	steps              []ChainStepInput
	rejectReason       string
	rejectRemediation  string
	digest             string
	projectID          string
	facts              Facts
	baseAct            map[string]any
	baseReq            systemone.Request
	admittedInputKey   string
	keyCfg             GroupKeyConfig
	celTracker         *ruleengine.BudgetTracker
	celMaxEvalTime     time.Duration
	soBudget           time.Duration
	useCachedCEL       bool // true for gate/shadow (Source form); false for /test (uncached Compile)
	enableGrouping     bool // true for gate/shadow; false for /test
	syntheticJudgments map[string]*systemone.Evaluation
}

func (e *Evaluator) newPolicyChainRun(
	soCtx context.Context,
	opts chainRunBuildOptions,
) (*ruleengine.ChainRun, *stepPolicyRecorder, *Classification) {
	// Guard against an empty AdmittedInputKey (triggers-arch D-A): never pass
	// an empty key into NewChainRun, which would silently fall back to the
	// per-RuleID hash and disable grouping on an internal encode error.
	if strings.TrimSpace(opts.admittedInputKey) == "" {
		prov := NewPreRunChainProvenance(string(ruleengine.StepClassFailed), ReasonAdmittedInputKeyUnavailable)
		prov.Digest = opts.digest
		cls := Classification{
			Class:           ClassFailed,
			Reason:          ReasonAdmittedInputKeyUnavailable,
			ChainProvenance: prov,
		}
		return nil, nil, &cls
	}
	elems := make([]ruleengine.ChainElement, len(opts.steps))
	scope := ScopeForPolicy(opts.policyID, opts.revision)
	envRef := ChainStepEnvironmentRef()
	bodyOversize := len(opts.facts.Message.Body) > MaxBodyBytes
	var bodyTruncatedSteps map[int]bool
	if bodyOversize {
		bodyTruncatedSteps = make(map[int]bool)
	}

	for si, st := range opts.steps {
		switch st.Role {
		case StepRoleGuard, StepRoleViolation:
			if opts.useCachedCEL {
				if bodyOversize {
					compiled, err := e.engine.CachedCompile(
						soCtx,
						ruleengine.DialectCEL,
						scope,
						st.Expr,
						ruleengine.KindFilter,
						envRef,
					)
					if err == nil {
						prog, ok := compiled.Rep().(celengine.Program)
						if !ok || prog.IsZero() || celProgramReferencesMessageBody(prog) {
							bodyTruncatedSteps[si] = true
						}
					} else {
						// Fail-safe: if cached compile errors, Next() will surface
						// the compile error before Additions; marking true guarantees
						// the step can never evaluate on a truncated prefix.
						bodyTruncatedSteps[si] = true
					}
				}
				elems[si] = ruleengine.ChainElement{
					Index:   si,
					Dialect: ruleengine.DialectCEL,
					Kind:    ruleengine.KindFilter,
					Source: &ruleengine.ChainElementSource{
						Expr:       st.Expr,
						Scope:      scope,
						Kind:       ruleengine.KindFilter,
						EnvRef:     envRef,
						EnvVersion: ChainEnvironmentVersion,
					},
					Role: st.Role,
				}
			} else {
				compileStart := time.Now()
				compiled, err := e.CompileChainStep(soCtx, st.Expr)
				if opts.celTracker != nil {
					opts.celTracker.Charge(time.Since(compileStart))
				}
				if err != nil {
					cls := ClassifyError(err)
					prov := NewPreRunChainProvenance(string(ruleengine.StepClassFailed), cls.Reason)
					prov.Digest = opts.digest
					cls.ChainProvenance = prov
					return nil, nil, &cls
				}
				if bodyOversize {
					prog, ok := compiled.Rep().(celengine.Program)
					if !ok || prog.IsZero() || celProgramReferencesMessageBody(prog) {
						bodyTruncatedSteps[si] = true
					}
				}
				elems[si] = ruleengine.ChainElement{
					Index:    si,
					Dialect:  ruleengine.DialectCEL,
					Kind:     ruleengine.KindFilter,
					Compiled: compiled,
					Role:     st.Role,
				}
			}

		case StepRoleJudgment:
			if synthEval, isSynth := opts.syntheticJudgments[st.ID]; isSynth && synthEval != nil {
				rawEval, mErr := json.Marshal(synthEval)
				if mErr != nil {
					cls := ClassifyError(mErr)
					prov := NewPreRunChainProvenance(string(ruleengine.StepClassFailed), cls.Reason)
					prov.Digest = opts.digest
					cls.ChainProvenance = prov
					return nil, nil, &cls
				}
				compiled, cErr := e.engine.Compile(
					soCtx,
					SyntheticDialectName,
					string(rawEval),
					ruleengine.KindJudgment,
					ruleengine.EnvironmentRef{
						Consumer: TestConsumerName,
						Name:     EnvironmentName,
					},
				)
				if cErr != nil {
					cls := ClassifyError(cErr)
					prov := NewPreRunChainProvenance(string(ruleengine.StepClassFailed), cls.Reason)
					prov.Digest = opts.digest
					cls.ChainProvenance = prov
					return nil, nil, &cls
				}
				elems[si] = ruleengine.ChainElement{
					Index:    si,
					Dialect:  SyntheticDialectName,
					Kind:     ruleengine.KindJudgment,
					Compiled: compiled,
					Role:     st.Role,
				}
			} else {
				compiled, cErr := e.CompileChainJudgment(soCtx, string(st.SystemOne))
				if cErr != nil {
					cls := e.classifyChainCompileErr(cErr, opts.digest)
					return nil, nil, &cls
				}
				gKey := ""
				if opts.enableGrouping {
					specCompiled, _ := systemone.CompiledSpec(compiled)
					gKey = GroupKey(specCompiled, opts.baseReq, opts.keyCfg)
				}
				elems[si] = ruleengine.ChainElement{
					Index:    si,
					Dialect:  systemone.DialectName,
					Kind:     ruleengine.KindJudgment,
					Compiled: compiled,
					Role:     st.Role,
					GroupKey: gKey,
				}
			}
		}
	}

	rec := newStepPolicyRecorder()
	polReq := opts.baseReq
	polReq.RuleID = opts.policyID
	polReq.Revision = opts.revision

	run, runErr := e.engine.NewChainRun(
		ruleengine.ChainDomains{
			Inline: ruleengine.Domain{
				Ctx: soCtx,
				Budget: ruleengine.Budget{
					MaxEvalTime: opts.celMaxEvalTime,
					Tracker:     opts.celTracker,
				},
			},
			IO: ruleengine.Domain{
				Ctx:    soCtx,
				Budget: ruleengine.Budget{MaxEvalTime: opts.soBudget},
			},
		},
		ruleengine.Chain{Elements: elems},
		ruleengine.Input{
			Activation:       opts.baseAct,
			Payload:          polReq,
			AdmittedInputKey: opts.admittedInputKey,
		},
		ruleengine.ChainLimits{
			MaxElements:   MaxChainSteps,
			MaxTraceBytes: MaxChainTraceBytes,
		},
		makeChainStepPolicyWithRecorder(opts.steps, rec),
		chainEnricher{steps: opts.steps, bodyTruncatedSteps: bodyTruncatedSteps},
		nil,
	)
	if runErr != nil {
		cls := ClassifyError(runErr)
		prov := NewPreRunChainProvenance(string(ruleengine.StepClassFailed), cls.Reason)
		prov.Digest = opts.digest
		cls.ChainProvenance = prov
		return nil, nil, &cls
	}
	return run, rec, nil
}

// RunChainPartition executes a batch of admitted chain-native policies on a
// single partition using the P4+P5 round scheduler (SP2 §2.1, P4+P5 §§1.3, 2.1):
//
//   - Reached-only: CEL steps run inline in Source form via Next(); unreached
//     judgment steps never yield a PendingStep and never cause provider I/O.
//   - Per-round grouping: PendingSteps collected in one round are partitioned
//     by GroupKey (empty GroupKey -> singleton). Distinct groups run concurrently.
//     Singletons use EvaluatePending; multi-member groups use EvaluateGroup with
//     deterministic leader selection (PolicyName ASC, PolicyID ASC, Index ASC).
//   - Strict state discipline: Next/Resume is never called while a run's step
//     is Dispatched; Resume is called only after all groups in the round finish.
//   - A later round with an equal GroupKey is a new execution, never a join.
//
// soCtx must carry systemone.WithProjectID(soCtx, projectID).
func (e *Evaluator) RunChainPartition(
	soCtx context.Context,
	policies []ChainPartitionPolicy,
	projectID string,
	facts Facts,
	celTracker *ruleengine.BudgetTracker,
	soBudget time.Duration,
) []ChainPartitionResult {
	if len(policies) == 0 {
		return nil
	}
	if soCtx == nil {
		soCtx = context.Background()
	}
	if projectID != "" && systemone.ProjectIDFromContext(soCtx) == "" {
		soCtx = systemone.WithProjectID(soCtx, projectID)
	}

	results := make([]ChainPartitionResult, len(policies))
	baseReq := systemone.Request{
		Input:     BuildSystemOneInput(facts),
		ProjectID: projectID,
	}
	keyCfg := GroupKeyConfig{
		Consumer:     ConsumerName,
		Dialect:      systemone.DialectName,
		AllowlistRef: projectID,
		MaxEvalTime:  soBudget,
	}
	admittedKey := AdmittedInputKey(baseReq, keyCfg)
	baseAct := NewChainBaseActivation(facts).Map()

	type activeRun struct {
		pos       int
		pol       ChainPartitionPolicy
		digest    string
		run       *ruleengine.ChainRun
		recorder  *stepPolicyRecorder
		groupProv map[int]stepGroupProvenance
		start     time.Time
		done      bool
		errCls    *Classification
	}

	runs := make([]*activeRun, 0, len(policies))

	for i, pol := range policies {
		start := time.Now()
		digest := pol.Digest
		if digest == "" {
			digest, _ = ComputeChainDigest(chainStepSpecsFromInputs(pol.Steps), pol.RejectReason, pol.RejectRemediation)
		}

		if err := soCtx.Err(); err != nil {
			cls := ClassifyError(&ruleengine.FailedError{Reason: celengine.ReasonCanceled, Cause: err})
			prov := NewPreRunChainProvenance(string(ruleengine.StepClassCanceled), cls.Reason)
			prov.Digest = digest
			cls.ChainProvenance = prov
			results[i] = ChainPartitionResult{Index: pol.Index, Classification: cls, Elapsed: time.Since(start)}
			continue
		}
		if !IsChainSupported(pol.Steps) {
			prov := NewPreRunChainProvenance("", ReasonChainUnsupported)
			prov.Digest = digest
			results[i] = ChainPartitionResult{
				Index: pol.Index,
				Classification: Classification{
					Class:           ClassFailed,
					Reason:          ReasonChainUnsupported,
					ChainProvenance: prov,
				},
				Elapsed: time.Since(start),
			}
			continue
		}

		// Build ChainRun through the shared constructor (Review R1).
		run, rec, preCls := e.newPolicyChainRun(soCtx, chainRunBuildOptions{
			policyID:          pol.PolicyID,
			revision:          pol.Revision,
			steps:             pol.Steps,
			rejectReason:      pol.RejectReason,
			rejectRemediation: pol.RejectRemediation,
			digest:            digest,
			projectID:         projectID,
			facts:             facts,
			baseAct:           baseAct,
			baseReq:           baseReq,
			admittedInputKey:  admittedKey,
			keyCfg:            keyCfg,
			celTracker:        celTracker,
			soBudget:          soBudget,
			useCachedCEL:      true,
			enableGrouping:    true,
		})
		if preCls != nil {
			results[i] = ChainPartitionResult{Index: pol.Index, Classification: *preCls, Elapsed: time.Since(start)}
			continue
		}

		runs = append(runs, &activeRun{
			pos:       i,
			pol:       pol,
			digest:    digest,
			run:       run,
			recorder:  rec,
			groupProv: make(map[int]stepGroupProvenance),
			start:     start,
		})
	}

	// Round loop (P4+P5 §1.3, A2 §3, O-5 Option b).
	type pendingEntry struct {
		ar      *activeRun
		pending *ruleengine.PendingStep
	}
	type roundMember struct {
		ar      *activeRun
		stepIdx int
	}
	var roundHistory [][]roundMember

	for {
		var roundPending []pendingEntry
		for _, ar := range runs {
			if ar.done {
				continue
			}
			for {
				_, pend, done, nextErr := ar.run.Next()
				if nextErr != nil {
					cls := ClassifyError(nextErr)
					prov := NewPreRunChainProvenance(string(ruleengine.StepClassFailed), cls.Reason)
					prov.Digest = ar.digest
					cls.ChainProvenance = prov
					ar.errCls = &cls
					ar.done = true
					break
				}
				if pend != nil {
					roundPending = append(roundPending, pendingEntry{ar: ar, pending: pend})
					break
				}
				if done {
					ar.done = true
					break
				}
			}
		}

		if len(roundPending) == 0 {
			break
		}

		// Sort deterministically by candidateLess order: PolicyName, PolicyID, Index.
		// This ensures deterministic leader selection for both same-GroupKey
		// clusters and multi-item batches inside Engine.EvaluateBatch.
		sort.Slice(roundPending, func(a, b int) bool {
			pa, pb := roundPending[a].ar.pol, roundPending[b].ar.pol
			if pa.PolicyName != pb.PolicyName {
				return pa.PolicyName < pb.PolicyName
			}
			if pa.PolicyID != pb.PolicyID {
				return pa.PolicyID < pb.PolicyID
			}
			return pa.Index < pb.Index
		})

		// Pre-record secondary group provenance for non-leader members sharing
		// a non-empty GroupKey (matching planBatches Phase 1 collapse order).
		seenGroupKey := make(map[string]struct{}, len(roundPending))
		pendingSteps := make([]*ruleengine.PendingStep, len(roundPending))
		members := make([]roundMember, len(roundPending))
		for i, pe := range roundPending {
			pendingSteps[i] = pe.pending
			members[i] = roundMember{ar: pe.ar, stepIdx: pe.pending.Index()}
			gk := pe.pending.GroupKey()
			if gk == "" {
				continue
			}
			if _, seen := seenGroupKey[gk]; seen {
				pe.ar.groupProv[pe.pending.Index()] = stepGroupProvenance{
					isSecondary: true,
				}
			} else {
				seenGroupKey[gk] = struct{}{}
			}
		}
		roundHistory = append(roundHistory, members)

		// Always dispatch via Engine.EvaluateBatch (O-5 Option b: flag-free
		// scheduler; distinct units execute concurrently; nil/false gate
		// reduces identically to EvaluateGroup / EvaluatePending).
		report, _ := e.engine.EvaluateBatch(pendingSteps)
		e.notifyBatchReport(soCtx, report)

		// Resume every run that had a pending step in this round.
		for _, pe := range roundPending {
			ctrl, resumeErr := pe.ar.run.Resume()
			if resumeErr != nil {
				cls := ClassifyError(errors.Join(errors.New("messagepolicy: chain scheduler resume error"), resumeErr))
				prov := NewPreRunChainProvenance(string(ruleengine.StepClassFailed), cls.Reason)
				prov.Digest = pe.ar.digest
				cls.ChainProvenance = prov
				pe.ar.errCls = &cls
				pe.ar.done = true
				continue
			}
			if ctrl.Stop {
				pe.ar.done = true
			}
		}
	}

	// Collect completed ChainResults and detect any *systemone.Evaluation
	// pointer shared across distinct non-secondary members in the same round
	// (Part I (B)(iii), P2) so classifyChainResultWithMeta clones deterministically
	// without mutating any shared source.
	runResults := make([]ruleengine.ChainResult, len(runs))
	stepEvalByRun := make(map[*activeRun]map[int]*systemone.Evaluation, len(runs))
	for i, ar := range runs {
		if ar.errCls != nil {
			continue
		}
		res, _ := ar.run.Result()
		runResults[i] = res
		evalMap := make(map[int]*systemone.Evaluation, len(res.Steps))
		for _, s := range res.Steps {
			var ev *systemone.Evaluation
			if s.Judgment != nil {
				ev, _ = s.Judgment.Detail.(*systemone.Evaluation)
			}
			if ev == nil && s.Err != nil {
				ev, _ = systemone.EvaluationFrom(s.Err)
			}
			if ev != nil {
				evalMap[s.Index] = ev
			}
		}
		stepEvalByRun[ar] = evalMap
	}
	for _, members := range roundHistory {
		seenPtr := make(map[*systemone.Evaluation]struct{}, len(members))
		for _, m := range members {
			if gp := m.ar.groupProv[m.stepIdx]; gp.isSecondary {
				continue
			}
			ev := stepEvalByRun[m.ar][m.stepIdx]
			if ev == nil {
				continue
			}
			if _, dup := seenPtr[ev]; dup {
				gp := m.ar.groupProv[m.stepIdx]
				gp.sharedBatchEval = true
				m.ar.groupProv[m.stepIdx] = gp
			} else {
				seenPtr[ev] = struct{}{}
			}
		}
	}

	// Finalize classifications for every run.
	for i, ar := range runs {
		elapsed := time.Since(ar.start)
		if ar.errCls != nil {
			results[ar.pos] = ChainPartitionResult{
				Index:          ar.pol.Index,
				Classification: *ar.errCls,
				Elapsed:        elapsed,
			}
			continue
		}
		res := runResults[i]
		cls := classifyChainResultWithMeta(
			res,
			ar.pol.Steps,
			ar.recorder,
			ar.groupProv,
			ar.pol.PolicyID,
			ar.pol.Revision,
			ChainSourceAuthored,
			ar.digest,
			ar.pol.RejectReason,
			ar.pol.RejectRemediation,
		)
		results[ar.pos] = ChainPartitionResult{
			Index:          ar.pol.Index,
			Classification: cls,
			Elapsed:        elapsed,
		}
	}

	return results
}
