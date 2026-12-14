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
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeBaselineSamples(n int, d time.Duration) []time.Duration {
	out := make([]time.Duration, n)
	for i := range out {
		out[i] = d
	}
	return out
}

func healthyDeliverResult() (*Result, EvalOptions) {
	now := time.Now()
	res := &Result{
		Mode:                           ModeDeliver,
		Duration:                       45 * time.Second,
		DeliverInterval:                2 * time.Second,
		AgentCount:                     50,
		ExpectedLargeBodyCount:         10,
		ExtraSubmits:                   2,
		ExtraSubmitDelay:               300 * time.Millisecond,
		ControlProbeRate:               4.0,
		ExpectedBrokerRPCConcurrency:   128,
		EffectiveMaxConcurrentRPCs:     128,
		BrokerRPCEnabled:               true,
		DeliverAttempts:                1135,
		DeliverPeriodicAttempts:        1125,
		DeliverSucceeded:               1135,
		DeliveriesRemote:               560,
		DeliveriesLocal:                565,
		LargeDeliveriesRemote:          5,
		LargeDeliveriesLocal:           5,
		LargeBodySucceeded:             10,
		LargeBodyMinBytesObserved:      509000,
		LargeBodyMaxBytesObserved:      511000,
		BrokerRPCSucceeded:             500,
		ControlProbeSucceeded:          120,
		PTYEchoSucceeded:               40,
		MaxConcurrentBrokerRPCs:        128,
		MaxConcurrentBrokerSessionRPCs: 128,
		BrokerSessionConcSamples:       200,
		BrokerSessionConcAtTarget:      190,
		BrokerSessionConcP10:           118,
		BrokerSessionConcP50:           121,
		BaselineControlLatencies:       makeBaselineSamples(30, 5*time.Millisecond),
		LoadControlLatencies:           makeBaselineSamples(180, 9*time.Millisecond),
		DeliverBaselineConcurrency:     1,
		BaselineDeliverCallLatencies:   makeBaselineSamples(30, 605*time.Millisecond),
		LoadDeliverCallLatencies:       makeBaselineSamples(100, 620*time.Millisecond),
		LoadDeliverCallRegular:         makeBaselineSamples(90, 615*time.Millisecond),
		LoadDeliverCall512K:            makeBaselineSamples(10, 650*time.Millisecond),
		DeliverPasteLatencies:          []time.Duration{700 * time.Millisecond},
		LargePasteLatencies: []time.Duration{
			time.Second, time.Second, time.Second, time.Second, time.Second,
			time.Second, time.Second, time.Second, time.Second, time.Second,
		},
		SendToReceiptDelays:            []time.Duration{500 * time.Millisecond},
		CombinedDeliverLatencies:       []time.Duration{1500 * time.Millisecond},
		PeakMemoryBytes:                256 * 1024 * 1024,
		MemorySource:                   "proc_hub_pids",
		MemoryPIDCount:                 2,
		BrokerInitialRelay:             "hub-a",
		BrokerCurrentRelay:             "hub-a",
		DrainTriggeredAt:               now.Add(-35 * time.Second),
		Drain4503Count:                 2,
		Drain4503RelayRestartCount:     2,
		Drain4503Delays:                []time.Duration{12500 * time.Millisecond},
		DrainAcceptedStreamAttempted:   true,
		DrainAcceptedStreamEstablished: true,
		DrainAcceptedStreamFinished:    true,
		DrainAcceptedStreamRelay:       "hub-b",
		DrainRefuseAttempted:           true,
		DrainRefuseObserved:            true,
		DrainRefuseAgentID:             "a1",
		DrainRefuseDetail:              "http 503",
		PostDrainWorkSucceeded:         10,
		PostDrainReplacementWork:       4,
		SessionReconnections:           2,
		StalledTunnelEnabled:           true,
		StalledBulkBytesAtStart:        256 * 1024,
		StalledBulkBytesWritten:        256 * 1024,
		StalledTunnelLivenessChecked:   true,
		StalledTunnelLiveAtEnd:         true,
		StalledTunnelResumedBytes:      320 * 1024,
	}
	opts := EvalOptions{
		HubURL:                 "https://lb.test",
		BrokerHubURL:           "https://hub-a.test",
		BrokerHubPinned:        true,
		MemoryBudgetBytes:      512 * 1024 * 1024,
		ExpectDrain:            true,
		HubShutdownGrace:       15 * time.Second,
		DrainDeadline:          13 * time.Second,
		DrainDeadlineTolerance: 5 * time.Second,
		DrainedRelayInstanceID: "hub-b",
		DrainedUpstream:        "hub-b",
		MessageRowsCreated:     1455,
		MessagePOSTAttempts:    1455,
		PGRowsChecked:          true,
		PGRowsTotal:            1455,
		PGRowsDelivered:        1455,
		PGStateBreakdown:       map[string]int64{"delivered:delivered": 1455},
		AllowUnevaluated:       []string{BarRotateTokenMix},
		CandidateSHA:           "c91627855dbffde889053aa49f3c0f0b5397c7fc",
		BuildProvenance: &Provenance{
			BuildRevision:       "c91627855dbffde889053aa49f3c0f0b5397c7fc",
			BuildRevisionSource: "vcs",
			BuildVCSRevision:    "c91627855dbffde889053aa49f3c0f0b5397c7fc",
		},
	}
	return res, opts
}

