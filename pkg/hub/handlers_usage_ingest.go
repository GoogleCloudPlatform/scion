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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	hubpricing "github.com/GoogleCloudPlatform/scion/pkg/hub/pricing"
	"github.com/GoogleCloudPlatform/scion/pkg/pricing"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// handleAgentUsageCapabilities serves GET /api/v1/agents/{id}/usage/capabilities.
// Gated behind tokenomics.usage_ledger (returns 404 when off so sciontool
// falls back to legacy direct-export behavior). Only the agent itself
// (X-Scion-Agent-Token) may query its capabilities.
func (s *Server) handleAgentUsageCapabilities(w http.ResponseWriter, r *http.Request, id string) {
	if !s.experimentEnabled(experiments.TokenomicsUsageLedger) {
		NotFound(w, "route")
		return
	}
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	ctx := r.Context()
	agentIdent := GetAgentIdentityFromContext(ctx)
	if agentIdent == nil {
		Unauthorized(w)
		return
	}
	if agentIdent.ID() != id {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Agents can only query their own usage capabilities", nil)
		return
	}

	agent, err := s.store.GetAgent(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if agent == nil {
		NotFound(w, "Agent")
		return
	}

	writeJSON(w, http.StatusOK, telemetrycontract.UsageCapabilitiesResponse{
		UsageIngestEnabled: true,
		// Advertise suppress_direct_otel=true only when tokenomics.usage_ledger
		// is enabled (checked above) AND this Hub actually constructed and
		// started an OTel metrics export sink (Cloud Monitoring or OTLP).
		SuppressDirectOTel:   s.UsageOTelMetrics().HasConfiguredSink(),
		MaxBatchEvents:       telemetrycontract.UsageIngestMaxBatchEvents,
		MaxBatchBytes:        telemetrycontract.UsageIngestMaxBatchBytes,
		HeartbeatIntervalSec: telemetrycontract.DefaultUsageHeartbeatIntervalSec,
		DrainIntervalSec:     telemetrycontract.DefaultUsageDrainIntervalSec,
		HubID:                s.usageLedgerHubID(),
		RunID:                agent.RunID,
	})
}

// handleAgentUsageEvents serves POST /api/v1/agents/{id}/usage/events.
// Gated behind tokenomics.usage_ledger. Only the agent itself
// (X-Scion-Agent-Token) may ingest its own usage events and heartbeats.
func (s *Server) handleAgentUsageEvents(w http.ResponseWriter, r *http.Request, id string) {
	if !s.experimentEnabled(experiments.TokenomicsUsageLedger) {
		NotFound(w, "route")
		return
	}
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()
	agentIdent := GetAgentIdentityFromContext(ctx)
	if agentIdent == nil {
		Unauthorized(w)
		return
	}
	if agentIdent.ID() != id {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Agents can only report their own usage", nil)
		return
	}

	tokenRunID := presentedAgentTokenRunID(ctx)
	s.ingestUsageEvents(w, r, id, "", tokenRunID)
}

// handleBrokerAgentUsageEvents serves POST /api/v1/brokers/{bid}/agents/{id}/usage/events
// for broker post-exit / pre-delete outbox harvest drains.
// Gated behind tokenomics.usage_ledger and authenticated via broker HMAC;
// the calling broker must match {bid} and be the owning broker for {id}.
func (s *Server) handleBrokerAgentUsageEvents(w http.ResponseWriter, r *http.Request, brokerID, agentID string) {
	if !s.experimentEnabled(experiments.TokenomicsUsageLedger) {
		NotFound(w, "route")
		return
	}
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()
	brokerIdent := GetBrokerIdentityFromContext(ctx)
	if brokerIdent == nil {
		Unauthorized(w)
		return
	}
	if brokerIdent.BrokerID() != brokerID {
		Forbidden(w)
		return
	}

	agent, err := s.store.GetAgent(ctx, agentID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if agent == nil {
		NotFound(w, "Agent")
		return
	}
	if agent.RuntimeBrokerID != brokerID {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"Broker does not own target agent", nil)
		return
	}

	s.ingestUsageEvents(w, r, agentID, brokerID, "")
}

func (s *Server) ingestUsageEvents(w http.ResponseWriter, r *http.Request, agentID, brokerID, tokenRunID string) {
	ctx := r.Context()

	// Enforce 256 KiB batch byte limit (§4.1).
	body, err := io.ReadAll(io.LimitReader(r.Body, int64(telemetrycontract.UsageIngestMaxBatchBytes)+1))
	if err != nil {
		BadRequest(w, "Failed to read request body: "+err.Error())
		return
	}
	if len(body) > telemetrycontract.UsageIngestMaxBatchBytes {
		writeError(w, http.StatusRequestEntityTooLarge, ErrCodeValidationError,
			fmt.Sprintf("request body exceeds maximum size of %d bytes", telemetrycontract.UsageIngestMaxBatchBytes), nil)
		return
	}

	var req telemetrycontract.UsageIngestRequest
	if err := json.Unmarshal(body, &req); err != nil {
		BadRequest(w, "Invalid request body: "+err.Error())
		return
	}

	if len(req.Events) > telemetrycontract.UsageIngestMaxBatchEvents {
		ValidationError(w, fmt.Sprintf("batch contains %d events, maximum is %d",
			len(req.Events), telemetrycontract.UsageIngestMaxBatchEvents), nil)
		return
	}
	if !telemetrycontract.ValidMeterFinalState(req.FinalState) {
		ValidationError(w, fmt.Sprintf("invalid final_state %q", req.FinalState), nil)
		return
	}
	if req.ProducerSeq < 0 || req.ProducerSeq > telemetrycontract.MaxSafeInteger {
		ValidationError(w, fmt.Sprintf("producer_seq %d out of safe integer range [0, %d]",
			req.ProducerSeq, int64(telemetrycontract.MaxSafeInteger)), nil)
		return
	}

	nowFn := s.usageIngestNowFn
	if nowFn == nil {
		nowFn = time.Now
	}
	receivedAt := nowFn().UTC().Truncate(time.Microsecond)
	maxFuture := receivedAt.Add(telemetrycontract.UsageIngestMaxFutureSkew)

	var lastSourceActivity *time.Time
	if req.LastSourceActivityAt != "" {
		t, err := telemetrycontract.ParseTS(req.LastSourceActivityAt)
		if err != nil {
			ValidationError(w, "invalid last_source_activity_at: "+err.Error(), nil)
			return
		}
		if t.After(maxFuture) {
			t = receivedAt
		}
		tUTC := t.UTC().Truncate(time.Microsecond)
		lastSourceActivity = &tUTC
	}

	agent, err := s.store.GetAgent(ctx, agentID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if agent == nil {
		NotFound(w, "Agent")
		return
	}

	effectiveHubID := s.usageLedgerHubID()

	attrCache := make(map[string]*store.RunAttribution)
	resolveAttribution := func(runID string) (*store.RunAttribution, string, string, error) {
		if runID == "" {
			return nil, telemetrycontract.UsageRejectUnknownRun, "run_id is required", nil
		}
		if cached, ok := attrCache[runID]; ok {
			if cached == nil {
				return nil, telemetrycontract.UsageRejectUnknownRun, "run_attribution not found for run_id", nil
			}
			if cached.AgentID != agentID {
				return nil, telemetrycontract.UsageRejectRunAgentMismatch, "run_id belongs to a different agent", nil
			}
			return cached, "", "", nil
		}

		attr, err := s.store.GetRunAttribution(ctx, runID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, "", "", err
		}
		if attr == nil {
			// Lazy attribution fallback (P1.1 review O2): handle the narrow
			// experiment OFF->ON race when an event names the live agent's
			// current run_id. Never create attribution from payload, and never
			// lazily attribute soft-deleted agents (SoftFinishRunID).
			if agent.DeletedAt.IsZero() && agent.RunID != "" && runID == agent.RunID {
				attr, err = s.store.EnsureRunAttributionForAgent(ctx, agentID, runID, effectiveHubID)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return nil, "", "", err
				}
			}
		}
		attrCache[runID] = attr
		if attr == nil {
			return nil, telemetrycontract.UsageRejectUnknownRun, "run_attribution not found for run_id", nil
		}
		if attr.AgentID != agentID {
			return nil, telemetrycontract.UsageRejectRunAgentMismatch, "run_id belongs to a different agent", nil
		}
		return attr, "", "", nil
	}

	type rejectedEventSeq struct {
		runID string
		epoch string
		seq   int64
	}
	rejected := make([]telemetrycontract.UsageIngestRejection, 0)
	rejectedSeqs := make([]rejectedEventSeq, 0)
	recordRejectedSeq := func(ev *telemetrycontract.UsageEvent) {
		if ev == nil || ev.ProducerSeq < 1 || ev.ProducerSeq > telemetrycontract.MaxSafeInteger {
			return
		}
		if ev.AgentID != "" && ev.AgentID != agentID {
			return
		}
		runID := strings.TrimSpace(ev.RunID)
		if runID == "" {
			runID = strings.TrimSpace(req.RunID)
		}
		if runID == "" {
			runID = strings.TrimSpace(tokenRunID)
		}
		epoch := strings.TrimSpace(ev.ProducerEpoch)
		if epoch == "" {
			epoch = strings.TrimSpace(req.ProducerEpoch)
		}
		if runID == "" || epoch == "" {
			return
		}
		rejectedSeqs = append(rejectedSeqs, rejectedEventSeq{
			runID: runID,
			epoch: epoch,
			seq:   ev.ProducerSeq,
		})
	}
	validEvents := make([]*store.UsageEvent, 0, len(req.Events))
	eventIndexByID := make(map[string]int, len(req.Events))

	for i := range req.Events {
		ev := &req.Events[i]

		if err := ev.Validate(); err != nil {
			rejected = append(rejected, telemetrycontract.UsageIngestRejection{
				Index:   i,
				EventID: ev.EventID,
				Code:    telemetrycontract.UsageRejectInvalidEvent,
				Reason:  err.Error(),
			})
			recordRejectedSeq(ev)
			continue
		}

		// Reject NUL bytes in free-text fields consistently across dialects
		// (Postgres TEXT columns reject 0x00 with SQLSTATE 22021).
		if err := checkUsageEventNoNULBytes(ev); err != nil {
			rejected = append(rejected, telemetrycontract.UsageIngestRejection{
				Index:   i,
				EventID: ev.EventID,
				Code:    telemetrycontract.UsageRejectInvalidEvent,
				Reason:  err.Error(),
			})
			recordRejectedSeq(ev)
			continue
		}

		// Agent path match (§4.1 item 3).
		if ev.AgentID != "" && ev.AgentID != agentID {
			rejected = append(rejected, telemetrycontract.UsageIngestRejection{
				Index:   i,
				EventID: ev.EventID,
				Code:    telemetrycontract.UsageRejectAgentMismatch,
				Reason:  "event agent_id does not match request path",
			})
			continue
		}

		// Hub ID match (§4.1 item 3).
		if ev.HubID != "" && ev.HubID != effectiveHubID {
			rejected = append(rejected, telemetrycontract.UsageIngestRejection{
				Index:   i,
				EventID: ev.EventID,
				Code:    telemetrycontract.UsageRejectHubMismatch,
				Reason:  "event hub_id does not match this hub",
			})
			recordRejectedSeq(ev)
			continue
		}

		// Safe integer bounds (§3.1, §4.1 item 3).
		if err := checkUsageEventSafeIntegers(ev); err != nil {
			rejected = append(rejected, telemetrycontract.UsageIngestRejection{
				Index:   i,
				EventID: ev.EventID,
				Code:    telemetrycontract.UsageRejectValueOutOfRange,
				Reason:  err.Error(),
			})
			recordRejectedSeq(ev)
			continue
		}

		// Timestamp parsing & bounded clock-skew clamp (§4.1 item 3).
		eventTS, err := telemetrycontract.ParseTS(ev.EventTS)
		if err != nil {
			rejected = append(rejected, telemetrycontract.UsageIngestRejection{
				Index:   i,
				EventID: ev.EventID,
				Code:    telemetrycontract.UsageRejectInvalidTimestamp,
				Reason:  err.Error(),
			})
			recordRejectedSeq(ev)
			continue
		}
		if eventTS.After(maxFuture) {
			eventTS = receivedAt
		}
		eventTS = eventTS.UTC().Truncate(time.Microsecond)

		// Run ID resolution: event -> batch -> agent token claim.
		runID := strings.TrimSpace(ev.RunID)
		if runID == "" {
			runID = strings.TrimSpace(req.RunID)
		}
		if runID == "" {
			runID = strings.TrimSpace(tokenRunID)
		}

		attr, rejectCode, rejectReason, err := resolveAttribution(runID)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		if rejectCode != "" {
			rejected = append(rejected, telemetrycontract.UsageIngestRejection{
				Index:   i,
				EventID: ev.EventID,
				Code:    rejectCode,
				Reason:  rejectReason,
			})
			continue
		}

		// Anomalous spike guard (§4.1 item 3): > 50,000,000 summable tokens.
		summable, overflow := ev.SummableTokens()
		anomalous := overflow || summable > telemetrycontract.UsageIngestAnomalousTokenThreshold
		if anomalous {
			slog.Warn("usage ingest: anomalous token spike flagged",
				"agent_id", agentID, "run_id", attr.RunID, "event_id", ev.EventID,
				"summable_tokens", summable, "overflow", overflow)
		}

		// Anti-spoofing (§3.2): stamp ALL dimensions from Hub-frozen
		// run_attribution, ignoring payload project_id/user_id/harness/labels.
		// An empty harness string on run_attribution means unknown and must
		// NOT fall back to payload values.
		harness := attr.Harness
		var nativeRequestID *string
		if ev.SourceIdentity == telemetrycontract.SourceIdentityRequestID && ev.SourceEventID != "" {
			idCopy := ev.SourceEventID
			nativeRequestID = &idCopy
		}
		var sessionIDHash *string
		if ev.SessionID != "" {
			sum := sha256.Sum256([]byte(ev.SessionID))
			h := hex.EncodeToString(sum[:])
			sessionIDHash = &h
		}
		var costCurrency, costSource *string
		if ev.ReportedCostCurrency != "" {
			c := ev.ReportedCostCurrency
			costCurrency = &c
		}
		if ev.ReportedCostSource != "" {
			src := ev.ReportedCostSource
			costSource = &src
		}

		inputDerivation := ev.InputDerivation
		identityAmbiguous := ev.IdentityAmbiguous
		sourceOccurrence := ev.SourceOccurrence
		sourceEventID := ev.SourceEventID
		sourceSchemaVersion := ev.SourceSchemaVersion

		storeEv := &store.UsageEvent{
			HubID:                effectiveHubID,
			EventID:              ev.EventID,
			RunID:                attr.RunID,
			ProjectID:            attr.ProjectID,
			AgentID:              attr.AgentID,
			BillingUserID:        copyUsageStringPtr(attr.BillingUserID),
			BrokerID:             attr.BrokerID,
			Harness:              harness,
			Model:                telemetrycontract.ResolveModelLabel(ev.Model, ""),
			ModelSource:          ev.ModelSource,
			UsageSource:          ev.UsageSource,
			SourceKind:           ev.SourceKind,
			SourceIdentity:       ev.SourceIdentity,
			NativeRequestID:      nativeRequestID,
			SessionIDHash:        sessionIDHash,
			Status:               ev.Status,
			Calls:                ev.Calls,
			Input:                copyUsageInt64Ptr(ev.Input),
			Output:               copyUsageInt64Ptr(ev.Output),
			CacheRead:            copyUsageInt64Ptr(ev.CacheRead),
			CacheWrite:           copyUsageInt64Ptr(ev.CacheWrite),
			CacheWrite1h:         copyUsageInt64Ptr(ev.CacheWrite1h),
			Reasoning:            copyUsageInt64Ptr(ev.Reasoning),
			TokenStatus:          ev.TokenStatus,
			MalformedFields:      append([]string(nil), ev.MalformedFields...),
			ReportedCostMicros:   copyUsageInt64Ptr(ev.ReportedCostMicros),
			ReportedCostCurrency: costCurrency,
			ReportedCostSource:   costSource,
			EventTS:              eventTS,
			ReceivedAt:           receivedAt,
			ProducerEpoch:        ev.ProducerEpoch,
			ProducerSeq:          ev.ProducerSeq,
			Anomalous:            anomalous,
			InputDerivation:      &inputDerivation,
			IdentityAmbiguous:    &identityAmbiguous,
			SourceOccurrence:     &sourceOccurrence,
			SourceEventID:        &sourceEventID,
			SourceSchemaVersion:  &sourceSchemaVersion,
		}
		if storeEv.BrokerID == "" && brokerID != "" {
			storeEv.BrokerID = brokerID
		}
		if _, exists := eventIndexByID[ev.EventID]; !exists {
			eventIndexByID[ev.EventID] = i
		}
		validEvents = append(validEvents, storeEv)
	}

	// Build meter_health update for events and/or empty heartbeats.
	mhUpdate, err := buildMeterHealthUpdate(
		agentID, agent, &req, tokenRunID, receivedAt, lastSourceActivity, validEvents,
		func(runID, epoch string) []int64 {
			var out []int64
			for _, rs := range rejectedSeqs {
				if rs.runID == runID && rs.epoch == epoch && rs.seq > 0 {
					out = append(out, rs.seq)
				}
			}
			return out
		},
		resolveAttribution,
	)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	// Populate usage_events.charged_group_ids (legacy raw/USD pooled budgets)
	// and usage_events.quota_group_ids (weighted operational quotas) from the
	// Hub-frozen run_attribution.BillingUserID (never from the request payload).
	if len(validEvents) > 0 && (s.experimentEnabled(experiments.TokenomicsTokenBudgets) || s.operationalQuotasEnabled()) {
		distinctUsers := make([]string, 0, len(validEvents))
		seenUsers := make(map[string]struct{}, len(validEvents))
		for _, ev := range validEvents {
			if ev.BillingUserID != nil && *ev.BillingUserID != "" {
				uid := *ev.BillingUserID
				if _, ok := seenUsers[uid]; !ok {
					seenUsers[uid] = struct{}{}
					distinctUsers = append(distinctUsers, uid)
				}
			}
		}
		if s.experimentEnabled(experiments.TokenomicsTokenBudgets) && len(distinctUsers) > 0 {
			if resolver := s.PooledGroupResolver(); resolver != nil {
				groupsByUser, resolveErr := resolver.ResolveForUsers(ctx, distinctUsers)
				if resolveErr != nil {
					resolver.RecordResolveError(ctx)
					slog.Warn("usage ingest: failed to resolve pooled budget groups",
						"agent_id", agentID, "error", resolveErr)
				} else {
					for _, ev := range validEvents {
						if ev.BillingUserID != nil && *ev.BillingUserID != "" {
							if gids := groupsByUser[*ev.BillingUserID]; len(gids) > 0 {
								ev.ChargedGroupIDs = append([]string(nil), gids...)
							}
						}
					}
				}
			}
		}

		// Weighted operational quota pools: resolve BEFORE commit and fail
		// closed with 503 Service Unavailable on lookup failure so weighted
		// team ceilings never silently fail open as empty membership.
		if s.operationalQuotasEnabled() {
			var wGroupsByUser map[string][]string
			if len(distinctUsers) > 0 {
				wResolver := s.usageQuotaArea().WeightedGroups()
				var wResolveErr error
				wGroupsByUser, wResolveErr = wResolver.ResolveForUsers(ctx, distinctUsers)
				if wResolveErr != nil {
					wResolver.RecordResolveError(ctx)
					slog.Warn("usage ingest: failed to resolve weighted quota groups",
						"agent_id", agentID, "error", wResolveErr)
					writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable,
						"weighted quota group resolution unavailable; retry", nil)
					return
				}
			}
			for _, ev := range validEvents {
				if ev.BillingUserID != nil && *ev.BillingUserID != "" {
					if gids := wGroupsByUser[*ev.BillingUserID]; len(gids) > 0 {
						ev.QuotaGroupIDs = append([]string(nil), gids...)
						continue
					}
				}
				ev.QuotaGroupIDs = []string{}
			}
		}
	}

	// Price accepted events prospectively at ingest when tokenomics.pricing is
	// enabled, resolving the provider once for the entire batch. Events ingested
	// while pricing is off leave cost columns NULL and do not increment
	// cost_metered_events in rollups.
	if len(validEvents) > 0 && s.experimentEnabled(experiments.TokenomicsPricing) {
		priceUsageBatch(ctx, s.PricingProvider(), validEvents)
	}

	res, err := s.store.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID:                  agentID,
		Events:                   validEvents,
		MeterHealth:              mhUpdate,
		OperationalQuotasEnabled: s.operationalQuotasEnabled(),
	})
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	// Post-commit Hub OTel re-emission (§4.1 item 2): runs strictly after
	// IngestUsageBatch commits, only for newly inserted (RETURNING) rows, and
	// only when the producer confirmed direct canonical-counter suppression
	// (preventing double counting from older sciontool images or pre-switch
	// residual batches). Emission never fails or slows the ingest response.
	if req.DirectOTelSuppressed && len(res.InsertedEvents) > 0 {
		s.UsageOTelMetrics().RecordCommittedEvents(ctx, res.InsertedEvents, attrCache)
	}

	// Post-commit raw-token budget evaluation (Tokenomics P3.1/P3.2 B1, D4):
	// runs strictly after IngestUsageBatch commits when tokenomics.token_budgets
	// is enabled. For batches with newly inserted rows, the notice is derived
	// directly from the evaluator pass (zero extra queries); otherwise (empty
	// heartbeats / all-duplicate batches) fall back to active budget state.
	// Evaluation errors are logged and never fail or change the HTTP status.
	var budgetNotice *telemetrycontract.UsageBudgetNotice
	if s.experimentEnabled(experiments.TokenomicsTokenBudgets) {
		if eval := s.TokenBudgetEvaluator(); eval != nil {
			var noticeStatus *BudgetNoticeStatus
			if len(res.InsertedEvents) > 0 {
				noticeStatus = eval.EvaluateIngestedEventsWithNotice(ctx, res.InsertedEvents)
			} else if agent != nil && agent.ProjectID != "" {
				var billingUserID string
				for _, attr := range attrCache {
					if attr != nil && attr.BillingUserID != nil && *attr.BillingUserID != "" {
						billingUserID = *attr.BillingUserID
						break
					}
				}
				if billingUserID == "" && len(attrCache) == 0 {
					if uid, rerr := s.resolveAdmissionBillingUserID(ctx, agent); rerr == nil {
						billingUserID = uid
					}
				}
				noticeStatus = eval.HighestActiveBudgetNotice(ctx, agent.ProjectID, billingUserID)
			}
			if noticeStatus != nil {
				budgetNotice = &telemetrycontract.UsageBudgetNotice{
					State:       noticeStatus.State,
					Limit:       noticeStatus.LimitName,
					Unit:        noticeStatus.Unit,
					ScopeKind:   noticeStatus.ScopeKind,
					Consumed:    noticeStatus.Consumed,
					Max:         noticeStatus.Cap,
					WindowEnd:   noticeStatus.WindowEnd.UTC().Format(time.RFC3339),
					TokenAction: noticeStatus.TokenAction,
				}
			}
		}
	}

	if len(res.Rejected) > 0 {
		for _, r := range res.Rejected {
			rejected = append(rejected, telemetrycontract.UsageIngestRejection{
				Index:   eventIndexByID[r.EventID],
				EventID: r.EventID,
				Code:    telemetrycontract.UsageRejectInvalidEvent,
				Reason:  r.Reason,
			})
		}
		sort.Slice(rejected, func(i, j int) bool {
			return rejected[i].Index < rejected[j].Index
		})
	}

	writeJSON(w, http.StatusOK, telemetrycontract.UsageIngestResponse{
		Accepted:   res.Accepted,
		Duplicates: res.Duplicates,
		Rejected:   rejected,
		Enforcement: &telemetrycontract.UsageEnforcement{
			Action: telemetrycontract.UsageEnforcementActionNone,
		},
		SuppressDirectOTel: s.UsageOTelMetrics().HasConfiguredSink(),
		BudgetNotice:       budgetNotice,
	})
}

