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
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const (
	// messagePolicyShadowWorkers bounds concurrent shadow-policy evaluation
	// and decision persistence goroutines per Hub replica.
	messagePolicyShadowWorkers = 2

	// messagePolicyShadowQueueCap bounds pending shadow evaluation batches so
	// spikes never allocate unbounded memory or goroutines.
	messagePolicyShadowQueueCap = 256

	// messagePolicyShadowDrainTimeout bounds how long Server shutdown waits
	// for queued shadow evaluations to finish before cancelling remaining work.
	messagePolicyShadowDrainTimeout = 5 * time.Second

	// messagePolicyDecisionWriteTimeout bounds persistence of one decision row
	// on a detached context so client disconnects do not lose audit decisions.
	messagePolicyDecisionWriteTimeout = 5 * time.Second

	// maxDecisionRecipientIDBytes matches the Ent schema MaxLen(128) on
	// message_policy_decisions.recipient_id.
	maxDecisionRecipientIDBytes = 128

	// maxDecisionCELReasonBytes matches the Ent schema MaxLen(64) on
	// message_policy_decisions.cel_error_reason.
	maxDecisionCELReasonBytes = 64

	// shadowDropReasonQueueFull labels shadow evaluations dropped because the
	// bounded shadow worker queue was full.
	shadowDropReasonQueueFull = "queue_full"
)

// OTelMessagePolicyMetrics exports content-free message policy counters and
// latency histograms (consumer design §5.8).
type OTelMessagePolicyMetrics struct {
	evaluations           metric.Int64Counter
	durationMs            metric.Float64Histogram
	shadowDrops           metric.Int64Counter
	admissionErrors       metric.Int64Counter
	uncovered             metric.Int64Counter
	selfExemptions        metric.Int64Counter
	legacyRowsUnsupported metric.Int64Counter
	startupCleanupErrors  metric.Int64Counter
}

// NewOTelMessagePolicyMetrics constructs OTel instruments for the message
// policy gate.
func NewOTelMessagePolicyMetrics(mp metric.MeterProvider) (*OTelMessagePolicyMetrics, error) {
	if mp == nil {
		return nil, errors.New("otel message policy metrics: nil MeterProvider")
	}
	meter := mp.Meter(instrumentationScope)
	evals, err := meter.Int64Counter("scion.message_policy.evaluations", metric.WithUnit("{evaluation}"))
	if err != nil {
		return nil, err
	}
	dur, err := meter.Float64Histogram("scion.message_policy.evaluation.duration", metric.WithUnit("ms"))
	if err != nil {
		return nil, err
	}
	drops, err := meter.Int64Counter("scion.message_policy.shadow.drops", metric.WithUnit("{evaluation}"))
	if err != nil {
		return nil, err
	}
	admErrs, err := meter.Int64Counter("scion.message_policy.admission.errors", metric.WithUnit("{error}"))
	if err != nil {
		return nil, err
	}
	uncov, err := meter.Int64Counter("scion.message_policy.uncovered", metric.WithUnit("{message}"))
	if err != nil {
		return nil, err
	}
	selfExempt, err := meter.Int64Counter(
		"scion.message_policy.self_delivery_exemptions",
		metric.WithUnit("{message}"),
		metric.WithDescription("Self-delivery units skipped at message-policy evaluation"),
	)
	if err != nil {
		return nil, err
	}
	legacyUnsupported, err := meter.Int64Counter(
		"scion.hub.message_policy.legacy_rows_unsupported",
		metric.WithUnit("{policy}"),
		metric.WithDescription("Old-format (chain IS NULL) message policies evaluated as failed/chain_unsupported by the runtime gate"),
	)
	if err != nil {
		return nil, err
	}
	cleanupErrs, err := meter.Int64Counter(
		"scion.hub.message_policy.startup_cleanup_errors",
		metric.WithUnit("{error}"),
		metric.WithDescription("Startup legacy cleanup or flag-fold activation audit errors"),
	)
	if err != nil {
		return nil, err
	}
	return &OTelMessagePolicyMetrics{
		evaluations:           evals,
		durationMs:            dur,
		shadowDrops:           drops,
		admissionErrors:       admErrs,
		uncovered:             uncov,
		selfExemptions:        selfExempt,
		legacyRowsUnsupported: legacyUnsupported,
		startupCleanupErrors:  cleanupErrs,
	}, nil
}

// SetMessagePolicyMetrics attaches OTel instruments for message policy
// evaluation, latency, shadow drops, and admission errors.
func (s *Server) SetMessagePolicyMetrics(m *OTelMessagePolicyMetrics) {
	s.messagePolicyMetrics.Store(m)
}