// TestAdversarial_DegradedInputsNeverPass verifies that every pass bar in
// hack/conduit-c19/BARS.md catches degraded inputs and yields FAIL or
// INCOMPLETE (never PASS).
func TestAdversarial_DegradedInputsNeverPass(t *testing.T) {
	// Baseline sanity check: healthy deliver inputs with rotate_token_mix
	// waived must yield PASS_WITH_WAIVERS (never plain PASS).
	baseRes, baseOpts := healthyDeliverResult()
	baseRep := BuildReport(baseRes, baseOpts)
	require.Equal(t, VerdictPassWithWaivers, baseRep.Verdict, "healthy deliver baseline with waived rotate_token_mix must yield PASS_WITH_WAIVERS:\n%s", FormatTable(baseRep))
	require.Len(t, baseRep.WaivedClauses, 1)
	require.Equal(t, BarRotateTokenMix, baseRep.WaivedClauses[0].Bar)

	cases := []struct {
		name        string
		wantVerdict string // VerdictFail or VerdictIncomplete
		degrade     func(res *Result, opts *EvalOptions)
	}{
		{
			name:        "baseline_control_probe_errors",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.BaselineControlErrors = 1
			},
		},
		{
			name:        "control_probe_errors_dropped_behind_fast_successes",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.ControlProbeSucceeded = 2
				res.ControlProbeErrors = 118
				res.LoadControlLatencies = []time.Duration{7 * time.Millisecond, 8 * time.Millisecond}
			},
		},
		{
			name:        "pty_echo_errors_during_load",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.PTYEchoSucceeded = 10
				res.PTYEchoErrors = 40
			},
		},
		{
			name:        "session_stall_zero_attempts_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				res.BaselineControlLatencies = nil
				res.LoadControlLatencies = nil
				res.ControlProbeSucceeded = 0
				res.PTYEchoSucceeded = 0
			},
		},
		{
			name:        "control_probe_missing_load_samples",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				res.LoadControlLatencies = nil
			},
		},
		{
			name:        "control_probe_missing_baseline_samples",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				res.BaselineControlLatencies = nil
			},
		},
		{
			name:        "control_p99_added_at_or_above_100ms",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.LoadControlLatencies = []time.Duration{106 * time.Millisecond}
			},
		},
		{
			name:        "http_429_direct_deliver",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.Deliver429s = 1
				res.Total429s = 1
			},
		},
		{
			name:        "http_429_broker_session_surfaced_as_502",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.BrokerRPC429s = 1
				res.Total429s = 1
			},
		},
		{
			name:        "http_429_retried_in_flusher_hidden_behind_200",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.FlusherDeliver429s = 1
			},
		},
		{
			name:        "deliver_paste_512k_unrecorded_payload_size",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.LargeBodyMinBytesObserved = 0
				res.LargeBodyMaxBytesObserved = 0
			},
		},
		{
			name:        "deliver_paste_512k_undersized_payload",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.LargeBodyMinBytesObserved = 100 * 1024
				res.LargeBodyMaxBytesObserved = 100 * 1024
			},
		},
		{
			name:        "deliver_paste_512k_zero_samples",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.LargePasteLatencies = nil
			},
		},
		{
			name:        "deliver_paste_512k_fewer_than_expected",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.LargePasteLatencies = []time.Duration{time.Second, time.Second}
			},
		},
		{
			name:        "deliver_paste_512k_nearest_rank_p99_exceeds_8s",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.LargePasteLatencies[9] = 9 * time.Second
			},
		},
		{
			name:        "deliver_paste_512k_large_body_error",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.LargeBodyErrors = 1
				res.DeliverErrors = 1
			},
		},
		{
			name:        "send_to_receipt_zero_samples",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.SendToReceiptDelays = nil
			},
		},
		{
			name:        "send_to_receipt_exceeds_10s",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.SendToReceiptDelays = []time.Duration{10500 * time.Millisecond}
			},
		},
		{
			name:        "combined_deliver_zero_samples",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.CombinedDeliverLatencies = nil
			},
		},
		{
			name:        "combined_deliver_at_or_above_18s",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.CombinedDeliverLatencies = []time.Duration{18 * time.Second}
			},
		},
		{
			name:        "deliver_non_delivered_outcome",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.DeliverNonDelivered = 1
			},
		},
		{
			name:        "deliver_zero_succeeded",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.DeliverSucceeded = 0
			},
		},
		{
			name:        "offered_load_closed_loop_slowdown",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.DeliverAttempts = 20
				res.DeliverPeriodicAttempts = 10
				res.DeliverSucceeded = 20
			},
		},
		{
			name:        "offered_load_large_bodies_cannot_inflate_periodic_rate",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.DeliverAttempts = 750
				res.DeliverPeriodicAttempts = 600 // < 90% of 750 = 675
			},
		},
		{
			name:        "pg_rows_delivered_unwaived_without_dsn_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(_ *Result, opts *EvalOptions) {
				opts.PGRowsChecked = false
			},
		},
		{
			name:        "pg_rows_delivered_row_not_delivered_fails_despite_200_http",
			wantVerdict: VerdictFail,
			degrade: func(_ *Result, opts *EvalOptions) {
				opts.PGRowsDelivered = opts.MessageRowsCreated - 1
			},
		},
		{
			name:        "pg_rows_delivered_query_error_fails",
			wantVerdict: VerdictFail,
			degrade: func(_ *Result, opts *EvalOptions) {
				opts.PGRowsQueryErr = "connection refused"
			},
		},
		{
			name:        "broker_rpc_error_nonzero",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.BrokerRPCErrors = 1
			},
		},
		{
			name:        "broker_rpc_zero_succeeded",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.BrokerRPCSucceeded = 0
			},
		},
		{
			name:        "broker_session_concurrency_vacuous_latency_zero",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.MaxConcurrentBrokerSessionRPCs = 1
			},
		},
		{
			name:        "rotate_token_mix_unwaived",
			wantVerdict: VerdictIncomplete,
			degrade: func(_ *Result, opts *EvalOptions) {
				opts.AllowUnevaluated = nil
			},
		},
		{
			name:        "rotate_token_mix_exercised_with_error",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, opts *EvalOptions) {
				opts.AllowUnevaluated = nil
				res.ExpectedRotateTokenCount = 5
				res.RotateTokenSucceeded = 4
				res.RotateTokenErrors = 1
			},
		},
		{
			name:        "hub_rss_over_budget",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.PeakMemoryBytes = 600 * 1024 * 1024
			},
		},
		{
			name:        "hub_rss_unreadable_non_drained_pid",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.MemorySampleErrors = 1
			},
		},
		{
			name:        "hub_rss_missing_sampler_or_budget",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, opts *EvalOptions) {
				res.PeakMemoryBytes = 0
				opts.MemoryBudgetBytes = 0
			},
		},
		{
			name:        "planned_drain_zero_readmitted_sessions",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.SessionReconnections = 0
				res.PostDrainWorkSucceeded = 50
				res.PostDrainReplacementWork = 0
			},
		},
		{
			name:        "planned_drain_reconnected_but_zero_replacement_work",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.SessionReconnections = 2
				res.PostDrainWorkSucceeded = 50
				res.PostDrainReplacementWork = 0
			},
		},
		{
			name:        "planned_drain_4503_exceeds_deadline",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.Drain4503Delays = []time.Duration{40 * time.Second}
			},
		},
		{
			name:        "planned_drain_only_non_relay_restart_4503",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.Drain4503RelayRestartCount = 0
				res.Drain4503OtherCount = 2
			},
		},
		{
			name:        "planned_drain_immediate_kill_before_deadline",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.Drain4503Delays = []time.Duration{100 * time.Millisecond}
			},
		},
		{
			name:        "planned_drain_accepted_stream_failed_during_drain",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.DrainAcceptedStreamEstablished = true
				res.DrainAcceptedStreamFinished = false
			},
		},
		{
			name:        "planned_drain_accepted_stream_never_established_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				res.DrainAcceptedStreamAttempted = true
				res.DrainAcceptedStreamEstablished = false
				res.DrainAcceptedStreamFinished = false
				res.DrainAcceptedStreamErr = "dial accepted stream PTY (HTTP 503, upstream=\"hub-b\"): websocket: bad handshake"
			},
		},
		{
			name:        "planned_drain_accepted_stream_not_attempted_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				res.DrainAcceptedStreamAttempted = false
				res.DrainAcceptedStreamFinished = false
			},
		},
		{
			name:        "planned_drain_refuses_new_streams_not_attempted_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				res.DrainRefuseAttempted = false
				res.DrainRefuseObserved = false
			},
		},
		{
			name:        "planned_drain_refuses_new_streams_accepted_during_drain_fails",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.DrainRefuseAttempted = true
				res.DrainRefuseObserved = false
				res.DrainRefuseDetail = "new stream open unexpectedly succeeded on draining session"
			},
		},
		{
			name:        "deliver_baseline_concurrent_is_non_waivable_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, opts *EvalOptions) {
				res.DeliverBaselineConcurrency = 15
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarDeliverCallP99Added)
			},
		},
		{
			name:        "drained_upstream_mismatch_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				res.DrainedUpstreamMismatch = `drained_upstream "hub-a" maps to "hub-a", expected drained_relay_id "hub-b"`
			},
		},
		{
			name:        "unplanned_broker_relocation_on_surviving_hub_fails",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				// Broker is pinned to surviving hub-a while hub-b drains: any
				// broker reconnect or relocation error MUST FAIL.
				res.BrokerInitialRelay = "hub-a"
				res.BrokerReconnects = 1
				res.BrokerRelocationErrors = 5
			},
		},
		{
			name:        "pg_waiver_free_text_only_without_numeric_counts_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(_ *Result, opts *EvalOptions) {
				opts.PGRowsChecked = false
				opts.PGWaiverReason = "x"
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarPGRowsDelivered)
			},
		},
		{
			name:        "pg_waiver_external_shortfall_fails",
			wantVerdict: VerdictFail,
			degrade: func(_ *Result, opts *EvalOptions) {
				opts.PGRowsChecked = false
				opts.PGWaiverReason = "checked via psql"
				opts.PGExternalFound = 1455
				opts.PGExternalDelivered = 1454
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarPGRowsDelivered)
			},
		},
		{
			name:        "deliver_relay_hop_periodic_39pct_below_40pct_floor_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				res.DeliveriesRemote = 390
				res.DeliveriesLocal = 610
			},
		},
		{
			name:        "deliver_relay_hop_large_3_of_10_below_4_floor_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				res.LargeDeliveriesRemote = 3
				res.LargeDeliveriesLocal = 7
			},
		},
		{
			name:        "hub_rss_comm_mismatch_is_non_waivable_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, opts *EvalOptions) {
				res.MemoryCommMismatches = []string{`pid=1234 comm="sleep" want=[scion]`}
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarHubRSSPeak)
			},
		},
		{
			name:        "broker_session_concurrency_low_rpc_concurrency_vs_default_128",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.ExpectedBrokerRPCConcurrency = 4
				res.MaxConcurrentBrokerRPCs = 4
				res.MaxConcurrentBrokerSessionRPCs = 4
			},
		},
		{
			name:        "http_429_non_default_max_concurrent_rpcs_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				res.EffectiveMaxConcurrentRPCs = 1000
			},
		},
		{
			name:        "send_to_receipt_clamped_negative_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				res.SendToReceiptClamped = 1
			},
		},
		{
			name:        "drain_window_surviving_hub_probe_error_not_excused",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				// errors on agents owned by the surviving hub ("hub-a")
				// during the drain of "hub-b" must NEVER be excused.
				if ShouldExcuseDrainError(true, "hub-a", "hub-b") {
					res.DrainExcusedControlErrors = 1
				} else {
					res.ControlProbeErrors = 1
				}
			},
		},
		{
			name:        "stalled_tunnel_reader_never_stalled_fails",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.StalledTunnelEnabled = true
				res.StalledBulkBytesAtStart = 256 * 1024
				res.StalledBulkBytesWritten = 256*1024 + 10*256*1024
			},
		},
		{
			name:        "stalled_tunnel_disabled_unwaived_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				res.StalledTunnelEnabled = false
				res.StalledBulkBytesAtStart = 0
				res.StalledBulkBytesWritten = 0
			},
		},
		{
			name:        "pg_rows_delivered_unrecorded_failed_row_from_504_fails",
			wantVerdict: VerdictFail,
			degrade: func(_ *Result, opts *EvalOptions) {
				opts.MessageRowsCreated = 100
				opts.MessagePOSTAttempts = 107
				opts.PGRowsTotal = 107
				opts.PGRowsDelivered = 100
			},
		},
		{
			name:        "pg_rows_delivered_fewer_found_than_post_attempts_fails",
			wantVerdict: VerdictFail,
			degrade: func(_ *Result, opts *EvalOptions) {
				opts.MessageRowsCreated = 100
				opts.MessagePOSTAttempts = 107
				opts.PGRowsTotal = 100
				opts.PGRowsDelivered = 100
			},
		},
		{
			name:        "pty_non_4503_close_1011_primary_stream_fails",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.PTYCloseEvents = []PTYCloseEvent{{Code: 1011, Reason: "boom", Stream: "primary", Excused: false}}
			},
		},
		{
			name:        "pty_close_on_replacement_stream_fails",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.PTYCloseEvents = []PTYCloseEvent{{Code: 4503, Reason: "relay_restart", Stream: "replacement", Excused: false}}
			},
		},
		{
			name:        "drain_window_surviving_upstream_header_not_excused",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				// Even if the agent's session is on hub-b, an HTTP/WS error
				// served by surviving upstream hub-a MUST NOT be excused.
				errFromHubA := &HTTPStatusError{Status: 502, Upstream: "hub-a"}
				if ShouldExcuseServingNodeError(true, errFromHubA, "hub-b", "hub-b", "hub-b") {
					res.DrainExcusedControlErrors = 1
				} else {
					res.ControlProbeErrors = 1
				}
			},
		},
		{
			name:        "planned_drain_accepted_stream_on_non_draining_relay_fails",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.DrainAcceptedStreamRelay = "hub-a"
			},
		},
		{
			name:        "planned_drain_missing_trigger_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				res.DrainTriggeredAt = time.Time{}
			},
		},
		{
			name:        "planned_drain_empty_delays_no_panic_fails",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				// relay_restart >= 1 with empty Drain4503Delays must not panic.
				res.Drain4503Delays = nil
			},
		},
		{
			name:        "planned_drain_broker_rpc_only_post_drain_no_agent_replacement_fails",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				// Post-drain work from broker RPCs alone does NOT count as
				// agent replacement work; replacement_work == 0 must FAIL.
				res.PostDrainWorkSucceeded = 2500
				res.PostDrainReplacementWork = 0
			},
		},
		{
			name:        "control_probe_load_n_below_90_pct_floor_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, opts *EvalOptions) {
				res.LoadControlLatencies = makeBaselineSamples(100, 9*time.Millisecond)
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarControlP99Added)
			},
		},
		{
			name:        "deliver_call_p99_regressed_while_pty_probe_fast_fails",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				// PTY control probe remains fast (4ms added), but /deliver RPC
				// p99 regresses by 145ms (>= 100ms) -> must FAIL.
				res.LoadDeliverCallLatencies = makeBaselineSamples(100, 750*time.Millisecond)
			},
		},
		{
			name:        "deliver_call_missing_baseline_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, opts *EvalOptions) {
				res.BaselineDeliverCallLatencies = nil
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarDeliverCallP99Added)
			},
		},
		{
			name:        "deliver_call_baseline_error_fails",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.BaselineDeliverCallErrors = 1
			},
		},
		{
			name:        "drain_deadline_shorter_than_frozen_profile_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, opts *EvalOptions) {
				opts.HubShutdownGrace = 4 * time.Second
				opts.DrainDeadline = 2 * time.Second
				opts.DrainDeadlineTolerance = 1 * time.Second
				res.Drain4503Delays = []time.Duration{2 * time.Second}
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarPlannedDrain4503)
			},
		},
		{
			name:        "drain_deadline_mismatched_with_grace_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, opts *EvalOptions) {
				opts.HubShutdownGrace = 15 * time.Second
				opts.DrainDeadline = 10 * time.Second
				res.Drain4503Delays = []time.Duration{10 * time.Second}
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarPlannedDrain4503)
			},
		},
		{
			name:        "pg_row_stranded_dispatched_with_flusher_exhausted_fails",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, opts *EvalOptions) {
				opts.PGRowsDelivered = 1454
				opts.PGStateBreakdown = map[string]int64{"delivered:delivered": 1454, "dispatched": 1}
				opts.PGNonDeliveredIDs = []string{"msg-1(dispatched)"}
				res.FlusherNotReachedExhausted = 1
				res.FlusherNotReachedDetails = []string{"agent=a1 status=503 outcome=not_reached ids=1"}
			},
		},
		{
			name:        "pg_row_stranded_partial_fails",
			wantVerdict: VerdictFail,
			degrade: func(_ *Result, opts *EvalOptions) {
				opts.PGRowsDelivered = 1454
				opts.PGStateBreakdown = map[string]int64{"delivered:delivered": 1454, "partial:timeout": 1}
				opts.PGNonDeliveredIDs = []string{"msg-2(partial:timeout)"}
			},
		},
		{
			name:        "broker_rpc_headerless_error_on_surviving_broker_not_excused",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				// Even if agent seq%N sits on hub-b, a header-less broker
				// RPC error when the broker's session is on surviving hub-a
				// MUST NOT be excused.
				if ShouldExcuseServingNodeError(true, context.DeadlineExceeded, "hub-a", "hub-b", "hub-b") {
					res.DrainExcusedBrokerRPCErrors = 1
				} else {
					res.BrokerRPCErrors = 1
				}
			},
		},
		{
			name:        "pty_headerless_replacement_redial_failure_not_excused",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				// A header-less PTY replacement re-dial failure inside the
				// drain window passes empty agentRelayID and MUST NOT be excused.
				if ShouldExcuseServingNodeError(true, context.DeadlineExceeded, "", "hub-b", "hub-b") {
					res.DrainExcusedPTYErrors = 1
				} else {
					res.PTYEchoErrors = 1
				}
			},
		},
		{
			name:        "broker_relocation_502_beyond_window_fails",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				// Broker-relocation 502 beyond reconnect_after_ms + tolerance
				// (inRelocWindow=false) MUST NOT be excused and must FAIL.
				err502 := &HTTPStatusError{
					Status:   502,
					Upstream: "hub-a",
					Err:      errors.New(`runtime broker "b1" has no HTTP endpoint configured`),
				}
				if ShouldExcuseBrokerRelocationError(false, err502) {
					res.BrokerRelocationErrors = 1
				} else {
					res.BrokerRPCErrors = 1
				}
			},
		},
		{
			name:        "broker_relocation_503_beyond_window_fails",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				// Future retryable 503 beyond relocation window MUST FAIL.
				err503 := &HTTPStatusError{Status: 503, Upstream: "hub-a"}
				if ShouldExcuseBrokerRelocationError(false, err503) {
					res.BrokerRelocationErrors = 1
				} else {
					res.BrokerRPCErrors = 1
				}
			},
		},
		{
			name:        "broker_relocation_500_inside_window_fails",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				// Non-relocation 500 error inside the relocation window MUST FAIL.
				err500 := &HTTPStatusError{Status: 500, Upstream: "hub-a"}
				if ShouldExcuseBrokerRelocationError(true, err500) {
					res.BrokerRelocationErrors = 1
				} else {
					res.BrokerRPCErrors = 1
				}
			},
		},
		{
			name:        "stalled_tunnel_closed_midrun_outside_drain_fails",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				// producer exited before load end outside
				// drain window even though at_start == written == 256 KiB.
				res.StalledTunnelLostAt = time.Now().Add(-27 * time.Second)
				res.StalledTunnelLostInDrain = false
				res.StalledTunnelLiveAtEnd = false
			},
		},
		{
			name:        "stalled_tunnel_lost_during_drain_is_incomplete_never_pass",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				// Stream lost inside drain window is INCOMPLETE (never PASS).
				res.StalledTunnelLostAt = time.Now().Add(-15 * time.Second)
				res.StalledTunnelLostInDrain = true
				res.StalledTunnelLiveAtEnd = false
			},
		},
		{
			name:        "stalled_tunnel_resume_flow_liveness_failed",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				// Stream failed load-end resume-flow check.
				res.StalledTunnelLivenessChecked = true
				res.StalledTunnelLiveAtEnd = false
				res.StalledTunnelLivenessErr = "resume read stalled tunnel: EOF"
			},
		},
		{
			name:        "control_p99_single_baseline_outlier_cannot_mask_195ms_added",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				// 29x5ms + 1x150ms baseline vs 177x5ms + {190,200,210}ms load;
				// 5-window median baseline p99 is 5ms so added = 195ms >= 100ms -> FAIL.
				base := makeBaselineSamples(30, 5*time.Millisecond)
				base[29] = 150 * time.Millisecond
				load := makeBaselineSamples(180, 5*time.Millisecond)
				load[177] = 190 * time.Millisecond
				load[178] = 200 * time.Millisecond
				load[179] = 210 * time.Millisecond
				res.BaselineControlLatencies = base
				res.LoadControlLatencies = load
			},
		},
		{
			name:        "control_p99_small_baseline_n_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				// baseline_n < MinRobustBaselineSamples (25) -> INCOMPLETE.
				res.BaselineControlLatencies = makeBaselineSamples(10, 5*time.Millisecond)
			},
		},
		{
			name:        "profile_deliver_interval_1h_alone_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				// Weakening --deliver-interval=1h must never PASS L6c.
				res.DeliverInterval = time.Hour
				res.DeliverPeriodicAttempts = 1
				res.DeliverAttempts = 11
			},
		},
		{
			name:        "profile_extra_submits_0_alone_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				// Weakening --extra-submits=0 removes 600ms of paste time; must not PASS.
				res.ExtraSubmits = 0
			},
		},
		{
			name:        "profile_extra_submit_delay_50ms_alone_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				// Weakening --extra-submit-delay=50ms deviates from shipped 300ms.
				res.ExtraSubmitDelay = 50 * time.Millisecond
			},
		},
		{
			name:        "profile_agents_2_alone_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				// Weakening --agents=2 below L6 N=50 must not PASS.
				res.AgentCount = 2
				res.DeliverPeriodicAttempts = 45
				res.DeliverAttempts = 55
			},
		},
		{
			name:        "profile_large_body_count_1_alone_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				// Weakening --large-body-count=1 below L6 floor (10) must not PASS.
				res.ExpectedLargeBodyCount = 1
				res.LargeBodySucceeded = 1
				res.LargePasteLatencies = []time.Duration{time.Second}
			},
		},
		{
			name:        "profile_control_probe_rate_low_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				res.ControlProbeRate = 1.0
			},
		},
		{
			name:        "profile_deviation_never_downgrades_fail_to_incomplete",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				res.AgentCount = 2
				res.LargePasteLatencies = makeBaselineSamples(10, 9*time.Second)
			},
		},
		{
			name:        "relay_hop_all_local_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				// All agents on broker hub -> 0 remote deliveries -> timing bars INCOMPLETE.
				res.DeliveriesRemote = 0
				res.DeliveriesLocal = 750
				res.LargeDeliveriesRemote = 0
				res.LargeDeliveriesLocal = 10
			},
		},
		{
			name:        "relay_hop_periodic_below_25pct_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				res.DeliveriesRemote = 100
				res.DeliveriesLocal = 650
				res.LargeDeliveriesRemote = 2
				res.LargeDeliveriesLocal = 8
			},
		},
		{
			name:        "relay_hop_zero_large_remote_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				res.DeliveriesRemote = 375
				res.DeliveriesLocal = 375
				res.LargeDeliveriesRemote = 0
				res.LargeDeliveriesLocal = 10
			},
		},
		{
			name:        "stalled_tunnel_no_non_drained_candidate_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				res.StalledTunnelSetupErr = "no non-drained agent accepted stalled tunnel (tried 2/2)"
			},
		},
		{
			name:        "broker_session_concurrency_square_wave_peak_only_fails",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				// Peak hits 128, but sustained 100ms occupancy is only 20% (< 70%) -> FAIL.
				res.MaxConcurrentBrokerSessionRPCs = 128
				res.BrokerSessionConcSamples = 200
				res.BrokerSessionConcAtTarget = 40
				res.BrokerSessionConcP10 = 12
				res.BrokerSessionConcP50 = 65
			},
		},
		{
			name:        "broker_session_concurrency_unsampled_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, _ *EvalOptions) {
				res.MaxConcurrentBrokerSessionRPCs = 128
				res.BrokerSessionConcSamples = 0
				res.BrokerSessionConcAtTarget = 0
			},
		},
		{
			name:        "deliver_drain_excusal_headerless_500_not_excused",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				// Header-less HTTP 500 for drained-relay agent during drain window must NOT be excused.
				err500 := &HTTPStatusError{Status: 500}
				if ShouldExcuseServingNodeError(true, err500, "hub-b", "hub-b", "hub-b") {
					res.DrainExcusedDeliverErrors = 1
				} else {
					res.DeliverErrors = 1
				}
			},
		},
		{
			name:        "deliver_drain_excusal_headerless_409_not_excused",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				err409 := &HTTPStatusError{Status: 409}
				if ShouldExcuseServingNodeError(true, err409, "hub-b", "hub-b", "hub-b") {
					res.DrainExcusedDeliverErrors = 1
				} else {
					res.DeliverErrors = 1
				}
			},
		},
		// Waiver allowlist cases: waivers MUST NEVER turn a profile
		// deviation, relay-hop shortfall, disabled component, or missing
		// measurement into PASS.
		{
			name:        "waiver_cannot_bypass_agents_2",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, opts *EvalOptions) {
				res.AgentCount = 2
				res.DeliverPeriodicAttempts = 45
				res.DeliverAttempts = 55
				opts.AllowUnevaluated = append(opts.AllowUnevaluated,
					BarControlP99Added, BarOfferedLoad, BarDeliverPasteP99, BarSendToReceiptMax, BarCombinedDeliver)
			},
		},
		{
			name:        "waiver_cannot_bypass_extra_submits_0",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, opts *EvalOptions) {
				res.ExtraSubmits = 0
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarDeliverPasteP99, BarCombinedDeliver)
			},
		},
		{
			name:        "waiver_cannot_bypass_relay_hop_zero",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, opts *EvalOptions) {
				res.DeliveriesRemote = 0
				res.DeliveriesLocal = 1125
				res.LargeDeliveriesRemote = 0
				res.LargeDeliveriesLocal = 10
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarDeliverPasteP99, BarSendToReceiptMax, BarCombinedDeliver)
			},
		},
		{
			name:        "waiver_cannot_bypass_stalled_tunnel_disabled",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, opts *EvalOptions) {
				res.StalledTunnelEnabled = false
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarStalledTunnel)
			},
		},
		{
			name:        "waiver_cannot_bypass_no_drain",
			wantVerdict: VerdictIncomplete,
			degrade: func(_ *Result, opts *EvalOptions) {
				opts.ExpectDrain = false
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarPlannedDrain4503)
			},
		},
		{
			name:        "waiver_cannot_bypass_no_rss",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, opts *EvalOptions) {
				res.PeakMemoryBytes = 0
				opts.MemoryBudgetBytes = 0
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarHubRSSPeak)
			},
		},
		{
			name:        "waiver_cannot_bypass_non_default_max_concurrent_rpcs",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, opts *EvalOptions) {
				res.EffectiveMaxConcurrentRPCs = 256
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarHTTP429Count)
			},
		},
		{
			name:        "waiver_cannot_bypass_clamped_send_to_receipt",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, opts *EvalOptions) {
				res.SendToReceiptClamped = 3
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarSendToReceiptMax)
			},
		},
		{
			name:        "waiver_cannot_bypass_small_baseline_n",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, opts *EvalOptions) {
				res.BaselineControlLatencies = makeBaselineSamples(10, 5*time.Millisecond)
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarControlP99Added)
			},
		},
		{
			name:        "waiver_cannot_bypass_unsampled_broker_concurrency",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, opts *EvalOptions) {
				res.BrokerSessionConcSamples = 0
				res.BrokerSessionConcAtTarget = 0
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarBrokerSessionConcurrency)
			},
		},
		{
			name:        "waiver_cannot_bypass_pg_rows_without_reason",
			wantVerdict: VerdictIncomplete,
			degrade: func(_ *Result, opts *EvalOptions) {
				opts.PGRowsChecked = false
				opts.PGWaiverReason = ""
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarPGRowsDelivered)
			},
		},
		{
			name:        "profile_duration_1s_cannot_pass_even_with_waivers",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, opts *EvalOptions) {
				res.Duration = time.Second
				res.DeliverPeriodicAttempts = 25
				res.DeliverAttempts = 35
				opts.AllowUnevaluated = append(opts.AllowUnevaluated,
					BarControlP99Added, BarOfferedLoad, BarDeliverPasteP99, BarSendToReceiptMax, BarCombinedDeliver, BarBrokerSessionConcurrency)
			},
		},
		{
			name:        "profile_drain_tolerance_1h_with_immediate_kill_cannot_pass",
			wantVerdict: VerdictIncomplete,
			degrade: func(res *Result, opts *EvalOptions) {
				opts.DrainDeadlineTolerance = time.Hour
				res.Drain4503Delays = []time.Duration{0}
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarPlannedDrain4503)
			},
		},
		{
			name:        "profile_nonzero_clock_skew_cannot_pass_even_with_waivers",
			wantVerdict: VerdictIncomplete,
			degrade: func(_ *Result, opts *EvalOptions) {
				opts.ClockSkew = 5 * time.Second
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarSendToReceiptMax, BarCombinedDeliver)
			},
		},
		{
			name:        "o1_unpinned_broker_hub_url_invalidates_relay_hop_even_with_waivers",
			wantVerdict: VerdictIncomplete,
			degrade: func(_ *Result, opts *EvalOptions) {
				opts.BrokerHubURL = opts.HubURL
				opts.BrokerHubPinned = false
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarDeliverPasteP99, BarSendToReceiptMax, BarCombinedDeliver)
			},
		},
		// O3 / T1: silently dropped POST, duplicate PG row, or non-excused POST 503 must FAIL.
		{
			name:        "o3_silently_dropped_post_fewer_pg_rows_than_post_attempts_fails",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, opts *EvalOptions) {
				res.DrainExcusedDeliverErrors = 2
				opts.MessagePOSTAttempts = 1487
				opts.MessageRowsCreated = 1485
				opts.PGRowsTotal = 1485
				opts.PGRowsDelivered = 1485
			},
		},
		{
			name:        "o3_duplicate_pg_row_exceeding_post_attempts_fails",
			wantVerdict: VerdictFail,
			degrade: func(_ *Result, opts *EvalOptions) {
				opts.MessagePOSTAttempts = 1455
				opts.MessageRowsCreated = 1455
				opts.PGRowsTotal = 1456
				opts.PGRowsDelivered = 1456
			},
		},
		{
			name:        "o3_non_excused_503_from_surviving_hub_or_exhausted_retries_fails",
			wantVerdict: VerdictFail,
			degrade: func(res *Result, _ *EvalOptions) {
				// NonExcused HTTPStatusError must never be excused even inside the
				// drain window for a drained-relay agent or drained upstream.
				err503 := &HTTPStatusError{Status: http.StatusServiceUnavailable, Upstream: "hub-b", NonExcused: true}
				if ShouldExcuseServingNodeError(true, err503, "hub-b", "hub-b", "hub-b") {
					res.DrainExcusedDeliverErrors = 1
				} else {
					res.DeliverErrors = 1
				}
			},
		},
		// O5: missing, invalid, or mismatched candidate SHA must yield non-waivable INCOMPLETE.
		{
			name:        "o5_missing_candidate_sha_non_waivable_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(_ *Result, opts *EvalOptions) {
				opts.CandidateSHA = ""
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarControlP99Added, BarDeliverErrors)
			},
		},
		{
			name:        "o5_invalid_candidate_sha_non_waivable_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(_ *Result, opts *EvalOptions) {
				opts.CandidateSHA = "not-a-valid-sha"
			},
		},
		{
			name:        "o5_mismatched_candidate_sha_vs_build_info_non_waivable_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(_ *Result, opts *EvalOptions) {
				opts.CandidateSHA = "1111111111111111111111111111111111111111"
				opts.BuildProvenance = &Provenance{
					BuildRevision:       "2222222222222222222222222222222222222222",
					BuildRevisionSource: "vcs",
					BuildVCSRevision:    "2222222222222222222222222222222222222222",
				}
			},
		},
		{
			name:        "o5_unavailable_build_info_non_waivable_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(_ *Result, opts *EvalOptions) {
				opts.BuildProvenance = &Provenance{BuildRevisionSource: "unavailable"}
				opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarControlP99Added, BarDeliverErrors)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, opts := healthyDeliverResult()
			tc.degrade(res, &opts)
			rep := BuildReport(res, opts)
			assert.False(t, rep.Pass, "degraded case %s must NEVER pass:\n%s", tc.name, FormatTable(rep))
			assert.Equal(t, tc.wantVerdict, rep.Verdict, "degraded case %s verdict mismatch:\n%s", tc.name, FormatTable(rep))
		})
	}

	// Positive counterpart for O3/T1: 2 pre-row drain-window 503 POSTs retried
	// through --hub-url so every intended message ends as 1 delivered PG row
	// PASSes with the retries disclosed.
	t.Run("o3_drain_retried_posts_disclosed_and_passes", func(t *testing.T) {
		res, opts := healthyDeliverResult()
		opts.MessagePOSTAttempts = 1487
		opts.MessageRowsCreated = 1487
		opts.MessagePOSTDrainRetries = 2
		opts.PGRowsTotal = 1487
		opts.PGRowsDelivered = 1487
		opts.PGStateBreakdown = map[string]int64{"delivered:delivered": 1487}
		rep := BuildReport(res, opts)
		assert.Equal(t, VerdictPassWithWaivers, rep.Verdict, "retried drain-window POSTs with 1:1 delivered PG rows must PASS_WITH_WAIVERS:\n%s", FormatTable(rep))
		assert.Equal(t, int64(2), rep.Counts.MessagePOSTDrainRetries)
		assert.Contains(t, findBar(t, rep.Bars, BarPGRowsDelivered).Observed, "post_drain_retries=2")
		assert.Contains(t, findBar(t, rep.Bars, BarDeliverErrors).Observed, "post_drain_retries=2")
	})

	// Positive counterpart for O5: an -ldflags-injected build matching
	// --candidate-sha and an abbreviated prefix matching vcs.revision both PASS,
	// while build_revision_source="unavailable" records candidate_sha_unverified
	// and marks FormatTable UNVERIFIED.
	t.Run("o5_ldflags_and_prefix_match_pass_and_unavailable_marks_unverified", func(t *testing.T) {
		res, opts := healthyDeliverResult()
		opts.BuildProvenance = &Provenance{
			BuildRevision:       opts.CandidateSHA,
			BuildRevisionSource: "ldflags",
		}
		rep := BuildReport(res, opts)
		assert.Equal(t, VerdictPassWithWaivers, rep.Verdict, FormatTable(rep))
		assert.False(t, rep.Provenance.Mismatch)
		assert.Equal(t, "ldflags", rep.Provenance.BuildRevisionSource)
		assert.Equal(t, opts.CandidateSHA, rep.Provenance.CandidateSHA)

		res2, opts2 := healthyDeliverResult()
		opts2.CandidateSHA = "c9162785"
		rep2 := BuildReport(res2, opts2)
		assert.Equal(t, VerdictPassWithWaivers, rep2.Verdict, FormatTable(rep2))
		assert.False(t, rep2.Provenance.Mismatch)

		res3, opts3 := healthyDeliverResult()
		opts3.BuildProvenance = &Provenance{BuildRevisionSource: "unavailable"}
		rep3 := BuildReport(res3, opts3)
		assert.Equal(t, VerdictIncomplete, rep3.Verdict)
		assert.Contains(t, rep3.Workload.ProfileDeviations, "candidate_sha_unverified=build_revision_source:unavailable")
		assert.Contains(t, FormatTable(rep3), "(UNVERIFIED:build_revision_source=unavailable)")
	})

	// Positive counterpart: 502 ("no HTTP endpoint configured") and 503
	// inside the bounded broker relocation window are classified into
	// BrokerRelocationErrors and PASS ONLY when a drain was triggered AND the
	// broker's initial relay was the drained relay ("hub-b").
	t.Run("broker_relocation_in_window_502_and_503_excused_passes_when_on_drained_relay", func(t *testing.T) {
		err502 := &HTTPStatusError{
			Status:   502,
			Upstream: "hub-a",
			Err:      errors.New(`runtime broker "b1" has no HTTP endpoint configured (control channel may be required)`),
		}
		err503 := &HTTPStatusError{Status: 503, Upstream: "hub-a"}
		assert.True(t, ShouldExcuseBrokerRelocationError(true, err502))
		assert.True(t, ShouldExcuseBrokerRelocationError(true, err503))

		res, opts := healthyDeliverResult()
		res.BrokerInitialRelay = "hub-b"
		res.BrokerCurrentRelay = "hub-a"
		res.BrokerReconnects = 1
		res.BrokerRelocationErrors = 12
		res.BrokerRelocationWindow = 1200 * time.Millisecond
		res.BrokerRelocationBudget = 8 * time.Second
		rep := BuildReport(res, opts)
		assert.Equal(t, VerdictPassWithWaivers, rep.Verdict, "in-window broker relocation on drained relay must PASS_WITH_WAIVERS:\n%s", FormatTable(rep))
		assert.Equal(t, int64(12), rep.Counts.BrokerRelocationErrors)
		assert.InDelta(t, 1200.0, rep.Counts.BrokerRelocationWindowMS, 1.0)
	})

	t.Run("pg_rows_delivered_waivable_only_with_reason_and_matching_numeric_counts", func(t *testing.T) {
		res, opts := healthyDeliverResult()
		opts.PGRowsChecked = false
		opts.PGWaiverReason = "verified externally via psql"
		opts.PGExternalFound = 1455
		opts.PGExternalDelivered = 1455
		opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarPGRowsDelivered)
		rep := BuildReport(res, opts)
		assert.Equal(t, VerdictPassWithWaivers, rep.Verdict, "pg_rows_delivered with reason + matching numeric counts must yield PASS_WITH_WAIVERS:\n%s", FormatTable(rep))
		assert.Equal(t, opts.PGWaiverReason, rep.PGCheck.WaiverReason)
		assert.Equal(t, int64(1455), rep.PGCheck.ExternalDelivered)
		assert.Len(t, rep.WaivedClauses, 2)
		pgBar := findBar(t, rep.Bars, BarPGRowsDelivered)
		assert.True(t, pgBar.Waivable)
		assert.True(t, pgBar.Waived)
		assert.False(t, pgBar.Pass)
	})

	t.Run("any_profile_deviation_marks_every_load_dependent_bar_incomplete", func(t *testing.T) {
		res, opts := healthyDeliverResult()
		res.AgentCount = 2
		rep := BuildReport(res, opts)
		assert.Equal(t, VerdictIncomplete, rep.Verdict)
		for _, b := range rep.Bars {
			if IsLoadDependentBar(b.Name) {
				assert.False(t, b.Pass, "bar %s must not PASS when profile deviated: %+v", b.Name, b)
			}
		}
	})
}