func buildMeterHealthUpdate(
	agentID string,
	agent *store.Agent,
	req *telemetrycontract.UsageIngestRequest,
	tokenRunID string,
	receivedAt time.Time,
	lastSourceActivity *time.Time,
	validEvents []*store.UsageEvent,
	rejectedSeqsFor func(runID, epoch string) []int64,
	resolveAttribution func(runID string) (*store.RunAttribution, string, string, error),
) (*store.UsageMeterHealthUpdate, error) {
	mhRunID := strings.TrimSpace(req.RunID)
	if mhRunID == "" {
		mhRunID = strings.TrimSpace(tokenRunID)
	}
	if mhRunID == "" && len(validEvents) > 0 {
		mhRunID = validEvents[len(validEvents)-1].RunID
	}
	if mhRunID == "" && len(req.Events) == 0 && agent != nil && agent.DeletedAt.IsZero() {
		mhRunID = agent.RunID
	}

	mhEpoch := strings.TrimSpace(req.ProducerEpoch)
	if mhEpoch == "" && len(validEvents) > 0 {
		mhEpoch = validEvents[len(validEvents)-1].ProducerEpoch
	}

	if mhRunID == "" || mhEpoch == "" {
		return nil, nil
	}

	// Verify mhRunID belongs to this agent before updating meter_health.
	attr, rejectCode, _, err := resolveAttribution(mhRunID)
	if err != nil {
		return nil, err
	}
	if rejectCode != "" || attr == nil {
		return nil, nil
	}

	var receivedSeqs []int64
	for _, ev := range validEvents {
		if ev.RunID == mhRunID && ev.ProducerEpoch == mhEpoch && ev.ProducerSeq > 0 {
			receivedSeqs = append(receivedSeqs, ev.ProducerSeq)
		}
	}
	var rejectedSeqs []int64
	if rejectedSeqsFor != nil {
		rejectedSeqs = rejectedSeqsFor(mhRunID, mhEpoch)
	}

	relocUndelivered := req.RelocatedUndelivered
	if relocUndelivered < 0 {
		relocUndelivered = 0
	}
	relocHubCount := req.RelocatedHubCount
	if relocHubCount < 0 {
		relocHubCount = 0
	}

	return &store.UsageMeterHealthUpdate{
		AgentID:              agentID,
		RunID:                mhRunID,
		ProducerEpoch:        mhEpoch,
		LastReceiptAt:        receivedAt,
		ProducerSeq:          req.ProducerSeq,
		ReceivedSeqs:         receivedSeqs,
		RejectedSeqs:         rejectedSeqs,
		LastSourceActivityAt: lastSourceActivity,
		SupportedSignals:     append([]string(nil), req.SupportedSignals...),
		SchemaDriftDetected:  req.SchemaDriftDetected,
		RelocatedUndelivered: relocUndelivered,
		RelocatedHubCount:    relocHubCount,
		FinalState:           req.FinalState,
	}, nil
}

