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

package c19driver

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
)

// v2.17 / v2.22 §6.2 pass-bar thresholds.
const (
	BarControlP99AddedMaxMS = 100.0   // < 100 ms (v2.17)
	BarDeliverPasteP99MaxMS = 8000.0  // <= 8 s (v2.22 §6.2)
	BarSendToReceiptMaxMS   = 10000.0 // <= 10 s (v2.22 §6.2)
	BarCombinedDeliverMaxMS = 18000.0 // < 18 s (v2.22 §6.2)
	Bar429MaxCount          = int64(0)
)

// Canonical bar names referenced by --allow-unevaluated and reports.
const (
	BarControlP99Added          = "control_p99_added"
	BarDeliverCallP99Added      = "deliver_call_p99_added"
	BarSessionStall             = "session_stall"
	BarHTTP429Count             = "http_429_count"
	BarDeliverPasteP99          = "deliver_paste_p99"
	BarSendToReceiptMax         = "send_to_receipt_max"
	BarCombinedDeliver          = "combined_deliver_max"
	BarDeliverErrors            = "deliver_errors"
	BarPGRowsDelivered          = "pg_rows_delivered"
	BarOfferedLoad              = "offered_load"
	BarBrokerRPCErrors          = "broker_rpc_errors"
	BarBrokerSessionConcurrency = "broker_session_concurrency"
	BarHubRSSPeak               = "hub_rss_peak"
	BarStalledTunnel            = "stalled_tunnel_backpressure"
	BarFlowingBulkTCP           = "flowing_bulk_tcp"
	BarPlannedDrain4503         = "planned_drain_4503"
	BarPlannedDrainRefusesNew   = "planned_drain_refuses_new_streams"
	BarRotateTokenMix           = "rotate_token_mix"
)

// Report verdicts.
const (
	VerdictPass            = "PASS"
	VerdictPassWithWaivers = "PASS_WITH_WAIVERS"
	VerdictFail            = "FAIL"
	VerdictIncomplete      = "INCOMPLETE"
)

// WaivedClause records one bar waived via --allow-unevaluated along with the
// external evidence or design justification backing the waiver.
type WaivedClause struct {
	Bar      string `json:"bar"`
	Reason   string `json:"reason"`
	Evidence string `json:"evidence,omitempty"`
}

// LatencySummaryMS is the JSON-friendly millisecond summary of a latency distribution.
type LatencySummaryMS struct {
	Count int     `json:"count"`
	P50MS float64 `json:"p50_ms"`
	P95MS float64 `json:"p95_ms"`
	P99MS float64 `json:"p99_ms"`
	MaxMS float64 `json:"max_ms"`
}

func summarizeMS(samples []time.Duration) LatencySummaryMS {
	s := SummarizeLatencies(samples)
	return LatencySummaryMS{
		Count: s.Count,
		P50MS: durMS(s.P50),
		P95MS: durMS(s.P95),
		P99MS: durMS(s.P99),
		MaxMS: durMS(s.Max),
	}
}

func durMS(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}

// BarResult records the evaluation of one v2.17 / v2.22 §6.2 pass bar.
// Unevaluated bars always carry Pass == false so they are never mistaken for
// passing measurements.
type BarResult struct {
	Name      string  `json:"name"`
	Threshold string  `json:"threshold"`
	Observed  string  `json:"observed"`
	Value     float64 `json:"value"`
	Unit      string  `json:"unit"`
	Required  bool    `json:"required"`
	Evaluated bool    `json:"evaluated"`
	Pass      bool    `json:"pass"`
	Waivable  bool    `json:"waivable,omitempty"`
	Waived    bool    `json:"waived,omitempty"`
	Note      string  `json:"note,omitempty"`
}

// EvalOptions configures pass-bar thresholds and metadata for BuildReport.
type EvalOptions struct {
	// MemoryBudgetBytes, when > 0, enforces PeakMemoryBytes <= MemoryBudgetBytes.
	MemoryBudgetBytes int64
	// MemoryBudgetSource documents where the RSS budget came from (e.g. "operator_specified").
	MemoryBudgetSource string
	// ExpectDrain, when true, evaluates planned_drain_4503 (relay_restart,
	// deadline, and post-drain replacement clauses).
	ExpectDrain bool
	// DrainAfter and DrainCmd echo the configured drain schedule and command.
	DrainAfter time.Duration
	DrainCmd   string
	// HubShutdownGrace records the hub's configured shutdown_grace (default 15s)
	// used to validate DrainDeadline == HubShutdownGrace - 2s.
	HubShutdownGrace time.Duration
	// DrainDeadline is the configured hub drain deadline (e.g. 13s) used to
	// evaluate whether 4503 closes occurred within DrainDeadline + Tolerance.
	DrainDeadline time.Duration
	// DrainDeadlineTolerance is added to DrainDeadline when evaluating 4503
	// close timing (default 5s when DrainDeadline > 0).
	DrainDeadlineTolerance time.Duration
	// DrainedUpstream and BrokerUpstream echo the configured LB upstream labels.
	DrainedUpstream string
	BrokerUpstream  string
	// AllowUnevaluated lists bar names explicitly permitted to remain
	// unevaluated without turning the overall verdict into INCOMPLETE.
	AllowUnevaluated []string
	// ClockSkew is recorded in the report metadata for auditability.
	ClockSkew time.Duration
	// HubURL is recorded in the report metadata.
	HubURL string
	// MessageHubURL and BrokerHubURL record optional per-role hub pins.
	MessageHubURL string
	BrokerHubURL  string
	// BrokerHubPinned explicitly asserts that BrokerHubURL points to a single
	// hub instance (rather than a round-robin LB). When false and HubURL != "",
	// BrokerHubURL must differ from HubURL for relay-hop classification to be valid.
	BrokerHubPinned bool
	// DrainedRelayInstanceID records the relay expected to own the bounded
	// pre-trigger accepted stream during planned drain.
	DrainedRelayInstanceID string
	// RunTag overrides res.RunTag if set.
	RunTag string
	// MessageRowsCreated is the count of Hub message rows whose POST returned 2xx.
	MessageRowsCreated int64
	// MessagePOSTAttempts is the total number of intended POST /message rows
	// (including timeouts/504s that may still have persisted a row in PG).
	// Drain-window pre-row 503 retries for the same intended message are counted
	// separately in MessagePOSTDrainRetries rather than inflating this count.
	MessagePOSTAttempts int64
	// MessagePOSTDrainRetries is the count of bounded drain-window retries
	// issued for pre-row HTTP 503 refusals from the verified drained upstream.
	MessagePOSTDrainRetries int64
	// DrainPOSTRetryBudget records the configured time budget for drain-window
	// pre-row HTTP 503 POST /message retries (echoed in workload params).
	DrainPOSTRetryBudget time.Duration
	// CandidateSHA is the CLI-supplied candidate Git commit SHA (--candidate-sha).
	CandidateSHA string
	// BuildProvenance optionally overrides ReadBinaryProvenance() for deterministic tests.
	BuildProvenance *Provenance
	// LargeBodyRowsPerDelivery records how many Hub message rows are bound per
	// 512 KiB delivery (e.g. 33 for ceil(512KiB/15886) with \n\n join).
	LargeBodyRowsPerDelivery int
	// ExpectedLargeBodyCount overrides res.ExpectedLargeBodyCount when > 0.
	ExpectedLargeBodyCount int
	// BrokerFlushMode documents the broker flush implementation and any
	// deviation from production defaults (e.g. mirrored_v2_22_short_debounce).
	BrokerFlushMode string
	// BrokerDebounceMS records the fake broker's debounce delay in milliseconds.
	BrokerDebounceMS int64
	// ExtraSubmits and ExtraSubmitDelay optionally override res.ExtraSubmits /
	// res.ExtraSubmitDelay for L6c profile verification.
	ExtraSubmits     *int
	ExtraSubmitDelay *time.Duration
	// PGRowsChecked is true when --pg-dsn was provided and the driver queried
	// Postgres messages.dispatch_state for all recorded message IDs.
	PGRowsChecked bool
	// PGRowsDelivered is the count of recorded message IDs in Postgres with
	// dispatch_state = 'delivered'.
	PGRowsDelivered int64
	// PGRowsTotal is the total count of recorded message IDs found in Postgres.
	PGRowsTotal int64
	// PGRowsQueryErr records any error encountered while querying Postgres.
	PGRowsQueryErr string
	// PGStateBreakdown records the per-state count of run rows in Postgres
	// (e.g. "delivered", "dispatched", "partial(partial)").
	PGStateBreakdown map[string]int64
	// PGNonDeliveredIDs lists up to 20 non-delivered message row IDs and states.
	PGNonDeliveredIDs []string
	// PGWaiverReason records the explicit external-verification reason required
	// to waive pg_rows_delivered when --pg-dsn is omitted (e.g. "verified via psql").
	PGWaiverReason string
	// PGExternalFound and PGExternalDelivered record the numeric row counts from
	// external Postgres verification required alongside PGWaiverReason.
	PGExternalFound     int64
	PGExternalDelivered int64
}

