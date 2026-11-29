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
	"sync/atomic"
	"testing"
	"time"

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
		DrainTriggeredAt:               now.Add(-35 * time.Second),
		Drain4503Count:                 2,
		Drain4503RelayRestartCount:     2,
		Drain4503Delays:                []time.Duration{12500 * time.Millisecond},
		DrainAcceptedStreamAttempted:   true,
		DrainAcceptedStreamEstablished: true,
		DrainAcceptedStreamFinished:    true,
		DrainAcceptedStreamRelay:       "hub-b",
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
		MemoryBudgetBytes:      512 * 1024 * 1024,
		ExpectDrain:            true,
		HubShutdownGrace:       15 * time.Second,
		DrainDeadline:          13 * time.Second,
		DrainDeadlineTolerance: 5 * time.Second,
		DrainedRelayInstanceID: "hub-b",
		MessageRowsCreated:     1455,
		MessagePOSTAttempts:    1455,
		PGRowsChecked:          true,
		PGRowsTotal:            1455,
		PGRowsDelivered:        1455,
		PGStateBreakdown:       map[string]int64{"delivered:delivered": 1455},
		AllowUnevaluated:       []string{BarRotateTokenMix, BarPlannedDrainRefusesNew},
	}
	return res, opts
}

// TestAdversarial_DegradedInputsNeverPass verifies that every pass bar in
// hack/conduit-c19/BARS.md catches degraded inputs and yields FAIL or
// INCOMPLETE (never PASS).
func TestAdversarial_DegradedInputsNeverPass(t *testing.T) {
	// Baseline sanity check: healthy inputs must PASS.
	baseRes, baseOpts := healthyDeliverResult()
	baseRep := BuildReport(baseRes, baseOpts)
	require.Equal(t, VerdictPass, baseRep.Verdict, "healthy baseline must PASS:\n%s", FormatTable(baseRep))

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
			name:        "planned_drain_refuses_new_streams_unwaived_is_incomplete",
			wantVerdict: VerdictIncomplete,
			degrade: func(_ *Result, opts *EvalOptions) {
				opts.AllowUnevaluated = []string{BarRotateTokenMix}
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

	// Positive counterpart: 502 ("no HTTP endpoint configured") and 503
	// inside the bounded broker relocation window are classified into
	// BrokerRelocationErrors and PASS.
	t.Run("broker_relocation_in_window_502_and_503_excused_passes", func(t *testing.T) {
		err502 := &HTTPStatusError{
			Status:   502,
			Upstream: "hub-a",
			Err:      errors.New(`runtime broker "b1" has no HTTP endpoint configured (control channel may be required)`),
		}
		err503 := &HTTPStatusError{Status: 503, Upstream: "hub-a"}
		assert.True(t, ShouldExcuseBrokerRelocationError(true, err502))
		assert.True(t, ShouldExcuseBrokerRelocationError(true, err503))

		res, opts := healthyDeliverResult()
		res.BrokerRelocationErrors = 12
		res.BrokerRelocationWindow = 1200 * time.Millisecond
		res.BrokerRelocationBudget = 8 * time.Second
		rep := BuildReport(res, opts)
		assert.True(t, rep.Pass, "in-window broker relocation 502/503 must PASS:\n%s", FormatTable(rep))
		assert.Equal(t, int64(12), rep.Counts.BrokerRelocationErrors)
		assert.InDelta(t, 1200.0, rep.Counts.BrokerRelocationWindowMS, 1.0)
	})

	t.Run("pg_rows_delivered_waivable_only_with_explicit_reason", func(t *testing.T) {
		res, opts := healthyDeliverResult()
		opts.PGRowsChecked = false
		opts.PGWaiverReason = "verified externally via psql: 1455/1455 delivered"
		opts.AllowUnevaluated = append(opts.AllowUnevaluated, BarPGRowsDelivered)
		rep := BuildReport(res, opts)
		assert.Equal(t, VerdictPass, rep.Verdict, "pg_rows_delivered with explicit reason must be waivable:\n%s", FormatTable(rep))
		assert.Equal(t, opts.PGWaiverReason, rep.PGCheck.WaiverReason)
		pgBar := findBar(t, rep.Bars, BarPGRowsDelivered)
		assert.True(t, pgBar.Waivable)
		assert.True(t, pgBar.Waived)
		assert.False(t, pgBar.Pass)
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
