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
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
)

// Frozen Phase 8 L6 profile constants (phase8-testbed-package.md §3.2 rows
// L6a, L6b, L6c and v2.17 / v2.22 §6.2). All workload-profile gating and
// deviation disclosure is driven from these definitions in one place so no bar
// can vacuously PASS on weakened flags.
const (
	L6MinAgents                 = 50
	L6Phase2MinDuration         = 30 * time.Second
	L6BrokerRPCMinDuration      = 30 * time.Second
	L6DeliverMinDuration        = 45 * time.Second
	L6MinBaselineSamples        = MinRobustBaselineSamples // 25
	L6MinControlProbeRate       = DefaultControlProbeRate  // 4.0 Hz
	L6Phase2MinPTYCount         = 4
	L6MaxDeliverInterval        = 2 * time.Second
	L6RequiredExtraSubmits      = 2
	L6RequiredExtraSubmitDelay  = 300 * time.Millisecond
	L6MinLargeBodyCount         = 10
	L6MinRPCConcurrency         = conduit.DefaultMaxConcurrentRPCs          // 128
	L6MinSustainedConcShare     = 0.70                                      // >= 70% of 100ms steady-state samples >= 116
	L6MinRemotePeriodicShare    = 0.40                                      // >= 40% of periodic deliveries cross a relay hop (pre-drain)
	L6MinRemoteLargeCount       = int64(4)                                  // >= 4/10 512 KiB deliveries cross a relay hop (pre-drain)
	L6MinRemoteLargeShare       = 0.40                                      // >= 40% of 512 KiB deliveries cross a relay hop
	L6Phase2MinCrossNodeShare   = 0.40                                      // >= 40% of L6a agents on non-majority hub (split across hubs)
	L6Phase2MinFlowingBulkBytes = int64(1024 * 1024)                        // >= 1 MiB transferred on flowing bulk TCP stream in L6a
	L6MaxDrainToleranceFraction = 0.5                                       // drain-deadline-tolerance <= drain_deadline / 2
	L6MaxDrainToleranceCap      = 10 * time.Second                          // absolute cap on drain-deadline-tolerance
	L6HubShutdownGrace          = 15 * time.Second                          // frozen L6 hub shutdown_grace
	L6DrainGraceHeadroom        = 2 * time.Second                           // hub Conduit drain cap = shutdown_grace - 2s
	L6DrainDeadline             = L6HubShutdownGrace - L6DrainGraceHeadroom // 13s
	L6MinControlLoadFraction    = 0.90                                      // load_n >= 90% of expected control probe ticks
	L6MinBrokerRPCRemoteShare   = 0.25                                      // >= 25% of broker /logs RPCs cross a relay hop in L6b
	L6MaxClockSkewAbs           = time.Duration(0)                          // Lane 2a single-host profile requires 0 clock skew
)

// L6Profile describes the frozen acceptance workload requirements for a C19 mode.
type L6Profile struct {
	Name                     string        `json:"name"`
	MinAgents                int           `json:"min_agents"`
	MinDuration              time.Duration `json:"min_duration"`
	MinBaselineSamples       int           `json:"min_baseline_samples"`
	MinControlProbeRate      float64       `json:"min_control_probe_rate"`
	MinPTYCount              int           `json:"min_pty_count,omitempty"`
	MaxConcurrentRPCsDefault int           `json:"max_concurrent_rpcs_default"`
	RequireBrokerRPC         bool          `json:"require_broker_rpc,omitempty"`
	MinRPCConcurrency        int           `json:"min_rpc_concurrency,omitempty"`
	MinSustainedConcShare    float64       `json:"min_sustained_conc_share,omitempty"`
	MaxDeliverInterval       time.Duration `json:"max_deliver_interval,omitempty"`
	RequiredExtraSubmits     int           `json:"required_extra_submits,omitempty"`
	RequiredExtraSubmitDelay time.Duration `json:"required_extra_submit_delay,omitempty"`
	MinLargeBodyCount        int           `json:"min_large_body_count,omitempty"`
	MinRemotePeriodicShare   float64       `json:"min_remote_periodic_share,omitempty"`
	MinRemoteLargeCount      int64         `json:"min_remote_large_count,omitempty"`
}