// Report is the machine-readable JSON output emitted by hack/conduit-c19.
type Report struct {
	TimestampUTC               string         `json:"timestamp_utc"`
	Mode                       Mode           `json:"mode"`
	RunTag                     string         `json:"run_tag,omitempty"`
	Provenance                 Provenance     `json:"provenance"`
	HubURL                     string         `json:"hub_url,omitempty"`
	MessageHubURL              string         `json:"message_hub_url,omitempty"`
	BrokerHubURL               string         `json:"broker_hub_url,omitempty"`
	HubPinDisclosure           string         `json:"hub_pin_disclosure,omitempty"`
	BrokerInitialRelay         string         `json:"broker_initial_relay,omitempty"`
	BrokerCurrentRelay         string         `json:"broker_current_relay,omitempty"`
	BrokerRelays               []string       `json:"broker_relays,omitempty"`
	BrokerReconnects           int64          `json:"broker_reconnects,omitempty"`
	ProbeAgentID               string         `json:"probe_agent_id,omitempty"`
	ProbeAgentRelay            string         `json:"probe_agent_relay,omitempty"`
	StalledTunnelAgentID       string         `json:"stalled_tunnel_agent_id,omitempty"`
	StalledTunnelAgentRelay    string         `json:"stalled_tunnel_agent_relay,omitempty"`
	DurationMS                 int64          `json:"duration_ms"`
	AgentCount                 int            `json:"agent_count"`
	RPCConcurrency             int            `json:"rpc_concurrency,omitempty"`
	EffectiveMaxConcurrentRPCs int            `json:"effective_max_concurrent_rpcs,omitempty"`
	ClockSkewMS                float64        `json:"clock_skew_ms"`
	BrokerFlushMode            string         `json:"broker_flush_mode,omitempty"`
	BrokerDebounceMS           int64          `json:"broker_debounce_ms,omitempty"`
	Workload                   WorkloadParams `json:"workload"`
	AllowUnevaluated           []string       `json:"allow_unevaluated,omitempty"`

	Counts struct {
		DeliverAttempts                 int64          `json:"deliver_attempts"`
		DeliverPeriodicAttempts         int64          `json:"deliver_periodic_attempts"`
		DeliverSucceeded                int64          `json:"deliver_succeeded"`
		DeliverNonDelivered             int64          `json:"deliver_non_delivered"`
		DeliveriesRemote                int64          `json:"deliveries_remote"`
		DeliveriesLocal                 int64          `json:"deliveries_local"`
		DeliveriesRemoteShare           float64        `json:"deliveries_remote_share"`
		LargeDeliveriesRemote           int64          `json:"large_remote"`
		LargeDeliveriesLocal            int64          `json:"large_local"`
		DeliveriesRemotePreDrain        int64          `json:"deliveries_remote_pre_drain,omitempty"`
		DeliveriesLocalPreDrain         int64          `json:"deliveries_local_pre_drain,omitempty"`
		DeliveriesRemoteSharePreDrain   float64        `json:"deliveries_remote_share_pre_drain,omitempty"`
		LargeDeliveriesRemotePreDrain   int64          `json:"large_remote_pre_drain,omitempty"`
		LargeDeliveriesLocalPreDrain    int64          `json:"large_local_pre_drain,omitempty"`
		DeliverErrors                   int64          `json:"deliver_errors"`
		DrainExcusedDeliverErrors       int64          `json:"drain_excused_deliver_errors,omitempty"`
		LargeBodySucceeded              int64          `json:"large_body_succeeded"`
		LargeBodyErrors                 int64          `json:"large_body_errors"`
		LargeBodyRowsPerDelivery        int            `json:"large_body_rows_per_delivery,omitempty"`
		MessageRowsCreated              int64          `json:"message_rows_created,omitempty"`
		MessagePOSTAttempts             int64          `json:"message_post_attempts,omitempty"`
		MessagePOSTDrainRetries         int64          `json:"message_post_drain_retries,omitempty"`
		RotateTokenSucceeded            int64          `json:"rotate_token_succeeded"`
		RotateTokenErrors               int64          `json:"rotate_token_errors"`
		BrokerRPCSucceeded              int64          `json:"broker_rpc_succeeded"`
		BrokerRPCErrors                 int64          `json:"broker_rpc_errors"`
		BrokerRPCsRemote                int64          `json:"broker_rpcs_remote,omitempty"`
		BrokerRPCsLocal                 int64          `json:"broker_rpcs_local,omitempty"`
		BrokerRPCsRemoteShare           float64        `json:"broker_rpcs_remote_share,omitempty"`
		BrokerRPCsRemotePreDrain        int64          `json:"broker_rpcs_remote_pre_drain,omitempty"`
		BrokerRPCsLocalPreDrain         int64          `json:"broker_rpcs_local_pre_drain,omitempty"`
		BrokerRPCsRemoteSharePreDrain   float64        `json:"broker_rpcs_remote_share_pre_drain,omitempty"`
		BrokerRPCsUnmapped              int64          `json:"broker_rpcs_unmapped,omitempty"`
		DrainExcusedBrokerRPCErrors     int64          `json:"drain_excused_broker_rpc_errors,omitempty"`
		BrokerRelocationErrors          int64          `json:"broker_relocation_errors,omitempty"`
		BrokerRelocationWindowMS        float64        `json:"broker_relocation_window_ms,omitempty"`
		BrokerRelocationBudgetMS        float64        `json:"broker_relocation_budget_ms,omitempty"`
		BrokerRPCRPS                    float64        `json:"broker_rpc_rps,omitempty"`
		BaselineControlErrors           int64          `json:"baseline_control_errors"`
		BaselineDeliverCallErrors       int64          `json:"baseline_deliver_call_errors,omitempty"`
		ControlProbeExpected            int64          `json:"control_probe_expected,omitempty"`
		ControlProbeSucceeded           int64          `json:"control_probe_succeeded"`
		ControlProbeOmittedTicks        int64          `json:"control_probe_omitted_ticks,omitempty"`
		ControlProbeErrors              int64          `json:"control_probe_errors"`
		DrainExcusedControlErrors       int64          `json:"drain_excused_control_errors,omitempty"`
		PTYEchoSucceeded                int64          `json:"pty_echo_succeeded"`
		PTYEchoErrors                   int64          `json:"pty_echo_errors"`
		DrainExcusedPTYErrors           int64          `json:"drain_excused_pty_errors,omitempty"`
		Deliver429s                     int64          `json:"deliver_429s"`
		FlusherDeliver429s              int64          `json:"flusher_deliver_429s"`
		FlusherDeliver503s              int64          `json:"flusher_deliver_503s,omitempty"`
		FlusherNotReachedExhausted      int64          `json:"flusher_not_reached_exhausted,omitempty"`
		FlusherNotReachedDetails        []string       `json:"flusher_not_reached_details,omitempty"`
		BrokerRPC429s                   int64          `json:"broker_rpc_429s"`
		Control429s                     int64          `json:"control_429s"`
		Total429s                       int64          `json:"total_429s"`
		MaxConcurrentBrokerRPCs         int64          `json:"max_concurrent_broker_rpcs"`
		MaxConcurrentBrokerSessionRPCs  int64          `json:"max_concurrent_broker_session_rpcs"`
		BrokerSessionConcSamples        int            `json:"broker_session_conc_samples,omitempty"`
		BrokerSessionConcAtTarget       int            `json:"broker_session_conc_at_target,omitempty"`
		BrokerSessionConcRelocSkipped   int            `json:"broker_session_conc_reloc_skipped,omitempty"`
		BrokerSessionConcSustainedShare float64        `json:"broker_session_conc_sustained_share,omitempty"`
		BrokerSessionConcP10            int64          `json:"broker_session_conc_p10,omitempty"`
		BrokerSessionConcP50            int64          `json:"broker_session_conc_p50,omitempty"`
		MaxConcurrentControls           int64          `json:"max_concurrent_controls"`
		StalledBulkBytesAtStart         int64          `json:"stalled_bulk_bytes_at_start"`
		StalledBulkBytesWritten         int64          `json:"stalled_bulk_bytes_written"`
		StalledTunnelSetupErr           string         `json:"stalled_tunnel_setup_err,omitempty"`
		ProbeAgentSelectionErr          string         `json:"probe_agent_selection_err,omitempty"`
		StalledTunnelLostAt             string         `json:"stalled_tunnel_lost_at,omitempty"`
		StalledTunnelLostInDrain        bool           `json:"stalled_tunnel_lost_in_drain,omitempty"`
		StalledTunnelLivenessChecked    bool           `json:"stalled_tunnel_liveness_checked,omitempty"`
		StalledTunnelLiveAtEnd          bool           `json:"stalled_tunnel_live_at_end,omitempty"`
		StalledTunnelResumedBytes       int64          `json:"stalled_tunnel_resumed_bytes,omitempty"`
		StalledTunnelLivenessErr        string         `json:"stalled_tunnel_liveness_err,omitempty"`
		FlowingBulkAgentID              string         `json:"flowing_bulk_agent_id,omitempty"`
		FlowingBulkBytesRead            int64          `json:"flowing_bulk_bytes_read,omitempty"`
		FlowingBulkMBPS                 float64        `json:"flowing_bulk_mbps,omitempty"`
		FlowingBulkErr                  string         `json:"flowing_bulk_err,omitempty"`
		Phase2AgentsByRelay             map[string]int `json:"phase2_agents_by_relay,omitempty"`
		Phase2CrossNodeShare            float64        `json:"phase2_cross_node_share,omitempty"`
		SendToReceiptClamped            int64          `json:"send_to_receipt_clamped"`
		SessionReconnections            int64          `json:"session_reconnections"`
	} `json:"counts"`

	Latencies struct {
		ControlBaseline              LatencySummaryMS `json:"control_baseline"`
		ControlBaselineRobustP99     float64          `json:"control_baseline_robust_p99_ms,omitempty"`
		ControlLoad                  LatencySummaryMS `json:"control_load"`
		ControlP99AddedMS            float64          `json:"control_p99_added_ms"`
		DeliverCallBaseline          LatencySummaryMS `json:"deliver_call_baseline"`
		DeliverCallBaselineRobustP99 float64          `json:"deliver_call_baseline_robust_p99_ms,omitempty"`
		DeliverCallLoad              LatencySummaryMS `json:"deliver_call_load"`
		DeliverCallRegular           LatencySummaryMS `json:"deliver_call_regular"`
		DeliverCall512K              LatencySummaryMS `json:"deliver_call_512k"`
		DeliverCallP99AddedMS        float64          `json:"deliver_call_p99_added_ms"`
		DeliverEndToEnd              LatencySummaryMS `json:"deliver_end_to_end"`
		DeliverPasteAll              LatencySummaryMS `json:"deliver_paste_all"`
		DeliverPaste512K             LatencySummaryMS `json:"deliver_paste_512k"`
		DeliverPaste512KMinBytes     int              `json:"deliver_paste_512k_min_bytes,omitempty"`
		DeliverPaste512KMaxBytes     int              `json:"deliver_paste_512k_max_bytes,omitempty"`
		SendToReceipt                LatencySummaryMS `json:"send_to_receipt_skew_corrected"`
		SendToReceiptRaw             LatencySummaryMS `json:"send_to_receipt_raw"`
		CombinedDeliver              LatencySummaryMS `json:"combined_deliver"`
		RotateToken                  LatencySummaryMS `json:"rotate_token"`
		BrokerRPC                    LatencySummaryMS `json:"broker_rpc"`
		PTYEcho                      LatencySummaryMS `json:"pty_echo"`
	} `json:"latencies"`

	Memory struct {
		PeakBytes            int64          `json:"peak_bytes"`
		BudgetBytes          int64          `json:"budget_bytes,omitempty"`
		BudgetSource         string         `json:"budget_source,omitempty"`
		Source               string         `json:"source,omitempty"`
		PIDCount             int            `json:"pid_count,omitempty"`
		PIDDetails           []string       `json:"pid_details,omitempty"`
		Cmd                  string         `json:"cmd,omitempty"`
		ExitedAfterDrainPIDs int            `json:"exited_after_drain_pids,omitempty"`
		ExitedAfterDrainPID  int            `json:"exited_after_drain_pid,omitempty"`
		CommMismatches       []string       `json:"comm_mismatches,omitempty"`
		SampleErrors         int64          `json:"sample_errors,omitempty"`
		Samples              []MemorySample `json:"samples,omitempty"`
	} `json:"memory"`

	Drain struct {
		Expected                   bool     `json:"expected"`
		Count4503                  int64    `json:"count_4503"`
		RelayRestartCount          int64    `json:"relay_restart_4503"`
		OtherCount                 int64    `json:"other_4503"`
		Reasons                    []string `json:"reasons,omitempty"`
		OtherReasons               []string `json:"other_reasons,omitempty"`
		TriggerTo4503MinMS         float64  `json:"trigger_to_4503_min_ms,omitempty"`
		TriggerTo4503MaxMS         float64  `json:"trigger_to_4503_max_ms,omitempty"`
		DeadlineMS                 int64    `json:"deadline_ms,omitempty"`
		DeadlineEvaluated          bool     `json:"deadline_evaluated"`
		AcceptedStreamAttempted    bool     `json:"accepted_stream_attempted"`
		AcceptedStreamEstablished  bool     `json:"accepted_stream_established"`
		AcceptedStreamFinished     bool     `json:"accepted_stream_finished"`
		AcceptedStreamRelay        string   `json:"accepted_stream_relay,omitempty"`
		AcceptedStreamErr          string   `json:"accepted_stream_err,omitempty"`
		RefuseAttempted            bool     `json:"refuse_new_streams_attempted"`
		RefuseObserved             bool     `json:"refuse_new_streams_observed"`
		RefuseAgentID              string   `json:"refuse_new_streams_agent_id,omitempty"`
		RefuseDetail               string   `json:"refuse_new_streams_detail,omitempty"`
		RefuseDrainedUpstreamDials int      `json:"refuse_new_streams_drained_upstream_dials,omitempty"`
		RefuseOtherErrorAttempts   int      `json:"refuse_new_streams_other_error_attempts,omitempty"`
		DrainedUpstreamMismatch    string   `json:"drained_upstream_mismatch,omitempty"`
		PostDrainWork              int64    `json:"post_drain_work_succeeded"`
		ReplacementWork            int64    `json:"post_drain_replacement_work"`
		ReplacementEvaluated       bool     `json:"replacement_evaluated"`
		Reconnects                 int64    `json:"session_reconnections"`
	} `json:"drain"`

	PGCheck struct {
		Checked           bool             `json:"checked"`
		Expected          int64            `json:"expected_rows,omitempty"`
		Total             int64            `json:"found_rows,omitempty"`
		Delivered         int64            `json:"delivered_rows,omitempty"`
		StateBreakdown    map[string]int64 `json:"state_breakdown,omitempty"`
		NonDeliveredIDs   []string         `json:"non_delivered_ids,omitempty"`
		Error             string           `json:"error,omitempty"`
		WaiverReason      string           `json:"waiver_reason,omitempty"`
		ExternalFound     int64            `json:"external_found_rows,omitempty"`
		ExternalDelivered int64            `json:"external_delivered_rows,omitempty"`
	} `json:"pg_check"`

	PTYCloseEvents []PTYCloseEvent `json:"pty_close_events,omitempty"`

	FirstError    string         `json:"first_error,omitempty"`
	Bars          []BarResult    `json:"bars"`
	WaivedClauses []WaivedClause `json:"waived_clauses,omitempty"`
	Verdict       string         `json:"verdict"`
	Pass          bool           `json:"pass"`
}

