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

package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
)

// ErrBatchTooLarge is returned strictly pre-flight (before admission, credential
// resolution, or any outbound provider call) when a merged batch request exceeds
// the attested/codec question cap or conservative input-token bound, or fails
// pre-I/O batch eligibility checks (C2, audit I-1, M-1, M-2, L-1).
var ErrBatchTooLarge = errors.New("systemone runtime: batch request too large")

// resolveBatchConfigTimeout bounds the instance-store lookup inside
// ResolveBatchConfig so batch planning cannot stall indefinitely on a slow store.
const resolveBatchConfigTimeout = 500 * time.Millisecond

const (
	// batchConfigCacheTTL bounds how long ResolveBatchConfig caches a
	// per-*spec.Compiled planning lookup so back-to-back BatchCompatKey +
	// QuestionLimit calls during one planning round avoid duplicate store
	// queries. Instance mutations on the Hub do not rebuild Runtime; planning
	// freshness relies on this 250ms TTL, reverts are always re-checked live
	// against r.batchReverts on every cache hit, and Runtime.EvaluateBatch
	// always re-resolves the binding and re-validates eligibility/attestation
	// live before auth or I/O (Audit I-1).
	batchConfigCacheTTL        = 250 * time.Millisecond
	maxBatchConfigCacheEntries = 256
)

// WithClockForTesting overrides Runtime's internal wall clock for deterministic
// unit tests (e.g. ResolveBatchConfig cache TTL expiry). Production callers
// pass no options.
func WithClockForTesting(nowFn func() time.Time) Option {
	return func(r *Runtime) {
		r.nowFn = nowFn
	}
}

func (r *Runtime) now() time.Time {
	if r != nil && r.nowFn != nil {
		return r.nowFn()
	}
	return time.Now()
}

type batchConfigCacheEntry struct {
	cfg       BatchConfig
	ok        bool
	expiresAt time.Time
}

// BatchRevertRecord captures content-free metadata for a configuration reverted
// to singleton evaluation after a post-response served_version_mismatch (Part G O-4(b)).
type BatchRevertRecord struct {
	ExpectedServed string
	ObservedServed string
	RevertedAt     time.Time
}

// BatchRevertStore holds per-process, in-memory, non-persisted served-version
// mismatch reverts keyed by pre-dispatch BatchAttestationKey (Part G O-4(b),
// arch-policy-chain R1). Passing a process-lifetime store via
// Config.BatchReverts ensures reverts survive Runtime rebuilds until process
// restart or an attestation-table code change.
type BatchRevertStore struct {
	mu       sync.RWMutex
	reverted map[provider.BatchAttestationKey]BatchRevertRecord
}

// NewBatchRevertStore constructs an empty in-memory BatchRevertStore.
func NewBatchRevertStore() *BatchRevertStore {
	return &BatchRevertStore{
		reverted: make(map[provider.BatchAttestationKey]BatchRevertRecord),
	}
}

// IsReverted reports whether key has been reverted to singleton evaluation.
func (s *BatchRevertStore) IsReverted(key provider.BatchAttestationKey) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.reverted[key]
	return ok
}

// RecordRevert marks key as reverted to singleton evaluation. It returns true
// on the first revert transition for key and false if key was already reverted.
func (s *BatchRevertStore) RecordRevert(key provider.BatchAttestationKey, expectedServed, observedServed string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.reverted[key]; exists {
		return false
	}
	s.reverted[key] = BatchRevertRecord{
		ExpectedServed: expectedServed,
		ObservedServed: observedServed,
		RevertedAt:     time.Now().UTC(),
	}
	return true
}

// BatchConfig summarizes the deterministic pre-I/O batching eligibility of a
// compiled System One spec on this Runtime.
type BatchConfig struct {
	CompatKey     string
	QuestionLimit int
	Attestation   provider.BatchAttestation
	Instance      Instance
	Capabilities  provider.Capabilities
}

// BatchEvalItem is one member spec within a Runtime.EvaluateBatch call.
type BatchEvalItem struct {
	Compiled    *spec.Compiled
	Input       Input
	Opts        EvalOptions
	QuestionIDs []string // engine-assigned request-local wire IDs ("q1".."qN")
}

// BatchEvalOutcome is the per-member outcome returned by Runtime.EvaluateBatch.
type BatchEvalOutcome struct {
	Decision    Decision
	Err         error
	AnsweredIDs []string // request-local wire IDs answered by the provider for this item
}