func (s *Server) recordMessagePolicyLegacyRowUnsupported(pol *store.MessagePolicy) {
	s.messagePolicyGate.legacyRowsUnsupportedCount.Add(1)
	if m := s.messagePolicyMetrics.Load(); m != nil && m.legacyRowsUnsupported != nil {
		m.legacyRowsUnsupported.Add(context.Background(), 1)
	}
	if pol != nil {
		slog.Warn("message policy gate encountered legacy row with NULL chain; resolving as failed/chain_unsupported",
			"policy_id", pol.ID,
			"project_id", pol.ProjectID,
			"name", pol.Name,
		)
	}
}

func (s *Server) recordMessagePolicyStartupCleanupError() {
	if m := s.messagePolicyMetrics.Load(); m != nil && m.startupCleanupErrors != nil {
		m.startupCleanupErrors.Add(context.Background(), 1)
	}
}

func (s *Server) recordMessagePolicyEvalMetric(class, mode, surface string, elapsed time.Duration) {
	m := s.messagePolicyMetrics.Load()
	if m == nil {
		return
	}
	m.evaluations.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("class", class),
		attribute.String("mode", mode),
		attribute.String("surface", surface),
	))
	m.durationMs.Record(context.Background(), float64(elapsed)/float64(time.Millisecond), metric.WithAttributes(
		attribute.String("mode", mode),
		attribute.String("surface", surface),
	))
}

func (s *Server) recordMessagePolicyShadowDrop(projectID string, policyCount int) {
	if policyCount <= 0 {
		return
	}
	s.messagePolicyShadowDrops.Add(int64(policyCount))
	if m := s.messagePolicyMetrics.Load(); m != nil {
		m.shadowDrops.Add(context.Background(), int64(policyCount), metric.WithAttributes(
			attribute.String("reason", shadowDropReasonQueueFull),
		))
	}
	slog.Warn("message policy shadow queue full; dropping shadow evaluation batch",
		"project_id", projectID,
		"policy_count", policyCount,
	)
}

func (s *Server) recordMessagePolicyShadowCapDrop(projectID string, droppedCount int) {
	if droppedCount <= 0 {
		return
	}
	s.messagePolicyShadowDrops.Add(int64(droppedCount))
	if m := s.messagePolicyMetrics.Load(); m != nil {
		m.shadowDrops.Add(context.Background(), int64(droppedCount), metric.WithAttributes(
			attribute.String("reason", messagepolicy.ReasonPolicyCapExceeded),
		))
	}
	slog.Warn("message policy shadow per-send cap exceeded; dropping excess shadow policies",
		"project_id", projectID,
		"dropped_count", droppedCount,
	)
}

func (s *Server) recordMessagePolicyAdmissionError(projectID, policyID, policyName, reason string) {
	s.messagePolicyAdmissionErrors.Add(1)
	if m := s.messagePolicyMetrics.Load(); m != nil {
		m.admissionErrors.Add(context.Background(), 1, metric.WithAttributes(
			attribute.String("reason", reason),
		))
	}
	slog.Error("message policy evaluation encountered ruleengine consumer admission failure",
		"project_id", projectID,
		"policy_id", policyID,
		"policy", policyName,
		"reason", reason,
	)
}

func (s *Server) recordMessagePolicyUncovered(snap h2FactSnapshot) {
	if snap.uncoveredPath == "" {
		return
	}
	s.messagePolicyUncovered.Add(1)
	if m := s.messagePolicyMetrics.Load(); m != nil {
		m.uncovered.Add(context.Background(), 1, metric.WithAttributes(
			attribute.String("uncovered_path", snap.uncoveredPath),
		))
	}
	log := s.messageLog
	if log == nil {
		log = slog.Default()
	}
	log.Info("message policy gate: admitting send on uncovered path",
		"uncovered_path", snap.uncoveredPath,
		"project_id", snap.projectID,
		"sender_id", snap.senderID,
		"conversation_id", snap.convID,
	)
}

// recordMessagePolicySelfExemption increments the operator counter for
// self-delivery units skipped at message-policy evaluation (including when a
// send with mention copies is later rejected by a copy unit).
func (s *Server) recordMessagePolicySelfExemption(surface, projectID, agentID string) {
	s.messagePolicySelfExemptions.Add(1)
	if m := s.messagePolicyMetrics.Load(); m != nil {
		m.selfExemptions.Add(context.Background(), 1, metric.WithAttributes(
			attribute.String("surface", surface),
		))
	}
	log := s.messageLog
	if log == nil {
		log = slog.Default()
	}
	log.Debug("message policy gate: skipping self-delivery unit",
		"surface", surface,
		"project_id", projectID,
		"agent_id", agentID,
	)
}