func checkUsageEventNoNULBytes(ev *telemetrycontract.UsageEvent) error {
	fields := []struct {
		name string
		val  string
	}{
		{"event_id", ev.EventID},
		{"run_id", ev.RunID},
		{"agent_id", ev.AgentID},
		{"hub_id", ev.HubID},
		{"model", ev.Model},
		{"model_source", ev.ModelSource},
		{"usage_source", ev.UsageSource},
		{"source_kind", ev.SourceKind},
		{"source_identity", ev.SourceIdentity},
		{"source_event_id", ev.SourceEventID},
		{"source_schema_version", ev.SourceSchemaVersion},
		{"session_id", ev.SessionID},
		{"status", ev.Status},
		{"token_status", ev.TokenStatus},
		{"reported_cost_currency", ev.ReportedCostCurrency},
		{"reported_cost_source", ev.ReportedCostSource},
		{"producer_epoch", ev.ProducerEpoch},
		{"event_ts", ev.EventTS},
	}
	for _, f := range fields {
		if strings.ContainsRune(f.val, 0) {
			return fmt.Errorf("%s contains invalid NUL byte", f.name)
		}
	}
	for _, mf := range ev.MalformedFields {
		if strings.ContainsRune(mf, 0) {
			return fmt.Errorf("malformed_fields contains invalid NUL byte")
		}
	}
	return nil
}