// ResolveBatchConfig determines whether compiled has a deterministic, attested,
// non-reverted instance configuration eligible for multi-question batching
// before any I/O (A2 §2, A2.1 §9.4, 4a–4b).
func (r *Runtime) ResolveBatchConfig(ctx context.Context, compiled *spec.Compiled) (BatchConfig, bool) {
	if r == nil || compiled == nil || r.instances == nil || r.registry == nil {
		return BatchConfig{}, false
	}
	if compiled.Spec.Form == spec.FormNative {
		return BatchConfig{}, false
	}
	if len(compiled.Spec.Questions) == 0 {
		return BatchConfig{}, false
	}
	if strings.TrimSpace(compiled.Spec.Binding.Pool) != "" {
		return BatchConfig{}, false
	}

	now := r.now()
	if cfg, ok, hit := r.lookupBatchConfigCache(compiled, now); hit {
		if ok && r.batchReverts.IsReverted(cfg.Attestation.Key) {
			return BatchConfig{}, false
		}
		if ok {
			cfg.Instance = cloneInstance(cfg.Instance)
		}
		return cfg, ok
	}

	if ctx == nil {
		ctx = context.Background()
	}
	lookupCtx, cancel := context.WithTimeout(ctx, resolveBatchConfigTimeout)
	defer cancel()

	cfg, ok := r.resolveBatchConfigUncached(lookupCtx, compiled)
	r.storeBatchConfigCache(compiled, cfg, ok, now.Add(batchConfigCacheTTL))
	if ok {
		cfg.Instance = cloneInstance(cfg.Instance)
	}
	return cfg, ok
}

func (r *Runtime) lookupBatchConfigCache(compiled *spec.Compiled, now time.Time) (BatchConfig, bool, bool) {
	r.batchCfgMu.RLock()
	entry, found := r.batchCfgCache[compiled]
	r.batchCfgMu.RUnlock()
	if !found || !now.Before(entry.expiresAt) {
		return BatchConfig{}, false, false
	}
	return entry.cfg, entry.ok, true
}

func (r *Runtime) storeBatchConfigCache(compiled *spec.Compiled, cfg BatchConfig, ok bool, expiresAt time.Time) {
	r.batchCfgMu.Lock()
	if r.batchCfgCache == nil || len(r.batchCfgCache) >= maxBatchConfigCacheEntries {
		r.batchCfgCache = make(map[*spec.Compiled]batchConfigCacheEntry, 16)
	}
	r.batchCfgCache[compiled] = batchConfigCacheEntry{
		cfg:       cfg,
		ok:        ok,
		expiresAt: expiresAt,
	}
	r.batchCfgMu.Unlock()
}

func (r *Runtime) resolveBatchConfigUncached(lookupCtx context.Context, compiled *spec.Compiled) (BatchConfig, bool) {

	var (
		inst Instance
		err  error
		ok   bool
	)
	bindName := strings.TrimSpace(compiled.Spec.Binding.Instance)
	if bindName != "" {
		inst, ok, err = r.instances.GetInstance(lookupCtx, bindName)
		if err != nil || !ok {
			return BatchConfig{}, false
		}
	} else if defName := strings.TrimSpace(r.defaultInstance); defName != "" {
		inst, ok, err = r.instances.GetInstance(lookupCtx, defName)
		if err != nil || !ok {
			return BatchConfig{}, false
		}
	} else {
		all, listErr := r.instances.ListInstances(lookupCtx)
		if listErr != nil {
			return BatchConfig{}, false
		}
		var enabled []Instance
		for _, cand := range all {
			if cand.Enabled {
				enabled = append(enabled, cand)
			}
		}
		// Unbound spec with several eligible instances (or none) is not
		// deterministic before I/O -> never batched (A2 §2).
		if len(enabled) != 1 {
			return BatchConfig{}, false
		}
		inst = enabled[0]
	}

	if !inst.Enabled {
		return BatchConfig{}, false
	}
	adapter, ok := r.registry.Get(inst.Adapter)
	if !ok {
		return BatchConfig{}, false
	}
	view := inst.View()
	caps, err := adapter.Capabilities(view)
	if err != nil || !caps.SideEffectFree {
		return BatchConfig{}, false
	}
	if !validateSpecForInstance(compiled, adapter, view, caps) {
		return BatchConfig{}, false
	}
	att, ok := provider.LookupBatchAttestation(adapter, view)
	if !ok {
		return BatchConfig{}, false
	}
	if r.batchReverts.IsReverted(att.Key) {
		return BatchConfig{}, false
	}
	limit := provider.UnionQuestionLimit(caps, att.MaxQuestions)
	if limit <= 0 {
		return BatchConfig{}, false
	}

	compatKey := computeBatchCompatKey(inst, adapter, att, compiled)
	return BatchConfig{
		CompatKey:     compatKey,
		QuestionLimit: limit,
		Attestation:   att,
		Instance:      cloneInstance(inst),
		Capabilities:  caps,
	}, true
}