// BuildReport converts a raw c19driver.Result into a structured Report and
// evaluates all applicable v2.17 / v2.22 §6.2 pass bars.
func BuildReport(res *Result, opts EvalOptions) Report {
	var r Report
	r.TimestampUTC = time.Now().UTC().Format(time.RFC3339)
	r.Mode = res.Mode
	r.RunTag = res.RunTag
	if opts.RunTag != "" {
		r.RunTag = opts.RunTag
	}
	r.HubURL = opts.HubURL
	r.MessageHubURL = opts.MessageHubURL
	r.BrokerHubURL = opts.BrokerHubURL
	if (opts.MessageHubURL != "" && opts.MessageHubURL != opts.HubURL) || (opts.BrokerHubURL != "" && opts.BrokerHubURL != opts.HubURL) {
		r.HubPinDisclosure = "message POSTs and/or broker dial pinned off --hub-url (PTY/probe/logs remain on --hub-url)"
	}
	r.BrokerInitialRelay = res.BrokerInitialRelay
	r.BrokerCurrentRelay = res.BrokerCurrentRelay
	if len(res.BrokerRelays) > 0 {
		r.BrokerRelays = append([]string(nil), res.BrokerRelays...)
	}
	r.BrokerReconnects = res.BrokerReconnects
	r.ProbeAgentID = res.ProbeAgentID
	r.ProbeAgentRelay = res.ProbeAgentRelay
	r.StalledTunnelAgentID = res.StalledTunnelAgentID
	r.StalledTunnelAgentRelay = res.StalledTunnelAgentRelay
	r.DurationMS = res.Duration.Milliseconds()
	r.AgentCount = res.AgentCount
	r.RPCConcurrency = res.ExpectedBrokerRPCConcurrency
	if r.RPCConcurrency <= 0 {
		r.RPCConcurrency = int(res.MaxConcurrentBrokerRPCs)
	}
	r.EffectiveMaxConcurrentRPCs = res.EffectiveMaxConcurrentRPCs
	if r.EffectiveMaxConcurrentRPCs <= 0 {
		r.EffectiveMaxConcurrentRPCs = conduit.DefaultMaxConcurrentRPCs
	}
	r.ClockSkewMS = durMS(opts.ClockSkew)
	r.BrokerFlushMode = opts.BrokerFlushMode
	r.BrokerDebounceMS = opts.BrokerDebounceMS
	if len(opts.AllowUnevaluated) > 0 {
		r.AllowUnevaluated = append([]string(nil), opts.AllowUnevaluated...)
	}

	extraSubmits := res.ExtraSubmits
	if opts.ExtraSubmits != nil {
		extraSubmits = *opts.ExtraSubmits
	}
	extraSubmitDelay := res.ExtraSubmitDelay
	if opts.ExtraSubmitDelay != nil {
		extraSubmitDelay = *opts.ExtraSubmitDelay
	}
	wantLargeCfg := res.ExpectedLargeBodyCount
	if opts.ExpectedLargeBodyCount > 0 {
		wantLargeCfg = opts.ExpectedLargeBodyCount
	}
	delivInt := res.DeliverInterval
	if delivInt <= 0 && r.Mode == ModeDeliver {
		delivInt = L6MaxDeliverInterval
	}
	drainTol := opts.DrainDeadlineTolerance
	if drainTol <= 0 && opts.DrainDeadline > 0 {
		drainTol = 5 * time.Second
	}
	hubGrace := opts.HubShutdownGrace
	if hubGrace <= 0 && opts.DrainDeadline > 0 {
		hubGrace = L6HubShutdownGrace
	}
	var baseProv Provenance
	if opts.BuildProvenance != nil {
		baseProv = *opts.BuildProvenance
	} else {
		baseProv = ReadBinaryProvenance()
	}
	r.Provenance = evaluateProvenance(opts.CandidateSHA, baseProv)

	prof := L6ProfileForMode(r.Mode)
	r.Workload = WorkloadParams{
		Profile:                    prof.Name,
		Agents:                     r.AgentCount,
		DurationMS:                 r.DurationMS,
		DeliverIntervalMS:          delivInt.Milliseconds(),
		ExtraSubmits:               extraSubmits,
		ExtraSubmitDelayMS:         extraSubmitDelay.Milliseconds(),
		LargeBodyCount:             wantLargeCfg,
		LargeBodyPacingMS:          res.LargeBodyPacing.Milliseconds(),
		PTYCount:                   res.PTYCount,
		BaselineSamples:            res.BaselineControlSamples,
		DeliverBaselineConcurrency: res.DeliverBaselineConcurrency,
		ControlProbeRate:           res.ControlProbeRate,
		RPCConcurrency:             r.RPCConcurrency,
		RPCPacingMS:                res.BrokerRPCPacing.Milliseconds(),
		BrokerRPCLatencyMS:         res.BrokerRPCLatency.Milliseconds(),
		BrokerRPCCount:             res.BrokerRPCCount,
		EffectiveMaxConcurrentRPCs: r.EffectiveMaxConcurrentRPCs,
		BrokerDebounceMS:           r.BrokerDebounceMS,
		ClockSkewMS:                r.ClockSkewMS,
		HubShutdownGraceMS:         hubGrace.Milliseconds(),
		DrainAfterMS:               opts.DrainAfter.Milliseconds(),
		DrainCmd:                   opts.DrainCmd,
		DrainDeadlineMS:            opts.DrainDeadline.Milliseconds(),
		DrainDeadlineToleranceMS:   drainTol.Milliseconds(),
		DrainPOSTRetryBudgetMS:     opts.DrainPOSTRetryBudget.Milliseconds(),
		DrainedUpstream:            opts.DrainedUpstream,
		DrainedRelayID:             opts.DrainedRelayInstanceID,
		BrokerUpstream:             opts.BrokerUpstream,
		BrokerHubPinnedVerified:    opts.BrokerHubPinned,
		UpstreamRelayMap:           res.UpstreamRelayMap,
		StalledTunnel:              res.StalledTunnelEnabled,
		FlowingBulkTCP:             res.FlowingBulkEnabled,
		CandidateSHA:               r.Provenance.CandidateSHA,
		BuildRevision:              r.Provenance.BuildRevision,
		BuildRevisionSource:        r.Provenance.BuildRevisionSource,
		CandidateSHAMismatch:       r.Provenance.MismatchDetail,
	}
	allDevs, devsByBar := EvaluateProfileDeviations(r.Mode, r.Workload)
	r.Workload.ProfileDeviations = allDevs

	r.Counts.DeliverAttempts = res.DeliverAttempts
	r.Counts.DeliverPeriodicAttempts = res.DeliverPeriodicAttempts
	r.Counts.DeliverSucceeded = res.DeliverSucceeded
	r.Counts.DeliverNonDelivered = res.DeliverNonDelivered
	r.Counts.DeliveriesRemote = res.DeliveriesRemote
	r.Counts.DeliveriesLocal = res.DeliveriesLocal
	if totalClassified := res.DeliveriesRemote + res.DeliveriesLocal; totalClassified > 0 {
		r.Counts.DeliveriesRemoteShare = float64(res.DeliveriesRemote) / float64(totalClassified)
	}
	r.Counts.LargeDeliveriesRemote = res.LargeDeliveriesRemote
	r.Counts.LargeDeliveriesLocal = res.LargeDeliveriesLocal
	r.Counts.DeliveriesRemotePreDrain = res.DeliveriesRemotePreDrain
	r.Counts.DeliveriesLocalPreDrain = res.DeliveriesLocalPreDrain
	if preTotal := res.DeliveriesRemotePreDrain + res.DeliveriesLocalPreDrain; preTotal > 0 {
		r.Counts.DeliveriesRemoteSharePreDrain = float64(res.DeliveriesRemotePreDrain) / float64(preTotal)
	}
	r.Counts.LargeDeliveriesRemotePreDrain = res.LargeDeliveriesRemotePreDrain
	r.Counts.LargeDeliveriesLocalPreDrain = res.LargeDeliveriesLocalPreDrain
	r.Counts.DeliverErrors = res.DeliverErrors
	r.Counts.DrainExcusedDeliverErrors = res.DrainExcusedDeliverErrors
	r.Counts.LargeBodySucceeded = res.LargeBodySucceeded
	r.Counts.LargeBodyErrors = res.LargeBodyErrors
	r.Counts.LargeBodyRowsPerDelivery = opts.LargeBodyRowsPerDelivery
	r.Counts.MessageRowsCreated = opts.MessageRowsCreated
	r.Counts.MessagePOSTAttempts = opts.MessagePOSTAttempts
	r.Counts.MessagePOSTDrainRetries = opts.MessagePOSTDrainRetries
	r.Counts.RotateTokenSucceeded = res.RotateTokenSucceeded
	r.Counts.RotateTokenErrors = res.RotateTokenErrors
	r.Counts.BrokerRPCSucceeded = res.BrokerRPCSucceeded
	r.Counts.BrokerRPCErrors = res.BrokerRPCErrors
	r.Counts.BrokerRPCsRemote = res.BrokerRPCsRemote
	r.Counts.BrokerRPCsLocal = res.BrokerRPCsLocal
	if totBRPC := res.BrokerRPCsRemote + res.BrokerRPCsLocal; totBRPC > 0 {
		r.Counts.BrokerRPCsRemoteShare = float64(res.BrokerRPCsRemote) / float64(totBRPC)
	}
	r.Counts.BrokerRPCsRemotePreDrain = res.BrokerRPCsRemotePreDrain
	r.Counts.BrokerRPCsLocalPreDrain = res.BrokerRPCsLocalPreDrain
	if totPreBRPC := res.BrokerRPCsRemotePreDrain + res.BrokerRPCsLocalPreDrain; totPreBRPC > 0 {
		r.Counts.BrokerRPCsRemoteSharePreDrain = float64(res.BrokerRPCsRemotePreDrain) / float64(totPreBRPC)
	}
	r.Counts.BrokerRPCsUnmapped = res.BrokerRPCsUnmapped
	r.Counts.DrainExcusedBrokerRPCErrors = res.DrainExcusedBrokerRPCErrors
	r.Counts.BrokerRelocationErrors = res.BrokerRelocationErrors
	r.Counts.BrokerRelocationWindowMS = durMS(res.BrokerRelocationWindow)
	r.Counts.BrokerRelocationBudgetMS = durMS(res.BrokerRelocationBudget)
	if res.Duration > 0 {
		totalBrokerRPCs := res.BrokerRPCSucceeded + res.BrokerRPCErrors + res.DrainExcusedBrokerRPCErrors + res.BrokerRelocationErrors
		if totalBrokerRPCs > 0 {
			r.Counts.BrokerRPCRPS = float64(totalBrokerRPCs) / res.Duration.Seconds()
		}
	}
	r.Counts.BaselineControlErrors = res.BaselineControlErrors
	r.Counts.BaselineDeliverCallErrors = res.BaselineDeliverCallErrors
	if res.Duration > 0 && res.ControlProbeRate > 0 {
		r.Counts.ControlProbeExpected = int64(math.Floor(res.Duration.Seconds() * res.ControlProbeRate))
	}
	r.Counts.ControlProbeSucceeded = res.ControlProbeSucceeded
	r.Counts.ControlProbeOmittedTicks = res.ControlProbeOmittedTicks
	r.Counts.ControlProbeErrors = res.ControlProbeErrors
	r.Counts.DrainExcusedControlErrors = res.DrainExcusedControlErrors
	r.Counts.PTYEchoSucceeded = res.PTYEchoSucceeded
	r.Counts.PTYEchoErrors = res.PTYEchoErrors
	r.Counts.DrainExcusedPTYErrors = res.DrainExcusedPTYErrors
	r.Counts.Deliver429s = res.Deliver429s
	r.Counts.FlusherDeliver429s = res.FlusherDeliver429s
	r.Counts.FlusherDeliver503s = res.FlusherDeliver503s
	r.Counts.FlusherNotReachedExhausted = res.FlusherNotReachedExhausted
	if len(res.FlusherNotReachedDetails) > 0 {
		r.Counts.FlusherNotReachedDetails = append([]string(nil), res.FlusherNotReachedDetails...)
	}
	r.Counts.BrokerRPC429s = res.BrokerRPC429s
	r.Counts.Control429s = res.Control429s
	sum429 := res.Deliver429s + res.FlusherDeliver429s + res.BrokerRPC429s + res.Control429s
	r.Counts.Total429s = max(res.Total429s, sum429)
	r.Counts.MaxConcurrentBrokerRPCs = res.MaxConcurrentBrokerRPCs
	r.Counts.MaxConcurrentBrokerSessionRPCs = res.MaxConcurrentBrokerSessionRPCs
	r.Counts.BrokerSessionConcSamples = res.BrokerSessionConcSamples
	r.Counts.BrokerSessionConcAtTarget = res.BrokerSessionConcAtTarget
	r.Counts.BrokerSessionConcRelocSkipped = res.BrokerSessionConcRelocSkipped
	if res.BrokerSessionConcSamples > 0 {
		r.Counts.BrokerSessionConcSustainedShare = float64(res.BrokerSessionConcAtTarget) / float64(res.BrokerSessionConcSamples)
	}
	r.Counts.BrokerSessionConcP10 = res.BrokerSessionConcP10
	r.Counts.BrokerSessionConcP50 = res.BrokerSessionConcP50
	r.Counts.MaxConcurrentControls = res.MaxConcurrentControls
	r.Counts.StalledBulkBytesAtStart = res.StalledBulkBytesAtStart
	r.Counts.StalledBulkBytesWritten = res.StalledBulkBytesWritten
	r.Counts.StalledTunnelSetupErr = res.StalledTunnelSetupErr
	r.Counts.ProbeAgentSelectionErr = res.ProbeAgentSelectionErr
	if !res.StalledTunnelLostAt.IsZero() {
		r.Counts.StalledTunnelLostAt = res.StalledTunnelLostAt.UTC().Format(time.RFC3339Nano)
	}
	r.Counts.StalledTunnelLostInDrain = res.StalledTunnelLostInDrain
	r.Counts.StalledTunnelLivenessChecked = res.StalledTunnelLivenessChecked
	r.Counts.StalledTunnelLiveAtEnd = res.StalledTunnelLiveAtEnd
	r.Counts.StalledTunnelResumedBytes = res.StalledTunnelResumedBytes
	r.Counts.StalledTunnelLivenessErr = res.StalledTunnelLivenessErr
	r.Counts.FlowingBulkAgentID = res.FlowingBulkAgentID
	r.Counts.FlowingBulkBytesRead = res.FlowingBulkBytesRead
	if res.FlowingBulkDuration > 0 && res.FlowingBulkBytesRead > 0 {
		r.Counts.FlowingBulkMBPS = (float64(res.FlowingBulkBytesRead) / (1024 * 1024)) / res.FlowingBulkDuration.Seconds()
	}
	r.Counts.FlowingBulkErr = res.FlowingBulkErr
	if len(res.Phase2AgentsByRelay) > 0 {
		r.Counts.Phase2AgentsByRelay = make(map[string]int, len(res.Phase2AgentsByRelay))
		totalRelayed := 0
		maxRelayCount := 0
		for k, v := range res.Phase2AgentsByRelay {
			r.Counts.Phase2AgentsByRelay[k] = v
			totalRelayed += v
			if v > maxRelayCount {
				maxRelayCount = v
			}
		}
		if totalRelayed > 0 {
			r.Counts.Phase2CrossNodeShare = float64(totalRelayed-maxRelayCount) / float64(totalRelayed)
		}
	}
	r.Counts.SendToReceiptClamped = res.SendToReceiptClamped
	r.Counts.SessionReconnections = res.SessionReconnections

	r.Latencies.ControlBaseline = summarizeMS(res.BaselineControlLatencies)
	r.Latencies.ControlLoad = summarizeMS(res.LoadControlLatencies)
	baseRefMS := r.Latencies.ControlBaseline.P99MS
	if robustP99, ok := RobustBaselineP99(res.BaselineControlLatencies); ok {
		r.Latencies.ControlBaselineRobustP99 = durMS(robustP99)
		baseRefMS = r.Latencies.ControlBaselineRobustP99
	}
	added := r.Latencies.ControlLoad.P99MS - baseRefMS
	if added < 0 {
		added = 0
	}
	r.Latencies.ControlP99AddedMS = added
	r.Latencies.DeliverCallBaseline = summarizeMS(res.BaselineDeliverCallLatencies)
	r.Latencies.DeliverCallLoad = summarizeMS(res.LoadDeliverCallLatencies)
	r.Latencies.DeliverCallRegular = summarizeMS(res.LoadDeliverCallRegular)
	r.Latencies.DeliverCall512K = summarizeMS(res.LoadDeliverCall512K)
	dcBaseRefMS := r.Latencies.DeliverCallBaseline.P99MS
	if dcRobust, ok := RobustBaselineP99(res.BaselineDeliverCallLatencies); ok {
		r.Latencies.DeliverCallBaselineRobustP99 = durMS(dcRobust)
		dcBaseRefMS = r.Latencies.DeliverCallBaselineRobustP99
	}
	dcAdded := r.Latencies.DeliverCallLoad.P99MS - dcBaseRefMS
	if dcAdded < 0 {
		dcAdded = 0
	}
	r.Latencies.DeliverCallP99AddedMS = dcAdded
	r.Latencies.DeliverEndToEnd = summarizeMS(res.DeliverLatencies)
	r.Latencies.DeliverPasteAll = summarizeMS(res.DeliverPasteLatencies)
	r.Latencies.DeliverPaste512K = summarizeMS(res.LargePasteLatencies)
	r.Latencies.DeliverPaste512KMinBytes = res.LargeBodyMinBytesObserved
	r.Latencies.DeliverPaste512KMaxBytes = res.LargeBodyMaxBytesObserved
	r.Latencies.SendToReceipt = summarizeMS(res.SendToReceiptDelays)
	r.Latencies.SendToReceiptRaw = summarizeMS(res.RawSendToReceiptDelays)
	r.Latencies.CombinedDeliver = summarizeMS(res.CombinedDeliverLatencies)
	r.Latencies.RotateToken = summarizeMS(res.RotateLatencies)
	r.Latencies.BrokerRPC = summarizeMS(res.BrokerRPCLatencies)
	r.Latencies.PTYEcho = summarizeMS(res.PTYLatencies)

	r.Memory.PeakBytes = res.PeakMemoryBytes
	r.Memory.BudgetBytes = opts.MemoryBudgetBytes
	r.Memory.BudgetSource = opts.MemoryBudgetSource
	if r.Memory.BudgetSource == "" && opts.MemoryBudgetBytes > 0 {
		r.Memory.BudgetSource = "operator_specified"
	}
	r.Memory.Source = res.MemorySource
	r.Memory.PIDCount = res.MemoryPIDCount
	if len(res.MemoryPIDDetails) > 0 {
		r.Memory.PIDDetails = append([]string(nil), res.MemoryPIDDetails...)
	}
	r.Memory.Cmd = res.MemoryCmd
	r.Memory.ExitedAfterDrainPIDs = res.MemoryExitedAfterDrainPIDs
	r.Memory.ExitedAfterDrainPID = res.MemoryExitedAfterDrainPID
	if len(res.MemoryCommMismatches) > 0 {
		r.Memory.CommMismatches = append([]string(nil), res.MemoryCommMismatches...)
	}
	r.Memory.SampleErrors = res.MemorySampleErrors
	r.Memory.Samples = res.MemorySamples

	r.Drain.Expected = opts.ExpectDrain
	r.Drain.Count4503 = res.Drain4503Count
	r.Drain.RelayRestartCount = res.Drain4503RelayRestartCount
	r.Drain.OtherCount = res.Drain4503OtherCount
	r.Drain.Reasons = res.Drain4503Reasons
	r.Drain.OtherReasons = res.Drain4503OtherReasons
	r.Drain.AcceptedStreamAttempted = res.DrainAcceptedStreamAttempted
	r.Drain.AcceptedStreamEstablished = res.DrainAcceptedStreamEstablished
	r.Drain.AcceptedStreamFinished = res.DrainAcceptedStreamFinished
	r.Drain.AcceptedStreamRelay = res.DrainAcceptedStreamRelay
	r.Drain.AcceptedStreamErr = res.DrainAcceptedStreamErr
	r.Drain.RefuseAttempted = res.DrainRefuseAttempted
	r.Drain.RefuseObserved = res.DrainRefuseObserved
	r.Drain.RefuseAgentID = res.DrainRefuseAgentID
	r.Drain.RefuseDetail = res.DrainRefuseDetail
	r.Drain.RefuseDrainedUpstreamDials = res.DrainRefuseDrainedUpstreamDials
	r.Drain.RefuseOtherErrorAttempts = res.DrainRefuseOtherErrorAttempts
	r.Drain.DrainedUpstreamMismatch = res.DrainedUpstreamMismatch
	r.Drain.PostDrainWork = res.PostDrainWorkSucceeded
	r.Drain.ReplacementWork = res.PostDrainReplacementWork
	r.Drain.Reconnects = res.SessionReconnections
	r.Drain.DeadlineMS = opts.DrainDeadline.Milliseconds()
	if len(res.Drain4503Delays) > 0 {
		cp := append([]time.Duration(nil), res.Drain4503Delays...)
		slices.Sort(cp)
		r.Drain.TriggerTo4503MinMS = durMS(cp[0])
		r.Drain.TriggerTo4503MaxMS = durMS(cp[len(cp)-1])
	}

	r.PGCheck.Checked = opts.PGRowsChecked
	r.PGCheck.Expected = max(opts.MessageRowsCreated, opts.MessagePOSTAttempts)
	r.PGCheck.Total = opts.PGRowsTotal
	r.PGCheck.Delivered = opts.PGRowsDelivered
	if len(opts.PGStateBreakdown) > 0 {
		r.PGCheck.StateBreakdown = make(map[string]int64, len(opts.PGStateBreakdown))
		for k, v := range opts.PGStateBreakdown {
			r.PGCheck.StateBreakdown[k] = v
		}
	}
	if len(opts.PGNonDeliveredIDs) > 0 {
		r.PGCheck.NonDeliveredIDs = append([]string(nil), opts.PGNonDeliveredIDs...)
	}
	r.PGCheck.Error = opts.PGRowsQueryErr
	r.PGCheck.WaiverReason = strings.TrimSpace(opts.PGWaiverReason)
	r.PGCheck.ExternalFound = opts.PGExternalFound
	r.PGCheck.ExternalDelivered = opts.PGExternalDelivered
	if len(res.PTYCloseEvents) > 0 {
		r.PTYCloseEvents = append([]PTYCloseEvent(nil), res.PTYCloseEvents...)
	}

	if res.FirstError != nil {
		r.FirstError = res.FirstError.Error()
	}

	r.Bars = evaluateBars(&r, res, opts, devsByBar)

	hasFail := false
	hasIncomplete := false
	for i := range r.Bars {
		b := &r.Bars[i]
		if !b.Evaluated {
			// Unevaluated bars must never claim pass=true. Only bars explicitly
			// marked Waivable (unmeasurable by design) may be waived via
			// --allow-unevaluated; profile deviations, relay-hop shortfalls,
			// disabled components, and missing measurements can never be waived.
			b.Pass = false
			if b.Required {
				if b.Waivable && slices.Contains(opts.AllowUnevaluated, b.Name) {
					b.Waived = true
					evidence := b.Note
					if b.Name == BarPGRowsDelivered && r.PGCheck.WaiverReason != "" {
						evidence = fmt.Sprintf("%s (external_delivered=%d/%d, expected>=%d)", r.PGCheck.WaiverReason, r.PGCheck.ExternalDelivered, r.PGCheck.ExternalFound, r.PGCheck.Expected)
					}
					r.WaivedClauses = append(r.WaivedClauses, WaivedClause{
						Bar:      b.Name,
						Reason:   b.Observed,
						Evidence: evidence,
					})
				} else {
					hasIncomplete = true
				}
			}
			continue
		}
		if !b.Pass {
			hasFail = true
		}
	}

	switch {
	case hasFail:
		r.Verdict = VerdictFail
		r.Pass = false
	case hasIncomplete:
		r.Verdict = VerdictIncomplete
		r.Pass = false
	case len(r.WaivedClauses) > 0:
		r.Verdict = VerdictPassWithWaivers
		r.Pass = true
	default:
		r.Verdict = VerdictPass
		r.Pass = true
	}
	return r
}