// messagePolicyGateRuntime holds the shared Evaluator wrapper, bounded shadow
// worker pool, and deterministic test seams for a Hub Server.
type messagePolicyGateRuntime struct {
	evaluator *messagepolicy.Evaluator

	// Startup cleanup / activation audit state (R-C/R-F fail-closed gate).
	startupReady               atomic.Bool
	startupFailed              atomic.Bool
	startupErr                 atomic.Pointer[string]
	startupCleanupErrCount     atomic.Int64
	legacyRowsUnsupportedCount atomic.Int64

	// Test seams (nil/zero in production).
	newSendBudget         func() *ruleengine.BudgetTracker
	newSystemOneBudget    func() time.Duration
	evalOverride          func(ctx context.Context, pol *store.MessagePolicy, act messagepolicy.Activation, tracker *ruleengine.BudgetTracker) (messagepolicy.Classification, bool)
	testShadowBeforeEval  func()
	startupRetryInitial   time.Duration
	startupRetryMax       time.Duration
	startupCleanupTimeout time.Duration

	mu                 sync.Mutex
	started            bool
	stopped            bool
	shadowCh           chan messagePolicyShadowJob
	workerCtx          context.Context
	workerStop         context.CancelFunc
	workersWG          sync.WaitGroup
	startupRetryCtx    context.Context
	startupRetryCancel context.CancelFunc
	startupRetryWG     sync.WaitGroup
}

type messagePolicyShadowJob struct {
	policies               []store.MessagePolicy
	snapshot               h2FactSnapshot
	facts                  messagepolicy.Facts
	hasFacts               bool
	activation             messagepolicy.Activation
	factsUnavailable       bool
	unmentionedUnavailable bool
	droppedCount           int
	messageID              string
	// Multi-unit shadow job fields (M3 Slice B).
	multiUnits    []policyEvalUnit
	shadowMatches []matchedPolicyUnits
	projectID     string
}

func policyUsesUnmentionedAgentSlugs(pol *store.MessagePolicy) bool {
	if pol == nil || !pol.HasChain() || pol.Chain == nil {
		return false
	}
	for _, st := range pol.Chain.Steps {
		if st.Role == store.MessagePolicyStepRoleJudgment && len(st.SystemOne) > 0 {
			if messagepolicy.SystemOneRuleReferencesInput(string(st.SystemOne), messagepolicy.FieldConversationUnmentionedAgentSlug) {
				return true
			}
		}
	}
	return false
}

type h2FactSnapshot struct {
	uncoveredPath   string
	surface         string
	projectID       string
	senderID        string
	senderSlug      string
	recipientKind   string
	recipientID     string
	recipientSlug   string
	msgType         string
	introBody       string
	msgBody         string
	hasChoices      bool
	urgent          bool
	attachmentCount int
	convKind        string
	convID          string
}

type h2PolicyInput struct {
	sendID              string
	agent               *store.Agent
	senderIdent         Identity
	req                 *OutboundMessageRequest
	routing             *routingResult
	hasChoices          bool
	promptText          string
	artifactAttachments int
	copyTargets         []resolvedCopyTarget
	copyBody            string
}

type h2PolicyOutcome struct {
	humanMembers       []chatMemberEntry
	humanMembersLoaded bool
	admittedDecisions  []*store.MessagePolicyDecision
	shadowJob          *messagePolicyShadowJob
	copyAdmission      *derivedAdmission
}

func (o *h2PolicyOutcome) releaseCopyAdmission() {
	if o != nil && o.copyAdmission != nil {
		o.copyAdmission.Close()
	}
}

// initMessagePolicyGate binds the gate to the Server's shared ruleengine.Engine.
func (s *Server) initMessagePolicyGate() error {
	ev, err := messagepolicy.New(s.RuleEngine())
	if err != nil {
		return err
	}
	ev.SetBatchReportObserver(s.recordRuleBatchReport)
	s.messagePolicyGate.evaluator = ev
	return nil
}

// MessagePolicyEvaluator returns the Hub's shared *messagepolicy.Evaluator
// bound to s.RuleEngine(), for policy CRUD cache invalidation and policy test
// handlers.
func (s *Server) MessagePolicyEvaluator() *messagepolicy.Evaluator {
	if s == nil {
		return nil
	}
	return s.messagePolicyGate.evaluator
}

func (g *messagePolicyGateRuntime) makeSendBudget() *ruleengine.BudgetTracker {
	if g.newSendBudget != nil {
		return g.newSendBudget()
	}
	return messagepolicy.NewSendBudget()
}

func (g *messagePolicyGateRuntime) systemOneSendBudget() time.Duration {
	if g.newSystemOneBudget != nil {
		if d := g.newSystemOneBudget(); d > 0 {
			if d > messagepolicy.MaxSystemOneSendBudget {
				return messagepolicy.MaxSystemOneSendBudget
			}
			return d
		}
	}
	return messagepolicy.DefaultSystemOneSendBudget
}