func computeBatchCompatKey(inst Instance, adapter provider.Adapter, att provider.BatchAttestation, compiled *spec.Compiled) string {
	h := sha256.New()
	writePart := func(label, val string) {
		_, _ = fmt.Fprintf(h, "%s=%d:%s\n", label, len(val), val)
	}
	writePart("inst_name", inst.Name)
	writePart("inst_rev", fmt.Sprintf("%d", inst.Revision))
	writePart("adapter", adapter.Name())
	writePart("adapter_ver", adapter.Version())
	writePart("model", strings.TrimSpace(inst.Model))
	writePart("endpoint", strings.TrimSpace(inst.Endpoint))
	writePart("location", strings.TrimSpace(inst.Location))
	writePart("auth_kind", strings.TrimSpace(inst.Auth.Kind))
	writePart("auth_secret", strings.TrimSpace(inst.Auth.SecretName))
	writePart("opts_digest", att.Key.OptionsDigest)
	writePart("secret_scope", inst.Options[provider.OptionSecretScope])
	writePart("call_timeout", fmt.Sprintf("%d", inst.Limits.CallTimeout))
	writePart("att_max_q", fmt.Sprintf("%d", att.MaxQuestions))
	writePart("att_expected", att.ExpectedServedModel)
	writePart("form", string(compiled.Spec.Form))
	writePart("env_name", compiled.Environment.Name)
	writePart("env_ver", fmt.Sprintf("%d", compiled.Environment.Version))
	writePart("on_oversize", compiled.OnOversize)
	writePart("timeout", fmt.Sprintf("%d", compiled.Timeout))

	inputs := slices.Clone(compiled.Inputs)
	sort.Strings(inputs)
	for _, in := range inputs {
		writePart("input", in)
	}
	paths := slices.Clone(compiled.PayloadPaths)
	sort.Strings(paths)
	for _, pp := range paths {
		writePart("payload_path", pp)
	}
	var choiceSetRefs []string
	for _, q := range compiled.Spec.Questions {
		if q.OptionsFrom != "" && !slices.Contains(choiceSetRefs, q.OptionsFrom) {
			choiceSetRefs = append(choiceSetRefs, q.OptionsFrom)
		}
	}
	sort.Strings(choiceSetRefs)
	for _, cs := range choiceSetRefs {
		writePart("options_from", cs)
	}

	return hex.EncodeToString(h.Sum(nil))
}