func evaluateBars(r *Report, res *Result, opts EvalOptions, devsByBar map[string][]string) []BarResult {
	var bars []BarResult

	// 1. Control RPC p99 added vs robust baseline (< 100 ms, v2.17). Required in all modes.
	//    Uses 5-window median-of-p99 baseline (requiring baseline_n >= 25,
	//    else INCOMPLETE) so a single baseline outlier cannot mask added latency.
	probeNonDrainErrs := r.Counts.BaselineControlErrors + r.Counts.ControlProbeErrors
	_, robustBaseOK := RobustBaselineP99(res.BaselineControlLatencies)
	baseRefMS := r.Latencies.ControlBaseline.P99MS
	if robustBaseOK {
		baseRefMS = r.Latencies.ControlBaselineRobustP99
	}
	switch {
	case probeNonDrainErrs > 0:
		val := r.Latencies.ControlP99AddedMS
		bars = append(bars, BarResult{
			Name:      BarControlP99Added,
			Threshold: "< 100 ms (0 probe errors)",
			Observed: fmt.Sprintf("%.2f ms (base %.2f -> load %.2f, n=%d/%d, base_err=%d, load_err=%d)",
				val, baseRefMS, r.Latencies.ControlLoad.P99MS,
				r.Latencies.ControlBaseline.Count, r.Latencies.ControlLoad.Count,
				r.Counts.BaselineControlErrors, r.Counts.ControlProbeErrors),
			Value:     val,
			Unit:      "ms",
			Required:  true,
			Evaluated: true,
			Pass:      false,
			Note:      "agent conduit session control probes failed outside drain window (possible session-window stall)",
		})
	case !robustBaseOK && r.Latencies.ControlBaseline.Count > 0 && r.Latencies.ControlLoad.Count > 0:
		bars = append(bars, BarResult{
			Name:      BarControlP99Added,
			Threshold: fmt.Sprintf("< 100 ms (baseline_n >= %d)", MinRobustBaselineSamples),
			Observed:  fmt.Sprintf("unevaluated (baseline_n=%d < %d, load_n=%d)", r.Latencies.ControlBaseline.Count, MinRobustBaselineSamples, r.Latencies.ControlLoad.Count),
			Unit:      "ms",
			Required:  true,
			Evaluated: false,
			Pass:      false,
			Note:      fmt.Sprintf("baseline_n=%d is below MinRobustBaselineSamples=%d required for 5-window median-of-p99 baseline; increase --baseline-samples", r.Latencies.ControlBaseline.Count, MinRobustBaselineSamples),
		})
	case robustBaseOK && r.Latencies.ControlLoad.Count > 0:
		val := r.Latencies.ControlP99AddedMS
		obs := fmt.Sprintf("%.2f ms (base %.2f [raw %.2f] -> load %.2f, n=%d/%d",
			val, baseRefMS, r.Latencies.ControlBaseline.P99MS, r.Latencies.ControlLoad.P99MS,
			r.Latencies.ControlBaseline.Count, r.Latencies.ControlLoad.Count)
		if r.Counts.ControlProbeExpected > 0 {
			obs += fmt.Sprintf("/%d_exp", r.Counts.ControlProbeExpected)
		}
		if r.Counts.ControlProbeOmittedTicks > 0 {
			obs += fmt.Sprintf(", omitted=%d", r.Counts.ControlProbeOmittedTicks)
		}
		if r.Counts.DrainExcusedControlErrors > 0 {
			obs += fmt.Sprintf(", drain_excused=%d", r.Counts.DrainExcusedControlErrors)
		}
		obs += ")"
		minLoadN := int64(0)
		if r.Counts.ControlProbeExpected > 0 {
			minLoadN = int64(math.Ceil(L6MinControlLoadFraction * float64(r.Counts.ControlProbeExpected)))
			if minLoadN < 1 {
				minLoadN = 1
			}
		}
		if val >= BarControlP99AddedMaxMS {
			bars = append(bars, BarResult{
				Name:      BarControlP99Added,
				Threshold: "< 100 ms",
				Observed:  obs,
				Value:     val,
				Unit:      "ms",
				Required:  true,
				Evaluated: true,
				Pass:      false,
				Note:      fmt.Sprintf("agent conduit session PTY open+echo probe (open-loop); baseline_n=%d (5-window median p99=%.2fms, raw_p99=%.2fms), load_n=%d (p99=%.2fms, omitted=%d)", r.Latencies.ControlBaseline.Count, baseRefMS, r.Latencies.ControlBaseline.P99MS, r.Latencies.ControlLoad.Count, r.Latencies.ControlLoad.P99MS, r.Counts.ControlProbeOmittedTicks),
			})
		} else if minLoadN > 0 && int64(r.Latencies.ControlLoad.Count) < minLoadN {
			bars = append(bars, BarResult{
				Name:      BarControlP99Added,
				Threshold: fmt.Sprintf("< 100 ms (load_n >= %d)", minLoadN),
				Observed:  obs,
				Value:     val,
				Unit:      "ms",
				Required:  true,
				Evaluated: false,
				Pass:      false,
				Note:      fmt.Sprintf("control probe load_n=%d is below %.0f%% floor (%d of %d expected ticks); non-waivable INCOMPLETE", r.Latencies.ControlLoad.Count, L6MinControlLoadFraction*100, minLoadN, r.Counts.ControlProbeExpected),
			})
		} else {
			bars = append(bars, BarResult{
				Name:      BarControlP99Added,
				Threshold: "< 100 ms",
				Observed:  obs,
				Value:     val,
				Unit:      "ms",
				Required:  true,
				Evaluated: true,
				Pass:      true,
				Note:      fmt.Sprintf("agent conduit session PTY open+echo probe (open-loop); baseline_n=%d (5-window median p99=%.2fms, raw_p99=%.2fms), load_n=%d (p99=%.2fms, omitted=%d)", r.Latencies.ControlBaseline.Count, baseRefMS, r.Latencies.ControlBaseline.P99MS, r.Latencies.ControlLoad.Count, r.Latencies.ControlLoad.P99MS, r.Counts.ControlProbeOmittedTicks),
			})
		}
	default:
		note := "missing baseline or under-load agent-session control probe samples"
		obs := "unevaluated"
		if res.ProbeAgentSelectionErr != "" {
			note = res.ProbeAgentSelectionErr
			obs = fmt.Sprintf("unevaluated (%s)", res.ProbeAgentSelectionErr)
		}
		bars = append(bars, BarResult{
			Name:      BarControlP99Added,
			Threshold: "< 100 ms",
			Observed:  obs,
			Unit:      "ms",
			Required:  true,
			Evaluated: false,
			Pass:      false,
			Note:      note,
		})
	}

	// 1b. Session stall gate (L6a/L6c: "no session-window stall"). Required in all modes.
	//     Gates non-drain control-probe (baseline + load), PTY echo errors, and
	//     any unexcused PTY WebSocket close (primary or replacement stream).
	var unexcusedCloses int64
	var closeSummaries []string
	for _, ev := range r.PTYCloseEvents {
		if !ev.Excused {
			unexcusedCloses++
			closeSummaries = append(closeSummaries, fmt.Sprintf("%s:%d(%s)", ev.Stream, ev.Code, ev.Reason))
		}
	}
	stallAttempts := int64(r.Latencies.ControlBaseline.Count) + r.Counts.BaselineControlErrors +
		r.Counts.ControlProbeSucceeded + r.Counts.ControlProbeErrors + r.Counts.DrainExcusedControlErrors +
		r.Counts.PTYEchoSucceeded + r.Counts.PTYEchoErrors + r.Counts.DrainExcusedPTYErrors + int64(len(r.PTYCloseEvents))
	stallNonDrainErrs := r.Counts.BaselineControlErrors + r.Counts.ControlProbeErrors + r.Counts.PTYEchoErrors + unexcusedCloses
	if stallAttempts == 0 {
		bars = append(bars, BarResult{
			Name:      BarSessionStall,
			Threshold: "0 non-drain probe/PTY errors or unexcused closes",
			Observed:  "unevaluated (0 probes/echoes)",
			Unit:      "count",
			Required:  true,
			Evaluated: false,
			Pass:      false,
			Note:      "no agent-session control probes or PTY echoes attempted",
		})
	} else {
		obs := fmt.Sprintf("base_err=%d probe_err=%d pty_err=%d unexcused_closes=%d",
			r.Counts.BaselineControlErrors, r.Counts.ControlProbeErrors, r.Counts.PTYEchoErrors, unexcusedCloses)
		if len(closeSummaries) > 0 {
			obs += fmt.Sprintf(" [%s]", strings.Join(closeSummaries, ","))
		}
		if r.Counts.DrainExcusedControlErrors > 0 || r.Counts.DrainExcusedPTYErrors > 0 {
			obs += fmt.Sprintf(" (drain_excused: probe=%d pty=%d)", r.Counts.DrainExcusedControlErrors, r.Counts.DrainExcusedPTYErrors)
		}
		bars = append(bars, BarResult{
			Name:      BarSessionStall,
			Threshold: "0 non-drain probe/PTY errors or unexcused closes",
			Observed:  obs,
			Value:     float64(stallNonDrainErrs),
			Unit:      "count",
			Required:  true,
			Evaluated: true,
			Pass:      stallNonDrainErrs == 0,
			Note:      "fails on any baseline/load control-probe error, PTY echo error, or non-excused PTY close (primary or replacement stream)",
		})
	}

	// 2. 429 count == 0 at default MaxConcurrentRPCs=128 (v2.17 / v2.22 §6.2). Required in all modes.
	//    If a non-default --broker-max-concurrent-rpcs override was used and 0 429s occurred,
	//    mark unevaluated (INCOMPLETE unless waived) so weakening the limit never passes silently.
	obs429 := fmt.Sprintf("%d (deliver=%d flusher_429=%d broker=%d control=%d",
		r.Counts.Total429s, r.Counts.Deliver429s, r.Counts.FlusherDeliver429s, r.Counts.BrokerRPC429s, r.Counts.Control429s)
	if r.Counts.FlusherDeliver503s > 0 {
		obs429 += fmt.Sprintf(", flusher_503=%d", r.Counts.FlusherDeliver503s)
	}
	obs429 += ")"
	nonDefaultMax := r.EffectiveMaxConcurrentRPCs != conduit.DefaultMaxConcurrentRPCs
	if r.Counts.Total429s > Bar429MaxCount {
		bars = append(bars, BarResult{
			Name:      BarHTTP429Count,
			Threshold: fmt.Sprintf("== 0 (at default MaxConcurrentRPCs=%d)", conduit.DefaultMaxConcurrentRPCs),
			Observed:  obs429,
			Value:     float64(r.Counts.Total429s),
			Unit:      "count",
			Required:  true,
			Evaluated: true,
			Pass:      false,
			Note:      "counts direct HTTP 429s from /message, every /deliver attempt (incl. retried attempts in broker flusher), control probes, and broker-session 429s surfaced as Hub 502",
		})
	} else if nonDefaultMax {
		bars = append(bars, BarResult{
			Name:      BarHTTP429Count,
			Threshold: fmt.Sprintf("== 0 (at default MaxConcurrentRPCs=%d)", conduit.DefaultMaxConcurrentRPCs),
			Observed:  fmt.Sprintf("%s [non_default_max_concurrent_rpcs=%d]", obs429, r.EffectiveMaxConcurrentRPCs),
			Value:     0,
			Unit:      "count",
			Required:  true,
			Evaluated: false,
			Pass:      false,
			Note:      fmt.Sprintf("non_default_max_concurrent_rpcs=%d overrides default %d; non-waivable INCOMPLETE (run with default --broker-max-concurrent-rpcs=%d)", r.EffectiveMaxConcurrentRPCs, conduit.DefaultMaxConcurrentRPCs, conduit.DefaultMaxConcurrentRPCs),
		})
	} else {
		bars = append(bars, BarResult{
			Name:      BarHTTP429Count,
			Threshold: fmt.Sprintf("== 0 (at default MaxConcurrentRPCs=%d)", conduit.DefaultMaxConcurrentRPCs),
			Observed:  obs429,
			Value:     0,
			Unit:      "count",
			Required:  true,
			Evaluated: true,
			Pass:      true,
			Note:      "counts direct HTTP 429s from /message, every /deliver attempt (incl. retried attempts in broker flusher), control probes, and broker-session 429s surfaced as Hub 502",
		})
	}

	// 3. Deliver-mode bars (v2.22 §6.2).
	if r.Mode == ModeDeliver {
		wantLarge := res.ExpectedLargeBodyCount
		if opts.ExpectedLargeBodyCount > 0 {
			wantLarge = opts.ExpectedLargeBodyCount
		}
		paste512 := r.Latencies.DeliverPaste512K
		minB := r.Latencies.DeliverPaste512KMinBytes
		maxB := r.Latencies.DeliverPaste512KMaxBytes
		switch {
		case paste512.Count == 0:
			bars = append(bars, BarResult{
				Name:      BarDeliverPasteP99,
				Threshold: "<= 8000 ms (512 KiB)",
				Observed:  fmt.Sprintf("0 samples (expected >= %d)", max(1, wantLarge)),
				Unit:      "ms",
				Required:  true,
				Evaluated: true,
				Pass:      false,
				Note:      "no 512 KiB agent-side paste timings recorded",
			})
		case wantLarge > 0 && paste512.Count < wantLarge:
			bars = append(bars, BarResult{
				Name:      BarDeliverPasteP99,
				Threshold: fmt.Sprintf("<= 8000 ms (n >= %d)", wantLarge),
				Observed:  fmt.Sprintf("%.2f ms (n=%d < %d, bytes=%d..%d)", paste512.P99MS, paste512.Count, wantLarge, minB, maxB),
				Value:     paste512.P99MS,
				Unit:      "ms",
				Required:  true,
				Evaluated: true,
				Pass:      false,
				Note:      "fewer 512 KiB paste samples than configured large-body-count",
			})
		case minB < LargeBodyMinBytes:
			bars = append(bars, BarResult{
				Name:      BarDeliverPasteP99,
				Threshold: fmt.Sprintf("<= 8000 ms (bytes >= %d)", LargeBodyMinBytes),
				Observed:  fmt.Sprintf("%.2f ms (n=%d, bytes=%d..%d < %d)", paste512.P99MS, paste512.Count, minB, maxB, LargeBodyMinBytes),
				Value:     paste512.P99MS,
				Unit:      "ms",
				Required:  true,
				Evaluated: true,
				Pass:      false,
				Note:      "large-body payload size unrecorded or below 496 KiB threshold",
			})
		case r.Counts.LargeBodyErrors > 0:
			bars = append(bars, BarResult{
				Name:      BarDeliverPasteP99,
				Threshold: "<= 8000 ms (0 large errors)",
				Observed:  fmt.Sprintf("%.2f ms (n=%d, large_err=%d, bytes=%d..%d)", paste512.P99MS, paste512.Count, r.Counts.LargeBodyErrors, minB, maxB),
				Value:     paste512.P99MS,
				Unit:      "ms",
				Required:  true,
				Evaluated: true,
				Pass:      false,
				Note:      "one or more 512 KiB deliveries errored",
			})
		default:
			bars = append(bars, BarResult{
				Name:      BarDeliverPasteP99,
				Threshold: "<= 8000 ms (512 KiB)",
				Observed:  fmt.Sprintf("%.2f ms (n=%d, bytes=%d..%d)", paste512.P99MS, paste512.Count, minB, maxB),
				Value:     paste512.P99MS,
				Unit:      "ms",
				Required:  true,
				Evaluated: true,
				Pass:      paste512.P99MS <= BarDeliverPasteP99MaxMS,
				Note:      "33 x 15,000-byte rows + Hub envelopes (~498 KiB / ~97% of 512 KiB); measures fake-agent RecordingTmuxRunner handler time (includes extra submits, not real tmux)",
			})
		}

		// Skew-corrected send-to-receipt delay max <= 10 s (p99 also recorded).
		// Clamped negative samples (> 0) indicate mis-signed --clock-skew or clock drift
		// and yield INCOMPLETE (never PASS) unless max already exceeded 10 s (FAIL).
		if r.Latencies.SendToReceipt.Count > 0 {
			obs := fmt.Sprintf("%.2f ms (p99 %.2f ms, n=%d", r.Latencies.SendToReceipt.MaxMS, r.Latencies.SendToReceipt.P99MS, r.Latencies.SendToReceipt.Count)
			if r.Counts.SendToReceiptClamped > 0 {
				obs += fmt.Sprintf(", clamped=%d", r.Counts.SendToReceiptClamped)
			}
			obs += ")"
			switch {
			case r.Latencies.SendToReceipt.MaxMS > BarSendToReceiptMaxMS:
				bars = append(bars, BarResult{
					Name:      BarSendToReceiptMax,
					Threshold: "<= 10000 ms (clamped == 0)",
					Observed:  obs,
					Value:     r.Latencies.SendToReceipt.MaxMS,
					Unit:      "ms",
					Required:  true,
					Evaluated: true,
					Pass:      false,
				})
			case r.Counts.SendToReceiptClamped > 0:
				bars = append(bars, BarResult{
					Name:      BarSendToReceiptMax,
					Threshold: "<= 10000 ms (clamped == 0)",
					Observed:  obs,
					Value:     r.Latencies.SendToReceipt.MaxMS,
					Unit:      "ms",
					Required:  true,
					Evaluated: false,
					Pass:      false,
					Note:      "clamped negative send-to-receipt samples detected; verify --clock-skew sign/value",
				})
			default:
				bars = append(bars, BarResult{
					Name:      BarSendToReceiptMax,
					Threshold: "<= 10000 ms (clamped == 0)",
					Observed:  obs,
					Value:     r.Latencies.SendToReceipt.MaxMS,
					Unit:      "ms",
					Required:  true,
					Evaluated: true,
					Pass:      true,
				})
			}
		} else {
			bars = append(bars, BarResult{
				Name:      BarSendToReceiptMax,
				Threshold: "<= 10000 ms",
				Observed:  "0 samples",
				Unit:      "ms",
				Required:  true,
				Evaluated: true,
				Pass:      false,
				Note:      "no send-to-receipt timings recorded",
			})
		}

		// Combined per-delivery max < 18 s.
		if r.Latencies.CombinedDeliver.Count > 0 {
			bars = append(bars, BarResult{
				Name:      BarCombinedDeliver,
				Threshold: "< 18000 ms",
				Observed:  fmt.Sprintf("%.2f ms (p99 %.2f ms, n=%d)", r.Latencies.CombinedDeliver.MaxMS, r.Latencies.CombinedDeliver.P99MS, r.Latencies.CombinedDeliver.Count),
				Value:     r.Latencies.CombinedDeliver.MaxMS,
				Unit:      "ms",
				Required:  true,
				Evaluated: true,
				Pass:      r.Latencies.CombinedDeliver.MaxMS < BarCombinedDeliverMaxMS,
			})
		} else {
			bars = append(bars, BarResult{
				Name:      BarCombinedDeliver,
				Threshold: "< 18000 ms",
				Observed:  "0 samples",
				Unit:      "ms",
				Required:  true,
				Evaluated: true,
				Pass:      false,
				Note:      "no combined delivery timings recorded",
			})
		}

		// Direct /deliver RPC p99 added vs unloaded baseline (< 100 ms).
		// Measures the control-plane /deliver RPC path itself (separately from
		// the agent-session PTY probe) with regular vs 512 KiB breakdown.
		_, robustDeliverBaseOK := RobustBaselineP99(res.BaselineDeliverCallLatencies)
		deliverBaseRefMS := r.Latencies.DeliverCallBaseline.P99MS
		if robustDeliverBaseOK {
			deliverBaseRefMS = r.Latencies.DeliverCallBaselineRobustP99
		}
		switch {
		case r.Counts.BaselineDeliverCallErrors > 0:
			val := r.Latencies.DeliverCallP99AddedMS
			bars = append(bars, BarResult{
				Name:      BarDeliverCallP99Added,
				Threshold: "< 100 ms (0 baseline /deliver errors)",
				Observed: fmt.Sprintf("%.2f ms (base %.2f -> load %.2f, n=%d/%d, base_err=%d)",
					val, deliverBaseRefMS, r.Latencies.DeliverCallLoad.P99MS,
					r.Latencies.DeliverCallBaseline.Count, r.Latencies.DeliverCallLoad.Count,
					r.Counts.BaselineDeliverCallErrors),
				Value:     val,
				Unit:      "ms",
				Required:  true,
				Evaluated: true,
				Pass:      false,
				Note:      "unloaded /deliver baseline calls failed before load phase",
			})
		case !robustDeliverBaseOK && r.Latencies.DeliverCallBaseline.Count > 0 && r.Latencies.DeliverCallLoad.Count > 0:
			bars = append(bars, BarResult{
				Name:      BarDeliverCallP99Added,
				Threshold: fmt.Sprintf("< 100 ms (baseline_n >= %d)", MinRobustBaselineSamples),
				Observed:  fmt.Sprintf("unevaluated (baseline_n=%d < %d, load_n=%d)", r.Latencies.DeliverCallBaseline.Count, MinRobustBaselineSamples, r.Latencies.DeliverCallLoad.Count),
				Unit:      "ms",
				Required:  true,
				Evaluated: false,
				Pass:      false,
				Note:      fmt.Sprintf("/deliver baseline_n=%d is below MinRobustBaselineSamples=%d required for 5-window median-of-p99 baseline", r.Latencies.DeliverCallBaseline.Count, MinRobustBaselineSamples),
			})
		case res.DeliverBaselineConcurrency > 1:
			bars = append(bars, BarResult{
				Name:      BarDeliverCallP99Added,
				Threshold: "< 100 ms (serial unloaded baseline, concurrency == 1)",
				Observed:  fmt.Sprintf("unevaluated (deliver_baseline_concurrency=%d != 1)", res.DeliverBaselineConcurrency),
				Unit:      "ms",
				Required:  true,
				Evaluated: false,
				Pass:      false,
				Note:      "deliver baseline must run serially (concurrency == 1) so concurrent baseline calls cannot self-inflate baseline p99",
			})
		case robustDeliverBaseOK && r.Latencies.DeliverCallLoad.Count > 0:
			val := r.Latencies.DeliverCallP99AddedMS
			obs := fmt.Sprintf("%.2f ms (base %.2f [raw %.2f] -> load p50=%.2f p95=%.2f p99=%.2f, n=%d/%d",
				val, deliverBaseRefMS, r.Latencies.DeliverCallBaseline.P99MS,
				r.Latencies.DeliverCallLoad.P50MS, r.Latencies.DeliverCallLoad.P95MS, r.Latencies.DeliverCallLoad.P99MS,
				r.Latencies.DeliverCallBaseline.Count, r.Latencies.DeliverCallLoad.Count)
			if r.Latencies.DeliverCallRegular.Count > 0 || r.Latencies.DeliverCall512K.Count > 0 {
				obs += fmt.Sprintf(", reg_p99=%.2f[n=%d] 512k_p99=%.2f[n=%d]",
					r.Latencies.DeliverCallRegular.P99MS, r.Latencies.DeliverCallRegular.Count,
					r.Latencies.DeliverCall512K.P99MS, r.Latencies.DeliverCall512K.Count)
			}
			obs += ")"
			bars = append(bars, BarResult{
				Name:      BarDeliverCallP99Added,
				Threshold: "< 100 ms",
				Observed:  obs,
				Value:     val,
				Unit:      "ms",
				Required:  true,
				Evaluated: true,
				Pass:      val < BarControlP99AddedMaxMS,
				Note:      fmt.Sprintf("broker /deliver RPC latency vs unloaded baseline (5-window median p99=%.2fms, raw_p99=%.2fms); load p50=%.2fms p95=%.2fms p99=%.2fms", deliverBaseRefMS, r.Latencies.DeliverCallBaseline.P99MS, r.Latencies.DeliverCallLoad.P50MS, r.Latencies.DeliverCallLoad.P95MS, r.Latencies.DeliverCallLoad.P99MS),
			})
		default:
			bars = append(bars, BarResult{
				Name:      BarDeliverCallP99Added,
				Threshold: "< 100 ms",
				Observed:  fmt.Sprintf("unevaluated (baseline_n=%d load_n=%d)", r.Latencies.DeliverCallBaseline.Count, r.Latencies.DeliverCallLoad.Count),
				Unit:      "ms",
				Required:  true,
				Evaluated: false,
				Pass:      false,
				Note:      "missing unloaded baseline or under-load /deliver RPC call timings",
			})
		}

		// Zero broker-observed /deliver HTTP errors / non-delivered outcomes.
		badDeliveries := r.Counts.DeliverErrors + r.Counts.DeliverNonDelivered + r.Counts.LargeBodyErrors
		deliverErrObs := fmt.Sprintf("errors=%d non_delivered=%d succeeded=%d", r.Counts.DeliverErrors, r.Counts.DeliverNonDelivered, r.Counts.DeliverSucceeded)
		deliverErrNote := "broker-observed /deliver HTTP outcomes only (not PG row state; Postgres terminal state is checked by pg_rows_delivered)"
		if r.Counts.MessagePOSTDrainRetries > 0 {
			deliverErrObs += fmt.Sprintf(" post_drain_retries=%d", r.Counts.MessagePOSTDrainRetries)
			deliverErrNote += fmt.Sprintf("; retried %d pre-row drain-window 503 POST(s) through --hub-url", r.Counts.MessagePOSTDrainRetries)
		}
		if r.Counts.FlusherNotReachedExhausted > 0 {
			deliverErrObs += fmt.Sprintf(" not_reached_exhausted=%d", r.Counts.FlusherNotReachedExhausted)
			deliverErrNote += fmt.Sprintf("; flusher exhausted 503/not_reached retries on %d batch(es)", r.Counts.FlusherNotReachedExhausted)
		}
		bars = append(bars, BarResult{
			Name:      BarDeliverErrors,
			Threshold: "== 0 (succeeded > 0)",
			Observed:  deliverErrObs,
			Value:     float64(badDeliveries),
			Unit:      "count",
			Required:  true,
			Evaluated: true,
			Pass:      badDeliveries == 0 && r.Counts.DeliverSucceeded > 0,
			Note:      deliverErrNote,
		})

		// Postgres terminal state check for ALL run rows (selected independently
		// of client-side HTTP success via run_tag + recipients + time window;
		// found count must be >= POST attempts and 100% must be delivered).
		expectedMin := max(r.Counts.MessageRowsCreated, r.Counts.MessagePOSTAttempts)
		switch {
		case !opts.PGRowsChecked:
			pgReason := strings.TrimSpace(opts.PGWaiverReason)
			// Numeric external evidence is required alongside --pg-waiver-reason:
			// free text alone can never waive pg_rows_delivered into PASS.
			if opts.PGExternalFound > 0 && opts.PGExternalDelivered < opts.PGExternalFound {
				bars = append(bars, BarResult{
					Name:      BarPGRowsDelivered,
					Threshold: fmt.Sprintf("delivered == found == %d (100%% of run rows)", expectedMin),
					Observed:  fmt.Sprintf("external_delivered=%d external_found=%d post_attempts=%d (reason=%q)", opts.PGExternalDelivered, opts.PGExternalFound, r.Counts.MessagePOSTAttempts, pgReason),
					Value:     float64(opts.PGExternalDelivered),
					Unit:      "rows",
					Required:  true,
					Evaluated: true,
					Pass:      false,
					Note:      "external Postgres verification reported non-delivered rows",
				})
			} else {
				pgNumericOK := expectedMin > 0 && opts.PGExternalFound == expectedMin && opts.PGExternalDelivered == opts.PGExternalFound
				pgWaivable := pgReason != "" && pgNumericOK
				pgObs := fmt.Sprintf("unevaluated (no --pg-dsn; post_attempts=%d recorded_ids=%d)", r.Counts.MessagePOSTAttempts, r.Counts.MessageRowsCreated)
				pgNote := "pass --pg-dsn (env C19_PG_DSN) to verify directly, or waive with --allow-unevaluated=pg_rows_delivered --pg-waiver-reason='<psql verification>' --pg-external-found=N --pg-external-delivered=N (checked == post_attempts)"
				if pgWaivable {
					pgObs = fmt.Sprintf("unevaluated (external_verification=%q external=%d/%d; post_attempts=%d)", pgReason, opts.PGExternalDelivered, opts.PGExternalFound, r.Counts.MessagePOSTAttempts)
					pgNote = fmt.Sprintf("waivable with explicit external verification reason and matching numeric counts: %s (%d/%d)", pgReason, opts.PGExternalDelivered, opts.PGExternalFound)
				} else if pgReason != "" {
					pgObs = fmt.Sprintf("unevaluated (reason=%q missing/mismatched numeric evidence: external=%d/%d vs expected==%d)", pgReason, opts.PGExternalDelivered, opts.PGExternalFound, expectedMin)
					pgNote = "pg_rows_delivered waiver requires --pg-external-found == post_attempts and --pg-external-delivered == --pg-external-found; free text alone is not waivable"
				}
				bars = append(bars, BarResult{
					Name:      BarPGRowsDelivered,
					Threshold: "100% run rows delivered in PG (found == POST attempts)",
					Observed:  pgObs,
					Unit:      "rows",
					Required:  true,
					Evaluated: false,
					Pass:      false,
					Waivable:  pgWaivable,
					Note:      pgNote,
				})
			}
		case opts.PGRowsQueryErr != "":
			bars = append(bars, BarResult{
				Name:      BarPGRowsDelivered,
				Threshold: "100% run rows delivered in PG (found == POST attempts)",
				Observed:  fmt.Sprintf("query_error=%s", opts.PGRowsQueryErr),
				Unit:      "rows",
				Required:  true,
				Evaluated: true,
				Pass:      false,
				Note:      "Postgres verification query failed",
			})
		default:
			pass := expectedMin > 0 && opts.PGRowsTotal == expectedMin && opts.PGRowsDelivered == opts.PGRowsTotal
			pgObs := fmt.Sprintf("delivered=%d found=%d post_attempts=%d recorded=%d", opts.PGRowsDelivered, opts.PGRowsTotal, r.Counts.MessagePOSTAttempts, r.Counts.MessageRowsCreated)
			if r.Counts.MessagePOSTDrainRetries > 0 {
				pgObs += fmt.Sprintf(" post_drain_retries=%d", r.Counts.MessagePOSTDrainRetries)
			}
			if len(r.PGCheck.StateBreakdown) > 0 {
				keys := make([]string, 0, len(r.PGCheck.StateBreakdown))
				for k := range r.PGCheck.StateBreakdown {
					keys = append(keys, k)
				}
				slices.Sort(keys)
				parts := make([]string, 0, len(keys))
				for _, k := range keys {
					parts = append(parts, fmt.Sprintf("%s=%d", k, r.PGCheck.StateBreakdown[k]))
				}
				pgObs += fmt.Sprintf(" states=[%s]", strings.Join(parts, ","))
			}
			if len(r.PGCheck.NonDeliveredIDs) > 0 {
				preview := r.PGCheck.NonDeliveredIDs
				if len(preview) > 5 {
					preview = preview[:5]
				}
				pgObs += fmt.Sprintf(" non_delivered=[%s]", strings.Join(preview, ","))
			}
			pgNote := "direct Postgres query over all run rows (by run_tag, recipients, and run window) independent of client HTTP success"
			if r.Counts.MessagePOSTDrainRetries > 0 {
				pgNote += fmt.Sprintf("; %d pre-row drain-window 503 POST(s) retried through --hub-url", r.Counts.MessagePOSTDrainRetries)
			}
			if r.Counts.FlusherNotReachedExhausted > 0 {
				pgObs += fmt.Sprintf(" flusher_not_reached_exhausted=%d", r.Counts.FlusherNotReachedExhausted)
				pgNote += fmt.Sprintf("; flusher exhausted 503/not_reached retries on %d batch(es)", r.Counts.FlusherNotReachedExhausted)
			}
			bars = append(bars, BarResult{
				Name:      BarPGRowsDelivered,
				Threshold: fmt.Sprintf("delivered == found == %d (100%% of run rows)", expectedMin),
				Observed:  pgObs,
				Value:     float64(opts.PGRowsDelivered),
				Unit:      "rows",
				Required:  true,
				Evaluated: true,
				Pass:      pass,
				Note:      pgNote,
			})
		}

		// Offered-load gate (L6c: 1 delivery/agent/2s; periodic deliveries only,
		// excluding large-body injections so large bodies do not inflate periodic rate).
		interval := res.DeliverInterval
		if interval <= 0 {
			interval = 2 * time.Second
		}
		if res.AgentCount <= 0 || res.Duration <= 0 {
			bars = append(bars, BarResult{
				Name:      BarOfferedLoad,
				Threshold: ">= 90% of configured delivery rate",
				Observed:  "unevaluated",
				Unit:      "attempts",
				Required:  true,
				Evaluated: false,
				Pass:      false,
				Note:      "missing agent count or duration for offered-load calculation",
			})
		} else {
			periodicAttempts := r.Counts.DeliverPeriodicAttempts
			if periodicAttempts == 0 && r.Counts.DeliverAttempts > 0 && r.Counts.LargeBodySucceeded == 0 && r.Counts.LargeBodyErrors == 0 {
				periodicAttempts = r.Counts.DeliverAttempts
			}
			expected := float64(res.AgentCount) * (float64(res.Duration) / float64(interval))
			minAttempts := int64(math.Ceil(0.9 * expected))
			if expected > 0 && minAttempts < 1 {
				minAttempts = 1
			}
			pct := 0.0
			if expected > 0 {
				pct = 100.0 * float64(periodicAttempts) / expected
			}
			ratePerSec := float64(periodicAttempts) / res.Duration.Seconds()
			bars = append(bars, BarResult{
				Name:      BarOfferedLoad,
				Threshold: fmt.Sprintf(">= %d periodic attempts (90%% of %.0f)", minAttempts, expected),
				Observed:  fmt.Sprintf("periodic_attempts=%d (%.0f%% of %.0f, %.1f/s; total=%d)", periodicAttempts, pct, expected, ratePerSec, r.Counts.DeliverAttempts),
				Value:     float64(periodicAttempts),
				Unit:      "attempts",
				Required:  true,
				Evaluated: true,
				Pass:      periodicAttempts >= minAttempts,
				Note:      "measures periodic delivery attempts only (excludes large-body injections); detects closed-loop slowdown / dropped ticks",
			})
		}

		// Rotate-token mix disclosure.
		if res.ExpectedRotateTokenCount > 0 {
			bars = append(bars, BarResult{
				Name:      BarRotateTokenMix,
				Threshold: fmt.Sprintf("errors == 0 (succeeded >= %d)", res.ExpectedRotateTokenCount),
				Observed:  fmt.Sprintf("errors=%d succeeded=%d", r.Counts.RotateTokenErrors, r.Counts.RotateTokenSucceeded),
				Value:     float64(r.Counts.RotateTokenErrors),
				Unit:      "count",
				Required:  true,
				Evaluated: true,
				Pass:      r.Counts.RotateTokenErrors == 0 && r.Counts.RotateTokenSucceeded >= int64(res.ExpectedRotateTokenCount),
			})
		} else {
			bars = append(bars, BarResult{
				Name:      BarRotateTokenMix,
				Threshold: "mixed with deliveries (v2.22 §6.2)",
				Observed:  "not exercised: no Hub rotation route",
				Unit:      "count",
				Required:  true,
				Evaluated: false,
				Pass:      false,
				Waivable:  true,
				Note:      "Hub has no HTTP route invoking Server.RequestAgentTokenRotation; waive via --allow-unevaluated=rotate_token_mix",
			})
		}
	}

	// 4. Broker RPC error & broker-session concurrency bars in every mode where broker-RPC churn ran.
	if r.Mode == ModeBrokerRPC || res.BrokerRPCEnabled {
		brokerObs := fmt.Sprintf("errors=%d succeeded=%d rps=%.1f/s client_conc=%d broker_session_conc=%d", r.Counts.BrokerRPCErrors, r.Counts.BrokerRPCSucceeded, r.Counts.BrokerRPCRPS, r.Counts.MaxConcurrentBrokerRPCs, r.Counts.MaxConcurrentBrokerSessionRPCs)
		if brokerTot := r.Counts.BrokerRPCsRemote + r.Counts.BrokerRPCsLocal; brokerTot > 0 {
			brokerObs += fmt.Sprintf(" remote=%d/%d(%.0f%%)", r.Counts.BrokerRPCsRemote, brokerTot, r.Counts.BrokerRPCsRemoteShare*100)
		}
		if r.Counts.DrainExcusedBrokerRPCErrors > 0 {
			brokerObs += fmt.Sprintf(" (drain_excused=%d)", r.Counts.DrainExcusedBrokerRPCErrors)
		}
		if r.Counts.BrokerRelocationErrors > 0 || r.Counts.BrokerRelocationWindowMS > 0 {
			brokerObs += fmt.Sprintf(" (broker_reloc_err=%d window=%.0fms/%.0fms)", r.Counts.BrokerRelocationErrors, r.Counts.BrokerRelocationWindowMS, r.Counts.BrokerRelocationBudgetMS)
		}
		brokerDrainRelocExpected := !res.DrainTriggeredAt.IsZero() && opts.DrainedRelayInstanceID != "" && r.BrokerInitialRelay == opts.DrainedRelayInstanceID
		unplannedBrokerLoss := (r.BrokerReconnects > 0 || r.Counts.BrokerRelocationErrors > 0) && !brokerDrainRelocExpected
		if unplannedBrokerLoss {
			brokerObs += fmt.Sprintf(" [unplanned_broker_loss: reconnects=%d reloc_err=%d initial_relay=%s drained_relay=%s]",
				r.BrokerReconnects, r.Counts.BrokerRelocationErrors, nonEmpty(r.BrokerInitialRelay, "none"), nonEmpty(opts.DrainedRelayInstanceID, "none"))
		}
		brokerNote := fmt.Sprintf("broker_rpc_rps=%.1f/s; client_conc is driver goroutine concurrency (--rpc-concurrency); broker_session_conc is inbound in-flight high-water on the broker conduit session; relocation excusal applies ONLY when a planned drain was triggered with the broker on --drained-relay-id", r.Counts.BrokerRPCRPS)
		if unplannedBrokerLoss {
			brokerNote = "unplanned broker session loss or relocation outside a triggered drained-relay drain (must FAIL)"
		}
		bars = append(bars, BarResult{
			Name:      BarBrokerRPCErrors,
			Threshold: "== 0 (succeeded > 0, no unplanned broker loss)",
			Observed:  brokerObs,
			Value:     float64(r.Counts.BrokerRPCErrors),
			Unit:      "count",
			Required:  true,
			Evaluated: true,
			Pass:      r.Counts.BrokerRPCErrors == 0 && r.Counts.BrokerRPCSucceeded > 0 && !unplannedBrokerLoss,
			Note:      brokerNote,
		})

		// Always evaluate broker_session_concurrency against conduit.DefaultMaxConcurrentRPCs (128)
		// for BOTH high-water (>= 116) AND sustained time-weighted occupancy (>= 70%
		// of 100ms steady-state samples >= 116), so transient square-wave peaks or
		// lowered flags cannot vacuously pass.
		defaultTarget := conduit.DefaultMaxConcurrentRPCs
		minHW := int64(math.Ceil(0.9 * float64(defaultTarget)))
		concThreshold := fmt.Sprintf("hw >= %d && >= %.0f%% of 100ms samples >= %d", minHW, L6MinSustainedConcShare*100, minHW)
		concObs := fmt.Sprintf("hw=%d sustained=%.0f%% (%d/%d >= %d, p10=%d, p50=%d, client_conc=%d)",
			r.Counts.MaxConcurrentBrokerSessionRPCs,
			r.Counts.BrokerSessionConcSustainedShare*100,
			r.Counts.BrokerSessionConcAtTarget,
			r.Counts.BrokerSessionConcSamples,
			minHW,
			r.Counts.BrokerSessionConcP10,
			r.Counts.BrokerSessionConcP50,
			r.Counts.MaxConcurrentBrokerRPCs)
		if r.Counts.BrokerSessionConcRelocSkipped > 0 {
			concObs += fmt.Sprintf(" [reloc_skipped=%d]", r.Counts.BrokerSessionConcRelocSkipped)
		}
		switch {
		case r.Counts.MaxConcurrentBrokerSessionRPCs < minHW:
			bars = append(bars, BarResult{
				Name:      BarBrokerSessionConcurrency,
				Threshold: concThreshold,
				Observed:  concObs,
				Value:     float64(r.Counts.MaxConcurrentBrokerSessionRPCs),
				Unit:      "count",
				Required:  true,
				Evaluated: true,
				Pass:      false,
				Note:      "high-water inbound broker-session RPC concurrency below 90% of default MaxConcurrentRPCs (128)",
			})
		case r.Counts.BrokerSessionConcSamples == 0:
			bars = append(bars, BarResult{
				Name:      BarBrokerSessionConcurrency,
				Threshold: concThreshold,
				Observed:  fmt.Sprintf("hw=%d (sustained concurrency not sampled)", r.Counts.MaxConcurrentBrokerSessionRPCs),
				Value:     float64(r.Counts.MaxConcurrentBrokerSessionRPCs),
				Unit:      "count",
				Required:  true,
				Evaluated: false,
				Pass:      false,
				Note:      "100ms steady-state broker-session concurrency sampler did not record samples",
			})
		default:
			sustainedOK := r.Counts.BrokerSessionConcSustainedShare >= L6MinSustainedConcShare
			note := "evaluated against default MaxConcurrentRPCs=128 for both high-water and sustained 100ms steady-state occupancy"
			if !sustainedOK {
				note = fmt.Sprintf("sustained concurrency %.1f%% (%d/%d samples >= %d) is below %.0f%% floor (bursty/square-wave churn cannot pass on peak alone)",
					r.Counts.BrokerSessionConcSustainedShare*100, r.Counts.BrokerSessionConcAtTarget, r.Counts.BrokerSessionConcSamples, minHW, L6MinSustainedConcShare*100)
			}
			bars = append(bars, BarResult{
				Name:      BarBrokerSessionConcurrency,
				Threshold: concThreshold,
				Observed:  concObs,
				Value:     float64(r.Counts.MaxConcurrentBrokerSessionRPCs),
				Unit:      "count",
				Required:  true,
				Evaluated: true,
				Pass:      sustainedOK,
				Note:      note,
			})
		}
	}

	// 5. Aggregate session memory / hub RSS. Required in all L6 modes.
	switch {
	case r.Memory.SampleErrors > 0:
		bars = append(bars, BarResult{
			Name:      BarHubRSSPeak,
			Threshold: formatBudget(opts.MemoryBudgetBytes),
			Observed:  fmt.Sprintf("sample_errors=%d peak=%.1f MiB (source=%s, pids=%d)", r.Memory.SampleErrors, bytesMiB(r.Memory.PeakBytes), nonEmpty(r.Memory.Source, "unknown"), r.Memory.PIDCount),
			Value:     float64(r.Memory.PeakBytes),
			Unit:      "bytes",
			Required:  true,
			Evaluated: true,
			Pass:      false,
			Note:      "one or more hub RSS samples failed (e.g. unreadable non-drained PID)",
		})
	case opts.MemoryBudgetBytes > 0 && r.Memory.PeakBytes > 0:
		obs := fmt.Sprintf("%.1f MiB (source=%s", bytesMiB(r.Memory.PeakBytes), nonEmpty(r.Memory.Source, "unknown"))
		if len(r.Memory.PIDDetails) > 0 {
			obs += fmt.Sprintf(", pids=[%s]", strings.Join(r.Memory.PIDDetails, ","))
		} else if r.Memory.PIDCount > 0 {
			obs += fmt.Sprintf(", pids=%d", r.Memory.PIDCount)
		}
		if r.Memory.Cmd != "" {
			obs += fmt.Sprintf(", cmd=%q", r.Memory.Cmd)
		}
		if r.Memory.ExitedAfterDrainPID > 0 {
			obs += fmt.Sprintf(", exited_after_drain_pid=%d", r.Memory.ExitedAfterDrainPID)
		} else if r.Memory.ExitedAfterDrainPIDs > 0 {
			obs += fmt.Sprintf(", exited_after_drain=%d", r.Memory.ExitedAfterDrainPIDs)
		}
		if r.Memory.BudgetSource != "" {
			obs += fmt.Sprintf(", budget_source=%s", r.Memory.BudgetSource)
		}
		obs += ")"
		if r.Memory.PeakBytes > opts.MemoryBudgetBytes {
			bars = append(bars, BarResult{
				Name:      BarHubRSSPeak,
				Threshold: formatBudget(opts.MemoryBudgetBytes),
				Observed:  obs,
				Value:     float64(r.Memory.PeakBytes),
				Unit:      "bytes",
				Required:  true,
				Evaluated: true,
				Pass:      false,
			})
		} else if len(r.Memory.CommMismatches) > 0 {
			obs += fmt.Sprintf(" [hub_rss_comm_mismatch: %s]", strings.Join(r.Memory.CommMismatches, ", "))
			bars = append(bars, BarResult{
				Name:      BarHubRSSPeak,
				Threshold: formatBudget(opts.MemoryBudgetBytes),
				Observed:  obs,
				Value:     float64(r.Memory.PeakBytes),
				Unit:      "bytes",
				Required:  true,
				Evaluated: false,
				Pass:      false,
				Note:      "sampled PID /proc/<pid>/comm did not match configured hub binary name (--hub-rss-comm); non-waivable INCOMPLETE",
			})
		} else {
			bars = append(bars, BarResult{
				Name:      BarHubRSSPeak,
				Threshold: formatBudget(opts.MemoryBudgetBytes),
				Observed:  obs,
				Value:     float64(r.Memory.PeakBytes),
				Unit:      "bytes",
				Required:  true,
				Evaluated: true,
				Pass:      true,
			})
		}
	default:
		note := "no hub RSS sampler configured"
		if r.Memory.PeakBytes > 0 && opts.MemoryBudgetBytes <= 0 {
			note = "no --memory-budget-mb configured"
		}
		bars = append(bars, BarResult{
			Name:      BarHubRSSPeak,
			Threshold: formatBudget(opts.MemoryBudgetBytes),
			Observed:  "unevaluated",
			Value:     float64(r.Memory.PeakBytes),
			Unit:      "bytes",
			Required:  true,
			Evaluated: false,
			Pass:      false,
			Note:      note,
		})
	}

	// 5b. Stalled bulk TCP tunnel backpressure + liveness bar (L6a/b/c
	//     require one bulk tunnel stream with a stalled reader that stays alive
	//     through load end and resumes flowing when unblocked).
	//     - Disabled => INCOMPLETE (waivable)
	//     - Lost mid-run inside drain window => INCOMPLETE with lost_at (never silent PASS)
	//     - Lost mid-run outside drain window => FAIL with lost_at
	//     - Not filled / kept flowing / failed resume-flow liveness check => FAIL
	stalledThreshold := fmt.Sprintf("at_start >= %d && written <= at_start + %d && live_at_end", conduit.DefaultStreamWindow, conduit.DefaultStreamWindow)
	switch {
	case !res.StalledTunnelEnabled:
		bars = append(bars, BarResult{
			Name:      BarStalledTunnel,
			Threshold: stalledThreshold,
			Observed:  "unevaluated (stalled tunnel disabled)",
			Unit:      "bytes",
			Required:  true,
			Evaluated: false,
			Pass:      false,
			Note:      "stalled bulk TCP tunnel was disabled (--stalled-tunnel=false); non-waivable INCOMPLETE (keep --stalled-tunnel enabled for L6 runs)",
		})
	case res.StalledTunnelSetupErr != "":
		bars = append(bars, BarResult{
			Name:      BarStalledTunnel,
			Threshold: stalledThreshold,
			Observed:  fmt.Sprintf("unevaluated (%s)", res.StalledTunnelSetupErr),
			Unit:      "bytes",
			Required:  true,
			Evaluated: false,
			Pass:      false,
			Note:      "stalled tunnel could not open on any non-drained candidate agent (never falls back onto a draining hub)",
		})
	case !res.StalledTunnelLostAt.IsZero() && res.StalledTunnelLostInDrain:
		bars = append(bars, BarResult{
			Name:      BarStalledTunnel,
			Threshold: stalledThreshold,
			Observed:  fmt.Sprintf("at_start=%d written=%d lost_at=%s (drain_excused)", res.StalledBulkBytesAtStart, res.StalledBulkBytesWritten, r.Counts.StalledTunnelLostAt),
			Value:     float64(res.StalledBulkBytesWritten),
			Unit:      "bytes",
			Required:  true,
			Evaluated: false,
			Pass:      false,
			Note:      fmt.Sprintf("stalled tunnel producer exited during planned drain window at %s; reported INCOMPLETE (never PASS when stream did not survive load)", r.Counts.StalledTunnelLostAt),
		})
	case !res.StalledTunnelLostAt.IsZero():
		bars = append(bars, BarResult{
			Name:      BarStalledTunnel,
			Threshold: stalledThreshold,
			Observed:  fmt.Sprintf("at_start=%d written=%d lost_at=%s", res.StalledBulkBytesAtStart, res.StalledBulkBytesWritten, r.Counts.StalledTunnelLostAt),
			Value:     float64(res.StalledBulkBytesWritten),
			Unit:      "bytes",
			Required:  true,
			Evaluated: true,
			Pass:      false,
			Note:      fmt.Sprintf("stalled tunnel stream/session died mid-run before load end at %s", r.Counts.StalledTunnelLostAt),
		})
	default:
		filled := res.StalledBulkBytesAtStart >= conduit.DefaultStreamWindow
		stayedStalled := res.StalledBulkBytesWritten <= res.StalledBulkBytesAtStart+conduit.DefaultStreamWindow
		liveOK := !res.StalledTunnelLivenessChecked || res.StalledTunnelLiveAtEnd
		pass := filled && stayedStalled && liveOK
		note := fmt.Sprintf("stalled bulk TCP tunnel filled receive window, remained backpressured, and resumed flowing at load end (resumed_bytes=%d)", res.StalledTunnelResumedBytes)
		switch {
		case !filled:
			note = fmt.Sprintf("stalled tunnel only filled %d bytes (< DefaultStreamWindow %d)", res.StalledBulkBytesAtStart, conduit.DefaultStreamWindow)
		case !stayedStalled:
			note = fmt.Sprintf("stalled tunnel kept flowing (%d -> %d bytes, delta > 1 stream window)", res.StalledBulkBytesAtStart, res.StalledBulkBytesWritten)
		case !liveOK:
			note = fmt.Sprintf("stalled tunnel failed load-end liveness check: %s", nonEmpty(res.StalledTunnelLivenessErr, "stream did not resume flowing"))
		}
		bars = append(bars, BarResult{
			Name:      BarStalledTunnel,
			Threshold: stalledThreshold,
			Observed:  fmt.Sprintf("at_start=%d written=%d live_at_end=%t resumed=%d", res.StalledBulkBytesAtStart, res.StalledBulkBytesWritten, liveOK, res.StalledTunnelResumedBytes),
			Value:     float64(res.StalledBulkBytesWritten),
			Unit:      "bytes",
			Required:  true,
			Evaluated: true,
			Pass:      pass,
			Note:      note,
		})
	}

	// 5c. Flowing bulk TCP tunnel bar in ModePhase2 (L6a requires active bulk
	//     TCP traffic on a non-probe agent alongside PTY + stalled reader).
	if r.Mode == ModePhase2 {
		flowingThresh := fmt.Sprintf(">= %d bytes (%.1f MiB)", L6Phase2MinFlowingBulkBytes, bytesMiB(L6Phase2MinFlowingBulkBytes))
		switch {
		case !res.FlowingBulkEnabled:
			bars = append(bars, BarResult{
				Name:      BarFlowingBulkTCP,
				Threshold: flowingThresh,
				Observed:  "unevaluated (flowing bulk TCP tunnel not enabled)",
				Unit:      "bytes",
				Required:  true,
				Evaluated: false,
				Pass:      false,
				Note:      "L6a phase2 requires a continuously flowing bulk TCP tunnel on a non-probe agent; non-waivable INCOMPLETE",
			})
		case res.FlowingBulkErr != "":
			bars = append(bars, BarResult{
				Name:      BarFlowingBulkTCP,
				Threshold: flowingThresh,
				Observed:  fmt.Sprintf("bytes=%d (%.2f MB/s) err=%q", res.FlowingBulkBytesRead, r.Counts.FlowingBulkMBPS, res.FlowingBulkErr),
				Value:     float64(res.FlowingBulkBytesRead),
				Unit:      "bytes",
				Required:  true,
				Evaluated: true,
				Pass:      false,
				Note:      "flowing bulk TCP tunnel encountered an error",
			})
		default:
			pass := res.FlowingBulkBytesRead >= L6Phase2MinFlowingBulkBytes
			bars = append(bars, BarResult{
				Name:      BarFlowingBulkTCP,
				Threshold: flowingThresh,
				Observed:  fmt.Sprintf("%.2f MiB (%.2f MB/s, agent=%s)", bytesMiB(res.FlowingBulkBytesRead), r.Counts.FlowingBulkMBPS, nonEmpty(res.FlowingBulkAgentID, "unknown")),
				Value:     float64(res.FlowingBulkBytesRead),
				Unit:      "bytes",
				Required:  true,
				Evaluated: true,
				Pass:      pass,
				Note:      "continuously flowing bulk TCP tunnel on a non-probe, non-drained agent during L6a load window",
			})
		}
	}

	// 6. Planned drain 4503 observation: evaluates relay_restart, lower+upper
	//    deadline window [deadline-tol, deadline+tol], bounded pre-trigger
	//    accepted stream completion ON THE DRAINED RELAY, session reconnection,
	//    and replacement work.
	drainObs := fmt.Sprintf("relay_restart=%d other_4503=%d delay=%.0f..%.0fms accepted_ok=%t(relay=%s) replacement_work=%d reconnects=%d",
		r.Drain.RelayRestartCount, r.Drain.OtherCount, r.Drain.TriggerTo4503MinMS, r.Drain.TriggerTo4503MaxMS,
		r.Drain.AcceptedStreamFinished, nonEmpty(r.Drain.AcceptedStreamRelay, "none"), r.Drain.ReplacementWork, r.Drain.Reconnects)
	if !opts.ExpectDrain {
		bars = append(bars, BarResult{
			Name:      BarPlannedDrain4503,
			Threshold: ">= 1 relay_restart at deadline + accepted stream + reconnect + replacement",
			Observed:  drainObs,
			Value:     float64(r.Drain.RelayRestartCount),
			Unit:      "count",
			Required:  true,
			Evaluated: false,
			Pass:      false,
			Note:      "planned drain not enabled (--expect-drain not set)",
		})
	} else {
		hasTrigger := !res.DrainTriggeredAt.IsZero()
		hasDeadline := opts.DrainDeadline > 0
		tol := opts.DrainDeadlineTolerance
		if tol <= 0 {
			tol = 5 * time.Second
		}
		minBound := opts.DrainDeadline - tol
		if minBound < 0 {
			minBound = 0
		}
		maxBound := opts.DrainDeadline + tol
		r.Drain.DeadlineEvaluated = hasTrigger && hasDeadline && len(res.Drain4503Delays) > 0
		r.Drain.ReplacementEvaluated = hasTrigger

		switch {
		case r.Drain.RelayRestartCount < 1:
			bars = append(bars, BarResult{
				Name:      BarPlannedDrain4503,
				Threshold: fmt.Sprintf(">= 1 relay_restart in [%s, %s] + accepted stream + reconnect + replacement", minBound, maxBound),
				Observed:  drainObs,
				Value:     0,
				Unit:      "count",
				Required:  true,
				Evaluated: true,
				Pass:      false,
				Note:      "no 4503 relay_restart close observed",
			})
		case !hasTrigger || !hasDeadline || !res.DrainAcceptedStreamAttempted || !r.Drain.AcceptedStreamEstablished:
			note := "deadline/replacement clauses unmeasurable without --drain-cmd/--drain-after and --drain-deadline"
			obs := drainObs
			if hasTrigger && hasDeadline && !res.DrainAcceptedStreamAttempted {
				note = "bounded pre-trigger accepted-stream check was not attempted"
			} else if hasTrigger && hasDeadline && !r.Drain.AcceptedStreamEstablished {
				errDetail := nonEmpty(res.DrainAcceptedStreamErr, "stream did not establish before trigger")
				note = fmt.Sprintf("bounded pre-trigger accepted stream never established on relay %s: %s", nonEmpty(res.DrainAcceptedStreamRelay, "none"), errDetail)
				obs = fmt.Sprintf("%s accepted_err=%q", drainObs, errDetail)
			}
			bars = append(bars, BarResult{
				Name:      BarPlannedDrain4503,
				Threshold: fmt.Sprintf(">= 1 relay_restart in [%s, %s] + accepted stream + reconnect + replacement", minBound, maxBound),
				Observed:  obs,
				Value:     float64(r.Drain.RelayRestartCount),
				Unit:      "count",
				Required:  true,
				Evaluated: false,
				Pass:      false,
				Note:      note,
			})
		default:
			cp := append([]time.Duration(nil), res.Drain4503Delays...)
			slices.Sort(cp)
			var minDelay, maxDelay time.Duration
			hasDelays := len(cp) > 0
			if hasDelays {
				minDelay = cp[0]
				maxDelay = cp[len(cp)-1]
			}
			withinDeadline := hasDelays && minDelay >= minBound && maxDelay <= maxBound
			acceptedRelayOK := opts.DrainedRelayInstanceID == "" || res.DrainAcceptedStreamRelay == opts.DrainedRelayInstanceID
			acceptedOK := res.DrainAcceptedStreamFinished && acceptedRelayOK
			reconnected := r.Drain.Reconnects >= 1
			replacementOK := r.Drain.ReplacementWork >= 1
			pass := withinDeadline && acceptedOK && reconnected && replacementOK
			note := fmt.Sprintf("window=[%s, %s], accepted_ok=%t(relay=%s), reconnects=%d, replacement_work=%d", minBound, maxBound, acceptedOK, nonEmpty(res.DrainAcceptedStreamRelay, "none"), r.Drain.Reconnects, r.Drain.ReplacementWork)
			switch {
			case !hasDelays:
				note = "no 4503 close delay recorded after drain trigger"
			case minDelay < minBound:
				note = fmt.Sprintf("4503 close delay %.0fms arrived before deadline lower bound %s (immediate kill, not graceful drain)", durMS(minDelay), minBound)
			case maxDelay > maxBound:
				note = fmt.Sprintf("4503 close delay %.0fms exceeded deadline upper bound %s", durMS(maxDelay), maxBound)
			case !acceptedRelayOK:
				note = fmt.Sprintf("bounded accepted stream ran on relay %q, not drained relay %q", res.DrainAcceptedStreamRelay, opts.DrainedRelayInstanceID)
			case !res.DrainAcceptedStreamFinished:
				note = "bounded pre-trigger accepted stream failed to complete during drain window"
			case !reconnected:
				note = "no agent session re-admitted after drain trigger (reconnects == 0)"
			case !replacementOK:
				note = "no work succeeded on a re-admitted session or re-dialed PTY stream after drain trigger"
			}
			bars = append(bars, BarResult{
				Name:      BarPlannedDrain4503,
				Threshold: fmt.Sprintf(">= 1 relay_restart in [%s, %s] + accepted stream + reconnect + replacement", minBound, maxBound),
				Observed:  drainObs,
				Value:     float64(r.Drain.RelayRestartCount),
				Unit:      "count",
				Required:  true,
				Evaluated: true,
				Pass:      pass,
				Note:      note,
			})
		}
	}

	// 6b. Measured sub-clause: "planned drain refuses new streams on draining session".
	//     After OnDrainTrigger fires, while the accepted-stream agent's session is
	//     still pinned to the draining relay, the driver opens a new PTY stream to
	//     that agent through the LB and verifies the draining relay refuses it.
	switch {
	case !opts.ExpectDrain:
		bars = append(bars, BarResult{
			Name:      BarPlannedDrainRefusesNew,
			Threshold: "new stream open on draining session refused",
			Observed:  "unevaluated (planned drain not enabled)",
			Unit:      "count",
			Required:  true,
			Evaluated: false,
			Pass:      false,
			Note:      "planned drain not enabled (--expect-drain not set)",
		})
	case !res.DrainRefuseAttempted:
		bars = append(bars, BarResult{
			Name:      BarPlannedDrainRefusesNew,
			Threshold: "new stream open on draining session refused",
			Observed:  "unevaluated (drain refuse probe not attempted)",
			Unit:      "count",
			Required:  true,
			Evaluated: false,
			Pass:      false,
			Note:      "post-trigger new-stream refusal probe did not run (requires --drain-cmd and established pre-trigger accepted stream on --drained-relay-id)",
		})
	case res.DrainRefuseInconclusive:
		bars = append(bars, BarResult{
			Name:      BarPlannedDrainRefusesNew,
			Threshold: "new stream open on draining session refused (HTTP 503 from non-drained upstream or WS close 4503)",
			Observed:  fmt.Sprintf("inconclusive (agent=%s, detail=%q)", nonEmpty(res.DrainRefuseAgentID, "unknown"), res.DrainRefuseDetail),
			Value:     0,
			Unit:      "count",
			Required:  true,
			Evaluated: false,
			Pass:      false,
			Note:      "real user PTY stream probe saw only non-refusal errors (e.g. HTTP 500/502 or drained-upstream error); expected HTTP 503 from non-drained upstream or WS close 4503",
		})
	case res.DrainRefuseObserved:
		bars = append(bars, BarResult{
			Name:      BarPlannedDrainRefusesNew,
			Threshold: "new stream open on draining session refused",
			Observed:  fmt.Sprintf("refused=true (agent=%s, detail=%q)", nonEmpty(res.DrainRefuseAgentID, "unknown"), res.DrainRefuseDetail),
			Value:     1,
			Unit:      "count",
			Required:  true,
			Evaluated: true,
			Pass:      true,
			Note:      "real user PTY stream open through --hub-url to draining-session agent (after GoAway, before re-admission) was refused",
		})
	default:
		bars = append(bars, BarResult{
			Name:      BarPlannedDrainRefusesNew,
			Threshold: "new stream open on draining session refused",
			Observed:  fmt.Sprintf("refused=false (agent=%s, detail=%q)", nonEmpty(res.DrainRefuseAgentID, "unknown"), nonEmpty(res.DrainRefuseDetail, "new stream succeeded")),
			Value:     0,
			Unit:      "count",
			Required:  true,
			Evaluated: true,
			Pass:      false,
			Note:      "new PTY stream open to draining-session agent unexpectedly succeeded during planned drain",
		})
	}

	// 7. Single-mechanism post-pass for:
	//    (a) ModeDeliver relay-hop floor (>= 40% periodic & >= 4/10 large pre-drain),
	//    (b) ModeBrokerRPC relay-hop floor (verified LB-upstream->relay map, remote > 0 & local > 0 & >= 25%),
	//    (c) ModePhase2 cross-node agent split floor (>= 40%),
	//    (d) --drained-upstream mismatch against authenticated upstream->relay map, and
	//    (e) frozen L6 profile deviations across ALL load-dependent bars.
	//    Never downgrades a FAIL to INCOMPLETE; only turns otherwise-PASSing bars
	//    into non-waivable INCOMPLETE with the exact failing clause(s).
	if r.Mode == ModeDeliver {
		brokerUnpinned := opts.HubURL != "" && !opts.BrokerHubPinned
		var relayReason string
		if brokerUnpinned {
			relayReason = "broker_hub_url_not_pinned: relay-hop classification requires --broker-hub-url verified pinned to a single hub relay (distinct URL strings / LB aliases without single-relay verification are treated as unpinned)"
		} else {
			windowLabel := "full_run"
			periodicRemote := r.Counts.DeliveriesRemote
			periodicTotal := r.Counts.DeliveriesRemote + r.Counts.DeliveriesLocal
			periodicShare := r.Counts.DeliveriesRemoteShare
			largeRemote := r.Counts.LargeDeliveriesRemote
			largeTotal := r.Counts.LargeDeliveriesRemote + r.Counts.LargeDeliveriesLocal
			if !res.DrainTriggeredAt.IsZero() && (r.Counts.DeliveriesRemotePreDrain+r.Counts.DeliveriesLocalPreDrain) > 0 {
				windowLabel = "pre_drain"
				periodicRemote = r.Counts.DeliveriesRemotePreDrain
				periodicTotal = r.Counts.DeliveriesRemotePreDrain + r.Counts.DeliveriesLocalPreDrain
				periodicShare = r.Counts.DeliveriesRemoteSharePreDrain
				largeRemote = r.Counts.LargeDeliveriesRemotePreDrain
				largeTotal = r.Counts.LargeDeliveriesRemotePreDrain + r.Counts.LargeDeliveriesLocalPreDrain
			}
			var failingClauses []string
			if periodicTotal == 0 || periodicShare < L6MinRemotePeriodicShare {
				failingClauses = append(failingClauses, fmt.Sprintf("periodic_remote=%d/%d (%.1f%% < %.0f%%)",
					periodicRemote, periodicTotal, periodicShare*100, L6MinRemotePeriodicShare*100))
			}
			if largeRemote < L6MinRemoteLargeCount {
				failingClauses = append(failingClauses, fmt.Sprintf("large_remote=%d/%d (need >= %d)",
					largeRemote, largeTotal, L6MinRemoteLargeCount))
			}
			if len(failingClauses) > 0 {
				relayReason = fmt.Sprintf("relay_hop_floor_not_met(%s): %s", windowLabel, strings.Join(failingClauses, ", "))
			}
		}
		if relayReason != "" {
			for i := range bars {
				b := &bars[i]
				if b.Evaluated && b.Pass && (b.Name == BarDeliverPasteP99 || b.Name == BarSendToReceiptMax || b.Name == BarCombinedDeliver || b.Name == BarDeliverCallP99Added) {
					b.Evaluated = false
					b.Pass = false
					b.Waivable = false
					b.Observed += " [" + relayReason + "]"
					if b.Note != "" {
						b.Note += "; "
					}
					b.Note += relayReason
				}
			}
		}
	}

	if r.Mode == ModeBrokerRPC {
		windowLabel := "full_run"
		rpcRemote := r.Counts.BrokerRPCsRemote
		rpcLocal := r.Counts.BrokerRPCsLocal
		rpcTotal := rpcRemote + rpcLocal
		rpcShare := r.Counts.BrokerRPCsRemoteShare
		if !res.DrainTriggeredAt.IsZero() && (r.Counts.BrokerRPCsRemotePreDrain+r.Counts.BrokerRPCsLocalPreDrain) > 0 {
			windowLabel = "pre_drain"
			rpcRemote = r.Counts.BrokerRPCsRemotePreDrain
			rpcLocal = r.Counts.BrokerRPCsLocalPreDrain
			rpcTotal = rpcRemote + rpcLocal
			rpcShare = r.Counts.BrokerRPCsRemoteSharePreDrain
		}
		var brokerRelayReason string
		switch {
		case r.Counts.BrokerRPCsUnmapped > 0:
			brokerRelayReason = fmt.Sprintf("broker_rpc_unmapped_upstreams=%d: verified LB-upstream->relay mapping (or --broker-upstream) required", r.Counts.BrokerRPCsUnmapped)
		case rpcTotal == 0:
			brokerRelayReason = fmt.Sprintf("broker_rpc_relay_hop_floor_not_met(%s): remote=0/0 (missing X-Cdt-Upstream response header or broker relay ID)", windowLabel)
		case rpcRemote == 0 || rpcLocal == 0:
			brokerRelayReason = fmt.Sprintf("broker_rpc_relay_hop_floor_not_met(%s): remote=%d local=%d (both remote > 0 and local > 0 required to prove verified LB split)", windowLabel, rpcRemote, rpcLocal)
		case rpcShare < L6MinBrokerRPCRemoteShare:
			brokerRelayReason = fmt.Sprintf("broker_rpc_relay_hop_floor_not_met(%s): remote=%d/%d (%.1f%% < %.0f%%)", windowLabel, rpcRemote, rpcTotal, rpcShare*100, L6MinBrokerRPCRemoteShare*100)
		}
		if brokerRelayReason != "" {
			for i := range bars {
				b := &bars[i]
				if b.Evaluated && b.Pass && (b.Name == BarBrokerRPCErrors || b.Name == BarBrokerSessionConcurrency) {
					b.Evaluated = false
					b.Pass = false
					b.Waivable = false
					b.Observed += " [" + brokerRelayReason + "]"
					if b.Note != "" {
						b.Note += "; "
					}
					b.Note += brokerRelayReason
				}
			}
		}
	}

	if r.Mode == ModePhase2 {
		if len(r.Counts.Phase2AgentsByRelay) > 0 && r.Counts.Phase2CrossNodeShare < L6Phase2MinCrossNodeShare {
			phase2Reason := fmt.Sprintf("phase2_cross_node_floor_not_met: cross_node_share=%.1f%% < %.0f%% (by_relay=%v)",
				r.Counts.Phase2CrossNodeShare*100, L6Phase2MinCrossNodeShare*100, r.Counts.Phase2AgentsByRelay)
			for i := range bars {
				b := &bars[i]
				if b.Evaluated && b.Pass && (b.Name == BarControlP99Added || b.Name == BarSessionStall || b.Name == BarFlowingBulkTCP) {
					b.Evaluated = false
					b.Pass = false
					b.Waivable = false
					b.Observed += " [" + phase2Reason + "]"
					if b.Note != "" {
						b.Note += "; "
					}
					b.Note += phase2Reason
				}
			}
		}
	}

	if res.DrainedUpstreamMismatch != "" {
		for i := range bars {
			b := &bars[i]
			if b.Evaluated && b.Pass && (b.Name == BarPlannedDrain4503 || b.Name == BarPlannedDrainRefusesNew || b.Name == BarControlP99Added || b.Name == BarSessionStall || b.Name == BarBrokerRPCErrors || b.Name == BarDeliverErrors) {
				b.Evaluated = false
				b.Pass = false
				b.Waivable = false
				b.Observed += " [drained_upstream_mismatch: " + res.DrainedUpstreamMismatch + "]"
				if b.Note != "" {
					b.Note += "; "
				}
				b.Note += "drained_upstream_mismatch: " + res.DrainedUpstreamMismatch
			}
		}
	}

	// Global profile-deviation gate: whenever ANY frozen L6 profile deviation
	// exists, mark every load-dependent bar that would otherwise PASS as
	// non-waivable INCOMPLETE (never downgrading a FAIL) so weakened runs
	// cannot produce per-bar PASS citations.
	allDevs := r.Workload.ProfileDeviations
	for i := range bars {
		b := &bars[i]
		if !b.Evaluated || !b.Pass {
			continue
		}
		devs := devsByBar[b.Name]
		if len(devs) == 0 && len(allDevs) > 0 && IsLoadDependentBar(b.Name) {
			devs = allDevs
		}
		if len(devs) > 0 {
			label := "profile_deviations: " + strings.Join(devs, ", ")
			b.Evaluated = false
			b.Pass = false
			b.Waivable = false
			b.Observed += " [" + label + "]"
			if b.Note != "" {
				b.Note += "; "
			}
			b.Note += label
		}
	}

	return bars
}