// TestDriver_OpenLoopControlProbeDefeatsCoordinatedOmission verifies that when
// a single control probe stalls for >1s during a 4 Hz run, the open-loop
// scheduler records coordinated-omission samples for all missed ticks so
// control_p99_added FAILS instead of silently dropping ticks.
func TestDriver_OpenLoopControlProbeDefeatsCoordinatedOmission(t *testing.T) {
	var loadCalls atomic.Int64
	var inLoad atomic.Bool
	probe := func(ctx context.Context, _ string) error {
		if inLoad.Load() {
			n := loadCalls.Add(1)
			if n == 2 {
				select {
				case <-time.After(1500 * time.Millisecond):
				case <-ctx.Done():
					return ctx.Err()
				}
				return nil
			}
		}
		time.Sleep(2 * time.Millisecond)
		return nil
	}

	hubA := startFakeRelayServer(t, "hub-a")
	cfg := Config{
		Mode:                   ModePhase2,
		Duration:               3 * time.Second,
		ControlProbeRate:       4.0,
		BaselineControlSamples: 25,
		Agents:                 []AgentTarget{{AgentID: "a0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: hubA.URL}},
	}
	var totalCalls atomic.Int64
	cfg.ControlProbe = func(ctx context.Context, id string) error {
		c := totalCalls.Add(1)
		if c > 27 {
			inLoad.Store(true)
		}
		return probe(ctx, id)
	}

	res, err := Run(context.Background(), cfg)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, res.ControlProbeOmittedTicks, int64(4), "1.5s stall at 4 Hz must record >= 4 omitted ticks")
	assert.GreaterOrEqual(t, len(res.LoadControlLatencies), 10, "open-loop sampler must record omitted ticks as latency samples")

	rep := BuildReport(res, EvalOptions{})
	ctrlBar := findBar(t, rep.Bars, BarControlP99Added)
	assert.True(t, ctrlBar.Evaluated, "control_p99_added must evaluate to FAIL on stall:\n%s", FormatTable(rep))
	assert.False(t, ctrlBar.Pass, "control_p99_added must FAIL when open-loop probe stalls:\n%s", FormatTable(rep))
	assert.Greater(t, rep.Latencies.ControlP99AddedMS, 100.0)
	assert.GreaterOrEqual(t, rep.Counts.ControlProbeOmittedTicks, int64(4))
}

// TestBrokerRPCRelayHopFloor verifies that broker-rpc mode requires >= 25% of
// /logs RPCs to land on a hub other than the broker's owning hub, and that a
// 0% remote run is non-waivable INCOMPLETE.
func TestBrokerRPCRelayHopFloor(t *testing.T) {
	base := func() (*Result, EvalOptions) {
		res, opts := healthyDeliverResult()
		res.Mode = ModeBrokerRPC
		res.BrokerRPCsRemote = 250
		res.BrokerRPCsLocal = 250
		res.BrokerRPCsRemotePreDrain = 150
		res.BrokerRPCsLocalPreDrain = 150
		return res, opts
	}

	t.Run("50pct_remote_passes", func(t *testing.T) {
		res, opts := base()
		rep := BuildReport(res, opts)
		assert.Equal(t, VerdictPass, rep.Verdict, FormatTable(rep))
		assert.InDelta(t, 0.5, rep.Counts.BrokerRPCsRemoteShare, 0.01)
	})

	t.Run("zero_remote_is_non_waivable_incomplete", func(t *testing.T) {
		res, opts := base()
		res.BrokerRPCsRemote = 0
		res.BrokerRPCsLocal = 500
		res.BrokerRPCsRemotePreDrain = 0
		res.BrokerRPCsLocalPreDrain = 300
		opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarBrokerRPCErrors, BarBrokerSessionConcurrency)
		rep := BuildReport(res, opts)
		assert.Equal(t, VerdictIncomplete, rep.Verdict, FormatTable(rep))
		bErr := findBar(t, rep.Bars, BarBrokerRPCErrors)
		assert.False(t, bErr.Evaluated)
		assert.False(t, bErr.Waivable)
		assert.Contains(t, bErr.Observed, "broker_rpc_relay_hop_floor_not_met")
		bConc := findBar(t, rep.Bars, BarBrokerSessionConcurrency)
		assert.False(t, bConc.Evaluated)
		assert.False(t, bConc.Waivable)
	})

	t.Run("missing_upstream_header_is_incomplete", func(t *testing.T) {
		res, opts := base()
		res.BrokerRPCsRemote = 0
		res.BrokerRPCsLocal = 0
		res.BrokerRPCsRemotePreDrain = 0
		res.BrokerRPCsLocalPreDrain = 0
		rep := BuildReport(res, opts)
		assert.Equal(t, VerdictIncomplete, rep.Verdict, FormatTable(rep))
		bErr := findBar(t, rep.Bars, BarBrokerRPCErrors)
		assert.False(t, bErr.Evaluated)
		assert.Contains(t, bErr.Observed, "broker_rpc_relay_hop_floor_not_met")
	})
}