// EvaluateBatch evaluates multiple compatible System One specs in a single
// outbound provider call using engine-assigned request-local wire IDs
// ("q1".."qN") and lossless authored-ID demuxing (A2 §2–§6, A2.1 §9).
//
// Contract guarantees:
//   - Pre-flight C2 (audit I-1): returns ErrBatchTooLarge strictly BEFORE
//     admission, credential resolution, or any outbound provider call when the
//     union request exceeds codec/token bounds.
//   - R4: the synthetic union spec carries questions only; member Required,
//     Output, and UncertainIf apply only in per-member classifyAndProject.
//   - C3 / N2: provider usage is recorded once on item 0 (leader) and left nil
//     on non-leaders.
//   - Part I (B)(ii) / §9 addendum 4d: post-build request-level failures return
//     topErr == nil with per-item EvaluationErrors (each carrying its own
//     EvalID, RuleRef, and the same singleton FailReason) and empty AnsweredIDs.
func (r *Runtime) EvaluateBatch(ctx context.Context, items []BatchEvalItem) ([]BatchEvalOutcome, error) {
	start := time.Now()
	if len(items) == 0 {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	// Initialize one Evaluation per member with its own distinct EvalID and RuleRef.
	evals := make([]*Evaluation, len(items))
	for i, it := range items {
		var elemIdx *int
		if it.Opts.ElementIndex != nil {
			v := *it.Opts.ElementIndex
			elemIdx = &v
		}
		ev := &Evaluation{
			EvalID: newEvalID(),
			Rule: RuleRef{
				Consumer:     it.Opts.Consumer,
				RuleID:       it.Opts.RuleID,
				Revision:     it.Opts.Revision,
				ElementIndex: elemIdx,
				Dialect:      DialectName,
			},
			ProjectID: it.Opts.ProjectID,
		}
		if it.Compiled != nil {
			ev.Rule.ContentHash = it.Compiled.ContentHash
			ev.Rule.Native = it.Compiled.Spec.Form == spec.FormNative
			ev.Requested = it.Compiled.Spec.Binding
		}
		evals[i] = ev
	}

	failAll := func(reason provider.FailReason, leaderAttempt *Attempt) ([]BatchEvalOutcome, error) {
		outcomes := make([]BatchEvalOutcome, len(items))
		elapsed := time.Since(start)
		for i, it := range items {
			ev := evals[i]
			ev.Class = ClassFailed
			ev.Reason = string(reason)
			ev.Elapsed = elapsed
			if leaderAttempt != nil {
				attCopy := *leaderAttempt
				if i > 0 {
					attCopy.Requests = 0
				}
				ev.Attempts = []Attempt{attCopy}
			}
			r.logEvaluation(ctx, ev)
			var kind spec.Kind
			if it.Compiled != nil {
				kind = it.Compiled.Kind
			}
			outcomes[i] = BatchEvalOutcome{
				Decision: Decision{Kind: kind, Eval: ev},
				Err:      &EvaluationError{Eval: ev},
			}
		}
		return outcomes, nil
	}

	for _, it := range items {
		if it.Compiled == nil {
			return failAll(provider.FailInternal, nil)
		}
	}

	// Pre-flight batch homogeneity & pool guard (strictly zero provider calls):
	// mixed consumers (audit L-1) or pooled bindings (R1) are never batched.
	leaderConsumer := strings.TrimSpace(items[0].Opts.Consumer)
	for i, it := range items {
		if strings.TrimSpace(it.Compiled.Spec.Binding.Pool) != "" {
			return nil, ErrBatchTooLarge
		}
		if i > 0 && strings.TrimSpace(it.Opts.Consumer) != leaderConsumer {
			return nil, ErrBatchTooLarge
		}
	}

	if err := ctx.Err(); err != nil {
		return failAll(provider.FailCanceled, nil)
	}

	// Compose runtime-owned deadline using the strictest member effectiveOwnDuration.
	baseOwnDur := r.effectiveOwnDuration(items[0].Compiled.Timeout, items[0].Opts, 0)
	for _, it := range items[1:] {
		if d := r.effectiveOwnDuration(it.Compiled.Timeout, it.Opts, 0); d < baseOwnDur {
			baseOwnDur = d
		}
	}
	ownDeadline := start.Add(baseOwnDur)
	runCtx, runCancel := context.WithDeadlineCause(ctx, ownDeadline, errRuntimeDeadline)
	defer runCancel()

	runtimeTimedOut := false
	latchCause := func(extraCauses ...error) error {
		if runtimeTimedOut {
			return errRuntimeDeadline
		}
		for _, c := range extraCauses {
			if errors.Is(c, errRuntimeDeadline) {
				runtimeTimedOut = true
				return errRuntimeDeadline
			}
		}
		rc := context.Cause(runCtx)
		if errors.Is(rc, errRuntimeDeadline) {
			runtimeTimedOut = true
			return errRuntimeDeadline
		}
		if len(extraCauses) > 0 && extraCauses[0] != nil {
			return extraCauses[0]
		}
		return rc
	}

	if runCtx.Err() != nil || ctx.Err() != nil {
		return failAll(classifyContextCause(ctx.Err(), latchCause()), nil)
	}

	// Step 1: Select and validate bounded content-environment fields and choice
	// sets per member; verify exact selected-input identity (never union inputs).
	var (
		leaderFields     []provider.InputField
		leaderChoiceSets map[string][]string
		leaderInputBytes int
	)
	for i, it := range items {
		fields, choiceSets, fp, totalBytes, fieldReason := selectInputFields(it.Compiled, it.Input)
		evals[i].Input = fp
		if fieldReason != "" {
			return failAll(fieldReason, nil)
		}
		if i == 0 {
			leaderFields = fields
			leaderChoiceSets = choiceSets
			leaderInputBytes = totalBytes
		} else if !equalInputFields(leaderFields, fields) || !equalChoiceSets(leaderChoiceSets, choiceSets) {
			return failAll(provider.FailInvalidRequest, nil)
		}
	}

	// Step 2: Single binding resolution (WithHubScopedCredentialsOnly is evaluated
	// inside resolveBinding BEFORE credential resolution).
	inst, adapter, caps, resolveReason := r.resolveBinding(runCtx, ctx, items[0].Compiled, items[0].Opts)
	if resolveReason != "" {
		if resolveReason == provider.FailCanceled && latchCause() == errRuntimeDeadline {
			resolveReason = provider.FailTimeout
		}
		return failAll(resolveReason, nil)
	}
	_ = latchCause()

	for i := range evals {
		evals[i].ConfiguredModel = inst.Model
	}
	// Verify every member shares the leader's ProjectID and passes project context check.
	leaderProjectID := strings.TrimSpace(items[0].Opts.ProjectID)
	for _, it := range items[1:] {
		if strings.TrimSpace(it.Opts.ProjectID) != leaderProjectID {
			return failAll(provider.FailNoEligibleInstance, nil)
		}
		if projReason := checkInstanceProjectContext(inst, it.Opts.ProjectID); projReason != "" {
			return failAll(projReason, nil)
		}
	}

	if csReason := checkChoiceSetInstanceLimits(leaderChoiceSets, caps); csReason != "" {
		return failAll(csReason, nil)
	}

	// Defensive pre-I/O per-member eligibility & attestation/revert verification
	// (R1, audit M-1, M-2): every member must be valid for the resolved instance,
	// and the instance must still be attested and non-reverted before auth or I/O.
	instView := inst.View()
	for _, it := range items {
		if bindName := strings.TrimSpace(it.Compiled.Spec.Binding.Instance); bindName != "" && bindName != inst.Name {
			return nil, ErrBatchTooLarge
		}
		if !validateSpecForInstance(it.Compiled, adapter, instView, caps) {
			return nil, ErrBatchTooLarge
		}
	}
	att, hasAtt := provider.LookupBatchAttestation(adapter, instView)
	if !hasAtt || r.batchReverts.IsReverted(att.Key) {
		return nil, ErrBatchTooLarge
	}
	unionLimit := provider.UnionQuestionLimit(caps, att.MaxQuestions)
	if unionLimit <= 0 {
		return nil, ErrBatchTooLarge
	}

	// Step 3: Build lossless union spec (R4: questions ONLY — no member Required,
	// Output, or UncertainIf) and run pre-flight C2 ErrBatchTooLarge checks
	// strictly BEFORE admission, credential resolution, or any provider call.
	type wireRef struct {
		itemIdx    int
		authoredID string
	}
	totalQ := 0
	for _, it := range items {
		if len(it.QuestionIDs) != len(it.Compiled.Spec.Questions) {
			return failAll(provider.FailInvalidRequest, nil)
		}
		totalQ += len(it.QuestionIDs)
	}
	if totalQ == 0 {
		return failAll(provider.FailInvalidRequest, nil)
	}

	// Pre-flight C2 / M-1 ErrBatchTooLarge question-cap check (strictly zero provider calls).
	if totalQ > unionLimit || totalQ > provider.CodecRequestQuestionCap(caps) {
		return nil, ErrBatchTooLarge
	}

	unionQuestions := make([]spec.Question, 0, totalQ)
	allWireIDs := make([]string, 0, totalQ)
	wireMap := make(map[string]wireRef, totalQ)
	questionBytes := 0

	for i, it := range items {
		for j, origQ := range it.Compiled.Spec.Questions {
			wireID := it.QuestionIDs[j]
			if wireID == "" {
				return failAll(provider.FailInvalidRequest, nil)
			}
			if _, dup := wireMap[wireID]; dup {
				return failAll(provider.FailInvalidRequest, nil)
			}
			qCopy := cloneQuestion(origQ)
			qCopy.ID = wireID
			unionQuestions = append(unionQuestions, qCopy)
			allWireIDs = append(allWireIDs, wireID)
			wireMap[wireID] = wireRef{itemIdx: i, authoredID: origQ.ID}
			questionBytes += estimateQuestionBytes(qCopy)
		}
	}

	// Pre-flight C2 ErrBatchTooLarge input-token check (strictly zero provider calls).
	if checkMaxInputTokensBytes(leaderInputBytes+questionBytes, caps, inst.Limits) != "" {
		return nil, ErrBatchTooLarge
	}

	// Step 4: Single auth scheme, secret-name policy, project context, and pinned endpoint check.
	selectedScheme, authReason := selectInstanceAuthScheme(caps, inst)
	if authReason != "" {
		return failAll(authReason, nil)
	}
	for i := range evals {
		evals[i].Auth = buildInitialAuthProvenance(inst, selectedScheme)
	}
	if !r.isNamedSecretAllowedForAdapter(adapter, inst) {
		return failAll(provider.FailAuth, nil)
	}
	if projReason := checkInstanceProjectContext(inst, leaderProjectID); projReason != "" {
		return failAll(projReason, nil)
	}
	if requiresPinnedDefaultEndpoint(inst, selectedScheme) {
		if _, ok := provider.MatchesAdapterDefaultEndpoint(adapter, inst.Endpoint); !ok {
			return failAll(provider.FailAuth, nil)
		}
	}

	// Step 5: Tighten runtime-owned deadline with per-instance CallTimeout ceiling.
	attemptOwnDur := r.effectiveOwnDuration(items[0].Compiled.Timeout, items[0].Opts, inst.Limits.CallTimeout)
	for _, it := range items[1:] {
		if d := r.effectiveOwnDuration(it.Compiled.Timeout, it.Opts, inst.Limits.CallTimeout); d < attemptOwnDur {
			attemptOwnDur = d
		}
	}
	ownDeadline = start.Add(attemptOwnDur)
	attemptCtx, attemptCancel := context.WithDeadlineCause(runCtx, ownDeadline, errRuntimeDeadline)
	defer attemptCancel()

	if runtimeTimedOut || attemptCtx.Err() != nil || ctx.Err() != nil {
		cause := latchCause(context.Cause(attemptCtx))
		return failAll(classifyContextCause(ctx.Err(), cause), nil)
	}

	// Step 5b: Acquire per-replica admission permits once for the batch.
	admissionStart := time.Now().UTC()
	releaseAdmission, stopCause := r.admission.acquire(attemptCtx, leaderProjectID, inst)
	if stopCause != admissionStopNone {
		admissionDur := time.Since(admissionStart)
		reason := provider.FailCapacity
		switch stopCause {
		case admissionStopCanceled:
			cause := latchCause(context.Cause(attemptCtx))
			if ctx.Err() != nil || errors.Is(cause, errRuntimeDeadline) {
				reason = classifyContextCause(ctx.Err(), cause)
			}
		case admissionStopAttemptDeadline:
			cause := latchCause(context.Cause(attemptCtx))
			if ctx.Err() != nil {
				reason = classifyContextCause(ctx.Err(), cause)
			} else if callerDL, ok := ctx.Deadline(); ok && !ownDeadline.Before(callerDL) {
				reason = classifyContextCause(context.DeadlineExceeded, cause)
			} else {
				reason = classifyContextCause(nil, errRuntimeDeadline)
			}
		case admissionStopCapacity:
			cause := latchCause(context.Cause(attemptCtx))
			if ctx.Err() != nil || errors.Is(cause, errRuntimeDeadline) {
				reason = classifyContextCause(ctx.Err(), cause)
			}
		}
		attRec := &Attempt{
			Instance:         inst.Name,
			InstanceRevision: inst.Revision,
			Adapter:          adapter.Name(),
			AdapterVersion:   adapter.Version(),
			ConfiguredModel:  inst.Model,
			Location:         inst.Location,
			Started:          admissionStart,
			Duration:         admissionDur,
			Requests:         0,
			Retries:          0,
			Outcome:          AttemptFailed,
			Reason:           string(reason),
		}
		return failAll(reason, attRec)
	}

	// Step 6: Build union ModelRequest (R4: questions ONLY) and invoke adapter ONCE.
	unionSpec := spec.Spec{
		Version:   spec.CurrentVersion,
		Form:      spec.FormPortable,
		Questions: unionQuestions,
	}
	unionReq := provider.ModelRequest{
		Rule:       unionSpec,
		Questions:  allWireIDs,
		Input:      leaderFields,
		ChoiceSets: leaderChoiceSets,
		RequestID:  evals[0].EvalID,
	}
	transport := r.transportForInstance(inst, selectedScheme)
	callTracker := &evalCallTracker{}
	callCtx := WithEvalProjectID(context.WithValue(attemptCtx, evalCallTrackerKey{}, callTracker), leaderProjectID)

	attemptStart := time.Now().UTC()
	res, invokeErr, panicked := invokeSafely(callCtx, adapter, transport, instView, unionReq)
	releaseAdmission()
	attemptDuration := time.Since(attemptStart)
	callerErr := ctx.Err()
	attemptErr := attemptCtx.Err()
	attemptCause := latchCause(context.Cause(attemptCtx))
	attemptCancel()

	var cleanResolvedModel string
	var resolvedModelViolated bool
	if !panicked && res.ResolvedModel != "" {
		if m, ok := sanitizeProviderIdentifier(res.ResolvedModel); ok {
			cleanResolvedModel = m
		} else {
			resolvedModelViolated = true
		}
	}
	var cleanRequestID string
	if !panicked && res.ProviderRequestID != "" {
		if id, ok := sanitizeProviderIdentifier(res.ProviderRequestID); ok {
			cleanRequestID = id
		}
	}

	attemptRequests := 1
	if callTracker.preCallAuthFailed.Load() || isPreCallEgressError(invokeErr) {
		attemptRequests = 0
	}

	// Attach non-secret auth & secret-ref provenance to every member's Evaluation.
	credType, saEmail := callTracker.authIdentity()
	secName, scopeUsed, secVer := callTracker.secretRefProvenance()
	secScope, _ := provider.SecretRefModeFromOptions(inst.Options)
	for _, ev := range evals {
		if credType != "" || saEmail != "" {
			if ev.Auth == nil {
				ev.Auth = &AuthProvenance{AuthKind: inst.Auth.Kind}
			}
			if credType != "" {
				ev.Auth.CredentialType = credType
			}
			if saEmail != "" {
				ev.Auth.ServiceAccountEmail = saEmail
			}
		}
		if secName != "" || scopeUsed != "" || secVer > 0 {
			if ev.Auth == nil {
				ev.Auth = &AuthProvenance{AuthKind: inst.Auth.Kind}
			}
			if ev.Auth.SecretRef == nil {
				ev.Auth.SecretRef = &SecretRefProvenance{Name: secName, Scope: secScope}
			}
			if secName != "" {
				ev.Auth.SecretRef.Name = secName
			}
			if scopeUsed != "" {
				ev.Auth.SecretRef.ScopeUsed = scopeUsed
			}
			if secVer > 0 {
				ev.Auth.SecretVersion = secVer
			}
		}
	}

	attempt := Attempt{
		Instance:          inst.Name,
		InstanceRevision:  inst.Revision,
		Adapter:           adapter.Name(),
		AdapterVersion:    adapter.Version(),
		ConfiguredModel:   inst.Model,
		ReportedModel:     cleanResolvedModel,
		ProviderRequestID: cleanRequestID,
		Location:          inst.Location,
		Started:           attemptStart,
		Duration:          attemptDuration,
		Requests:          attemptRequests,
		Retries:           0,
		HTTPStatusClass:   provider.HTTPStatusClass(res.HTTPStatus),
	}

	if panicked {
		attempt.Outcome = AttemptFailed
		attempt.Reason = string(provider.FailInternal)
		return failAll(provider.FailInternal, &attempt)
	}

	if invokeErr != nil {
		reason, statusClass := classifyInvokeError(invokeErr, callerErr, attemptErr, attemptCause)
		if statusClass != "" {
			attempt.HTTPStatusClass = statusClass
		}
		if pe, ok := provider.AsProviderError(invokeErr); ok && provider.IsValidAuthHint(pe.AuthHint) {
			for _, ev := range evals {
				if ev.Auth == nil {
					ev.Auth = &AuthProvenance{AuthKind: inst.Auth.Kind}
				}
				ev.Auth.ReasonHint = pe.AuthHint
			}
		}
		attempt.Outcome = AttemptFailed
		attempt.Reason = string(reason)
		for _, ev := range evals {
			if cleanResolvedModel != "" {
				ev.ResolvedModel = cleanResolvedModel
			}
			ev.Notes = mergeNotes(ev.Notes, res.Notes)
			if resolvedModelViolated {
				ev.Notes = mergeNotes(ev.Notes, []string{provider.NoteModelUnreported})
			}
		}
		return failAll(reason, &attempt)
	}

	if runtimeTimedOut || callerErr != nil || attemptErr != nil {
		reason := classifyContextCause(callerErr, attemptCause)
		attempt.Outcome = AttemptFailed
		attempt.Reason = string(reason)
		for _, ev := range evals {
			if cleanResolvedModel != "" {
				ev.ResolvedModel = cleanResolvedModel
			}
			ev.Notes = mergeNotes(ev.Notes, res.Notes)
			if resolvedModelViolated {
				ev.Notes = mergeNotes(ev.Notes, []string{provider.NoteModelUnreported})
			}
		}
		return failAll(reason, &attempt)
	}

	// Step 7: Post-response served_version_mismatch check (A2.1 §9 4b, Part G O-4, R1, R3).
	// For an attestation with ExpectedServedModel != "", an unreported model,
	// alias-reported model, or different served model counts as a mismatch:
	// keep the answers, attach NoteServedVersionMismatch to every member, and
	// revert the pre-dispatch attestation key to singleton in BatchRevertStore.
	var mismatchNotes []string
	if hasAtt && att.ExpectedServedModel != "" {
		aliasReported := slices.Contains(res.Notes, provider.NoteModelAliasReported)
		if cleanResolvedModel == "" || aliasReported || cleanResolvedModel != att.ExpectedServedModel {
			mismatchNotes = []string{provider.NoteServedVersionMismatch}
			firstRevert := r.batchReverts.RecordRevert(att.Key, att.ExpectedServedModel, cleanResolvedModel)
			r.logger.Warn("systemone: batching reverted to singleton due to served_version_mismatch",
				"adapter", att.Key.Adapter,
				"adapter_version", att.Key.AdapterVersion,
				"configured_model", att.Key.Model,
				"expected_served_model", att.ExpectedServedModel,
				"observed_served_model", cleanResolvedModel,
				"first_revert", firstRevert,
			)
			if firstRevert && r.onBatchAttestationRevert != nil {
				r.onBatchAttestationRevert(att.Key, att.ExpectedServedModel, cleanResolvedModel)
			}
		}
	}

	// Step 8: Per-member lossless demux and classifyAndProject (A2 §5, C3/N2, R4).
	outcomes := make([]BatchEvalOutcome, len(items))
	for i, it := range items {
		ev := evals[i]
		ev.ResolvedModel = cleanResolvedModel
		ev.Notes = mergeNotes(ev.Notes, res.Notes)
		if cleanResolvedModel == "" {
			ev.Notes = mergeNotes(ev.Notes, []string{provider.NoteModelUnreported})
		}
		if len(mismatchNotes) > 0 {
			ev.Notes = mergeNotes(ev.Notes, mismatchNotes)
		}
		// C3 / N2: record provider usage ONCE on the leader (item 0); nil on non-leaders.
		if i == 0 && !ev.HasUsageUnreported() && hasMeasuredProviderUsage(res.Usage) {
			ev.Usage = cloneProviderUsage(res.Usage)
		}

		memberAnswers := make(map[string]provider.Answer, len(it.QuestionIDs))
		answeredIDs := make([]string, 0, len(it.QuestionIDs))
		for _, wireID := range it.QuestionIDs {
			rawAns, ok := res.Answers[wireID]
			if !ok {
				continue
			}
			ref := wireMap[wireID]
			ansCopy := cloneProviderAnswer(rawAns)
			ansCopy.QuestionID = ref.authoredID
			memberAnswers[ref.authoredID] = ansCopy
			answeredIDs = append(answeredIDs, wireID)
		}

		memberModelRes := provider.ModelResult{
			Answers:           memberAnswers,
			ResolvedModel:     res.ResolvedModel,
			ProviderRequestID: res.ProviderRequestID,
			HTTPStatus:        res.HTTPStatus,
			Notes:             slices.Clone(res.Notes),
		}
		if i == 0 {
			memberModelRes.Usage = res.Usage
		} else if res.Usage.Truncated != nil {
			// Pass Truncated to every member so classifyAndProject classifies
			// input truncation identically to singleton (ev.Usage remains nil
			// on non-leaders per C3/N2).
			tCopy := *res.Usage.Truncated
			memberModelRes.Usage = provider.Usage{Truncated: &tCopy}
		}

		dec, class, reason := classifyAndProject(it.Compiled, caps, memberModelRes, ev)
		ev.Class = class
		ev.Reason = reason
		ev.Elapsed = time.Since(start)

		attCopy := attempt
		if i > 0 {
			attCopy.Requests = 0
		}
		switch class {
		case ClassSuccess:
			attCopy.Outcome = AttemptSuccess
			ev.Attempts = []Attempt{attCopy}
			dec.Eval = ev
			r.logEvaluation(ctx, ev)
			outcomes[i] = BatchEvalOutcome{
				Decision:    dec,
				AnsweredIDs: answeredIDs,
			}
		case ClassUncertain:
			attCopy.Outcome = AttemptUncertain
			attCopy.Reason = reason
			ev.Attempts = []Attempt{attCopy}
			r.logEvaluation(ctx, ev)
			outcomes[i] = BatchEvalOutcome{
				Decision:    Decision{Kind: it.Compiled.Kind, Eval: ev},
				Err:         &EvaluationError{Eval: ev},
				AnsweredIDs: answeredIDs,
			}
		default:
			attCopy.Outcome = AttemptFailed
			attCopy.Reason = reason
			ev.Attempts = []Attempt{attCopy}
			r.logEvaluation(ctx, ev)
			outcomes[i] = BatchEvalOutcome{
				Decision:    Decision{Kind: it.Compiled.Kind, Eval: ev},
				Err:         &EvaluationError{Eval: ev},
				AnsweredIDs: answeredIDs,
			}
		}
	}

	return outcomes, nil
}

func cloneQuestion(q spec.Question) spec.Question {
	cp := q
	if q.Criteria != nil {
		crit := *q.Criteria
		cp.Criteria = &crit
	}
	if len(q.Options) > 0 {
		cp.Options = make([]spec.Option, len(q.Options))
		copy(cp.Options, q.Options)
	}
	if len(q.Levels) > 0 {
		cp.Levels = make([]spec.Level, len(q.Levels))
		copy(cp.Levels, q.Levels)
	}
	return cp
}

func cloneProviderAnswer(a provider.Answer) provider.Answer {
	cp := a
	if a.Bool != nil {
		v := *a.Bool
		cp.Bool = &v
	}
	if a.Choice != nil {
		v := *a.Choice
		cp.Choice = &v
	}
	if a.Level != nil {
		v := *a.Level
		cp.Level = &v
	}
	if a.ExpectedIndex != nil {
		v := *a.ExpectedIndex
		cp.ExpectedIndex = &v
	}
	if a.Distribution != nil {
		cp.Distribution = make(map[string]float64, len(a.Distribution))
		maps.Copy(cp.Distribution, a.Distribution)
	}
	if a.Metrics != nil {
		cp.Metrics = make(map[string]provider.Metric, len(a.Metrics))
		maps.Copy(cp.Metrics, a.Metrics)
	}
	if a.NativeMetrics != nil {
		cp.NativeMetrics = make(map[string]provider.Metric, len(a.NativeMetrics))
		maps.Copy(cp.NativeMetrics, a.NativeMetrics)
	}
	if len(a.Notes) > 0 {
		cp.Notes = slices.Clone(a.Notes)
	}
	return cp
}

func equalInputFields(a, b []provider.InputField) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func equalChoiceSets(a, b map[string][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || !slices.Equal(va, vb) {
			return false
		}
	}
	return true
}

func estimateQuestionBytes(q spec.Question) int {
	n := len(q.ID) + len(q.Instructions)
	if q.Criteria != nil {
		n += len(q.Criteria.True) + len(q.Criteria.False)
	}
	for _, opt := range q.Options {
		n += len(opt.ID) + len(opt.Description)
	}
	for _, lvl := range q.Levels {
		n += len(lvl.ID) + len(lvl.Description)
	}
	return n
}