// L6ProfileForMode returns the frozen L6 profile specification for mode.
func L6ProfileForMode(mode Mode) L6Profile {
	base := L6Profile{
		MinAgents:                L6MinAgents,
		MinBaselineSamples:       L6MinBaselineSamples,
		MinControlProbeRate:      L6MinControlProbeRate,
		MaxConcurrentRPCsDefault: conduit.DefaultMaxConcurrentRPCs,
	}
	switch mode {
	case ModePhase2:
		base.Name = "L6a"
		base.MinDuration = L6Phase2MinDuration
		base.MinPTYCount = L6Phase2MinPTYCount
	case ModeBrokerRPC:
		base.Name = "L6b"
		base.MinDuration = L6BrokerRPCMinDuration
		base.RequireBrokerRPC = true
		base.MinRPCConcurrency = L6MinRPCConcurrency
		base.MinSustainedConcShare = L6MinSustainedConcShare
	default: // ModeDeliver
		base.Name = "L6c"
		base.MinDuration = L6DeliverMinDuration
		base.RequireBrokerRPC = true
		base.MinRPCConcurrency = L6MinRPCConcurrency
		base.MinSustainedConcShare = L6MinSustainedConcShare
		base.MaxDeliverInterval = L6MaxDeliverInterval
		base.RequiredExtraSubmits = L6RequiredExtraSubmits
		base.RequiredExtraSubmitDelay = L6RequiredExtraSubmitDelay
		base.MinLargeBodyCount = L6MinLargeBodyCount
		base.MinRemotePeriodicShare = L6MinRemotePeriodicShare
		base.MinRemoteLargeCount = L6MinRemoteLargeCount
	}
	return base
}

// WorkloadParams echoes every workload configuration parameter in the JSON
// report alongside any deviations from the selected mode's frozen L6 profile.
type WorkloadParams struct {
	Profile                    string            `json:"profile"`
	Agents                     int               `json:"agents"`
	DurationMS                 int64             `json:"duration_ms"`
	DeliverIntervalMS          int64             `json:"deliver_interval_ms,omitempty"`
	ExtraSubmits               int               `json:"extra_submits"`
	ExtraSubmitDelayMS         int64             `json:"extra_submit_delay_ms"`
	LargeBodyCount             int               `json:"large_body_count"`
	LargeBodyPacingMS          int64             `json:"large_body_pacing_ms"`
	PTYCount                   int               `json:"pty_count"`
	BaselineSamples            int               `json:"baseline_samples"`
	DeliverBaselineConcurrency int               `json:"deliver_baseline_concurrency,omitempty"`
	ControlProbeRate           float64           `json:"control_probe_rate"`
	RPCConcurrency             int               `json:"rpc_concurrency"`
	RPCPacingMS                int64             `json:"rpc_pacing_ms"`
	BrokerRPCLatencyMS         int64             `json:"broker_rpc_latency_ms"`
	BrokerRPCCount             int               `json:"broker_rpc_count,omitempty"`
	EffectiveMaxConcurrentRPCs int               `json:"effective_max_concurrent_rpcs"`
	BrokerDebounceMS           int64             `json:"broker_debounce_ms,omitempty"`
	ClockSkewMS                float64           `json:"clock_skew_ms"`
	HubShutdownGraceMS         int64             `json:"hub_shutdown_grace_ms,omitempty"`
	DrainAfterMS               int64             `json:"drain_after_ms,omitempty"`
	DrainCmd                   string            `json:"drain_cmd,omitempty"`
	DrainDeadlineMS            int64             `json:"drain_deadline_ms,omitempty"`
	DrainDeadlineToleranceMS   int64             `json:"drain_deadline_tolerance_ms,omitempty"`
	DrainPOSTRetryBudgetMS     int64             `json:"drain_post_retry_budget_ms,omitempty"`
	DrainedUpstream            string            `json:"drained_upstream,omitempty"`
	DrainedRelayID             string            `json:"drained_relay_id,omitempty"`
	BrokerUpstream             string            `json:"broker_upstream,omitempty"`
	BrokerHubPinnedVerified    bool              `json:"broker_hub_pinned_verified"`
	UpstreamRelayMap           map[string]string `json:"upstream_relay_map,omitempty"`
	StalledTunnel              bool              `json:"stalled_tunnel"`
	FlowingBulkTCP             bool              `json:"flowing_bulk_tcp,omitempty"`
	CandidateSHA               string            `json:"candidate_sha,omitempty"`
	BuildRevision              string            `json:"build_revision,omitempty"`
	BuildRevisionSource        string            `json:"build_revision_source,omitempty"`
	CandidateSHAMismatch       string            `json:"candidate_sha_mismatch,omitempty"`
	ProfileDeviations          []string          `json:"profile_deviations,omitempty"`
}