func bytesMiB(b int64) float64 {
	return float64(b) / (1024 * 1024)
}

func formatBudget(b int64) string {
	if b <= 0 {
		return "configured budget"
	}
	return fmt.Sprintf("<= %.1f MiB", bytesMiB(b))
}

func nonEmpty(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// FormatTable renders a concise human-readable summary table of r.
func FormatTable(r Report) string {
	var sb strings.Builder
	verdict := r.Verdict
	if verdict == "" {
		if r.Pass {
			verdict = VerdictPass
		} else {
			verdict = VerdictFail
		}
	}
	verdictLabel := verdict
	if verdict == VerdictPassWithWaivers && len(r.WaivedClauses) > 0 {
		names := make([]string, len(r.WaivedClauses))
		for i, w := range r.WaivedClauses {
			names[i] = w.Bar
		}
		verdictLabel = fmt.Sprintf("%s (waived: %s)", verdict, strings.Join(names, ","))
	}
	meta := ""
	if r.BrokerInitialRelay != "" || r.BrokerCurrentRelay != "" {
		meta += fmt.Sprintf(" broker_relay=%s->%s(reconn=%d)", nonEmpty(r.BrokerInitialRelay, "none"), nonEmpty(r.BrokerCurrentRelay, "none"), r.BrokerReconnects)
	}
	if r.Workload.DrainedRelayID != "" || r.Workload.DrainedUpstream != "" {
		meta += fmt.Sprintf(" drained=%s/%s", nonEmpty(r.Workload.DrainedUpstream, "none"), nonEmpty(r.Workload.DrainedRelayID, "none"))
	}
	if r.Workload.BrokerUpstream != "" {
		meta += fmt.Sprintf(" broker_upstream=%s", r.Workload.BrokerUpstream)
	}
	if r.Provenance.CandidateSHA != "" {
		meta += fmt.Sprintf(" candidate_sha=%s", r.Provenance.CandidateSHA)
		if r.Provenance.Mismatch {
			meta += "(MISMATCH)"
		} else if r.Provenance.BuildRevisionSource == "unavailable" || strings.TrimSpace(r.Provenance.BuildRevision) == "" {
			meta += "(UNVERIFIED:build_revision_source=unavailable)"
		}
	}
	fmt.Fprintf(&sb, "C19 Load Report [%s] mode=%s run_tag=%s agents=%d duration=%dms client_rpc_conc=%d broker_session_rpc_conc=%d%s\n",
		verdictLabel, r.Mode, r.RunTag, r.AgentCount, r.DurationMS, r.Counts.MaxConcurrentBrokerRPCs, r.Counts.MaxConcurrentBrokerSessionRPCs, meta)
	tw := tabwriter.NewWriter(&sb, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "BAR\tTHRESHOLD\tOBSERVED\tSTATUS")
	for _, b := range r.Bars {
		var status string
		switch {
		case !b.Evaluated && b.Waived:
			status = "WAIVED"
		case !b.Evaluated && b.Required:
			status = "INCOMPLETE"
		case !b.Evaluated:
			status = "UNEVALUATED"
		case b.Pass:
			status = "PASS"
		default:
			status = "FAIL"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", b.Name, b.Threshold, b.Observed, status)
	}
	_ = tw.Flush()
	if r.FirstError != "" {
		fmt.Fprintf(&sb, "First error: %s\n", r.FirstError)
	}
	return sb.String()
}