func (s *Server) enqueueMessagePolicyShadow(job messagePolicyShadowJob) {
	rt := &s.messagePolicyGate
	rt.mu.Lock()
	if rt.stopped {
		rt.mu.Unlock()
		return
	}
	if !rt.started {
		rt.started = true
		rt.shadowCh = make(chan messagePolicyShadowJob, messagePolicyShadowQueueCap)
		rt.workerCtx, rt.workerStop = context.WithCancel(context.Background())
		for i := 0; i < messagePolicyShadowWorkers; i++ {
			rt.workersWG.Add(1)
			go s.runMessagePolicyShadowWorker(rt.workerCtx, rt.shadowCh)
		}
	}
	select {
	case rt.shadowCh <- job:
		rt.mu.Unlock()
	default:
		rt.mu.Unlock()
		s.recordMessagePolicyShadowDrop(job.snapshot.projectID, len(job.policies))
	}
}

func (s *Server) runMessagePolicyShadowWorker(ctx context.Context, ch <-chan messagePolicyShadowJob) {
	defer s.messagePolicyGate.workersWG.Done()
	for job := range ch {
		if hook := s.messagePolicyGate.testShadowBeforeEval; hook != nil {
			hook()
		}
		if ctx.Err() != nil {
			continue
		}
		s.processMessagePolicyShadowJob(ctx, job)
	}
}

func (s *Server) processMessagePolicyShadowJob(ctx context.Context, job messagePolicyShadowJob) {
	if ctx.Err() != nil {
		return
	}
	if len(job.shadowMatches) > 0 {
		s.processMultiUnitShadowJob(ctx, job)
	}
}

// stopMessagePolicyGate stops new shadow submissions, stops any background
// startup-cleanup retry loop, and drains queued shadow jobs up to
// min(ctx deadline, messagePolicyShadowDrainTimeout) before joining all worker
// goroutines. Safe to call multiple times or when never started.
func (s *Server) stopMessagePolicyGate(ctx context.Context) {
	rt := &s.messagePolicyGate
	rt.mu.Lock()
	if rt.stopped {
		rt.mu.Unlock()
		return
	}
	rt.stopped = true
	retryCancel := rt.startupRetryCancel
	rt.startupRetryCancel = nil
	started := rt.started
	var workerStop context.CancelFunc
	if started {
		close(rt.shadowCh)
		workerStop = rt.workerStop
	}
	rt.mu.Unlock()

	if retryCancel != nil {
		retryCancel()
	}
	rt.startupRetryWG.Wait()

	if !started {
		return
	}

	done := make(chan struct{})
	go func() {
		rt.workersWG.Wait()
		close(done)
	}()

	drainCtx, cancel := context.WithTimeout(ctx, messagePolicyShadowDrainTimeout)
	defer cancel()

	select {
	case <-done:
	case <-drainCtx.Done():
		if workerStop != nil {
			workerStop()
		}
		<-done
	}
	if workerStop != nil {
		workerStop()
	}
}

// evaluateH2MessagePolicies runs the H2 outbound message policy gate for
// non-agent-DM sends (agent_to_user and agent_to_conversation).
//
// When hub.message_policies is disabled, it performs zero store reads and
// returns (_, true). When an enforce policy rejects the send, it writes the
// HTTP 422 message_policy_rejected response, records all evaluated decisions,
// and returns (_, false) before any message persistence, attachment ingestion,
// mention fan-out, default-agent wake, or channel dispatch occurs.
func (s *Server) evaluateH2MessagePolicies(ctx context.Context, w http.ResponseWriter, in *h2PolicyInput) (h2PolicyOutcome, bool) {
	if !s.experimentEnabled(experiments.MessagePolicies) {
		return h2PolicyOutcome{}, true
	}
	if in == nil || in.agent == nil || in.agent.ProjectID == "" || in.req == nil || in.routing == nil {
		return h2PolicyOutcome{}, true
	}
	if ctx.Err() != nil {
		writeError(w, 499, "request_canceled", "request context done", nil)
		return h2PolicyOutcome{}, false
	}

	snap := deriveH2FactSnapshot(in)
	copyBody := in.copyBody
	if copyBody == "" {
		copyBody = in.req.Msg
	}
	out, rej := s.evaluateOriginMessagePolicies(ctx, originPolicyEvalInput{
		sendID:              in.sendID,
		sender:              in.agent,
		senderIdent:         in.senderIdent,
		originSnap:          snap,
		copyTargets:         in.copyTargets,
		copyBody:            copyBody,
		copyAttachmentCount: in.artifactAttachments + len(in.req.Attachments),
		copyUrgent:          false,
	})
	if rej != nil {
		rej.writeHTTP(w)
		return h2PolicyOutcome{}, false
	}
	return out, true
}