func checkUsageEventSafeIntegers(ev *telemetrycontract.UsageEvent) error {
	if ev.Calls < 0 || ev.Calls > telemetrycontract.MaxSafeInteger {
		return fmt.Errorf("calls %d out of safe integer range [0, %d]", ev.Calls, int64(telemetrycontract.MaxSafeInteger))
	}
	if ev.ProducerSeq < 1 || ev.ProducerSeq > telemetrycontract.MaxSafeInteger {
		return fmt.Errorf("producer_seq %d out of safe integer range [1, %d]", ev.ProducerSeq, int64(telemetrycontract.MaxSafeInteger))
	}
	checks := []struct {
		name string
		val  *int64
	}{
		{"input", ev.Input},
		{"output", ev.Output},
		{"cache_read", ev.CacheRead},
		{"cache_write", ev.CacheWrite},
		{"cache_write_1h", ev.CacheWrite1h},
		{"reasoning", ev.Reasoning},
		{"reported_cost_micros", ev.ReportedCostMicros},
	}
	for _, c := range checks {
		if c.val != nil && (*c.val < 0 || *c.val > telemetrycontract.MaxSafeInteger) {
			return fmt.Errorf("%s %d out of safe integer range [0, %d]", c.name, *c.val, int64(telemetrycontract.MaxSafeInteger))
		}
	}
	return nil
}