// IsWaivableBarName reports whether name is in the strict allowlist of bars
// that may ever be waived via --allow-unevaluated (only bars unmeasurable by
// design: rotate_token_mix, and pg_rows_delivered when paired with an explicit
// external-verification reason AND matching numeric row counts).
func IsWaivableBarName(name string) bool {
	switch name {
	case BarRotateTokenMix, BarPGRowsDelivered:
		return true
	default:
		return false
	}
}

// IsLoadDependentBar reports whether bar name depends on the frozen L6 workload
// profile (so any profile deviation must mark it non-waivable INCOMPLETE rather
// than allowing per-bar PASS citation from a weakened run).
func IsLoadDependentBar(name string) bool {
	return name != BarRotateTokenMix
}

// EvaluateProfileDeviations compares the echoed workload parameters against the
// frozen L6 profile for mode. It returns the complete ordered list of deviation
// labels and a map from canonical bar name to the specific deviations that make
// that bar INCOMPLETE (never waivable, and never downgrading a FAIL).
func EvaluateProfileDeviations(mode Mode, w WorkloadParams) (all []string, byBar map[string][]string) {
	p := L6ProfileForMode(mode)
	byBar = make(map[string][]string)
	add := func(label string, bars ...string) {
		all = append(all, label)
		for _, b := range bars {
			byBar[b] = append(byBar[b], label)
		}
	}

	if strings.TrimSpace(w.CandidateSHA) == "" {
		add("candidate_sha_missing")
	} else if !IsValidCandidateSHA(w.CandidateSHA) {
		add(fmt.Sprintf("candidate_sha_invalid=%q", w.CandidateSHA))
	} else if w.CandidateSHAMismatch != "" {
		add(fmt.Sprintf("candidate_sha_mismatch=%s!=%s", w.CandidateSHA, w.BuildRevision))
	} else if w.BuildRevisionSource == "unavailable" || strings.TrimSpace(w.BuildRevision) == "" {
		add("candidate_sha_unverified=build_revision_source:unavailable")
	}

	if w.Agents < p.MinAgents {
		bars := []string{BarControlP99Added}
		switch mode {
		case ModeBrokerRPC:
			bars = append(bars, BarBrokerSessionConcurrency)
		case ModeDeliver:
			bars = append(bars, BarOfferedLoad, BarDeliverPasteP99, BarSendToReceiptMax, BarCombinedDeliver)
		}
		add(fmt.Sprintf("agents=%d<%d", w.Agents, p.MinAgents), bars...)
	}

	if minDurMS := p.MinDuration.Milliseconds(); minDurMS > 0 && w.DurationMS < minDurMS {
		bars := []string{BarControlP99Added}
		switch mode {
		case ModeBrokerRPC:
			bars = append(bars, BarBrokerSessionConcurrency)
		case ModeDeliver:
			bars = append(bars, BarOfferedLoad, BarDeliverPasteP99, BarSendToReceiptMax, BarCombinedDeliver, BarBrokerSessionConcurrency)
		}
		add(fmt.Sprintf("duration_ms=%d<%d", w.DurationMS, minDurMS), bars...)
	}

	if w.ControlProbeRate > 0 && w.ControlProbeRate < p.MinControlProbeRate {
		add(fmt.Sprintf("control_probe_rate=%.2f<%.2f", w.ControlProbeRate, p.MinControlProbeRate), BarControlP99Added)
	}

	if p.MinPTYCount > 0 && w.PTYCount < p.MinPTYCount {
		add(fmt.Sprintf("pty_count=%d<%d", w.PTYCount, p.MinPTYCount), BarSessionStall, BarControlP99Added)
	}

	if w.EffectiveMaxConcurrentRPCs != p.MaxConcurrentRPCsDefault {
		add(fmt.Sprintf("non_default_max_concurrent_rpcs=%d", w.EffectiveMaxConcurrentRPCs), BarHTTP429Count)
	}

	if w.DrainDeadlineMS > 0 {
		graceMS := w.HubShutdownGraceMS
		if graceMS <= 0 {
			graceMS = L6HubShutdownGrace.Milliseconds()
		}
		if graceMS != L6HubShutdownGrace.Milliseconds() {
			add(fmt.Sprintf("hub_shutdown_grace_ms=%d!=%d", graceMS, L6HubShutdownGrace.Milliseconds()), BarPlannedDrain4503)
		}
		expectedDeadlineMS := graceMS - L6DrainGraceHeadroom.Milliseconds()
		if w.DrainDeadlineMS != expectedDeadlineMS {
			add(fmt.Sprintf("drain_deadline_ms=%d!=%d", w.DrainDeadlineMS, expectedDeadlineMS), BarPlannedDrain4503)
		}
		if w.DrainDeadlineToleranceMS > 0 {
			maxTolMS := min(int64(float64(w.DrainDeadlineMS)*L6MaxDrainToleranceFraction), L6MaxDrainToleranceCap.Milliseconds())
			if w.DrainDeadlineToleranceMS > maxTolMS {
				add(fmt.Sprintf("drain_deadline_tolerance_ms=%d>%d", w.DrainDeadlineToleranceMS, maxTolMS), BarPlannedDrain4503)
			}
		}
	}

	if p.RequireBrokerRPC {
		if w.RPCConcurrency < p.MinRPCConcurrency {
			add(fmt.Sprintf("rpc_concurrency=%d<%d", w.RPCConcurrency, p.MinRPCConcurrency), BarBrokerSessionConcurrency)
		}
		if w.BrokerRPCCount > 0 {
			add(fmt.Sprintf("bounded_broker_rpc_count=%d", w.BrokerRPCCount), BarBrokerSessionConcurrency)
		}
	}

	if mode == ModeDeliver {
		maxIntMS := p.MaxDeliverInterval.Milliseconds()
		if w.DeliverIntervalMS > maxIntMS {
			add(fmt.Sprintf("deliver_interval_ms=%d>%d", w.DeliverIntervalMS, maxIntMS),
				BarOfferedLoad, BarControlP99Added, BarDeliverPasteP99, BarSendToReceiptMax, BarCombinedDeliver)
		}
		if w.ExtraSubmits != p.RequiredExtraSubmits {
			add(fmt.Sprintf("extra_submits=%d!=%d", w.ExtraSubmits, p.RequiredExtraSubmits),
				BarDeliverPasteP99, BarCombinedDeliver)
		}
		reqDelayMS := p.RequiredExtraSubmitDelay.Milliseconds()
		if w.ExtraSubmitDelayMS != reqDelayMS {
			add(fmt.Sprintf("extra_submit_delay_ms=%d!=%d", w.ExtraSubmitDelayMS, reqDelayMS),
				BarDeliverPasteP99, BarCombinedDeliver)
		}
		if w.LargeBodyCount < p.MinLargeBodyCount {
			add(fmt.Sprintf("large_body_count=%d<%d", w.LargeBodyCount, p.MinLargeBodyCount),
				BarDeliverPasteP99)
		}
		if w.ClockSkewMS != 0 {
			add(fmt.Sprintf("clock_skew_ms=%.1f!=0", w.ClockSkewMS),
				BarSendToReceiptMax, BarCombinedDeliver)
		}
	}

	return all, byBar
}