// evaluateAppInputMessagePolicies is the shared evaluate-only message policy
// seam for interactive artifact app invocations (ptone/scion#12159). It runs
// the same policy evaluator as evaluateH2MessagePolicies against canonical
// action and input under the real viewer sender and owning agent recipient,
// failing closed if a policy requires copying content, visible history, or
// unsupported facts.
//
// Unlike ordinary chat admission (which honours per-policy on_uncertain and
// on_failed outcomes), this seam intentionally fails closed on any non-Pass
// evaluation class and never writes chat audit (MessagePolicyDecision) rows or
// enqueues shadow evaluation jobs.
func evaluateAppInputMessagePolicies(
	ctx context.Context,
	s *Server,
	projectID, viewerID, ownerAgentID, ownerSlug, action, canonicalInputJSON string,
) error {
	if s == nil || !s.experimentEnabled(experiments.MessagePolicies) {
		return nil
	}
	if s.messagePolicyStartupFailed() {
		return artifacts.ErrAppPolicyDenied
	}
	if ctx.Err() != nil {
		return artifacts.ErrAppPolicyDenied
	}
	enabledTrue := true
	polList, err := s.store.ListMessagePolicies(ctx, store.MessagePolicyFilter{
		ProjectID: projectID,
		Enabled:   &enabledTrue,
	}, store.ListOptions{
		Limit:          store.MaxMessagePoliciesPerProject,
		SkipTotalCount: true,
	})
	if err != nil {
		return artifacts.ErrAppPolicyDenied
	}
	body := action + "\n" + canonicalInputJSON
	snap := h2FactSnapshot{
		surface:       messagepolicy.SurfaceAgentDM,
		projectID:     projectID,
		senderID:      viewerID,
		recipientKind: "agent",
		recipientID:   ownerAgentID,
		recipientSlug: ownerSlug,
		msgType:       "app_action",
		introBody:     body,
		msgBody:       body,
	}
	var matched []*store.MessagePolicy
	for i := range polList.Items {
		p := &polList.Items[i]
		if p.Mode != store.MessagePolicyModeEnforce {
			continue
		}
		if p.Matches(snap.surface, snap.senderID, snap.recipientKind, snap.recipientID) {
			matched = append(matched, p)
		}
	}
	if len(matched) == 0 {
		return nil
	}

	builtFacts, _, _, factsErr, _ := s.buildH2MessagePolicyFacts(ctx, snap, nil, false, false)
	if factsErr != nil {
		return artifacts.ErrAppPolicyDenied
	}
	unit := &policyEvalUnit{
		isOrigin: true,
		snap:     snap,
		facts:    builtFacts,
		act:      messagepolicy.NewChainBaseActivation(builtFacts),
		hasFacts: true,
	}
	budget := s.messagePolicyGate.makeSendBudget()
	for _, pol := range matched {
		// Fail closed if policy requires visible conversation history / roster
		// facts or has no supported chain.
		if !pol.HasChain() || policyUsesUnmentionedAgentSlugs(pol) {
			return artifacts.ErrAppPolicyDenied
		}
		cls, _ := s.evaluateChainPolicyOnUnit(ctx, pol, store.MessagePolicyModeEnforce, 0, snap, unit, budget)
		if cls.Class != messagepolicy.ClassPass {
			return artifacts.ErrAppPolicyDenied
		}
	}
	return nil
}

// recordAdmittedH2PolicyDecisions persists admitted enforce decisions and
// enqueues matching shadow policies once the outbound message has been stored
// (or accepted by the in-process persisting broker subscriber, which stores
// the pre-assigned PersistMessageID). Deferring until after storage prevents
// decision rows from referencing a message_id that failed channel validation,
// broker admission, or database persistence.
func (s *Server) recordAdmittedH2PolicyDecisions(ctx context.Context, out *h2PolicyOutcome, persistedMessageID string) {
	if out == nil {
		return
	}
	if out.copyAdmission != nil {
		out.copyAdmission.AttachMessageID(persistedMessageID)
	}
	for _, dec := range out.admittedDecisions {
		dec.MessageID = persistedMessageID
		s.persistMessagePolicyDecision(ctx, dec)
	}
	out.admittedDecisions = nil
	if out.shadowJob != nil {
		job := *out.shadowJob
		job.messageID = persistedMessageID
		out.shadowJob = nil
		projID := job.projectID
		if projID == "" {
			projID = job.snapshot.projectID
		}
		s.recordMessagePolicyShadowCapDrop(projID, job.droppedCount)
		s.enqueueMessagePolicyShadow(job)
	}
}