func copyUsageStringPtr(s *string) *string {
	if s == nil {
		return nil
	}
	cp := *s
	return &cp
}

func copyUsageInt64Ptr(v *int64) *int64 {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

// eventCostClassification is the single pure output of classifyEventCost for
// one Track 1 usage event at ingest.
type eventCostClassification struct {
	CostSource     string
	CostUSDNanos   *int64
	UnpricedReason string
	Malformed      bool
}

// budgetChargeNanos is the single choke point returning the nano-USD amount
// charged to USD budgets for one usage event (Tokenomics P9.2b, contract v7).
//
// Policy (higher of two):
//
//	max(valid reported USD cost nanos, resolver-priced nanos from override or catalog)
//
// over whichever of the two exist; if neither exists, returns 0. Anomalous
// events always charge 0. An event that is unpriced by C3 display rules (e.g.
// unmeasured tokens or unavailable resolver) but carries a valid reported USD
// cost is still charged that reported cost while still counting as unpriced for
// coverage and deny. Displayed estimates keep C3 precedence unchanged.
func budgetChargeNanos(ev *store.UsageEvent, c eventCostClassification, res *pricing.Resolver, resolveErr error) int64 {
	if ev == nil || ev.Anomalous {
		return 0
	}

	var reportedNanos int64
	if ev.ReportedCostMicros != nil && *ev.ReportedCostMicros > 0 {
		currency := ""
		if ev.ReportedCostCurrency != nil {
			currency = strings.TrimSpace(*ev.ReportedCostCurrency)
		}
		if currency == "" || strings.EqualFold(currency, "USD") {
			if *ev.ReportedCostMicros <= math.MaxInt64/1000 {
				reportedNanos = *ev.ReportedCostMicros * 1000
			} else {
				reportedNanos = math.MaxInt64
			}
		}
	}

	var resolverNanos int64
	switch c.CostSource {
	case string(pricing.CostSourceOverride), string(pricing.CostSourceCatalog):
		if c.CostUSDNanos != nil && *c.CostUSDNanos > 0 {
			resolverNanos = *c.CostUSDNanos
		}
	case string(pricing.CostSourceReported):
		// C3 chose Tier 2 (reported) over Tier 3 (catalog). Price without the
		// reported cost so budgets charge max(reported, catalog).
		if res != nil && resolveErr == nil && (ev.Calls <= 0 || !isUnmeasuredTokenStatus(ev.TokenStatus)) {
			in := pricing.UsageInput{
				Model:             ev.Model,
				ServiceTier:       pricing.ServiceTierDefault,
				EventTS:           ev.EventTS,
				Calls:             ev.Calls,
				Input:             ev.Input,
				Output:            ev.Output,
				CacheRead:         ev.CacheRead,
				CacheWrite:        ev.CacheWrite,
				CacheWrite1h:      ev.CacheWrite1h,
				ContextInputTotal: nil,
			}
			priced := res.Price(in)
			if (priced.CostSource == pricing.CostSourceOverride || priced.CostSource == pricing.CostSourceCatalog) && priced.TotalCostUSD != nil {
				if nanos, ok := pricing.RatToNanos(priced.TotalCostUSD); ok && nanos > 0 {
					resolverNanos = nanos
				}
			}
		}
	}

	if reportedNanos > resolverNanos {
		return reportedNanos
	}
	return resolverNanos
}

// budgetCostCountsAsUnpriced is the single choke point determining whether a
// classified usage event increments unpriced budget coverage counters. Its
// result is persisted on usage_events.cost_counts_unpriced so ingest counters,
// group seeder backfill, and member breakdowns sum the persisted column only.
func budgetCostCountsAsUnpriced(ev *store.UsageEvent, c eventCostClassification) bool {
	if c.CostSource != string(pricing.CostSourceUnpriced) {
		return false
	}
	return store.UsageEventCountsAsUnpriced(ev)
}

// priceUsageBatch resolves the Hub's pricing provider once for the entire
// ingest batch and classifies each validated event through classifyEventCost.
// When provider is nil, events are left unmetered (nil CostSource,
// BudgetChargeNanos, and CostCountsUnpriced).
// When the provider has never loaded a resolver (ErrPricingUnavailable),
// PricingRevision is left nil so it is not mistaken for revision 0.
func priceUsageBatch(ctx context.Context, provider hubpricing.ResolverProvider, events []*store.UsageEvent) {
	if provider == nil || len(events) == 0 {
		return
	}
	res, rev, err := provider.Current(ctx)
	var revPtr *int64
	if err == nil || errors.Is(err, hubpricing.ErrConfigInvalid) {
		r := rev
		revPtr = &r
	}
	for _, ev := range events {
		if ev == nil {
			continue
		}
		c := classifyEventCost(ev, res, err)
		src := c.CostSource
		ev.CostSource = &src
		ev.CostUSDNanos = c.CostUSDNanos
		if c.UnpricedReason != "" {
			r := c.UnpricedReason
			ev.CostUnpricedReason = &r
		} else {
			ev.CostUnpricedReason = nil
		}
		ev.PricingRevision = copyUsageInt64Ptr(revPtr)
		ev.CostPricingMalformed = c.Malformed
		charge := budgetChargeNanos(ev, c, res, err)
		ev.BudgetChargeNanos = &charge
		unpriced := budgetCostCountsAsUnpriced(ev, c)
		ev.CostCountsUnpriced = &unpriced
	}
}

func isUnmeasuredTokenStatus(tokenStatus string) bool {
	switch tokenStatus {
	case telemetrycontract.TokenStatusPartial,
		telemetrycontract.TokenStatusNotReported,
		telemetrycontract.TokenStatusUnverified,
		telemetrycontract.TokenStatusMalformed:
		return true
	default:
		return false
	}
}

// classifyEventCost is the single pure classification choke point for Track 1
// ingest pricing. It applies the unmeasured-token rule before any resolver
// branch, maps resolver/provider errors explicitly, and forwards
// PricedUsage.Malformed so downstream rollup aggregation never matches reason
// strings.
func classifyEventCost(ev *store.UsageEvent, res *pricing.Resolver, resolveErr error) eventCostClassification {
	if ev == nil {
		return eventCostClassification{}
	}

	// Calls with partial, unmeasured, or malformed token counts must never price
	// as a confident estimate, regardless of whether a resolver is available.
	if ev.Calls > 0 && isUnmeasuredTokenStatus(ev.TokenStatus) {
		return eventCostClassification{
			CostSource:     string(pricing.CostSourceUnpriced),
			UnpricedReason: "unmeasured_tokens",
			Malformed:      true,
		}
	}

	if resolveErr != nil || res == nil {
		reason := hubpricing.UnpricedReasonUnavailable
		if errors.Is(resolveErr, hubpricing.ErrConfigInvalid) {
			reason = hubpricing.UnpricedReasonConfigInvalid
		}
		_, overflow := telemetrycontract.SumNonNegativeTokens(ev.Input, ev.Output, ev.CacheRead, ev.CacheWrite)
		return eventCostClassification{
			CostSource:     string(pricing.CostSourceUnpriced),
			UnpricedReason: reason,
			Malformed:      overflow || ev.Calls != 0,
		}
	}

	var reportedCurrency string
	if ev.ReportedCostCurrency != nil {
		reportedCurrency = *ev.ReportedCostCurrency
	}
	in := pricing.UsageInput{
		Model:                ev.Model,
		ServiceTier:          pricing.ServiceTierDefault,
		EventTS:              ev.EventTS,
		Calls:                ev.Calls,
		Input:                ev.Input,
		Output:               ev.Output,
		CacheRead:            ev.CacheRead,
		CacheWrite:           ev.CacheWrite,
		CacheWrite1h:         ev.CacheWrite1h,
		ContextInputTotal:    nil,
		ReportedCostMicros:   ev.ReportedCostMicros,
		ReportedCostCurrency: reportedCurrency,
	}
	priced := res.Price(in)

	if priced.CostSource != pricing.CostSourceUnpriced && priced.TotalCostUSD != nil {
		nanos, ok := pricing.RatToNanos(priced.TotalCostUSD)
		if ok {
			return eventCostClassification{
				CostSource:   string(priced.CostSource),
				CostUSDNanos: &nanos,
			}
		}
		// Per-event conversion exceeding int64 is treated as malformed
		// (unpriced, reason cost_overflow).
		return eventCostClassification{
			CostSource:     string(pricing.CostSourceUnpriced),
			UnpricedReason: "cost_overflow",
			Malformed:      true,
		}
	}

	return eventCostClassification{
		CostSource:     string(pricing.CostSourceUnpriced),
		UnpricedReason: priced.UnpricedReason,
		Malformed:      priced.Malformed,
	}
}