// TestDriver_DeliverBaselineRunsSerially verifies that the unloaded /deliver
// baseline never runs > 1 concurrent probe in flight and records
// DeliverBaselineConcurrency == 1.
func TestDriver_DeliverBaselineRunsSerially(t *testing.T) {
	hubA := startFakeRelayServer(t, "hub-a")
	var inFlight, maxInFlight atomic.Int64
	res, err := Run(context.Background(), Config{
		Mode:                   ModeDeliver,
		Duration:               300 * time.Millisecond,
		DeliverInterval:        200 * time.Millisecond,
		BaselineControlSamples: 25,
		ControlProbeRate:       4.0,
		Agents: []AgentTarget{
			{AgentID: "a0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: hubA.URL},
			{AgentID: "a1", ProjectID: "p1", LaunchID: "l1", Token: "t1", HubURL: hubA.URL},
			{AgentID: "a2", ProjectID: "p1", LaunchID: "l2", Token: "t2", HubURL: hubA.URL},
		},
		ControlProbe: func(_ context.Context, _ string) error { return nil },
		Deliver:      func(_ context.Context, _, _ string) (int, string, error) { return 200, "delivered", nil },
		DeliverBaselineProbe: func(_ context.Context, _ string) (time.Duration, error) {
			cur := inFlight.Add(1)
			updateHighWater(&maxInFlight, cur)
			time.Sleep(5 * time.Millisecond)
			inFlight.Add(-1)
			return 5 * time.Millisecond, nil
		},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), maxInFlight.Load(), "unloaded /deliver baseline must execute strictly serially")
	assert.Equal(t, 1, res.DeliverBaselineConcurrency)
	assert.Len(t, res.BaselineDeliverCallLatencies, 25)
}

// TestDriver_DrainedUpstreamMislabelDoesNotExcuseSurvivor verifies that when
// --drained-upstream is mislabelled as the surviving hub while UpstreamRelayMap
// shows it maps to the surviving relay, surviving-hub 500s are NOT excused and
// the run FAILS (plus DrainedUpstreamMismatch is recorded).
func TestDriver_DrainedUpstreamMislabelDoesNotExcuseSurvivor(t *testing.T) {
	hubA := startFakeRelayServer(t, "hub-a")
	var drained atomic.Bool
	res, err := Run(context.Background(), Config{
		Mode:                   ModePhase2,
		Duration:               1200 * time.Millisecond,
		BaselineControlSamples: 2,
		ControlProbeRate:       8.0,
		DrainAfter:             300 * time.Millisecond,
		DrainDeadline:          500 * time.Millisecond,
		DrainedRelayInstanceID: "hub-b",
		DrainedUpstream:        "hub-a", // mislabelled as surviving hub!
		UpstreamRelayMap:       map[string]string{"hub-a": "hub-a", "hub-b": "hub-b"},
		Agents:                 []AgentTarget{{AgentID: "a0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: hubA.URL}},
		OnDrainTrigger: func(_ context.Context) error {
			drained.Store(true)
			return nil
		},
		ControlProbe: func(_ context.Context, _ string) error {
			if drained.Load() {
				return &HTTPStatusError{Status: http.StatusInternalServerError, Upstream: "hub-a", Err: errors.New("surviving hub 500")}
			}
			return nil
		},
	})
	require.NoError(t, err)
	assert.NotEmpty(t, res.DrainedUpstreamMismatch)
	assert.Equal(t, int64(0), res.DrainExcusedControlErrors, "mislabelled drained-upstream must NOT excuse surviving-hub 500")
	assert.Greater(t, res.ControlProbeErrors, int64(0))
	rep := BuildReport(res, EvalOptions{ExpectDrain: true, DrainedRelayInstanceID: "hub-b", DrainedUpstream: "hub-a"})
	assert.Equal(t, VerdictFail, rep.Verdict, FormatTable(rep))
}

// TestDriver_EndWindowStallLast10PctFails verifies that a session stall
// beginning in the final ~10% of the load window (at realistic n >= 100 so only
// coordinated-omission samples carry nearest-rank p99) FAILS control_p99_added
// instead of being silently dropped at load end.
func TestDriver_EndWindowStallLast10PctFails(t *testing.T) {
	hubA := startFakeRelayServer(t, "hub-a")
	var (
		total       atomic.Int64
		firstLoadNS atomic.Int64
	)
	// 4s @ 25 Hz = 100 expected ticks; stall once we enter the final 10%
	// (~3.6s into the 4s window, ~400ms / ~10 ticks remaining). Keying on
	// elapsed load time rather than call count avoids drifting past the
	// deadline if earlier ticks are omitted under CPU contention.
	cfg := Config{
		Mode:                   ModePhase2,
		Duration:               4 * time.Second,
		ControlProbeRate:       25.0,
		BaselineControlSamples: 25,
		Agents:                 []AgentTarget{{AgentID: "a0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: hubA.URL}},
	}
	cfg.ControlProbe = func(ctx context.Context, _ string) error {
		c := total.Add(1)
		if c > 27 { // 2 warmup + 25 baseline
			now := time.Now().UnixNano()
			firstLoadNS.CompareAndSwap(0, now)
			// First load probe fires at ~40ms (one 25 Hz tick), so +3560ms
			// lands at ~3.6s (final 10% of the 4s load window).
			if time.Duration(now-firstLoadNS.Load()) >= 3560*time.Millisecond {
				<-ctx.Done()
				return ctx.Err()
			}
		}
		time.Sleep(2 * time.Millisecond)
		return nil
	}
	res, err := Run(context.Background(), cfg)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, res.ControlProbeOmittedTicks, int64(4), "end-window stall must account remaining ticks as omitted")
	rep := BuildReport(res, EvalOptions{})
	ctrlBar := findBar(t, rep.Bars, BarControlP99Added)
	assert.True(t, ctrlBar.Evaluated, "end-window stall must evaluate to FAIL:\n%s", FormatTable(rep))
	assert.False(t, ctrlBar.Pass, "stall in final 10%% of window must FAIL control_p99_added:\n%s", FormatTable(rep))
	assert.Greater(t, rep.Latencies.ControlP99AddedMS, 100.0)
}

// TestDriver_BrokerUpstreamNamingMismatchNotVacuous verifies that when LB
// upstream names ("hubA") do not match the broker relay ID ("cdt-a.internal")
// and no verified UpstreamRelayMap or --broker-upstream is supplied, RPCs are
// counted as unmapped (not remote) and broker_rpc_errors is INCOMPLETE.
func TestDriver_BrokerUpstreamNamingMismatchNotVacuous(t *testing.T) {
	hubA := startFakeRelayServer(t, "hub-a")
	res, err := Run(context.Background(), Config{
		Mode:                 ModeBrokerRPC,
		Duration:             600 * time.Millisecond,
		BrokerRPCConcurrency: 4,
		BrokerRPCPacing:      50 * time.Millisecond,
		Agents:               []AgentTarget{{AgentID: "a0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: hubA.URL}},
		BrokerRPCWithUpstream: func(_ context.Context, _ int) (string, error) {
			return "hubA", nil // 100% served by broker's own hub under mismatched name
		},
		BrokerSessionStats: func() (string, []string, int64) {
			return "cdt-a.internal", []string{"cdt-a.internal"}, 0
		},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(0), res.BrokerRPCsRemote, "unmapped upstream name must NOT be classified as remote")
	assert.Greater(t, res.BrokerRPCsUnmapped, int64(0), "unmapped upstream name must increment BrokerRPCsUnmapped")
	rep := BuildReport(res, EvalOptions{})
	bErr := findBar(t, rep.Bars, BarBrokerRPCErrors)
	assert.False(t, bErr.Evaluated, "unmapped broker-RPC upstream must be non-waivable INCOMPLETE:\n%s", FormatTable(rep))
	assert.Contains(t, bErr.Observed, "broker_rpc_unmapped_upstreams")
}

// TestDriver_UnplannedBrokerRelocationWithoutDrainFails verifies that broker
// 502/503 relocation errors are NOT excused when no planned drain was triggered.
func TestDriver_UnplannedBrokerRelocationWithoutDrainFails(t *testing.T) {
	hubA := startFakeRelayServer(t, "hub-a")
	var seq atomic.Int64
	res, err := Run(context.Background(), Config{
		Mode:                 ModeBrokerRPC,
		Duration:             500 * time.Millisecond,
		BrokerRPCConcurrency: 2,
		BrokerRPCPacing:      50 * time.Millisecond,
		Agents:               []AgentTarget{{AgentID: "a0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: hubA.URL}},
		BrokerSessionStats:   func() (string, []string, int64) { return "hub-a", []string{"hub-a"}, 1 },
		BrokerRelocationState: func() (bool, time.Duration, time.Duration) {
			return true, 500 * time.Millisecond, 8 * time.Second
		},
		BrokerRPCWithUpstream: func(_ context.Context, _ int) (string, error) {
			if seq.Add(1) == 2 {
				return "hub-a", &HTTPStatusError{Status: http.StatusServiceUnavailable, Upstream: "hub-a", Err: errors.New("broker lost")}
			}
			return "hub-a", nil
		},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(0), res.BrokerRelocationErrors, "relocation error without triggered drain must NOT be excused")
	assert.Greater(t, res.BrokerRPCErrors, int64(0))
	rep := BuildReport(res, EvalOptions{})
	bErr := findBar(t, rep.Bars, BarBrokerRPCErrors)
	assert.True(t, bErr.Evaluated)
	assert.False(t, bErr.Pass, "unplanned broker loss must FAIL broker_rpc_errors:\n%s", FormatTable(rep))
}

// TestPhase2_FlowingBulkTCPAndCrossNodeFloor verifies L6a phase2 requires both
// a flowing bulk TCP tunnel (>= 1 MiB) and a >= 40% cross-node agent split.
func TestPhase2_FlowingBulkTCPAndCrossNodeFloor(t *testing.T) {
	base := func() (*Result, EvalOptions) {
		res, opts := healthyDeliverResult()
		res.Mode = ModePhase2
		res.Duration = 30 * time.Second
		res.PTYCount = 8
		res.BrokerRPCEnabled = false
		res.LoadControlLatencies = makeBaselineSamples(120, 9*time.Millisecond)
		res.FlowingBulkEnabled = true
		res.FlowingBulkAgentID = "a2"
		res.FlowingBulkBytesRead = 4 * 1024 * 1024
		res.FlowingBulkDuration = 30 * time.Second
		res.Phase2AgentsByRelay = map[string]int{"hub-a": 25, "hub-b": 25}
		opts.AllowUnevaluated = nil
		return res, opts
	}

	t.Run("healthy_phase2_passes_with_zero_waivers", func(t *testing.T) {
		res, opts := base()
		rep := BuildReport(res, opts)
		assert.Equal(t, VerdictPass, rep.Verdict, FormatTable(rep))
		assert.Empty(t, rep.WaivedClauses)
		assert.True(t, findBar(t, rep.Bars, BarFlowingBulkTCP).Pass)
		assert.True(t, findBar(t, rep.Bars, BarPlannedDrainRefusesNew).Pass)
	})

	t.Run("missing_flowing_bulk_is_incomplete", func(t *testing.T) {
		res, opts := base()
		res.FlowingBulkEnabled = false
		rep := BuildReport(res, opts)
		assert.Equal(t, VerdictIncomplete, rep.Verdict, FormatTable(rep))
		assert.False(t, findBar(t, rep.Bars, BarFlowingBulkTCP).Evaluated)
	})

	t.Run("single_hub_agent_split_is_incomplete", func(t *testing.T) {
		res, opts := base()
		res.Phase2AgentsByRelay = map[string]int{"hub-a": 49, "hub-b": 1}
		rep := BuildReport(res, opts)
		assert.Equal(t, VerdictIncomplete, rep.Verdict, FormatTable(rep))
		assert.Contains(t, findBar(t, rep.Bars, BarControlP99Added).Observed, "phase2_cross_node_floor_not_met")
		assert.Contains(t, findBar(t, rep.Bars, BarFlowingBulkTCP).Observed, "phase2_cross_node_floor_not_met")
	})

	t.Run("flowing_bulk_below_1mib_threshold_fails", func(t *testing.T) {
		res, opts := base()
		res.FlowingBulkBytesRead = 512 * 1024 // 512 KiB < 1 MiB threshold
		rep := BuildReport(res, opts)
		assert.Equal(t, VerdictFail, rep.Verdict, FormatTable(rep))
		b := findBar(t, rep.Bars, BarFlowingBulkTCP)
		assert.True(t, b.Evaluated)
		assert.False(t, b.Pass, "flowing_bulk_tcp below 1 MiB must FAIL")
	})
}

// TestBrokerHubURLAliasUnverifiedIsNonWaivableIncomplete verifies that an
// unverified --broker-hub-url (such as an LB URL alias differing only by string
// from --hub-url) marks deliver relay-hop bars non-waivable INCOMPLETE.
func TestBrokerHubURLAliasUnverifiedIsNonWaivableIncomplete(t *testing.T) {
	res, opts := healthyDeliverResult()
	opts.HubURL = "http://127.0.0.1:8080"
	opts.BrokerHubURL = "http://localhost:8080" // alias of LB; verifyBrokerHubPinned returns false
	opts.BrokerHubPinned = false
	rep := BuildReport(res, opts)
	assert.Equal(t, VerdictIncomplete, rep.Verdict, FormatTable(rep))
	assert.False(t, rep.Workload.BrokerHubPinnedVerified)
	for _, name := range []string{BarDeliverPasteP99, BarSendToReceiptMax, BarCombinedDeliver, BarDeliverCallP99Added} {
		b := findBar(t, rep.Bars, name)
		assert.False(t, b.Evaluated, "%s must be INCOMPLETE when broker_hub_url pin is unverified", name)
		assert.False(t, b.Waivable, "%s must be non-waivable", name)
		assert.Contains(t, b.Observed, "broker_hub_url_not_pinned")
	}
}

// TestDriver_DrainedUpstreamEmptyMapIsUnverified verifies that setting
// --drained-upstream when UpstreamRelayMap is empty fails closed (disables
// upstream-header excusal and records DrainedUpstreamMismatch -> INCOMPLETE).
func TestDriver_DrainedUpstreamEmptyMapIsUnverified(t *testing.T) {
	hubA := startFakeRelayServer(t, "hub-a")
	hubB := startFakeRelayServer(t, "hub-b")
	var calls atomic.Int64
	res, err := Run(context.Background(), Config{
		Mode:                   ModePhase2,
		Duration:               1500 * time.Millisecond,
		ControlProbeRate:       10.0,
		BaselineControlSamples: 5,
		DrainAfter:             300 * time.Millisecond,
		DrainDeadline:          600 * time.Millisecond,
		DrainedRelayInstanceID: "hub-b",
		DrainedUpstream:        "hub-a", // unverified because UpstreamRelayMap is empty
		UpstreamRelayMap:       nil,
		Agents: []AgentTarget{
			{AgentID: "a0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: hubA.URL},
			{AgentID: "a1", ProjectID: "p1", LaunchID: "l1", Token: "t1", HubURL: hubB.URL},
		},
		OnDrainTrigger: func(context.Context) error { return nil },
		ControlProbe: func(_ context.Context, _ string) error {
			if calls.Add(1) <= 7 { // 2 warmup + 5 baseline
				return nil
			}
			return &HTTPStatusError{Status: http.StatusInternalServerError, Upstream: "hub-a", Err: errors.New("boom")}
		},
	})
	require.NoError(t, err)
	assert.Contains(t, res.DrainedUpstreamMismatch, "unverified")
	assert.Greater(t, res.ControlProbeErrors, int64(0), "unverified drained_upstream must not excuse errors")
	assert.Equal(t, int64(0), res.DrainExcusedControlErrors)
}

// TestDriver_DrainRefuseProbeAcceptsFails verifies that planned_drain_refuses_new_streams
// invokes the real user-stream probe after drain trigger and ONLY PASSes on
// HTTP 503 from a non-drained upstream or WS close 4503; HTTP 500/502 or
// drained-upstream 503 report non-waivable INCOMPLETE, and acceptance FAILS.
func TestDriver_DrainRefuseProbeAcceptsFails(t *testing.T) {
	for _, tc := range []struct {
		name          string
		probeErr      error
		wantEvaluated bool
		wantPass      bool
		wantSubstr    string
		wantInconcl   bool
	}{
		{
			name:          "refused_with_http_503_from_non_drained_upstream_passes",
			probeErr:      &HTTPStatusError{Status: http.StatusServiceUnavailable, Upstream: "hub-a", Err: errors.New("session draining")},
			wantEvaluated: true,
			wantPass:      true,
			wantSubstr:    "HTTP 503",
		},
		{
			name:          "refused_with_ws_close_4503_passes",
			probeErr:      &websocket.CloseError{Code: int(conduit.CloseRelayRestart), Text: "relay_restart: session draining"},
			wantEvaluated: true,
			wantPass:      true,
			wantSubstr:    "WS close 4503",
		},
		{
			name:          "http_500_from_surviving_hub_is_not_pass",
			probeErr:      &HTTPStatusError{Status: http.StatusInternalServerError, Upstream: "hub-a", Err: errors.New("internal error")},
			wantEvaluated: false,
			wantPass:      false,
			wantInconcl:   true,
			wantSubstr:    "HTTP 500",
		},
		{
			name:          "http_502_from_drained_upstream_is_not_pass",
			probeErr:      &HTTPStatusError{Status: http.StatusBadGateway, Upstream: "hub-b", Err: errors.New("bad gateway")},
			wantEvaluated: false,
			wantPass:      false,
			wantInconcl:   true,
			wantSubstr:    "HTTP 502",
		},
		{
			name:          "http_503_from_drained_upstream_is_not_pass",
			probeErr:      &HTTPStatusError{Status: http.StatusServiceUnavailable, Upstream: "hub-b", Err: errors.New("listener closed")},
			wantEvaluated: false,
			wantPass:      false,
			wantInconcl:   true,
			wantSubstr:    "HTTP 503",
		},
		{
			name:          "unexpectedly_accepted_fails",
			probeErr:      nil,
			wantEvaluated: true,
			wantPass:      false,
			wantSubstr:    "refused=false",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hubB := startFakeRelayServer(t, "hub-b")
			var probeOnce sync.Once
			probeRan := make(chan struct{})
			res, err := Run(context.Background(), Config{
				Mode:                   ModePhase2,
				Duration:               1500 * time.Millisecond,
				ControlProbeRate:       4.0,
				BaselineControlSamples: 5,
				DrainAfter:             300 * time.Millisecond,
				DrainDeadline:          600 * time.Millisecond,
				DrainedRelayInstanceID: "hub-b",
				DrainedUpstream:        "hub-b",
				UpstreamRelayMap:       map[string]string{"hub-b": "hub-b"},
				Agents:                 []AgentTarget{{AgentID: "a0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: hubB.URL}},
				OnDrainTrigger:         func(context.Context) error { return nil },
				DrainAcceptedStream: func(ctx context.Context, _ string, ready chan<- struct{}) error {
					close(ready)
					select {
					case <-probeRan:
					case <-ctx.Done():
					}
					return nil
				},
				DrainRefuseProbe: func(context.Context, string) error {
					probeOnce.Do(func() { close(probeRan) })
					return tc.probeErr
				},
			})
			require.NoError(t, err)
			assert.True(t, res.DrainRefuseAttempted)
			assert.Equal(t, tc.wantPass, res.DrainRefuseObserved)
			assert.Equal(t, tc.wantInconcl, res.DrainRefuseInconclusive)
			rep := BuildReport(res, EvalOptions{
				ExpectDrain:            true,
				DrainAfter:             300 * time.Millisecond,
				DrainDeadline:          600 * time.Millisecond,
				DrainedRelayInstanceID: "hub-b",
				DrainedUpstream:        "hub-b",
			})
			b := findBar(t, rep.Bars, BarPlannedDrainRefusesNew)
			assert.False(t, b.Waivable)
			if tc.wantInconcl {
				assert.False(t, b.Evaluated, "non-refusal error must report INCOMPLETE, not PASS")
				assert.False(t, b.Pass)
				assert.Contains(t, b.Observed, "inconclusive")
				assert.Contains(t, b.Observed, tc.wantSubstr)
			} else if tc.wantPass {
				assert.Contains(t, res.DrainRefuseDetail, tc.wantSubstr)
				assert.Contains(t, b.Observed, "refused=true")
				// Verify pure PASS (Evaluated=true, Pass=true) on a full-profile report.
				fullRes, fullOpts := healthyDeliverResult()
				fullRes.DrainRefuseAttempted = res.DrainRefuseAttempted
				fullRes.DrainRefuseObserved = res.DrainRefuseObserved
				fullRes.DrainRefuseInconclusive = res.DrainRefuseInconclusive
				fullRes.DrainRefuseAgentID = res.DrainRefuseAgentID
				fullRes.DrainRefuseDetail = res.DrainRefuseDetail
				fullRep := BuildReport(fullRes, fullOpts)
				fb := findBar(t, fullRep.Bars, BarPlannedDrainRefusesNew)
				assert.True(t, fb.Evaluated && fb.Pass, "expected PASS on full profile for %s: %s", tc.name, fb.Observed)
			} else {
				assert.True(t, b.Evaluated)
				assert.False(t, b.Pass, "accepted user stream during drain must FAIL")
			}
		})
	}
}

// TestDriver_DrainRefuseProbeDrainedUpstreamDoesNotBurnBudget verifies that
// HTTP 503 responses attributed to the verified --drained-upstream do not
// consume the refusal probe's retry budget: the probe keeps retrying within
// the pre-re-admit deadline until a non-drained upstream gives a decisive
// answer (refusal -> PASS; unexpected accept -> FAIL) or the deadline expires
// (inconclusive -> INCOMPLETE with drained-upstream vs other error counts),
// while non-drained retryable errors remain bounded.
func TestDriver_DrainRefuseProbeDrainedUpstreamDoesNotBurnBudget(t *testing.T) {
	t.Run("drained_503_gt_4_then_non_drained_503_passes", func(t *testing.T) {
		hubB := startFakeRelayServer(t, "hub-b")
		var dials atomic.Int32
		var probeOnce sync.Once
		probeRan := make(chan struct{})
		res, err := Run(context.Background(), Config{
			Mode:                   ModePhase2,
			Duration:               2500 * time.Millisecond,
			ControlProbeRate:       4.0,
			BaselineControlSamples: 5,
			DrainAfter:             300 * time.Millisecond,
			DrainDeadline:          600 * time.Millisecond,
			DrainedRelayInstanceID: "hub-b",
			DrainedUpstream:        "hub-b",
			UpstreamRelayMap:       map[string]string{"hub-b": "hub-b"},
			Agents:                 []AgentTarget{{AgentID: "a0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: hubB.URL}},
			OnDrainTrigger:         func(context.Context) error { return nil },
			DrainAcceptedStream: func(ctx context.Context, _ string, ready chan<- struct{}) error {
				close(ready)
				select {
				case <-probeRan:
				case <-ctx.Done():
				}
				return nil
			},
			DrainRefuseProbe: func(context.Context, string) error {
				n := dials.Add(1)
				if n <= 6 {
					return &HTTPStatusError{Status: http.StatusServiceUnavailable, Upstream: "hub-b", Err: errors.New("listener closed")}
				}
				probeOnce.Do(func() { close(probeRan) })
				return &HTTPStatusError{Status: http.StatusServiceUnavailable, Upstream: "hub-a", Err: errors.New("session draining")}
			},
		})
		require.NoError(t, err)
		assert.Equal(t, int32(7), dials.Load(), "probe must continue past 4 drained-upstream 503s to reach surviving hub")
		assert.True(t, res.DrainRefuseAttempted)
		assert.True(t, res.DrainRefuseObserved, "non-drained 503 after 6 drained-upstream 503s must be observed: %s", res.DrainRefuseDetail)
		assert.False(t, res.DrainRefuseInconclusive)
		assert.Equal(t, 6, res.DrainRefuseDrainedUpstreamDials)
		assert.Equal(t, 0, res.DrainRefuseOtherErrorAttempts)
		assert.Contains(t, res.DrainRefuseDetail, "HTTP 503")
		assert.Contains(t, res.DrainRefuseDetail, "6 drained-upstream dials")

		fullRes, fullOpts := healthyDeliverResult()
		fullRes.DrainRefuseAttempted = res.DrainRefuseAttempted
		fullRes.DrainRefuseObserved = res.DrainRefuseObserved
		fullRes.DrainRefuseInconclusive = res.DrainRefuseInconclusive
		fullRes.DrainRefuseAgentID = res.DrainRefuseAgentID
		fullRes.DrainRefuseDetail = res.DrainRefuseDetail
		fullRes.DrainRefuseDrainedUpstreamDials = res.DrainRefuseDrainedUpstreamDials
		rep := BuildReport(fullRes, fullOpts)
		assert.Equal(t, 6, rep.Drain.RefuseDrainedUpstreamDials)
		b := findBar(t, rep.Bars, BarPlannedDrainRefusesNew)
		assert.True(t, b.Evaluated && b.Pass, "expected PASS: %s", b.Observed)
	})

	t.Run("drained_503_until_probe_deadline_is_inconclusive_with_counts", func(t *testing.T) {
		hubB := startFakeRelayServer(t, "hub-b")
		var dials atomic.Int32
		var probeOnce sync.Once
		probeRan := make(chan struct{})
		res, err := Run(context.Background(), Config{
			Mode:                     ModePhase2,
			Duration:                 2500 * time.Millisecond,
			ControlProbeRate:         4.0,
			BaselineControlSamples:   5,
			DrainAfter:               300 * time.Millisecond,
			DrainDeadline:            600 * time.Millisecond,
			DrainRefuseProbeDeadline: 750 * time.Millisecond,
			DrainedRelayInstanceID:   "hub-b",
			DrainedUpstream:          "hub-b",
			UpstreamRelayMap:         map[string]string{"hub-b": "hub-b"},
			Agents:                   []AgentTarget{{AgentID: "a0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: hubB.URL}},
			OnDrainTrigger:           func(context.Context) error { return nil },
			DrainAcceptedStream: func(ctx context.Context, _ string, ready chan<- struct{}) error {
				close(ready)
				select {
				case <-probeRan:
				case <-ctx.Done():
				}
				return nil
			},
			DrainRefuseProbe: func(ctx context.Context, _ string) error {
				probeOnce.Do(func() { close(probeRan) })
				n := dials.Add(1)
				if n >= 5 {
					// Block until the probe deadline cuts off this dial and
					// return an unwrapped timeout error (like net.Error from
					// conn.SetReadDeadline) to verify deadline-cut dials are
					// never counted as other error attempts.
					<-ctx.Done()
					return errors.New("read tcp: i/o timeout")
				}
				return &HTTPStatusError{Status: http.StatusServiceUnavailable, Upstream: "hub-b", Err: errors.New("listener closed")}
			},
		})
		require.NoError(t, err)
		assert.Equal(t, int32(5), dials.Load(), "probe must make 4 drained-upstream dials plus 1 deadline-cut dial")
		assert.True(t, res.DrainRefuseAttempted)
		assert.False(t, res.DrainRefuseObserved)
		assert.True(t, res.DrainRefuseInconclusive)
		assert.Equal(t, 4, res.DrainRefuseDrainedUpstreamDials)
		assert.Equal(t, 0, res.DrainRefuseOtherErrorAttempts, "deadline-cut dial must not be counted as an other error attempt")
		assert.Contains(t, res.DrainRefuseDetail, "inconclusive after 4 drained-upstream dials and 0 other error attempts")

		rep := BuildReport(res, EvalOptions{
			ExpectDrain:            true,
			DrainAfter:             300 * time.Millisecond,
			DrainDeadline:          600 * time.Millisecond,
			DrainedRelayInstanceID: "hub-b",
			DrainedUpstream:        "hub-b",
		})
		assert.Equal(t, 4, rep.Drain.RefuseDrainedUpstreamDials)
		assert.Equal(t, 0, rep.Drain.RefuseOtherErrorAttempts)
		b := findBar(t, rep.Bars, BarPlannedDrainRefusesNew)
		assert.False(t, b.Evaluated)
		assert.False(t, b.Pass)
		assert.False(t, b.Waivable)
		assert.Contains(t, b.Observed, "4 drained-upstream dials and 0 other error attempts")
	})

	t.Run("drained_503_gt_4_then_accept_still_fails", func(t *testing.T) {
		hubB := startFakeRelayServer(t, "hub-b")
		var dials atomic.Int32
		var probeOnce sync.Once
		probeRan := make(chan struct{})
		res, err := Run(context.Background(), Config{
			Mode:                   ModePhase2,
			Duration:               2500 * time.Millisecond,
			ControlProbeRate:       4.0,
			BaselineControlSamples: 5,
			DrainAfter:             300 * time.Millisecond,
			DrainDeadline:          600 * time.Millisecond,
			DrainedRelayInstanceID: "hub-b",
			DrainedUpstream:        "hub-b",
			UpstreamRelayMap:       map[string]string{"hub-b": "hub-b"},
			Agents:                 []AgentTarget{{AgentID: "a0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: hubB.URL}},
			OnDrainTrigger:         func(context.Context) error { return nil },
			DrainAcceptedStream: func(ctx context.Context, _ string, ready chan<- struct{}) error {
				close(ready)
				select {
				case <-probeRan:
				case <-ctx.Done():
				}
				return nil
			},
			DrainRefuseProbe: func(context.Context, string) error {
				n := dials.Add(1)
				if n <= 5 {
					return &HTTPStatusError{Status: http.StatusServiceUnavailable, Upstream: "hub-b", Err: errors.New("listener closed")}
				}
				probeOnce.Do(func() { close(probeRan) })
				return nil
			},
		})
		require.NoError(t, err)
		assert.Equal(t, int32(6), dials.Load())
		assert.True(t, res.DrainRefuseAttempted)
		assert.False(t, res.DrainRefuseObserved)
		assert.False(t, res.DrainRefuseInconclusive)
		assert.Equal(t, 5, res.DrainRefuseDrainedUpstreamDials)
		assert.Contains(t, res.DrainRefuseDetail, "5 drained-upstream dials")

		rep := BuildReport(res, EvalOptions{
			ExpectDrain:            true,
			DrainAfter:             300 * time.Millisecond,
			DrainDeadline:          600 * time.Millisecond,
			DrainedRelayInstanceID: "hub-b",
			DrainedUpstream:        "hub-b",
		})
		b := findBar(t, rep.Bars, BarPlannedDrainRefusesNew)
		assert.True(t, b.Evaluated)
		assert.False(t, b.Pass, "unexpectedly accepted stream after drained-upstream 503s must still FAIL")
		assert.Contains(t, b.Observed, "refused=false")
	})

	t.Run("non_drained_retryable_errors_remain_bounded", func(t *testing.T) {
		hubB := startFakeRelayServer(t, "hub-b")
		var dials atomic.Int32
		var probeOnce sync.Once
		probeRan := make(chan struct{})
		res, err := Run(context.Background(), Config{
			Mode:                   ModePhase2,
			Duration:               3000 * time.Millisecond,
			ControlProbeRate:       4.0,
			BaselineControlSamples: 5,
			DrainAfter:             300 * time.Millisecond,
			DrainDeadline:          600 * time.Millisecond,
			DrainedRelayInstanceID: "hub-b",
			DrainedUpstream:        "hub-b",
			UpstreamRelayMap:       map[string]string{"hub-b": "hub-b"},
			Agents:                 []AgentTarget{{AgentID: "a0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: hubB.URL}},
			OnDrainTrigger:         func(context.Context) error { return nil },
			DrainAcceptedStream: func(ctx context.Context, _ string, ready chan<- struct{}) error {
				close(ready)
				select {
				case <-probeRan:
				case <-ctx.Done():
				}
				return nil
			},
			DrainRefuseProbe: func(context.Context, string) error {
				probeOnce.Do(func() { close(probeRan) })
				n := dials.Add(1)
				if n <= 2 {
					return &HTTPStatusError{Status: http.StatusServiceUnavailable, Upstream: "hub-b", Err: errors.New("listener closed")}
				}
				return &HTTPStatusError{Status: http.StatusInternalServerError, Upstream: "hub-a", Err: errors.New("internal error")}
			},
		})
		require.NoError(t, err)
		assert.Equal(t, int32(6), dials.Load(), "2 drained-upstream 503s + 4 bounded non-drained retryable errors")
		assert.True(t, res.DrainRefuseAttempted)
		assert.False(t, res.DrainRefuseObserved)
		assert.True(t, res.DrainRefuseInconclusive)
		assert.Equal(t, 2, res.DrainRefuseDrainedUpstreamDials)
		assert.Equal(t, 4, res.DrainRefuseOtherErrorAttempts)
		assert.Contains(t, res.DrainRefuseDetail, "inconclusive after 2 drained-upstream dials and 4 other error attempts")
		assert.Contains(t, res.DrainRefuseDetail, "HTTP 500")

		rep := BuildReport(res, EvalOptions{
			ExpectDrain:            true,
			DrainAfter:             300 * time.Millisecond,
			DrainDeadline:          600 * time.Millisecond,
			DrainedRelayInstanceID: "hub-b",
			DrainedUpstream:        "hub-b",
		})
		assert.Equal(t, 2, rep.Drain.RefuseDrainedUpstreamDials)
		assert.Equal(t, 4, rep.Drain.RefuseOtherErrorAttempts)
	})

	t.Run("singular_plural_grammar_in_detail", func(t *testing.T) {
		assert.Equal(t, "HTTP 503 (after 1 drained-upstream dial)", formatDrainRefuseDetail("HTTP 503", 1, 0))
		assert.Equal(t, "HTTP 503 (after 1 drained-upstream dial, 1 other error attempt)", formatDrainRefuseDetail("HTTP 503", 1, 1))
		assert.Equal(t, "HTTP 503 (after 2 drained-upstream dials, 1 other error attempt)", formatDrainRefuseDetail("HTTP 503", 2, 1))
		assert.Equal(t, "HTTP 503", formatDrainRefuseDetail("HTTP 503", 0, 0))
	})
}

// TestDriver_DrainRefuseProbeHoldsReconnectUntilProbeReturns verifies that
// PauseReconnect holds the probed agent's replacement reconnect dial until the
// refusal probe finishes, and releases it on both the decisive-answer path and
// the OnDrainTrigger-error path.
func TestDriver_DrainRefuseProbeHoldsReconnectUntilProbeReturns(t *testing.T) {
	t.Run("held_during_probe_and_released_on_decisive_answer", func(t *testing.T) {
		relay := startControllableFakeRelayServer(t, "hub-b")
		var probeDials atomic.Int32
		var relayDialsBeforeDecisive atomic.Int32
		var probeOnce sync.Once
		probeRan := make(chan struct{})
		res, err := Run(context.Background(), Config{
			Mode:                   ModePhase2,
			Duration:               3000 * time.Millisecond,
			ControlProbeRate:       4.0,
			BaselineControlSamples: 5,
			DrainAfter:             200 * time.Millisecond,
			DrainDeadline:          600 * time.Millisecond,
			DrainedRelayInstanceID: "hub-b",
			DrainedUpstream:        "hub-b",
			UpstreamRelayMap:       map[string]string{"hub-b": "hub-b"},
			Agents:                 []AgentTarget{{AgentID: "a0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: relay.URL}},
			OnDrainTrigger: func(context.Context) error {
				// Close the active conduit session immediately so the agent
				// attempts to reconnect right away; PauseReconnect must hold
				// that reconnect dial until DrainRefuseProbe exits.
				relay.closeFirstSession()
				return nil
			},
			DrainAcceptedStream: func(ctx context.Context, _ string, ready chan<- struct{}) error {
				close(ready)
				select {
				case <-probeRan:
				case <-ctx.Done():
				}
				return nil
			},
			DrainRefuseProbe: func(context.Context, string) error {
				n := probeDials.Add(1)
				if n <= 3 {
					return &HTTPStatusError{Status: http.StatusServiceUnavailable, Upstream: "hub-b", Err: errors.New("listener closed")}
				}
				relayDialsBeforeDecisive.Store(relay.dials.Load())
				probeOnce.Do(func() { close(probeRan) })
				return &HTTPStatusError{Status: http.StatusServiceUnavailable, Upstream: "hub-a", Err: errors.New("session draining")}
			},
			OnLoadComplete: func(ctx context.Context) error {
				select {
				case <-relay.secondDialCh:
				case <-time.After(1 * time.Second):
				case <-ctx.Done():
				}
				return nil
			},
		})
		require.NoError(t, err)
		assert.True(t, res.DrainRefuseObserved)
		assert.Equal(t, int32(1), relayDialsBeforeDecisive.Load(), "probed agent must not reconnect while DrainRefuseProbe is still running")
		assert.GreaterOrEqual(t, relay.dials.Load(), int32(2), "probed agent reconnect must be released after decisive refusal")
	})

	t.Run("released_on_drain_trigger_error", func(t *testing.T) {
		relay := startControllableFakeRelayServer(t, "hub-b")
		res, err := Run(context.Background(), Config{
			Mode:                   ModePhase2,
			Duration:               2000 * time.Millisecond,
			ControlProbeRate:       4.0,
			BaselineControlSamples: 5,
			DrainAfter:             200 * time.Millisecond,
			DrainDeadline:          600 * time.Millisecond,
			DrainedRelayInstanceID: "hub-b",
			DrainedUpstream:        "hub-b",
			UpstreamRelayMap:       map[string]string{"hub-b": "hub-b"},
			Agents:                 []AgentTarget{{AgentID: "a0", ProjectID: "p1", LaunchID: "l0", Token: "t0", HubURL: relay.URL}},
			OnDrainTrigger: func(context.Context) error {
				relay.closeFirstSession()
				return errors.New("simulated drain trigger failure")
			},
			DrainAcceptedStream: func(_ context.Context, _ string, ready chan<- struct{}) error {
				close(ready)
				return nil
			},
			DrainRefuseProbe: func(context.Context, string) error {
				t.Error("DrainRefuseProbe must not run when OnDrainTrigger returns an error")
				return nil
			},
			OnLoadComplete: func(ctx context.Context) error {
				select {
				case <-relay.secondDialCh:
				case <-time.After(1 * time.Second):
				case <-ctx.Done():
				}
				return nil
			},
		})
		require.NoError(t, err)
		assert.False(t, res.DrainRefuseAttempted)
		assert.GreaterOrEqual(t, relay.dials.Load(), int32(2), "probed agent reconnect must be released on OnDrainTrigger error")
	})
}

// TestBrokerRPC_OneHundredPctRemoteZeroLocalIsIncomplete verifies L6b requires
// both remote > 0 and local > 0 (not 100% remote with 0 local).
func TestBrokerRPC_OneHundredPctRemoteZeroLocalIsIncomplete(t *testing.T) {
	res, opts := healthyDeliverResult()
	res.Mode = ModeBrokerRPC
	res.Duration = 30 * time.Second
	res.BrokerRPCsRemote = 500
	res.BrokerRPCsLocal = 0
	res.BrokerRPCsRemotePreDrain = 250
	res.BrokerRPCsLocalPreDrain = 0
	opts.AllowUnevaluated = nil
	rep := BuildReport(res, opts)
	assert.Equal(t, VerdictIncomplete, rep.Verdict, FormatTable(rep))
	b := findBar(t, rep.Bars, BarBrokerRPCErrors)
	assert.False(t, b.Evaluated)
	assert.Contains(t, b.Observed, "both remote > 0 and local > 0 required")
}

// TestProfileDeviation_MarksEveryLoadDependentBarIncomplete verifies the global
// profile-deviation post-pass marks every load-dependent bar (including
// http_429_count) non-waivable INCOMPLETE when the profile deviates.
func TestProfileDeviation_MarksEveryLoadDependentBarIncomplete(t *testing.T) {
	res, opts := healthyDeliverResult()
	res.AgentCount = 2 // deviates from L6Agents=50
	rep := BuildReport(res, opts)
	assert.Equal(t, VerdictIncomplete, rep.Verdict, FormatTable(rep))
	b429 := findBar(t, rep.Bars, BarHTTP429Count)
	assert.False(t, b429.Evaluated, "http_429_count must be INCOMPLETE on profile deviation")
	assert.False(t, b429.Waivable)
	assert.Contains(t, b429.Observed, "profile_deviation")
}