type policyEvalResult struct {
	policy         *store.MessagePolicy
	classification messagepolicy.Classification
	outcome        string
	elapsed        time.Duration
}

func deriveH2FactSnapshot(in *h2PolicyInput) h2FactSnapshot {
	res := in.routing
	req := in.req
	agent := in.agent

	var isGroup bool
	if res.ConvResult != nil {
		isGroup = res.ConvResult.Kind == "group"
	} else {
		isGroup = strings.HasPrefix(res.Recipient, "thread:") ||
			strings.HasPrefix(res.Recipient, "conv:")
	}

	msgBody := req.Msg
	if in.promptText != "" {
		if msgBody == "" {
			msgBody = in.promptText
		} else {
			msgBody = msgBody + "\n\n" + in.promptText
		}
	}

	snap := h2FactSnapshot{
		projectID:       agent.ProjectID,
		senderID:        agent.ID,
		senderSlug:      agent.Slug,
		msgType:         req.Type,
		introBody:       req.Msg,
		msgBody:         msgBody,
		hasChoices:      in.hasChoices,
		urgent:          req.Urgent,
		attachmentCount: len(req.Attachments) + in.artifactAttachments,
		convID:          res.ConversationID,
	}
	if snap.convID == "" && res.ConvResult != nil {
		snap.convID = res.ConvResult.ConversationID
	}

	if isGroup {
		snap.surface = messagepolicy.SurfaceAgentToConversation
		snap.convKind = "group"
		snap.recipientKind = "conversation"
		snap.recipientID = snap.convID
		if snap.recipientID == "" {
			snap.recipientID = res.RecipientID
		}
		switch {
		case res.ConvResult != nil && res.ConvResult.DisplayName != "":
			snap.recipientSlug = res.ConvResult.DisplayName
		case strings.HasPrefix(res.Recipient, "thread:"):
			snap.recipientSlug = strings.TrimPrefix(res.Recipient, "thread:")
		case strings.HasPrefix(res.Recipient, "conv:"):
			snap.recipientSlug = strings.TrimPrefix(res.Recipient, "conv:")
		default:
			snap.recipientSlug = snap.recipientID
		}
		return snap
	}

	snap.convKind = "direct"

	// A direct ConvResult whose DM key names two agents, with RecipientID empty
	// or equal to the non-sender agent, is an uncovered agent_dm send in M1.
	if res.ConvResult != nil && res.ConvResult.Kind == "direct" {
		if kindA, idA, kindB, idB, err := messages.ParseDMKey(res.ConvResult.ExternalRef); err == nil && kindA == "agent" && kindB == "agent" {
			var peerAgentID string
			var senderInKey bool
			switch {
			case idA == agent.ID:
				peerAgentID = idB
				senderInKey = true
			case idB == agent.ID:
				peerAgentID = idA
				senderInKey = true
			}
			if senderInKey && (res.RecipientID == "" || res.RecipientID == peerAgentID) {
				snap.uncoveredPath = messagepolicy.SurfaceAgentDM
				snap.recipientKind = "agent"
				snap.recipientID = peerAgentID
				if strings.HasPrefix(res.Recipient, "agent:") {
					snap.recipientSlug = strings.TrimPrefix(res.Recipient, "agent:")
				} else {
					snap.recipientSlug = peerAgentID
				}
				return snap
			}
		}
	}

	// Never classify a recipient as "user" unless its ID came from user resolution.
	if res.UserResolved && res.RecipientID != "" {
		snap.surface = messagepolicy.SurfaceAgentToUser
		snap.recipientKind = "user"
		snap.recipientID = res.RecipientID
		if strings.HasPrefix(res.Recipient, "user:") {
			snap.recipientSlug = strings.TrimPrefix(res.Recipient, "user:")
		} else if res.ConvResult == nil {
			snap.recipientSlug = res.Recipient
		}
		if snap.recipientSlug == "" {
			snap.recipientSlug = snap.recipientID
		}
	}
	return snap
}

func (s *Server) buildH2MessagePolicyFacts(
	ctx context.Context,
	snap h2FactSnapshot,
	preloadedHumans []chatMemberEntry,
	humansLoaded bool,
	needUnmentioned bool,
) (messagepolicy.Facts, []chatMemberEntry, bool, error, error) {
	var factsErr error
	var unmentionedErr error

	mentionOpts := s.mentionOptions()
	var (
		mentionedAgentIDs []string
		projectAgents     []store.Agent
		agentsLoaded      bool
	)
	if snap.projectID != "" && strings.Contains(snap.introBody, "@") {
		proseAgentMentions := dropSelfMentionName(messages.ExtractProseMentionsWithOptions(snap.introBody, mentionOpts), snap.senderSlug)
		if len(proseAgentMentions) > 0 {
			agents, err := listAllProjectAgents(ctx, s.store, snap.projectID)
			if err != nil {
				factsErr = errors.Join(factsErr, err)
			} else {
				projectAgents = agents
				agentsLoaded = true
				if len(agents) > 0 {
					slugToID := make(map[string]string, len(agents))
					for i := range agents {
						if agents[i].Slug != "" {
							slugToID[strings.ToLower(agents[i].Slug)] = agents[i].ID
						}
					}
					seen := make(map[string]bool, len(proseAgentMentions))
					for _, m := range proseAgentMentions {
						if id, ok := slugToID[strings.ToLower(m)]; ok && !seen[id] {
							seen[id] = true
							mentionedAgentIDs = append(mentionedAgentIDs, id)
						}
					}
				}
			}
		}
	}

	var mentionedUserIDs []string
	humans := preloadedHumans
	if snap.projectID != "" && strings.Contains(snap.introBody, "@") {
		if wrapped := messages.ExtractProseWrappedMentionsWithOptions(snap.introBody, mentionOpts); len(wrapped) > 0 {
			if !humansLoaded {
				loadedHumans, err := s.projectHumanMembersStrict(ctx, snap.projectID)
				if err != nil {
					factsErr = errors.Join(factsErr, err)
				} else {
					humans = loadedHumans
					humansLoaded = true
				}
			}
			if humansLoaded {
				var agentSlugs []string
				if agentsLoaded {
					agentSlugs = make([]string, 0, len(projectAgents))
					for i := range projectAgents {
						if projectAgents[i].Slug != "" {
							agentSlugs = append(agentSlugs, projectAgents[i].Slug)
						}
					}
				} else {
					agentSlugs = s.resolveProjectAgentSlugs(ctx, snap.projectID)
				}
				mentionedUserIDs = mentionedHumanIDsWithAgents(humans, agentSlugs, wrapped, "")
			}
		}
	}

	var agentParticipantIDs []string
	var userParticipantIDs []string
	var unmentionedAgentSlugs []string
	if snap.convKind == "group" && snap.convID != "" {
		parts, err := s.store.ListParticipants(ctx, snap.convID)
		if err != nil {
			factsErr = errors.Join(factsErr, err)
		} else {
			for _, p := range parts {
				if p.PrincipalID == "" {
					continue
				}
				switch p.PrincipalKind {
				case "agent":
					agentParticipantIDs = append(agentParticipantIDs, p.PrincipalID)
				case "user":
					userParticipantIDs = append(userParticipantIDs, p.PrincipalID)
				}
			}
			if needUnmentioned && len(agentParticipantIDs) > 0 && snap.projectID != "" {
				if !agentsLoaded {
					agents, err := listAllProjectAgents(ctx, s.store, snap.projectID)
					if err != nil {
						unmentionedErr = err
					} else {
						projectAgents = agents
						agentsLoaded = true
					}
				}
				if agentsLoaded && len(projectAgents) > 0 {
					idToSlug := make(map[string]string, len(projectAgents))
					for i := range projectAgents {
						if projectAgents[i].Slug != "" {
							idToSlug[projectAgents[i].ID] = projectAgents[i].Slug
						}
					}
					for _, pid := range agentParticipantIDs {
						if pid == snap.senderID || slices.Contains(mentionedAgentIDs, pid) {
							continue
						}
						if slug := idToSlug[pid]; slug != "" && !slices.Contains(unmentionedAgentSlugs, slug) {
							unmentionedAgentSlugs = append(unmentionedAgentSlugs, slug)
						}
					}
					slices.Sort(unmentionedAgentSlugs)
				}
			}
		}
	}

	if factsErr != nil && ctx.Err() == nil {
		s.messageLog.Warn("message policy gate: fact lookup failed",
			"project_id", snap.projectID,
			"surface", snap.surface,
			"error", factsErr,
		)
	}

	if unmentionedErr != nil && ctx.Err() == nil {
		s.messageLog.Warn("message policy gate: unmentioned agent slug lookup failed",
			"project_id", snap.projectID,
			"surface", snap.surface,
			"error", unmentionedErr,
		)
	}

	facts := messagepolicy.Facts{
		Surface: snap.surface,
		Sender: messagepolicy.SenderFacts{
			Kind:      "agent",
			ID:        snap.senderID,
			Slug:      snap.senderSlug,
			ProjectID: snap.projectID,
		},
		Recipient: messagepolicy.RecipientFacts{
			Kind: snap.recipientKind,
			ID:   snap.recipientID,
			Slug: snap.recipientSlug,
		},
		Message: messagepolicy.MessageFacts{
			Type:            snap.msgType,
			Body:            snap.msgBody,
			HasChoices:      snap.hasChoices,
			Urgent:          snap.urgent,
			AttachmentCount: snap.attachmentCount,
		},
		MentionedAgentIDs: mentionedAgentIDs,
		MentionedUserIDs:  mentionedUserIDs,
		Conversation: messagepolicy.ConversationFacts{
			Kind:                  snap.convKind,
			AgentParticipantIDs:   agentParticipantIDs,
			UserParticipantIDs:    userParticipantIDs,
			UnmentionedAgentSlugs: unmentionedAgentSlugs,
		},
	}
	return facts, humans, humansLoaded, factsErr, unmentionedErr
}

func renderPolicyRejectReason(pol *store.MessagePolicy, tplData messagepolicy.TemplateData) string {
	if pol == nil {
		return messagepolicy.DefaultRejectReason("")
	}
	var raw string
	if pol.HasChain() {
		raw = pol.Chain.RejectReason
	}
	if strings.TrimSpace(raw) == "" {
		return messagepolicy.DefaultRejectReason(pol.Name)
	}
	rendered := strings.TrimSpace(messagepolicy.RenderTemplate(raw, tplData))
	if rendered == "" {
		return messagepolicy.DefaultRejectReason(pol.Name)
	}
	return rendered
}

func renderClassificationRejectReason(pol *store.MessagePolicy, cls messagepolicy.Classification, tplData messagepolicy.TemplateData) string {
	if pol != nil && pol.HasChain() && strings.TrimSpace(cls.DecidingReason) != "" {
		if rendered := strings.TrimSpace(messagepolicy.RenderTemplate(cls.DecidingReason, tplData)); rendered != "" {
			return rendered
		}
	}
	return renderPolicyRejectReason(pol, tplData)
}

func renderClassificationRejectRemediation(pol *store.MessagePolicy, cls messagepolicy.Classification, tplData messagepolicy.TemplateData) string {
	if pol == nil || !pol.HasChain() {
		return ""
	}
	if strings.TrimSpace(cls.DecidingRemediation) != "" {
		return messagepolicy.RenderTemplate(cls.DecidingRemediation, tplData)
	}
	return messagepolicy.RenderTemplate(pol.Chain.RejectRemediation, tplData)
}

func buildMessagePolicyDecisionRecord(
	pol *store.MessagePolicy,
	snap h2FactSnapshot,
	messageID string,
	classification messagepolicy.Classification,
	action string,
	outcome string,
	tplData messagepolicy.TemplateData,
	elapsed time.Duration,
) *store.MessagePolicyDecision {
	var reason string
	switch {
	case classification.Class == messagepolicy.ClassPass:
		reason = ""
	case classification.Class == messagepolicy.ClassViolation || outcome == messagepolicy.OutcomeReject:
		reason = renderClassificationRejectReason(pol, classification, tplData)
	default:
		reason = classification.Reason
	}

	var celErrReason string
	if classification.Class == messagepolicy.ClassFailed {
		celErrReason = truncateASCIIOrUTF8(classification.Reason, maxDecisionCELReasonBytes)
	}

	elapsedMs := elapsed.Milliseconds()
	if elapsedMs < 0 {
		elapsedMs = 0
	}

	return &store.MessagePolicyDecision{
		ProjectID:      snap.projectID,
		PolicyID:       pol.ID,
		PolicyName:     pol.Name,
		PolicyRevision: pol.Revision,
		Mode:           pol.Mode,
		Surface:        snap.surface,
		SenderKind:     "agent",
		SenderID:       snap.senderID,
		RecipientKind:  snap.recipientKind,
		RecipientID:    truncateASCIIOrUTF8(snap.recipientID, maxDecisionRecipientIDBytes),
		MessageID:      messageID,
		Class:          classification.Class,
		Action:         action,
		Reason:         reason,
		CELErrorReason: celErrReason,
		Evaluation:     messagepolicy.MarshalEvaluationProjectionWithSource(classification.Evaluation, classification.SourceEvalID),
		Chain:          messagepolicy.MarshalChainProvenance(classification.ChainProvenance),
		ElapsedMs:      elapsedMs,
	}
}

func (s *Server) persistMessagePolicyDecision(ctx context.Context, dec *store.MessagePolicyDecision) {
	if s.store == nil || dec == nil {
		return
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), messagePolicyDecisionWriteTimeout)
	defer cancel()
	if err := s.store.CreateMessagePolicyDecision(writeCtx, dec); err != nil {
		s.messageLog.Error("failed to persist message policy decision",
			"project_id", dec.ProjectID,
			"policy_id", dec.PolicyID,
			"mode", dec.Mode,
			"action", dec.Action,
			"class", dec.Class,
			"error", err,
		)
	}
}

func truncateASCIIOrUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut]
}
