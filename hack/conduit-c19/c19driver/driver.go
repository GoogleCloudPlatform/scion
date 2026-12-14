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

// Package c19driver implements the Criterion 19 Conduit load profile used by
// both the CI functional smoke test (pkg/hub/conduit_ha_c19_test.go) and the
// live load-driver CLI binary (hack/conduit-c19/main.go). This package is
// validation tooling and is not shipped in production binaries.
package c19driver

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/internal/conduittest"
	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
	"github.com/gorilla/websocket"
)

// LargeBodyBytes is the 512 KiB payload size exercised by the C19 profile.
// LargeBodyMinBytes is the minimum agent-received text size classified as a
// 512 KiB delivery (accounting for Hub DeliveryText framing overhead when 33
// rows are coalesced within the 512 KiB MaxDeliverText cap).
const (
	LargeBodyBytes    = 512 * 1024
	LargeBodyMinBytes = LargeBodyBytes - 16*1024
)

// DefaultControlProbeRate is the default under-load control probe frequency (Hz).
const DefaultControlProbeRate = 4.0

// brokerDrainOnEndGap bounds the brief interval between a server-side hub drain
// trigger and the broker client's OnEnd GoAway callback when the broker sits on
// the drained relay.
const brokerDrainOnEndGap = 8 * time.Second

// Mode selects which Criterion 19 traffic mix to execute.
type Mode string

const (
	// ModePhase2 runs Phase 2 traffic: PTY echo/keepalive + stalled bulk TCP
	// tunnel + control RPCs + planned drain observation.
	ModePhase2 Mode = "phase2"
	// ModeBrokerRPC runs Phase 3 broker-RPC traffic: high-concurrency hub->broker
	// RPC churn + stalled bulk TCP tunnel + control RPCs + planned drain.
	ModeBrokerRPC Mode = "broker-rpc"
	// ModeDeliver runs Phase 4 / v2.22 §6.2 deliver-message traffic: per-agent
	// deliveries + 512 KiB bodies + rotate-token + concurrent broker RPC churn +
	// stalled bulk TCP tunnel + planned drain.
	ModeDeliver Mode = "deliver"
)

// Valid reports whether m is a recognized C19 mode.
func (m Mode) Valid() bool {
	switch m {
	case ModePhase2, ModeBrokerRPC, ModeDeliver:
		return true
	default:
		return false
	}
}

// HTTPStatusError wraps an error with an HTTP status code and optional
// serving-node upstream identifier (from X-Cdt-Upstream) so c19driver can
// distinguish 429 responses and attribute drain-window errors to the serving
// node across BrokerRPC/ControlProbe/PTY/Deliver.
type HTTPStatusError struct {
	Status     int
	Session429 bool
	Upstream   string
	NonExcused bool
	Err        error
}

func (e *HTTPStatusError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("http %d: %v", e.Status, e.Err)
	}
	return fmt.Sprintf("http %d", e.Status)
}

func (e *HTTPStatusError) Unwrap() error { return e.Err }

func is429(err error) bool {
	var se *HTTPStatusError
	return errors.As(err, &se) && (se.Status == http.StatusTooManyRequests || se.Session429)
}

// AgentTarget identifies one fake agent to launch in the C19 load profile.
type AgentTarget struct {
	AgentID   string `json:"agent_id"`
	Slug      string `json:"slug,omitempty"`
	ProjectID string `json:"project_id"`
	LaunchID  string `json:"launch_id"`
	Token     string `json:"token"`
	HubURL    string `json:"hub_url,omitempty"`
}

// PTYCloseEvent records any server-initiated WebSocket close frame observed on
// a PTY worker's primary or replacement stream.
type PTYCloseEvent struct {
	Code    int    `json:"code"`
	Reason  string `json:"reason,omitempty"`
	Stream  string `json:"stream"` // "primary" or "replacement"
	Excused bool   `json:"excused"`
}

// PTYResult summarizes one PTY worker's echo/keepalive loop and any observed
// WebSocket close frames.
type PTYResult struct {
	EchoSucceeded          int64
	EchoErrors             int64
	DrainWindowErrors      int64
	PostDrainEchoSucceeded int64
	Latencies              []time.Duration
	Drain4503              bool
	CloseCode              int
	CloseReason            string
	ClosedAt               time.Time
	CloseEvents            []PTYCloseEvent
}

// MemorySample records one point-in-time RSS / memory observation.
type MemorySample struct {
	Timestamp            time.Time `json:"timestamp"`
	Bytes                int64     `json:"bytes"`
	Source               string    `json:"source"`
	PIDCount             int       `json:"pid_count,omitempty"`
	PIDDetails           []string  `json:"pid_details,omitempty"`
	Cmd                  string    `json:"cmd,omitempty"`
	ExitedAfterDrainPIDs int       `json:"exited_after_drain_pids,omitempty"`
	ExitedAfterDrainPID  int       `json:"exited_after_drain_pid,omitempty"`
	CommMismatches       []string  `json:"comm_mismatches,omitempty"`
}

// Config configures a C19 load run.
type Config struct {
	// Mode selects the traffic mix (default ModeDeliver when empty).
	Mode Mode
	// RunTag is an optional unique identifier included in message payloads and
	// echoed in the report so operators can verify Postgres rows for this run.
	RunTag string
	// Agents lists the N fake agents to start concurrently (e.g. N=50).
	Agents []AgentTarget
	// DefaultHubURL is used for any AgentTarget whose HubURL is empty.
	DefaultHubURL string
	// HTTPClient and TLSClientConfig are forwarded to fake agents when set.
	HTTPClient      *http.Client
	TLSClientConfig *tls.Config
	// Duration is the active load phase length (default 5s).
	Duration time.Duration
	// DeliverInterval is the per-agent delivery cadence (default 2s).
	DeliverInterval time.Duration
	// LargeBodyCount is the number of 512 KiB deliver-message calls to inject
	// across the run (default 0 when unset).
	LargeBodyCount int
	// LargeBodyPacing explicitly sets the delay between 512 KiB deliveries.
	// When 0, large bodies are spaced evenly across Duration/(LargeBodyCount+1).
	// Set to a negative duration (e.g. -1) to send without inter-delivery sleep.
	LargeBodyPacing time.Duration
	// RotateTokenCount is the number of rotate-token control RPCs to inject
	// when RotateToken is non-nil.
	RotateTokenCount int
	// BrokerRPCCount is the total number of broker RPCs to execute when > 0.
	// When 0 and BrokerRPCContinuous is true (or Mode == ModeBrokerRPC),
	// workers run continuously for Duration.
	BrokerRPCCount int
	// BrokerRPCContinuous runs broker RPC workers for the full Duration even
	// when BrokerRPCCount is 0.
	BrokerRPCContinuous bool
	// BrokerRPCConcurrency is the number of concurrent goroutines issuing
	// BrokerRPC calls (default 1). Set to 128 to exercise MaxConcurrentRPCs.
	BrokerRPCConcurrency int
	// BrokerRPCPacing optionally sleeps for this duration between successive
	// BrokerRPC calls within each worker (0 = no sleep).
	BrokerRPCPacing time.Duration
	// BrokerRPCLatency records the configured broker RPC handler latency so
	// worker phases can be staggered evenly across one full cycle
	// (BrokerRPCLatency + BrokerRPCPacing) and echoed in the report.
	BrokerRPCLatency time.Duration
	// BrokerMaxConcurrentRPCs records the effective MaxConcurrentRPCs on the
	// broker conduit session (0 = default 128) for the broker_session_concurrency bar.
	BrokerMaxConcurrentRPCs int
	// ExtraSubmits and ExtraSubmitDelay record the configured deliver-message
	// submit settings (shipped default: 2, 300ms) for L6c profile enforcement.
	ExtraSubmits     int
	ExtraSubmitDelay time.Duration
	// ControlConcurrency is the number of concurrent workers for RotateToken
	// during load (default 1).
	ControlConcurrency int
	// BaselineControlSamples is the number of control probes measured before
	// load starts to establish the baseline p99 for control_p99_added_ms.
	BaselineControlSamples int
	// BaselineWarmupSamples is the number of warmup control probes discarded
	// before recording baseline samples (default 2 when BaselineControlSamples > 0).
	BaselineWarmupSamples int
	// ControlProbeRate is the fixed probe rate (probes/sec) for under-load
	// control latency sampling (default DefaultControlProbeRate = 4.0/s).
	ControlProbeRate float64
	// EnableBulkTunnelOnAgent0 installs an in-memory bulk TCP producer on
	// Agents[0]'s DialLocal so StalledTunnel fills the stream receive window.
	EnableBulkTunnelOnAgent0 bool
	// EnablePTY installs a FakePTYSpawner on every agent (enabled automatically
	// in ModePhase2, when PTYWorker != nil, or when ControlProbe != nil).
	EnablePTY bool
	// PTYCount is the number of concurrent PTY workers to spawn when PTYWorker
	// is non-nil (default 1).
	PTYCount int
	// Clock optionally overrides the time source used for the load-window
	// deadline and broker-RPC worker stagger, pacing, and occupancy sampling
	// loops (defaults to clock.Real()). Intended for deterministic unit tests;
	// only supported for ModeBrokerRPC without ControlProbe, Deliver, or
	// MemorySampler.
	Clock clock.Clock

	// ClockSkew is subtracted from raw (receipt - hub_send) send-to-receipt
	// delays to compute skew-corrected send-to-receipt delay.
	ClockSkew time.Duration
	// DrainAfter triggers OnDrainTrigger after this offset into Duration.
	DrainAfter time.Duration
	// DrainDeadline defines the drain window [DrainTriggeredAt, DrainTriggeredAt+DrainDeadline+Tolerance]
	// during which serving-node errors from the drained hub are excused and reported separately (default 30s).
	DrainDeadline time.Duration
	// DrainDeadlineTolerance is added to DrainDeadline for the drain excusal window (default 5s).
	DrainDeadlineTolerance time.Duration
	// DrainedRelayInstanceID identifies the hub/relay instance being drained
	// (from Welcome.relay_instance_id).
	DrainedRelayInstanceID string
	// DrainedUpstream identifies the LB upstream name (matched against the
	// X-Cdt-Upstream response header) being drained. Must match UpstreamRelayMap
	// -> DrainedRelayInstanceID when UpstreamRelayMap is populated; mislabelled
	// upstreams are NOT excused and mark drain bars INCOMPLETE.
	DrainedUpstream string
	// UpstreamRelayMap maps LB X-Cdt-Upstream header names to authenticated
	// Welcome.relay_instance_id values learned before load starts. Used to
	// cross-validate DrainedUpstream and classify L6b broker-RPC relay hops.
	UpstreamRelayMap map[string]string
	// EnableFlowingBulkTunnel enables a continuously flowing bulk TCP tunnel on
	// a non-probe, non-drained agent in ModePhase2 (L6a).
	EnableFlowingBulkTunnel bool
	// FlowingBulkTunnel opens a flowing bulk TCP tunnel on agentID and returns
	// a handle that tracks bytes read until Close is called at load end.
	FlowingBulkTunnel func(ctx context.Context, agentID string) (FlowingBulkTunnelHandle, error)
	// MemorySampleInterval controls how often MemorySampler is called during
	// the load window (default 1s when MemorySampler != nil).
	MemorySampleInterval time.Duration

	// Deliver sends one deliver-message flush to agentID with body and returns
	// the HTTP status code, outcome string, and any error. Required in ModeDeliver.
	Deliver func(ctx context.Context, agentID, body string) (status int, outcome string, err error)
	// FlusherAttemptStats optionally returns total HTTP 429 and 503 counts
	// observed across all /deliver attempts (including retried attempts) inside
	// the broker flusher so retried 429s are never hidden from http_429_count.
	FlusherAttemptStats func() (deliver429s, deliver503s int64)
	// FlusherDeliverCallStats optionally returns per-attempt /deliver call
	// latencies (all, regular, 512 KiB) recorded during the load phase inside
	// the broker flusher, plus a reset hook called after the baseline phase.
	FlusherDeliverCallStats func() (all, regular, large []time.Duration)
	ResetDeliverCallStats   func()
	// FlusherNotReachedStats optionally returns the count and details of
	// /deliver batches that exhausted pre-paste retries on 503/not_reached.
	FlusherNotReachedStats func() (exhausted int64, details []string)
	// DeliverBaselineProbe, when set in ModeDeliver, executes one unloaded
	// /deliver call against agentID during the baseline phase and returns the
	// per-attempt /deliver call duration.
	DeliverBaselineProbe func(ctx context.Context, agentID string) (time.Duration, error)
	// OnLoadComplete, when non-nil, is called after the load loops finish and
	// before fake agents are closed (e.g. to drain buffered broker flushes).
	OnLoadComplete func(ctx context.Context) error
	// RotateToken invokes POST /v1/control/rotate-token on agentID. Optional.
	RotateToken func(ctx context.Context, agentID string) error
	// BrokerRPC invokes one hub->broker list/status/logs RPC. Optional.
	BrokerRPC func(ctx context.Context, seq int) error
	// BrokerRPCWithUpstream, when set, is used instead of BrokerRPC so each
	// /logs response can report its serving hub (X-Cdt-Upstream) for L6b
	// relay-hop classification.
	BrokerRPCWithUpstream func(ctx context.Context, seq int) (upstream string, err error)
	// BrokerUpstream optionally specifies the LB X-Cdt-Upstream name of the
	// broker's pinned hub for L6b relay-hop classification (when unset, matched
	// against the broker's Welcome.relay_instance_id).
	BrokerUpstream string
	// BrokerSessionHighWater optionally returns the broker-side inbound
	// conduit RPC in-flight high-water mark observed inside the broker handler.
	BrokerSessionHighWater func() int64
	// BrokerSessionInFlight optionally returns the current broker-side inbound
	// conduit RPC in-flight count, sampled every 100ms during steady-state load
	// to verify sustained concurrency rather than transient peaks.
	BrokerSessionInFlight func() int64
	// BrokerSessionStats optionally returns the broker Conduit session's current
	// Welcome.relay_instance_id, the chronological list of admitted relay IDs,
	// and the count of broker Conduit session reconnections. Used to attribute
	// broker placement in reports and key broker-RPC drain excusal on the
	// broker's relay rather than an unrelated agent's relay.
	BrokerSessionStats func() (currentRelay string, relays []string, reconnects int64)
	// BrokerRelocationState optionally reports whether the broker is inside a
	// bounded GoAway/session-loss relocation window (reconnect_after_ms + tol),
	// plus the measured window and budget. Broker-RPC 502 ("no HTTP endpoint
	// configured") or 503 errors inside this window are classified separately as
	// BrokerRelocationErrors; errors outside the window still fail.
	BrokerRelocationState func() (inWindow bool, measured time.Duration, budget time.Duration)
	// ControlProbe invokes one lightweight control-plane probe crossing the
	// agent's conduit session (off the broker-RPC churn path) for baseline vs
	// under-load p99 measurement. Never falls back to RotateToken or BrokerRPC.
	ControlProbe func(ctx context.Context, agentID string) error
	// StalledTunnelHandle represents an open stalled bulk TCP tunnel stream.
	// ResumeAndRead is invoked at load end (before Close) to verify that the
	// stream is still open and bytes resume flowing when the reader unblocks.
	StalledTunnel func(ctx context.Context, agentID string) (StalledTunnelHandle, error)
	// PTYWorker runs an interactive PTY echo/keepalive session against agentID
	// until ctx is cancelled or the server closes the stream (e.g. 4503 drain).
	PTYWorker func(ctx context.Context, agentID string) (*PTYResult, error)
	// MemorySampler samples hub/aggregate RSS memory. Optional.
	MemorySampler func(ctx context.Context) (MemorySample, error)
	// OnDrainTrigger is invoked once at DrainAfter into the load window to
	// initiate a planned hub drain (e.g. SIGINT to hub-b). Optional.
	OnDrainTrigger func(ctx context.Context) error
	// DrainAcceptedStream, when set alongside OnDrainTrigger, is started before
	// the drain trigger to execute a bounded exchange on an agent owned by
	// DrainedRelayInstanceID. It must close ready after its first echo round-trip
	// succeeds; Run waits (bounded) for ready before firing OnDrainTrigger. If
	// ready never fires, the clause is reported INCOMPLETE with the dial error.
	DrainAcceptedStream func(ctx context.Context, agentID string, ready chan<- struct{}) error
	// DrainRefuseProbe, when set alongside OnDrainTrigger, attempts to open a
	// NEW stream to the draining-session agent shortly after drain trigger to
	// verify planned_drain_refuses_new_streams. Returning a non-nil error
	// indicates the draining relay refused the new stream open (PASS); returning
	// nil indicates the new stream unexpectedly succeeded (FAIL).
	DrainRefuseProbe func(ctx context.Context, agentID string) error
	// DrainRefuseProbeDeadline optionally overrides the pre-re-admit deadline
	// for DrainRefuseProbe retries (default 5s). The probed agent's replacement
	// reconnect dial stays paused until the probe exits.
	DrainRefuseProbeDeadline time.Duration
}

// FlowingBulkTunnelHandle represents an open continuously flowing bulk TCP
// tunnel stream in ModePhase2 (L6a).
type FlowingBulkTunnelHandle struct {
	BytesRead func() int64
	Err       func() error
	Close     func()
}

// StalledTunnelHandle represents an open stalled bulk TCP tunnel stream.
// ResumeAndRead is called at load end (before Close) to prove the stream is
// still open and blocked by receive-window backpressure rather than torn down.
type StalledTunnelHandle struct {
	ResumeAndRead func(ctx context.Context) (bytesRead int64, err error)
	Close         func()
}

// MinRobustBaselineSamples is the minimum number of baseline control probe
// samples required for 5-window median-of-p99 evaluation. Below this,
// control_p99_added reports INCOMPLETE so a small baseline cannot mask added
// latency with a single outlier max.
const MinRobustBaselineSamples = 25

// RobustBaselineP99 computes an outlier-resistant baseline p99 by splitting
// samples into 5 contiguous windows, taking nearest-rank p99 of each window,
// and returning the median of those 5 window p99s. Returns (0, false) when
// len(samples) < MinRobustBaselineSamples.
func RobustBaselineP99(samples []time.Duration) (time.Duration, bool) {
	n := len(samples)
	if n < MinRobustBaselineSamples {
		return 0, false
	}
	const numWindows = 5
	winP99s := make([]time.Duration, 0, numWindows)
	for w := 0; w < numWindows; w++ {
		start := w * n / numWindows
		end := (w + 1) * n / numWindows
		if end <= start {
			continue
		}
		winP99s = append(winP99s, SummarizeLatencies(samples[start:end]).P99)
	}
	slices.Sort(winP99s)
	return winP99s[len(winP99s)/2], true
}

// LatencyStats summarizes a slice of recorded durations.
type LatencyStats struct {
	Count int           `json:"count"`
	P50   time.Duration `json:"p50"`
	P95   time.Duration `json:"p95"`
	P99   time.Duration `json:"p99"`
	Max   time.Duration `json:"max"`
}

// SummarizeLatencies computes count, nearest-rank p50, p95, p99, and max over
// samples. Nearest-rank uses idx = ceil(p*n) - 1, so p99 equals the maximum
// for n <= 100 and never drops the worst sample at small n.
func SummarizeLatencies(samples []time.Duration) LatencyStats {
	if len(samples) == 0 {
		return LatencyStats{}
	}
	cp := append([]time.Duration(nil), samples...)
	slices.Sort(cp)
	n := len(cp)
	pct := func(p float64) time.Duration {
		idx := int(math.Ceil(p*float64(n))) - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= n {
			idx = n - 1
		}
		return cp[idx]
	}
	return LatencyStats{
		Count: n,
		P50:   pct(0.50),
		P95:   pct(0.95),
		P99:   pct(0.99),
		Max:   cp[n-1],
	}
}

// SkewCorrectedDelay computes the skew-corrected send-to-receipt delay from the
// hub-stamped NotAfterUnixMS, the agent receipt timestamp, and known clockSkew
// (agentClock - hubClock). Returns raw delay, non-negative skew-corrected
// delay, whether a negative result was clamped to zero, and ok (false when
// notAfterUnixMS <= 0).
func SkewCorrectedDelay(notAfterUnixMS int64, receiptAt time.Time, clockSkew time.Duration) (raw, corrected time.Duration, clamped, ok bool) {
	if notAfterUnixMS <= 0 {
		return 0, 0, false, false
	}
	hubSendAt := time.UnixMilli(notAfterUnixMS).Add(-agentcontrol.DeliverNotAfter)
	raw = receiptAt.Sub(hubSendAt)
	corrected = raw - clockSkew
	if corrected < 0 {
		corrected = 0
		clamped = true
	}
	return raw, corrected, clamped, true
}

// Result holds counters, errors, and latencies from a C19 load run.
type Result struct {
	Mode                            Mode
	RunTag                          string
	Duration                        time.Duration
	DeliverInterval                 time.Duration
	AgentCount                      int
	ExpectedLargeBodyCount          int
	LargeBodyPacing                 time.Duration
	ExtraSubmits                    int
	ExtraSubmitDelay                time.Duration
	PTYCount                        int
	BaselineControlSamples          int
	DeliverBaselineConcurrency      int
	ControlProbeRate                float64
	UpstreamRelayMap                map[string]string
	DrainedUpstreamMismatch         string
	BrokerRPCCount                  int
	BrokerRPCPacing                 time.Duration
	BrokerRPCLatency                time.Duration
	ExpectedRotateTokenCount        int
	ExpectedBrokerRPCConcurrency    int
	EffectiveMaxConcurrentRPCs      int
	BrokerRPCEnabled                bool
	DeliverAttempts                 int64
	DeliverPeriodicAttempts         int64
	DeliverSucceeded                int64
	DeliverNonDelivered             int64
	DeliveriesRemote                int64
	DeliveriesLocal                 int64
	LargeDeliveriesRemote           int64
	LargeDeliveriesLocal            int64
	DeliveriesRemotePreDrain        int64
	DeliveriesLocalPreDrain         int64
	LargeDeliveriesRemotePreDrain   int64
	LargeDeliveriesLocalPreDrain    int64
	Deliver429s                     int64
	FlusherDeliver429s              int64
	FlusherDeliver503s              int64
	FlusherNotReachedExhausted      int64
	FlusherNotReachedDetails        []string
	DeliverErrors                   int64
	DrainExcusedDeliverErrors       int64
	LargeBodySucceeded              int64
	LargeBodyErrors                 int64
	LargeBodyMinBytesObserved       int
	LargeBodyMaxBytesObserved       int
	RotateTokenSucceeded            int64
	RotateTokenErrors               int64
	BrokerRPCSucceeded              int64
	BrokerRPCErrors                 int64
	BrokerRPCsRemote                int64
	BrokerRPCsLocal                 int64
	BrokerRPCsRemotePreDrain        int64
	BrokerRPCsLocalPreDrain         int64
	BrokerRPCsUnmapped              int64
	DrainExcusedBrokerRPCErrors     int64
	BrokerRelocationErrors          int64
	BrokerRelocationWindow          time.Duration
	BrokerRelocationBudget          time.Duration
	BrokerRPC429s                   int64
	BaselineControlErrors           int64
	BaselineDeliverCallErrors       int64
	ControlProbeSucceeded           int64
	ControlProbeOmittedTicks        int64
	ControlProbeErrors              int64
	DrainExcusedControlErrors       int64
	Control429s                     int64
	Total429s                       int64
	MaxConcurrentBrokerRPCs         int64
	MaxConcurrentBrokerSessionRPCs  int64
	BrokerSessionConcSamples        int
	BrokerSessionConcAtTarget       int
	BrokerSessionConcRelocSkipped   int
	BrokerSessionConcP10            int64
	BrokerSessionConcP50            int64
	MaxConcurrentControls           int64
	PTYEchoSucceeded                int64
	PTYEchoErrors                   int64
	DrainExcusedPTYErrors           int64
	PTYCloseEvents                  []PTYCloseEvent
	DrainTriggeredAt                time.Time
	Drain4503Count                  int64
	Drain4503RelayRestartCount      int64
	Drain4503OtherCount             int64
	Drain4503Reasons                []string
	Drain4503OtherReasons           []string
	Drain4503Delays                 []time.Duration
	DrainAcceptedStreamAttempted    bool
	DrainAcceptedStreamEstablished  bool
	DrainAcceptedStreamFinished     bool
	DrainAcceptedStreamRelay        string
	DrainAcceptedStreamErr          string
	DrainRefuseAttempted            bool
	DrainRefuseObserved             bool
	DrainRefuseInconclusive         bool
	DrainRefuseAgentID              string
	DrainRefuseDetail               string
	DrainRefuseDrainedUpstreamDials int
	DrainRefuseOtherErrorAttempts   int
	BrokerInitialRelay              string
	BrokerCurrentRelay              string
	BrokerRelays                    []string
	BrokerReconnects                int64
	PostDrainWorkSucceeded          int64
	PostDrainReplacementWork        int64
	SessionReconnections            int64
	Phase2AgentsByRelay             map[string]int
	FlowingBulkEnabled              bool
	FlowingBulkAgentID              string
	FlowingBulkBytesRead            int64
	FlowingBulkDuration             time.Duration
	FlowingBulkErr                  string
	StalledTunnelEnabled            bool
	StalledTunnelAgentID            string
	StalledTunnelAgentRelay         string
	StalledTunnelSetupErr           string
	ProbeAgentID                    string
	ProbeAgentRelay                 string
	ProbeAgentSelectionErr          string
	StalledBulkBytesAtStart         int64
	StalledBulkBytesWritten         int64
	StalledTunnelLostAt             time.Time
	StalledTunnelLostInDrain        bool
	StalledTunnelLivenessChecked    bool
	StalledTunnelLiveAtEnd          bool
	StalledTunnelResumedBytes       int64
	StalledTunnelLivenessErr        string
	SendToReceiptClamped            int64
	PeakMemoryBytes                 int64
	MemorySource                    string
	MemoryPIDCount                  int
	MemoryPIDDetails                []string
	MemoryCmd                       string
	MemoryExitedAfterDrainPIDs      int
	MemoryExitedAfterDrainPID       int
	MemoryCommMismatches            []string
	MemorySampleErrors              int64
	MemorySamples                   []MemorySample

	DeliverLatencies             []time.Duration
	DeliverPasteLatencies        []time.Duration
	LargePasteLatencies          []time.Duration
	BaselineDeliverCallLatencies []time.Duration
	LoadDeliverCallLatencies     []time.Duration
	LoadDeliverCallRegular       []time.Duration
	LoadDeliverCall512K          []time.Duration
	SendToReceiptDelays          []time.Duration
	RawSendToReceiptDelays       []time.Duration
	CombinedDeliverLatencies     []time.Duration
	RotateLatencies              []time.Duration
	BrokerRPCLatencies           []time.Duration
	BaselineControlLatencies     []time.Duration
	LoadControlLatencies         []time.Duration
	PTYLatencies                 []time.Duration
	FirstError                   error
}

// ShouldExcuseDrainError reports whether a post-upgrade error (without an
// X-Cdt-Upstream serving-node header) during a planned drain may be excused:
// ONLY when inside the drain window AND the agent's session is owned by the
// explicitly designated drained relay.
func ShouldExcuseDrainError(inDrainWindow bool, agentRelayID, drainedRelayID string) bool {
	return inDrainWindow && drainedRelayID != "" && agentRelayID == drainedRelayID
}

// IsBrokerRelocationError reports whether err is a transient broker-unavailable
// response during a broker Conduit session relocation: either the current Hub
// HTTP 502 ("no HTTP endpoint configured") or a future retryable HTTP 503.
func IsBrokerRelocationError(err error) bool {
	var se *HTTPStatusError
	if !errors.As(err, &se) {
		return false
	}
	if se.Session429 {
		return false
	}
	if se.Status == http.StatusServiceUnavailable {
		return true
	}
	if se.Status == http.StatusBadGateway && se.Err != nil &&
		strings.Contains(strings.ToLower(se.Err.Error()), "no http endpoint configured") {
		return true
	}
	return false
}

// ShouldExcuseBrokerRelocationError returns true IFF the broker is inside its
// bounded GoAway/session-loss relocation window (elapsed <= reconnect_after_ms
// + tolerance) AND err is a recognized broker-unavailable response (502 "no
// HTTP endpoint configured" or 503). Errors outside the window always return false.
func ShouldExcuseBrokerRelocationError(inRelocWindow bool, err error) bool {
	return inRelocWindow && IsBrokerRelocationError(err)
}

// ShouldExcuseServingNodeError implements the unified drain-window excusal rule
// across probe, PTY, /logs, and deliver paths:
//  1. Must be inside [DrainTriggeredAt, DrainTriggeredAt + DrainDeadline + Tolerance].
//  2. When err carries an HTTPStatusError with Upstream (from X-Cdt-Upstream):
//     - excuse if Upstream == drainedUpstream;
//     - excuse if Status == 503 and agentRelayID == drainedRelayID (brief reconnect gap);
//     - all other surviving-node errors (500, 502, 409, 429, etc.) are NEVER excused.
//  3. When err carries an HTTPStatusError without Upstream: excuse ONLY if
//     Status == 503 and agentRelayID == drainedRelayID (never 500, 409, 429).
//  4. Otherwise (transport error / post-upgrade WS drop), excuse if
//     agentRelayID == drainedRelayID.
func ShouldExcuseServingNodeError(inDrainWindow bool, err error, agentRelayID, drainedRelayID, drainedUpstream string) bool {
	if !inDrainWindow {
		return false
	}
	var se *HTTPStatusError
	if errors.As(err, &se) {
		if se.NonExcused {
			return false
		}
		if se.Upstream != "" && drainedUpstream != "" && se.Upstream == drainedUpstream {
			return true
		}
		if se.Status == http.StatusServiceUnavailable && drainedRelayID != "" && agentRelayID == drainedRelayID {
			return true
		}
		return false
	}
	return drainedRelayID != "" && agentRelayID == drainedRelayID
}

// VerifiedDrainedUpstream cross-validates drainedUpstream against
// upstreamRelayMap and drainedRelayID. If upstreamRelayMap is empty or
// drainedUpstream does not map to drainedRelayID, effective is returned empty
// (disabling upstream-header excusal/retry) alongside a non-empty mismatch
// reason.
func VerifiedDrainedUpstream(drainedUpstream, drainedRelayID string, upstreamRelayMap map[string]string) (effective string, mismatch string) {
	if drainedUpstream == "" || drainedRelayID == "" {
		return drainedUpstream, ""
	}
	if len(upstreamRelayMap) == 0 {
		return "", fmt.Sprintf("drained_upstream %q is unverified (empty upstream_relay_map)", drainedUpstream)
	}
	if mappedRelay, ok := upstreamRelayMap[drainedUpstream]; !ok || mappedRelay != drainedRelayID {
		return "", fmt.Sprintf("drained_upstream %q maps to %q, expected drained_relay_id %q", drainedUpstream, mappedRelay, drainedRelayID)
	}
	return drainedUpstream, ""
}

func updateHighWater(high *atomic.Int64, cur int64) {
	for {
		prev := high.Load()
		if cur <= prev {
			return
		}
		if high.CompareAndSwap(prev, cur) {
			return
		}
	}
}

// ClassifyDrainRefuseError classifies the result of DrainRefuseProbe against
// the product's planned-drain refusal signatures:
//   - HTTP 503 whose X-Cdt-Upstream is a non-drained upstream (or unlabelled), or
//   - WebSocket close 4503 (relay_restart / stream_open_failed) or conduit CloseError 4503.
//
// An HTTP 503 attributed to the verified drainedUpstream sets
// fromDrainedUpstream=true alongside retryable=true so the caller can keep
// retrying through a round-robin LB within the pre-re-admit deadline without
// burning the bounded budget reserved for other retryable errors (HTTP 500,
// 502, 401, timeout, transport error). If no decisive refusal or unexpected
// accept occurs before the deadline or budget expires, the caller reports
// non-waivable INCOMPLETE.
func ClassifyDrainRefuseError(err error, drainedUpstream string) (refused bool, retryable bool, fromDrainedUpstream bool, detail string) {
	if err == nil {
		return false, false, false, "new user PTY stream open through hub unexpectedly succeeded while agent session was draining (before re-admission)"
	}
	var hse *HTTPStatusError
	if errors.As(err, &hse) {
		detail = fmt.Sprintf("HTTP %d (upstream=%q): %v", hse.Status, hse.Upstream, hse.Err)
		if hse.Status == http.StatusServiceUnavailable {
			if drainedUpstream != "" && hse.Upstream == drainedUpstream {
				return false, true, true, detail
			}
			return true, false, false, detail
		}
		return false, true, false, detail
	}
	var wce *websocket.CloseError
	if errors.As(err, &wce) {
		detail = fmt.Sprintf("WS close %d (%q)", wce.Code, wce.Text)
		if wce.Code == int(conduit.CloseRelayRestart) {
			return true, false, false, detail
		}
		return false, true, false, detail
	}
	var cce *conduit.CloseError
	if errors.As(err, &cce) {
		detail = fmt.Sprintf("conduit close %d (%q)", cce.Code, cce.Reason)
		if cce.Code == conduit.CloseRelayRestart {
			return true, false, false, detail
		}
		return false, true, false, detail
	}
	return false, true, false, err.Error()
}

func pluralCount(n int, singular, plural string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, singular)
	}
	return fmt.Sprintf("%d %s", n, plural)
}

func formatDrainRefuseDetail(detail string, drainedUpstreamDials, otherAttempts int) string {
	switch {
	case drainedUpstreamDials == 0 && otherAttempts == 0:
		return detail
	case otherAttempts == 0:
		return fmt.Sprintf("%s (after %s)", detail, pluralCount(drainedUpstreamDials, "drained-upstream dial", "drained-upstream dials"))
	default:
		return fmt.Sprintf("%s (after %s, %s)", detail,
			pluralCount(drainedUpstreamDials, "drained-upstream dial", "drained-upstream dials"),
			pluralCount(otherAttempts, "other error attempt", "other error attempts"),
		)
	}
}

// Run starts all configured fake agents, optionally establishes a baseline
// control latency, opens a stalled bulk TCP tunnel on a non-probe, non-drained
// agent, executes the configured C19 workload for cfg.Duration, tears
// everything down cleanly, and returns the aggregated Result.
func Run(ctx context.Context, cfg Config) (*Result, error) {
	if len(cfg.Agents) == 0 {
		return nil, errors.New("c19driver: at least one agent target is required")
	}
	mode := cfg.Mode
	if mode == "" {
		mode = ModeDeliver
	}
	if !mode.Valid() {
		return nil, fmt.Errorf("c19driver: invalid mode %q", mode)
	}
	if mode == ModeDeliver && cfg.Deliver == nil {
		return nil, errors.New("c19driver: Deliver callback is required in deliver mode")
	}
	if mode == ModeBrokerRPC && cfg.BrokerRPC == nil && cfg.BrokerRPCWithUpstream == nil {
		return nil, errors.New("c19driver: BrokerRPC callback is required in broker-rpc mode")
	}
	if cfg.Duration <= 0 {
		cfg.Duration = 5 * time.Second
	}
	if cfg.DeliverInterval <= 0 {
		cfg.DeliverInterval = 2 * time.Second
	}
	if cfg.LargeBodyCount < 0 {
		cfg.LargeBodyCount = 0
	}
	if cfg.RotateTokenCount < 0 {
		cfg.RotateTokenCount = 0
	}
	if cfg.BrokerRPCCount < 0 {
		cfg.BrokerRPCCount = 0
	}
	if cfg.BrokerRPCConcurrency <= 0 {
		cfg.BrokerRPCConcurrency = 1
	}
	if cfg.ControlConcurrency <= 0 {
		cfg.ControlConcurrency = 1
	}
	if cfg.ControlProbeRate <= 0 {
		cfg.ControlProbeRate = DefaultControlProbeRate
	}
	if cfg.PTYCount <= 0 && cfg.PTYWorker != nil {
		cfg.PTYCount = 1
	}
	if cfg.MemorySampleInterval <= 0 {
		cfg.MemorySampleInterval = time.Second
	}
	warmupSamples := cfg.BaselineWarmupSamples
	if warmupSamples == 0 && cfg.BaselineControlSamples > 0 {
		warmupSamples = 2
	}

	enablePTY := cfg.EnablePTY || mode == ModePhase2 || cfg.PTYWorker != nil || cfg.ControlProbe != nil
	runBrokerRPC := (cfg.BrokerRPC != nil || cfg.BrokerRPCWithUpstream != nil) && (cfg.BrokerRPCCount > 0 || cfg.BrokerRPCContinuous || mode == ModeBrokerRPC)
	drainWindow := cfg.DrainDeadline
	if drainWindow <= 0 {
		drainWindow = 30 * time.Second
	}
	drainTol := cfg.DrainDeadlineTolerance
	if drainTol <= 0 {
		drainTol = 5 * time.Second
	}
	excusalWindow := drainWindow + drainTol
	effMaxConc := cfg.BrokerMaxConcurrentRPCs
	if effMaxConc <= 0 {
		effMaxConc = conduit.DefaultMaxConcurrentRPCs
	}

	var (
		mu                              sync.Mutex
		bulkWritten                     atomic.Int64
		bulkProducerLostAtNS            atomic.Int64
		bulkProducerLostInDrain         atomic.Bool
		stalledAgentIdx                 atomic.Int64
		drainRefuseTargetAgentIdx       atomic.Int64
		drainRefuseAttempted            atomic.Bool
		drainRefuseObserved             atomic.Bool
		drainRefuseInconclusive         atomic.Bool
		drainRefuseAgentID              string
		drainRefuseDetail               string
		drainRefuseDrainedUpstreamDials int
		drainRefuseOtherErrorAttempts   int
		drainGoAwayCh                   = make(chan struct{})
		drainGoAwayOnce                 sync.Once
		inLoadPhase                     atomic.Bool
		loadFinished                    atomic.Bool
		reconnections                   atomic.Int64
		clampedDelays                   atomic.Int64
		memSampleErrs                   atomic.Int64
		drainTriggered                  atomic.Int64 // unix nanos when OnDrainTrigger fired (0 if not triggered)
		postDrainWork                   atomic.Int64
		postDrainReplacementWork        atomic.Int64
		baselineControlErr              atomic.Int64
		baselineDeliverCallErr          atomic.Int64
		controlProbeOmitted             atomic.Int64
		drainExcusedControlErr          atomic.Int64
		drainExcusedPTYErr              atomic.Int64
		admittedCounts                  = make([]atomic.Int64, len(cfg.Agents))
		reAdmittedAfterDrain            = make([]atomic.Bool, len(cfg.Agents))
		agentRelayIDs                   = make([]string, len(cfg.Agents))
		res                             = &Result{
			Mode:                         mode,
			RunTag:                       cfg.RunTag,
			Duration:                     cfg.Duration,
			DeliverInterval:              cfg.DeliverInterval,
			ExpectedLargeBodyCount:       cfg.LargeBodyCount,
			LargeBodyPacing:              cfg.LargeBodyPacing,
			ExtraSubmits:                 cfg.ExtraSubmits,
			ExtraSubmitDelay:             cfg.ExtraSubmitDelay,
			PTYCount:                     cfg.PTYCount,
			BaselineControlSamples:       cfg.BaselineControlSamples,
			ControlProbeRate:             cfg.ControlProbeRate,
			UpstreamRelayMap:             cfg.UpstreamRelayMap,
			BrokerRPCCount:               cfg.BrokerRPCCount,
			BrokerRPCPacing:              cfg.BrokerRPCPacing,
			BrokerRPCLatency:             cfg.BrokerRPCLatency,
			ExpectedRotateTokenCount:     cfg.RotateTokenCount,
			ExpectedBrokerRPCConcurrency: cfg.BrokerRPCConcurrency,
			EffectiveMaxConcurrentRPCs:   effMaxConc,
			BrokerRPCEnabled:             runBrokerRPC,
		}
	)
	stalledAgentIdx.Store(-1)
	drainRefuseTargetAgentIdx.Store(-1)

	// Cross-validate DrainedUpstream against UpstreamRelayMap before load starts.
	// If UpstreamRelayMap is empty or DrainedUpstream does not map to
	// DrainedRelayInstanceID, disable upstream-header excusal so a mislabelled
	// or unverified hub can NEVER excuse surviving-node failures, and record
	// DrainedUpstreamMismatch for reporting.
	effectiveDrainedUpstream, mismatch := VerifiedDrainedUpstream(cfg.DrainedUpstream, cfg.DrainedRelayInstanceID, cfg.UpstreamRelayMap)
	res.DrainedUpstreamMismatch = mismatch

	var brokerInitialRelay string
	if cfg.BrokerSessionStats != nil {
		brokerInitialRelay, _, _ = cfg.BrokerSessionStats()
	}

	inDrainWindow := func() bool {
		trig := drainTriggered.Load()
		if trig <= 0 {
			return false
		}
		return time.Since(time.Unix(0, trig)) <= excusalWindow
	}

	shouldExcuseErr := func(agentIdx int, err error) bool {
		var rid string
		if agentIdx >= 0 && agentIdx < len(agentRelayIDs) {
			mu.Lock()
			rid = agentRelayIDs[agentIdx]
			mu.Unlock()
		}
		return ShouldExcuseServingNodeError(inDrainWindow(), err, rid, cfg.DrainedRelayInstanceID, effectiveDrainedUpstream)
	}

	shouldExcuseBrokerRPCErr := func(err error) bool {
		var brokerRelay string
		if cfg.BrokerSessionStats != nil {
			brokerRelay, _, _ = cfg.BrokerSessionStats()
		}
		return ShouldExcuseServingNodeError(inDrainWindow(), err, brokerRelay, cfg.DrainedRelayInstanceID, effectiveDrainedUpstream)
	}

	recordPostDrainForAgent := func(agentIdx int) {
		if drainTriggered.Load() <= 0 {
			return
		}
		postDrainWork.Add(1)
		if agentIdx >= 0 && agentIdx < len(reAdmittedAfterDrain) && reAdmittedAfterDrain[agentIdx].Load() {
			postDrainReplacementWork.Add(1)
		}
	}

	agentOpts := make([]conduittest.AgentOptions, len(cfg.Agents))
	for i, target := range cfg.Agents {
		hubURL := target.HubURL
		if hubURL == "" {
			hubURL = cfg.DefaultHubURL
		}
		tok := target.Token
		agentIdx := i
		opt := conduittest.AgentOptions{
			HubURL:          hubURL,
			AgentID:         target.AgentID,
			ProjectID:       target.ProjectID,
			LaunchID:        target.LaunchID,
			Token:           func() string { return tok },
			HTTPClient:      cfg.HTTPClient,
			TLSClientConfig: cfg.TLSClientConfig,
			EnablePTY:       enablePTY,
			OnSession: func(w *conduitv1.Welcome) {
				if w != nil && w.GetRelayInstanceId() != "" {
					mu.Lock()
					agentRelayIDs[agentIdx] = w.GetRelayInstanceId()
					mu.Unlock()
				}
				if admittedCounts[agentIdx].Add(1) > 1 {
					reconnections.Add(1)
					if drainTriggered.Load() > 0 {
						reAdmittedAfterDrain[agentIdx].Store(true)
					}
				}
			},
			OnDeliverTiming: func(dt conduittest.DeliverTiming) {
				if dt.Status != http.StatusOK || !inLoadPhase.Load() {
					return
				}
				raw, corrected, clamped, hasDelay := SkewCorrectedDelay(dt.NotAfterUnixMS, dt.ReceiptAt, cfg.ClockSkew)
				if clamped {
					clampedDelays.Add(1)
				}
				var brokerRelay string
				if cfg.BrokerSessionStats != nil {
					brokerRelay, _, _ = cfg.BrokerSessionStats()
				}
				mu.Lock()
				agentRelay := agentRelayIDs[agentIdx]
				res.DeliverPasteLatencies = append(res.DeliverPasteLatencies, dt.PasteDuration)
				isLarge := dt.TextBytes >= LargeBodyMinBytes
				if isLarge {
					res.LargePasteLatencies = append(res.LargePasteLatencies, dt.PasteDuration)
					if res.LargeBodyMinBytesObserved == 0 || dt.TextBytes < res.LargeBodyMinBytesObserved {
						res.LargeBodyMinBytesObserved = dt.TextBytes
					}
					if dt.TextBytes > res.LargeBodyMaxBytesObserved {
						res.LargeBodyMaxBytesObserved = dt.TextBytes
					}
				}
				if agentRelay != "" && brokerRelay != "" {
					isRemote := agentRelay != brokerRelay
					preDrain := drainTriggered.Load() == 0
					if isLarge {
						if isRemote {
							res.LargeDeliveriesRemote++
							if preDrain {
								res.LargeDeliveriesRemotePreDrain++
							}
						} else {
							res.LargeDeliveriesLocal++
							if preDrain {
								res.LargeDeliveriesLocalPreDrain++
							}
						}
					} else {
						if isRemote {
							res.DeliveriesRemote++
							if preDrain {
								res.DeliveriesRemotePreDrain++
							}
						} else {
							res.DeliveriesLocal++
							if preDrain {
								res.DeliveriesLocalPreDrain++
							}
						}
					}
				}
				if hasDelay {
					res.RawSendToReceiptDelays = append(res.RawSendToReceiptDelays, raw)
					res.SendToReceiptDelays = append(res.SendToReceiptDelays, corrected)
					res.CombinedDeliverLatencies = append(res.CombinedDeliverLatencies, corrected+dt.PasteDuration)
				}
				mu.Unlock()
			},
		}
		if cfg.EnableBulkTunnelOnAgent0 || cfg.EnableFlowingBulkTunnel {
			opt.DialLocal = func(_ context.Context, _, _ string) (net.Conn, error) {
				isStalled := int64(agentIdx) == stalledAgentIdx.Load()
				serverConn, clientConn := net.Pipe()
				go func() {
					defer func() { _ = serverConn.Close() }()
					chunk := make([]byte, 16*1024)
					for j := range chunk {
						chunk[j] = byte(j)
					}
					for {
						n, err := serverConn.Write(chunk)
						if n > 0 && isStalled {
							bulkWritten.Add(int64(n))
						}
						if err != nil {
							if isStalled && !loadFinished.Load() {
								if bulkProducerLostAtNS.CompareAndSwap(0, time.Now().UnixNano()) {
									bulkProducerLostInDrain.Store(inDrainWindow())
								}
							}
							return
						}
					}
				}()
				return clientConn, nil
			}
		}
		if cfg.OnDrainTrigger != nil && cfg.DrainAfter > 0 && cfg.DrainRefuseProbe != nil {
			// Observe inbound GoAway on streamAgent's draining session so the
			// driver fires the real user-stream refusal probe after GoAway and
			// before streamAgent re-admits on a surviving hub.
			opt.Session.Interceptor = func(dir conduit.Direction, f *conduitv1.Frame) []*conduitv1.Frame {
				if dir == conduit.Inbound && int64(agentIdx) == drainRefuseTargetAgentIdx.Load() &&
					f.GetGoAway() != nil && drainTriggered.Load() > 0 {
					drainGoAwayOnce.Do(func() { close(drainGoAwayCh) })
				}
				return []*conduitv1.Frame{f}
			}
		}
		agentOpts[i] = opt
	}

	admitCtx, admitCancel := context.WithTimeout(ctx, 45*time.Second)
	agents, err := conduittest.StartAgents(admitCtx, agentOpts)
	admitCancel()
	if err != nil {
		return nil, fmt.Errorf("c19driver: start agents: %w", err)
	}
	defer func() {
		var closeWg sync.WaitGroup
		for _, a := range agents {
			closeWg.Add(1)
			go func(ag *conduittest.Agent) {
				defer closeWg.Done()
				_ = ag.Close()
			}(a)
		}
		closeWg.Wait()
	}()
	res.AgentCount = len(agents)

	// Pick candidate agents for the stalled bulk tunnel and agent-session
	// control probe. When DrainedRelayInstanceID is set, ONLY non-drained
	// agents are eligible; we never fall back onto a draining relay.
	var candidates []int
	mu.Lock()
	for i := range cfg.Agents {
		if cfg.DrainedRelayInstanceID != "" {
			if r := agentRelayIDs[i]; r == "" || r == cfg.DrainedRelayInstanceID {
				continue
			}
		}
		candidates = append(candidates, i)
	}
	mu.Unlock()

	probeAgentIdx := -1
	if len(candidates) > 0 {
		probeAgentIdx = candidates[0]
	} else {
		res.ProbeAgentSelectionErr = fmt.Sprintf("no non-drained candidate agent available (all %d agents on drained relay %q)", len(cfg.Agents), cfg.DrainedRelayInstanceID)
		if cfg.StalledTunnel != nil {
			res.StalledTunnelSetupErr = res.ProbeAgentSelectionErr
		}
	}

	runBaselineProbes := func(idx int) {
		if cfg.ControlProbe == nil || cfg.BaselineControlSamples <= 0 || idx < 0 {
			return
		}
		res.BaselineControlLatencies = nil
		baselineControlErr.Store(0)
		probeAgentID := cfg.Agents[idx].AgentID
		for i := 0; i < warmupSamples; i++ {
			callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_ = cfg.ControlProbe(callCtx, probeAgentID)
			cancel()
		}
		for i := 0; i < cfg.BaselineControlSamples; i++ {
			callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			start := time.Now()
			err := cfg.ControlProbe(callCtx, probeAgentID)
			elapsed := time.Since(start)
			cancel()
			if err != nil {
				baselineControlErr.Add(1)
				mu.Lock()
				if res.FirstError == nil {
					res.FirstError = fmt.Errorf("baseline control probe agent %s: %w", probeAgentID, err)
				}
				mu.Unlock()
				continue
			}
			res.BaselineControlLatencies = append(res.BaselineControlLatencies, elapsed)
		}
	}

	// Snapshot initial per-relay agent placement for L6a cross-node evaluation.
	mu.Lock()
	byRelay := make(map[string]int)
	for _, rid := range agentRelayIDs {
		if rid != "" {
			byRelay[rid]++
		}
	}
	if len(byRelay) > 0 {
		res.Phase2AgentsByRelay = byRelay
	}
	mu.Unlock()

	// Baseline control-plane latency phase (before stalled tunnel and load).
	// Uses only cfg.ControlProbe (never RotateToken or BrokerRPC) so baseline
	// measures the agent's conduit session without side effects or churn overlap.
	// Warmup probes discard initial TCP/TLS setup latency so baseline p99 is not
	// biased high.
	runBaselineProbes(probeAgentIdx)

	// Unloaded /deliver call baseline phase (ModeDeliver only, before stalled
	// tunnel and load loops). Strictly serial (1 call in flight at a time) so
	// concurrent baseline calls cannot self-inflate baseline p99 and mask a
	// real under-load regression.
	if mode == ModeDeliver && cfg.DeliverBaselineProbe != nil && cfg.BaselineControlSamples > 0 && len(candidates) > 0 {
		res.DeliverBaselineConcurrency = 1
		// 2 warmup probes on candidates[0]
		for i := 0; i < warmupSamples; i++ {
			callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			_, _ = cfg.DeliverBaselineProbe(callCtx, cfg.Agents[candidates[0]].AgentID)
			cancel()
		}
		for idx := 0; idx < cfg.BaselineControlSamples; idx++ {
			agID := cfg.Agents[candidates[idx%len(candidates)]].AgentID
			callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			d, derr := cfg.DeliverBaselineProbe(callCtx, agID)
			cancel()
			if derr != nil {
				baselineDeliverCallErr.Add(1)
				mu.Lock()
				if res.FirstError == nil {
					res.FirstError = fmt.Errorf("baseline deliver call agent %s: %w", agID, derr)
				}
				mu.Unlock()
				continue
			}
			mu.Lock()
			res.BaselineDeliverCallLatencies = append(res.BaselineDeliverCallLatencies, d)
			mu.Unlock()
		}
		if cfg.ResetDeliverCallStats != nil {
			cfg.ResetDeliverCallStats()
		}
	}

	recordErr := func(e error) {
		if e == nil {
			return
		}
		mu.Lock()
		if res.FirstError == nil {
			res.FirstError = e
		}
		mu.Unlock()
	}

	// Take initial memory sample if configured.
	sampleMemory := func() {
		if cfg.MemorySampler == nil {
			return
		}
		sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		sample, err := cfg.MemorySampler(sctx)
		cancel()
		if err != nil {
			memSampleErrs.Add(1)
			recordErr(fmt.Errorf("memory sample: %w", err))
			return
		}
		if sample.Bytes <= 0 {
			memSampleErrs.Add(1)
			recordErr(errors.New("memory sample: returned non-positive bytes"))
			return
		}
		if sample.Timestamp.IsZero() {
			sample.Timestamp = time.Now().UTC()
		}
		mu.Lock()
		res.MemorySamples = append(res.MemorySamples, sample)
		if sample.Source != "" {
			res.MemorySource = sample.Source
		}
		if sample.PIDCount > 0 {
			res.MemoryPIDCount = sample.PIDCount
		}
		if len(sample.PIDDetails) > 0 {
			res.MemoryPIDDetails = append([]string(nil), sample.PIDDetails...)
		}
		if sample.Cmd != "" {
			res.MemoryCmd = sample.Cmd
		}
		if sample.ExitedAfterDrainPIDs > res.MemoryExitedAfterDrainPIDs {
			res.MemoryExitedAfterDrainPIDs = sample.ExitedAfterDrainPIDs
		}
		if sample.ExitedAfterDrainPID > 0 {
			res.MemoryExitedAfterDrainPID = sample.ExitedAfterDrainPID
		}
		if len(sample.CommMismatches) > 0 {
			res.MemoryCommMismatches = append([]string(nil), sample.CommMismatches...)
		}
		if sample.Bytes > res.PeakMemoryBytes {
			res.PeakMemoryBytes = sample.Bytes
		}
		mu.Unlock()
	}
	sampleMemory()

	// Open the stalled bulk tunnel stream before the load window starts so its
	// receive window fills and backpressures before any workload begins.
	// Only non-drained candidates are tried in order. If a later candidate
	// succeeds (selectedIdx != probeAgentIdx), we close the probe tunnel,
	// re-run baseline probes on selectedIdx (unloaded), and re-open the tunnel
	// on selectedIdx so baseline and load always probe the exact same agent.
	// If no non-drained candidate accepts the tunnel, we record
	// StalledTunnelSetupErr so stalled_tunnel_backpressure reports INCOMPLETE
	// rather than silently falling back onto a draining hub.
	var stalledAtStart int64
	var stalledHandle StalledTunnelHandle
	var hasStalledHandle bool
	if cfg.StalledTunnel != nil && len(candidates) > 0 {
		var (
			selectedIdx = -1
			lastErr     error
		)
		tryDeadline := time.Now().Add(20 * time.Second)
		tried := 0
		for _, cand := range candidates {
			if tried > 0 && time.Now().After(tryDeadline) {
				break
			}
			tried++
			stalledAgentIdx.Store(int64(cand))
			h, herr := cfg.StalledTunnel(ctx, cfg.Agents[cand].AgentID)
			if herr != nil {
				stalledAgentIdx.Store(-1)
				lastErr = herr
				continue
			}
			selectedIdx = cand
			stalledHandle = h
			break
		}
		if selectedIdx < 0 {
			res.StalledTunnelSetupErr = fmt.Sprintf("no non-drained agent accepted stalled tunnel (tried %d/%d non-drained candidates; last error: %v)", tried, len(candidates), lastErr)
		} else {
			if selectedIdx != probeAgentIdx {
				// Re-align baseline onto the selected non-drained agent without
				// the stalled tunnel open, then re-open the stalled tunnel.
				if stalledHandle.Close != nil {
					loadFinished.Store(true)
					stalledHandle.Close()
					loadFinished.Store(false)
				}
				bulkWritten.Store(0)
				bulkProducerLostAtNS.Store(0)
				bulkProducerLostInDrain.Store(false)
				probeAgentIdx = selectedIdx
				runBaselineProbes(probeAgentIdx)
				h, herr := cfg.StalledTunnel(ctx, cfg.Agents[selectedIdx].AgentID)
				if herr != nil {
					res.StalledTunnelSetupErr = fmt.Sprintf("re-open stalled tunnel on agent %s after baseline alignment: %v", cfg.Agents[selectedIdx].AgentID, herr)
				} else {
					stalledHandle = h
					hasStalledHandle = true
				}
			} else {
				hasStalledHandle = true
			}
		}
		if hasStalledHandle {
			res.StalledTunnelAgentID = cfg.Agents[selectedIdx].AgentID
			mu.Lock()
			res.StalledTunnelAgentRelay = agentRelayIDs[selectedIdx]
			mu.Unlock()
			if stalledHandle.Close != nil {
				defer func() {
					loadFinished.Store(true)
					stalledHandle.Close()
				}()
			}

			if cfg.EnableBulkTunnelOnAgent0 {
				deadline := time.Now().Add(10 * time.Second)
				for bulkWritten.Load() < conduit.DefaultStreamWindow {
					if time.Now().After(deadline) {
						return nil, fmt.Errorf("c19driver: stalled tunnel only wrote %d bytes (< %d)", bulkWritten.Load(), conduit.DefaultStreamWindow)
					}
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(15 * time.Millisecond):
					}
				}
				// Wait until the bulk producer is actually backpressured (5
				// consecutive 100ms quiet windows = 500ms with zero byte progress)
				// so staged window fills under CPU load do not trigger mid-fill.
				stallDeadline := time.Now().Add(20 * time.Second)
				const requiredQuietWindows = 5
				quietCount := 0
				lastBytes := bulkWritten.Load()
				for {
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(100 * time.Millisecond):
					}
					nowBytes := bulkWritten.Load()
					if nowBytes == lastBytes {
						quietCount++
						if quietCount >= requiredQuietWindows {
							stalledAtStart = nowBytes
							break
						}
					} else {
						quietCount = 0
						lastBytes = nowBytes
					}
					if time.Now().After(stallDeadline) {
						stalledAtStart = nowBytes
						break
					}
				}
			}
		}
	}
	if probeAgentIdx >= 0 {
		res.ProbeAgentID = cfg.Agents[probeAgentIdx].AgentID
		mu.Lock()
		res.ProbeAgentRelay = agentRelayIDs[probeAgentIdx]
		mu.Unlock()
	}
	res.StalledTunnelEnabled = cfg.StalledTunnel != nil
	res.StalledBulkBytesAtStart = stalledAtStart

	// Open a continuously flowing bulk TCP tunnel on a non-probe, non-drained
	// candidate agent in ModePhase2 (L6a) so control p99 is measured under real
	// bulk TCP traffic in addition to the stalled-reader backpressure stream.
	var (
		flowingHandle    FlowingBulkTunnelHandle
		hasFlowingHandle bool
		flowingStart     time.Time
	)
	if mode == ModePhase2 && cfg.EnableFlowingBulkTunnel && cfg.FlowingBulkTunnel != nil {
		res.FlowingBulkEnabled = true
		flowingCand := -1
		for _, cand := range candidates {
			if cand != probeAgentIdx {
				flowingCand = cand
				break
			}
		}
		if flowingCand < 0 && len(candidates) > 0 {
			flowingCand = candidates[0]
		}
		if flowingCand >= 0 {
			agID := cfg.Agents[flowingCand].AgentID
			res.FlowingBulkAgentID = agID
			fh, ferr := cfg.FlowingBulkTunnel(ctx, agID)
			if ferr != nil {
				res.FlowingBulkErr = ferr.Error()
			} else {
				flowingHandle = fh
				hasFlowingHandle = true
				flowingStart = time.Now()
			}
		} else {
			res.FlowingBulkErr = "no non-drained candidate agent available for flowing bulk TCP tunnel"
		}
	}

	var (
		deliverAttempt           atomic.Int64
		deliverPeriodicAttempt   atomic.Int64
		deliverOK                atomic.Int64
		deliverNonDelivered      atomic.Int64
		deliver429               atomic.Int64
		deliverErr               atomic.Int64
		drainExcusedDeliverErr   atomic.Int64
		largeOK                  atomic.Int64
		largeErr                 atomic.Int64
		rotateOK                 atomic.Int64
		rotateErr                atomic.Int64
		brokerOK                 atomic.Int64
		brokerErr                atomic.Int64
		drainExcusedBrokerRPCErr atomic.Int64
		brokerRelocErr           atomic.Int64
		broker429                atomic.Int64
		brokerInFlight           atomic.Int64
		brokerHighWater          atomic.Int64
		controlOK                atomic.Int64
		controlErr               atomic.Int64
		control429               atomic.Int64
		controlInFlight          atomic.Int64
		controlHighWater         atomic.Int64
		ptyOK                    atomic.Int64
		ptyErr                   atomic.Int64
		drain4503                atomic.Int64
		drainRelayRestart        atomic.Int64
		drainOther               atomic.Int64
		drainAcceptedAttempted   atomic.Bool
		drainAcceptedEstablished atomic.Bool
		drainAcceptedFinished    atomic.Bool
		drainAcceptedRelay       string
		drainAcceptedErr         string
	)

	clk := cfg.Clock
	realClk := clock.Real()
	useRealClock := clk == nil || clk == realClk
	if clk == nil {
		clk = realClk
	}

	inLoadPhase.Store(true)
	loadStart := clk.Now()
	loadDeadline := loadStart.Add(cfg.Duration)
	var (
		loadCtx    context.Context
		loadCancel context.CancelFunc
	)
	if useRealClock {
		loadCtx, loadCancel = context.WithDeadline(ctx, loadDeadline)
		defer loadCancel()
	} else {
		loadCtx, loadCancel = context.WithCancel(ctx)
		loadTimer := clk.AfterFunc(cfg.Duration, loadCancel)
		defer func() {
			loadTimer.Stop()
			loadCancel()
		}()
	}
	atLoadEnd := func() bool {
		return loadCtx.Err() != nil || !clk.Now().Before(loadDeadline.Add(-5*time.Millisecond))
	}

	var wg sync.WaitGroup

	// 0a. Periodic memory sampling during load.
	if cfg.MemorySampler != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tick := time.NewTicker(cfg.MemorySampleInterval)
			defer tick.Stop()
			for {
				select {
				case <-loadCtx.Done():
					return
				case <-tick.C:
					sampleMemory()
				}
			}
		}()
	}

	// 0b. Optional planned drain trigger at DrainAfter.
	if cfg.OnDrainTrigger != nil && cfg.DrainAfter > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case <-loadCtx.Done():
				return
			case <-time.After(cfg.DrainAfter):
			}
			// Pick an agent whose session is owned by DrainedRelayInstanceID,
			// start DrainAcceptedStream, and wait (bounded by min(5s, deadline/2))
			// until its first echo round-trip succeeds before firing OnDrainTrigger.
			// If the stream never establishes, leave Established=false and record the
			// dial error so planned_drain_4503 reports INCOMPLETE rather than FAIL.
			var streamAgent string
			if cfg.DrainAcceptedStream != nil && cfg.DrainedRelayInstanceID != "" {
				mu.Lock()
				for idx, rid := range agentRelayIDs {
					if rid == cfg.DrainedRelayInstanceID {
						streamAgent = cfg.Agents[idx].AgentID
						drainAcceptedRelay = rid
						drainRefuseTargetAgentIdx.Store(int64(idx))
						break
					}
				}
				mu.Unlock()
				if streamAgent != "" {
					drainAcceptedAttempted.Store(true)
					readyCh := make(chan struct{})
					probeDone := make(chan error, 1)
					wg.Add(1)
					go func(agID string) {
						defer wg.Done()
						sctx, scancel := context.WithTimeout(ctx, excusalWindow+5*time.Second)
						defer scancel()
						err := cfg.DrainAcceptedStream(sctx, agID, readyCh)
						probeDone <- err
						if err == nil {
							drainAcceptedFinished.Store(true)
						} else {
							mu.Lock()
							if drainAcceptedErr == "" {
								drainAcceptedErr = err.Error()
							}
							mu.Unlock()
							recordErr(fmt.Errorf("drain accepted stream: %w", err))
						}
					}(streamAgent)
					readyTimeout := min(5*time.Second, drainWindow/2)
					if readyTimeout < 500*time.Millisecond {
						readyTimeout = 500 * time.Millisecond
					}
					select {
					case <-loadCtx.Done():
						return
					case <-readyCh:
						drainAcceptedEstablished.Store(true)
					case perr := <-probeDone:
						// Probe exited before signalling ready (e.g. dial 503).
						if perr != nil {
							mu.Lock()
							drainAcceptedErr = perr.Error()
							mu.Unlock()
						}
					case <-time.After(readyTimeout):
						mu.Lock()
						if drainAcceptedErr == "" {
							drainAcceptedErr = fmt.Sprintf("accepted stream did not establish within %s", readyTimeout)
						}
						mu.Unlock()
					}
				}
			}
			// Hold ONLY streamAgent's replacement reconnect dial briefly while
			// DrainRefuseProbe opens a real user PTY stream through the hub
			// after GoAway and before streamAgent re-admits on a surviving hub.
			// All other drained agents reconnect immediately.
			var releaseReconnect func()
			if cfg.DrainRefuseProbe != nil && streamAgent != "" && drainAcceptedEstablished.Load() {
				if idx := int(drainRefuseTargetAgentIdx.Load()); idx >= 0 && idx < len(agents) {
					releaseReconnect = agents[idx].PauseReconnect()
					defer releaseReconnect()
				}
			}
			now := time.Now()
			drainTriggered.Store(now.UnixNano())
			mu.Lock()
			res.DrainTriggeredAt = now
			mu.Unlock()
			if err := cfg.OnDrainTrigger(loadCtx); err != nil {
				recordErr(fmt.Errorf("drain trigger: %w", err))
			} else if cfg.DrainRefuseProbe != nil && streamAgent != "" && drainAcceptedEstablished.Load() {
				// Wait for GoAway on streamAgent's draining session (or bounded
				// fallback for unit tests without a GoAway-emitting relay).
				goAwayWait := min(2*time.Second, drainWindow/2)
				if goAwayWait < 200*time.Millisecond {
					goAwayWait = 200 * time.Millisecond
				}
				select {
				case <-loadCtx.Done():
				case <-drainGoAwayCh:
				case <-time.After(goAwayWait):
				}
				if loadCtx.Err() == nil {
					drainRefuseAttempted.Store(true)
					mu.Lock()
					drainRefuseAgentID = streamAgent
					mu.Unlock()
					probeBudget := cfg.DrainRefuseProbeDeadline
					if probeBudget <= 0 {
						probeBudget = 5 * time.Second
					}
					probeDeadline := time.Now().Add(probeBudget)
					const maxOtherAttempts = 4
					const retryInterval = 150 * time.Millisecond
					var (
						lastDetail           string
						decided              bool
						drainedUpstreamDials int
						otherAttempts        int
					)
					for {
						rem := time.Until(probeDeadline)
						if rem <= 0 || loadCtx.Err() != nil {
							break
						}
						pctx, pcancel := context.WithTimeout(loadCtx, rem)
						rerr := cfg.DrainRefuseProbe(pctx, streamAgent)
						pctxErr := pctx.Err()
						pcancel()
						if rerr != nil && pctxErr != nil && (errors.Is(rerr, context.DeadlineExceeded) || errors.Is(rerr, context.Canceled)) {
							if lastDetail == "" {
								lastDetail = rerr.Error()
							}
							break
						}
						refused, retryable, drainedHit, detail := ClassifyDrainRefuseError(rerr, effectiveDrainedUpstream)
						lastDetail = detail
						if rerr == nil {
							drainRefuseObserved.Store(false)
							drainRefuseInconclusive.Store(false)
							mu.Lock()
							drainRefuseDetail = formatDrainRefuseDetail(detail, drainedUpstreamDials, otherAttempts)
							drainRefuseDrainedUpstreamDials = drainedUpstreamDials
							drainRefuseOtherErrorAttempts = otherAttempts
							mu.Unlock()
							decided = true
							break
						}
						if refused {
							drainRefuseObserved.Store(true)
							drainRefuseInconclusive.Store(false)
							mu.Lock()
							drainRefuseDetail = formatDrainRefuseDetail(detail, drainedUpstreamDials, otherAttempts)
							drainRefuseDrainedUpstreamDials = drainedUpstreamDials
							drainRefuseOtherErrorAttempts = otherAttempts
							mu.Unlock()
							decided = true
							break
						}
						if drainedHit {
							drainedUpstreamDials++
						} else {
							otherAttempts++
						}
						if !retryable || otherAttempts >= maxOtherAttempts {
							break
						}
						wait := min(retryInterval, time.Until(probeDeadline))
						if wait <= 0 {
							break
						}
						select {
						case <-loadCtx.Done():
						case <-time.After(wait):
						}
					}
					if !decided {
						if lastDetail == "" {
							lastDetail = "deadline expired before probe dial"
						}
						drainRefuseObserved.Store(false)
						drainRefuseInconclusive.Store(true)
						mu.Lock()
						drainRefuseDrainedUpstreamDials = drainedUpstreamDials
						drainRefuseOtherErrorAttempts = otherAttempts
						drainRefuseDetail = fmt.Sprintf(
							"inconclusive after %s and %s (last: %s)",
							pluralCount(drainedUpstreamDials, "drained-upstream dial", "drained-upstream dials"),
							pluralCount(otherAttempts, "other error attempt", "other error attempts"),
							lastDetail,
						)
						mu.Unlock()
					}
				}
				if releaseReconnect != nil {
					releaseReconnect()
				}
			}
		}()
	}

	// 1. Open-loop per-agent periodic delivery schedule (ModeDeliver).
	//    Each periodic delivery is scheduled at its absolute per-agent offset
	//    (loadStart + stagger + k*DeliverInterval), counted immediately when
	//    scheduled, and executed asynchronously with a bounded deadline so slow
	//    deliveries or production 2s broker debounce never drop ticks.
	if mode == ModeDeliver && cfg.Deliver != nil {
		msgPrefix := "c19"
		if cfg.RunTag != "" {
			msgPrefix = cfg.RunTag
		}
		for i, target := range cfg.Agents {
			wg.Add(1)
			go func(idx int, agentID string) {
				defer wg.Done()
				stagger := time.Duration(idx) * cfg.DeliverInterval / time.Duration(len(cfg.Agents))
				for k := 0; ; k++ {
					targetTime := loadStart.Add(stagger + time.Duration(k)*cfg.DeliverInterval)
					if !targetTime.Before(loadDeadline) {
						return
					}
					if wait := time.Until(targetTime); wait > 0 {
						select {
						case <-loadCtx.Done():
							return
						case <-time.After(wait):
						}
					}
					if loadCtx.Err() != nil {
						return
					}
					seq := k
					deliverAttempt.Add(1)
					deliverPeriodicAttempt.Add(1)
					wg.Add(1)
					go func(seqNum int) {
						defer wg.Done()
						callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
						defer cancel()
						start := time.Now()
						status, outcome, err := cfg.Deliver(callCtx, agentID, fmt.Sprintf("%s-agent-%d-msg-%d", msgPrefix, idx, seqNum))
						elapsed := time.Since(start)
						// When FlusherAttemptStats is wired, /deliver 429s are counted
						// once in FlusherDeliver429s; only count /message 429s (HTTPStatusError)
						// here to avoid double-counting.
						if is429(err) || (cfg.FlusherAttemptStats == nil && status == http.StatusTooManyRequests) {
							deliver429.Add(1)
						}
						if err != nil || status != http.StatusOK {
							checkErr := err
							if checkErr == nil {
								checkErr = &HTTPStatusError{Status: status}
							}
							if shouldExcuseErr(idx, checkErr) {
								drainExcusedDeliverErr.Add(1)
								return
							}
							deliverErr.Add(1)
							if err != nil {
								recordErr(fmt.Errorf("deliver agent %s: %w", agentID, err))
							} else {
								recordErr(fmt.Errorf("deliver agent %s: status %d", agentID, status))
							}
							return
						}
						if outcome != "delivered" {
							deliverNonDelivered.Add(1)
							recordErr(fmt.Errorf("deliver agent %s: outcome %q, want delivered", agentID, outcome))
							return
						}
						deliverOK.Add(1)
						recordPostDrainForAgent(idx)
						mu.Lock()
						res.DeliverLatencies = append(res.DeliverLatencies, elapsed)
						mu.Unlock()
					}(seq)
				}
			}(i, target.AgentID)
		}

		// 2. Large (512 KiB) deliver-message bodies: one goroutine per body
		//    dispatched at its absolute offset from loadStart so a slow body
		//    cannot shift or drop later bodies. Off the periodic schedule.
		if cfg.LargeBodyCount > 0 {
			largePayload := strings.Repeat("X", LargeBodyBytes)
			pacing := cfg.LargeBodyPacing
			if pacing == 0 && cfg.LargeBodyCount > 1 && cfg.Duration > 0 {
				pacing = cfg.Duration / time.Duration(cfg.LargeBodyCount+1)
				// When a mid-run drain is scheduled, ensure the first 4 remote
				// large-body deliveries fire within the first 50% of DrainAfter
				// so >= 4/10 finish before drain even under CPU throttling.
				if cfg.DrainAfter > 0 && cfg.LargeBodyCount >= 4 {
					preDrainCap := cfg.DrainAfter / 8
					if preDrainCap > 0 && preDrainCap < pacing {
						pacing = preDrainCap
					}
				}
			}
			if pacing < 0 {
				pacing = 0
			}
			// Build large-body target indices: when both remote (relay != broker)
			// and local agents exist, schedule remote-heavy early slots so that
			// half of the 10 large bodies cross the relay hop AND >= 4/10 fire
			// before a mid-run planned drain (at e.g. 25s of 45s). When all
			// agents share the broker's relay, remoteIdxs is empty and the
			// relay-hop floor honestly fails closed (INCOMPLETE).
			var remoteIdxs, localIdxs []int
			mu.Lock()
			for i := range cfg.Agents {
				rid := agentRelayIDs[i]
				if brokerInitialRelay != "" && rid != "" && rid != brokerInitialRelay {
					remoteIdxs = append(remoteIdxs, i)
				} else {
					localIdxs = append(localIdxs, i)
				}
			}
			mu.Unlock()
			largeTargets := make([]int, cfg.LargeBodyCount)
			if len(remoteIdxs) > 0 && len(localIdxs) > 0 {
				// Target half remote and half local overall, placing the remote
				// targets in the first half so >= 4/10 cross the hop pre-drain.
				remoteQuota := (cfg.LargeBodyCount + 1) / 2
				rPos, lPos := 0, 0
				for i := 0; i < cfg.LargeBodyCount; i++ {
					if rPos < remoteQuota && (i < 4 || i%2 == 0) {
						largeTargets[i] = remoteIdxs[rPos%len(remoteIdxs)]
						rPos++
					} else {
						largeTargets[i] = localIdxs[lPos%len(localIdxs)]
						lPos++
					}
				}
			} else {
				for i := 0; i < cfg.LargeBodyCount; i++ {
					largeTargets[i] = (i * len(cfg.Agents) / max(1, cfg.LargeBodyCount)) % len(cfg.Agents)
				}
			}
			for i := 0; i < cfg.LargeBodyCount; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					if idx > 0 && pacing > 0 {
						targetTime := loadStart.Add(time.Duration(idx) * pacing)
						if wait := time.Until(targetTime); wait > 0 {
							select {
							case <-loadCtx.Done():
								return
							case <-time.After(wait):
							}
						}
					}
					if loadCtx.Err() != nil {
						return
					}
					targetIdx := largeTargets[idx]
					target := cfg.Agents[targetIdx]
					callCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
					start := time.Now()
					deliverAttempt.Add(1)
					status, outcome, err := cfg.Deliver(callCtx, target.AgentID, largePayload)
					elapsed := time.Since(start)
					cancel()
					if is429(err) || (cfg.FlusherAttemptStats == nil && status == http.StatusTooManyRequests) {
						deliver429.Add(1)
					}
					if err != nil || status != http.StatusOK {
						largeErr.Add(1)
						deliverErr.Add(1)
						if err != nil {
							recordErr(fmt.Errorf("large deliver agent %s: %w", target.AgentID, err))
						} else {
							recordErr(fmt.Errorf("large deliver agent %s: status %d", target.AgentID, status))
						}
						return
					}
					if outcome != "delivered" {
						largeErr.Add(1)
						deliverNonDelivered.Add(1)
						recordErr(fmt.Errorf("large deliver agent %s: outcome %q, want delivered", target.AgentID, outcome))
						return
					}
					largeOK.Add(1)
					deliverOK.Add(1)
					recordPostDrainForAgent(targetIdx)
					mu.Lock()
					res.DeliverLatencies = append(res.DeliverLatencies, elapsed)
					mu.Unlock()
				}(i)
			}
		}
	}

	// 3. Control RPCs (rotate-token) mixed across agents, starting with agent 0
	//    (which shares its session with the stalled bulk tunnel).
	if cfg.RotateToken != nil && cfg.RotateTokenCount > 0 {
		var rotateSeq atomic.Int64
		workers := min(cfg.ControlConcurrency, cfg.RotateTokenCount)
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					i := int(rotateSeq.Add(1) - 1)
					if i >= cfg.RotateTokenCount {
						return
					}
					target := cfg.Agents[i%len(cfg.Agents)]
					cur := controlInFlight.Add(1)
					updateHighWater(&controlHighWater, cur)
					callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
					start := time.Now()
					err := cfg.RotateToken(callCtx, target.AgentID)
					elapsed := time.Since(start)
					cancel()
					controlInFlight.Add(-1)
					if is429(err) {
						control429.Add(1)
					}
					if err != nil {
						rotateErr.Add(1)
						recordErr(fmt.Errorf("rotate-token agent %s: %w", target.AgentID, err))
						continue
					}
					rotateOK.Add(1)
					mu.Lock()
					res.RotateLatencies = append(res.RotateLatencies, elapsed)
					mu.Unlock()
				}
			}()
		}
	}

	// 3b. Open-loop under-load control probe loop on probeAgentIdx (shares its
	//     conduit session with the stalled tunnel, off the broker-RPC churn path).
	//     Scheduled at absolute tick times loadStart + (k+1)*probeInterval so a
	//     blocking stall cannot silently drop ticks (coordinated omission): every
	//     tick that could not start before the blocked probe finished is recorded
	//     with its actual delay (doneAt - intendedTick).
	if cfg.ControlProbe != nil && cfg.BaselineControlSamples > 0 && probeAgentIdx >= 0 {
		probeAgentID := cfg.Agents[probeAgentIdx].AgentID
		probeInterval := time.Duration(float64(time.Second) / cfg.ControlProbeRate)
		if probeInterval < 10*time.Millisecond {
			probeInterval = 10 * time.Millisecond
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := 0; ; k++ {
				intended := loadStart.Add(time.Duration(k+1) * probeInterval)
				if !intended.Before(loadDeadline) {
					return
				}
				if wait := time.Until(intended); wait > 0 {
					select {
					case <-loadCtx.Done():
						return
					case <-time.After(wait):
					}
				}
				if loadCtx.Err() != nil {
					return
				}
				cur := controlInFlight.Add(1)
				updateHighWater(&controlHighWater, cur)
				callCtx, cancel := context.WithTimeout(loadCtx, 10*time.Second)
				err := cfg.ControlProbe(callCtx, probeAgentID)
				doneAt := time.Now()
				elapsed := doneAt.Sub(intended)
				cancel()
				controlInFlight.Add(-1)
				if is429(err) {
					control429.Add(1)
				}
				if err != nil {
					if atLoadEnd() {
						// Account for an in-flight probe cut off by loadDeadline
						// as a lower-bound coordinated-omission sample plus any
						// remaining ticks in the window, so a stall starting in
						// the final ~10% of the window cannot slip past the bar.
						endElapsed := loadDeadline.Sub(intended)
						if endElapsed < 0 {
							endElapsed = elapsed
						}
						mu.Lock()
						res.LoadControlLatencies = append(res.LoadControlLatencies, endElapsed)
						for {
							nextIntended := loadStart.Add(time.Duration(k+2) * probeInterval)
							if !nextIntended.Before(loadDeadline) {
								break
							}
							k++
							controlProbeOmitted.Add(1)
							res.LoadControlLatencies = append(res.LoadControlLatencies, loadDeadline.Sub(nextIntended))
						}
						mu.Unlock()
						if endElapsed >= time.Second {
							controlErr.Add(1)
							recordErr(fmt.Errorf("control probe agent %s stalled through load end (%s): %w", probeAgentID, endElapsed.Round(time.Millisecond), err))
						}
						return
					}
					if shouldExcuseErr(probeAgentIdx, err) {
						drainExcusedControlErr.Add(1)
					} else {
						controlErr.Add(1)
						recordErr(fmt.Errorf("control probe agent %s: %w", probeAgentID, err))
					}
					// Advance k past ticks elapsed during the failed call.
					for {
						nextIntended := loadStart.Add(time.Duration(k+2) * probeInterval)
						if !nextIntended.Before(doneAt) || !nextIntended.Before(loadDeadline) {
							break
						}
						k++
					}
					continue
				}
				controlOK.Add(1)
				recordPostDrainForAgent(probeAgentIdx)
				mu.Lock()
				res.LoadControlLatencies = append(res.LoadControlLatencies, elapsed)
				// Coordinated-omission accounting: record any ticks whose
				// intended start passed while this probe was blocked.
				for {
					nextIntended := loadStart.Add(time.Duration(k+2) * probeInterval)
					if !nextIntended.Before(doneAt) || !nextIntended.Before(loadDeadline) {
						break
					}
					k++
					controlProbeOmitted.Add(1)
					res.LoadControlLatencies = append(res.LoadControlLatencies, doneAt.Sub(nextIntended))
				}
				mu.Unlock()
			}
		}()
	}

	// 4. Concurrent broker RPC churn (list/status/logs) over the broker's
	//    conduit session with full-cycle worker phase staggering and 100ms
	//    steady-state concurrency sampling.
	var (
		brokerConcSamples      []int64
		brokerConcRelocSkipped int
	)
	if runBrokerRPC {
		workers := cfg.BrokerRPCConcurrency
		if cfg.BrokerRPCCount > 0 && workers > cfg.BrokerRPCCount {
			workers = cfg.BrokerRPCCount
		}
		cycle := cfg.BrokerRPCLatency + cfg.BrokerRPCPacing
		if cycle <= 0 {
			cycle = cfg.BrokerRPCPacing
		}
		brokerDrainRelocationAllowed := func() bool {
			return drainTriggered.Load() > 0 && cfg.DrainedRelayInstanceID != "" && brokerInitialRelay == cfg.DrainedRelayInstanceID
		}
		if cfg.BrokerSessionInFlight != nil {
			rampUp := min(cycle, cfg.Duration/2)
			wg.Add(1)
			go func() {
				defer wg.Done()
				if rampUp > 0 {
					ch, stop := clock.After(clk, rampUp)
					select {
					case <-loadCtx.Done():
						stop()
						return
					case <-ch:
					}
				}
				for {
					ch, stop := clock.After(clk, 100*time.Millisecond)
					select {
					case <-loadCtx.Done():
						stop()
						return
					case <-ch:
						if cfg.BrokerRelocationState != nil && brokerDrainRelocationAllowed() {
							if inReloc, _, _ := cfg.BrokerRelocationState(); inReloc {
								mu.Lock()
								brokerConcRelocSkipped++
								mu.Unlock()
								continue
							}
						}
						cur := cfg.BrokerSessionInFlight()
						mu.Lock()
						brokerConcSamples = append(brokerConcSamples, cur)
						mu.Unlock()
					}
				}
			}()
		}
		var brokerSeq atomic.Int64
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(workerID int) {
				defer wg.Done()
				if cycle > 0 && workers > 1 {
					stagger := time.Duration(workerID) * cycle / time.Duration(workers)
					if stagger > 0 {
						ch, stop := clock.After(clk, stagger)
						select {
						case <-loadCtx.Done():
							stop()
							return
						case <-ch:
						}
					}
				}
				for {
					var seq int
					if cfg.BrokerRPCCount > 0 {
						seq = int(brokerSeq.Add(1) - 1)
						if seq >= cfg.BrokerRPCCount {
							return
						}
					} else {
						if loadCtx.Err() != nil {
							return
						}
						seq = int(brokerSeq.Add(1) - 1)
					}
					cur := brokerInFlight.Add(1)
					updateHighWater(&brokerHighWater, cur)
					parentCtx := ctx
					if cfg.BrokerRPCCount == 0 {
						parentCtx = loadCtx
					}
					callCtx, cancel := context.WithTimeout(parentCtx, 15*time.Second)
					startedPreDrain := drainTriggered.Load() <= 0
					start := time.Now()
					var (
						upstream string
						err      error
					)
					if cfg.BrokerRPCWithUpstream != nil {
						upstream, err = cfg.BrokerRPCWithUpstream(callCtx, seq)
					} else {
						err = cfg.BrokerRPC(callCtx, seq)
					}
					elapsed := time.Since(start)
					cancel()
					brokerInFlight.Add(-1)
					if is429(err) {
						broker429.Add(1)
					}
					if err != nil {
						if cfg.BrokerRPCCount == 0 && atLoadEnd() {
							return
						}
						// Classify transient broker-relocation 502/503s ONLY when
						// a planned drain was triggered AND the broker's session
						// was on DrainedRelayInstanceID. Unplanned broker session
						// loss (or loss on the surviving hub) is NEVER excused.
						inReloc := false
						if brokerDrainRelocationAllowed() {
							if cfg.BrokerRelocationState != nil {
								inReloc, _, _ = cfg.BrokerRelocationState()
							}
							if !inReloc && inDrainWindow() && cfg.BrokerSessionStats != nil {
								curRelay, _, _ := cfg.BrokerSessionStats()
								if curRelay == cfg.DrainedRelayInstanceID {
									if trig := drainTriggered.Load(); trig > 0 && time.Since(time.Unix(0, trig)) <= brokerDrainOnEndGap {
										inReloc = true
									}
								}
							}
						}
						if ShouldExcuseBrokerRelocationError(inReloc, err) {
							brokerRelocErr.Add(1)
						} else if shouldExcuseBrokerRPCErr(err) {
							drainExcusedBrokerRPCErr.Add(1)
						} else {
							brokerErr.Add(1)
							recordErr(fmt.Errorf("broker RPC %d: %w", seq, err))
						}
					} else {
						brokerOK.Add(1)
						// Never count broker /logs RPCs as agent replacement work.
						if drainTriggered.Load() > 0 {
							postDrainWork.Add(1)
						}
						var brokerRelay string
						if cfg.BrokerSessionStats != nil {
							brokerRelay, _, _ = cfg.BrokerSessionStats()
						}
						mu.Lock()
						res.BrokerRPCLatencies = append(res.BrokerRPCLatencies, elapsed)
						if upstream != "" && brokerRelay != "" {
							if len(cfg.UpstreamRelayMap) > 0 {
								if servingRelay, ok := cfg.UpstreamRelayMap[upstream]; ok {
									if servingRelay == brokerRelay {
										res.BrokerRPCsLocal++
										if startedPreDrain {
											res.BrokerRPCsLocalPreDrain++
										}
									} else {
										res.BrokerRPCsRemote++
										if startedPreDrain {
											res.BrokerRPCsRemotePreDrain++
										}
									}
								} else {
									res.BrokerRPCsUnmapped++
								}
							} else if cfg.BrokerUpstream != "" {
								if upstream == cfg.BrokerUpstream {
									res.BrokerRPCsLocal++
									if startedPreDrain {
										res.BrokerRPCsLocalPreDrain++
									}
								} else {
									res.BrokerRPCsRemote++
									if startedPreDrain {
										res.BrokerRPCsRemotePreDrain++
									}
								}
							} else {
								res.BrokerRPCsUnmapped++
							}
						} else {
							res.BrokerRPCsUnmapped++
						}
						mu.Unlock()
					}
					if cfg.BrokerRPCPacing > 0 {
						ch, stop := clock.After(clk, cfg.BrokerRPCPacing)
						select {
						case <-loadCtx.Done():
							stop()
							if cfg.BrokerRPCCount == 0 {
								return
							}
						case <-ch:
						}
					}
				}
			}(w)
		}
	}

	// 5. Interactive PTY echo/keepalive workers (ModePhase2 or drain observer).
	//    When DrainedRelayInstanceID is set, select half the PTY workers from
	//    agents owned by the drained relay so 4503 relay_restart is observed
	//    deterministically behind a round-robin LB.
	if cfg.PTYWorker != nil && cfg.PTYCount > 0 {
		ptyAgentIndices := make([]int, 0, cfg.PTYCount)
		if cfg.DrainedRelayInstanceID != "" {
			var drainedIdxs, otherIdxs []int
			mu.Lock()
			for idx, rid := range agentRelayIDs {
				if rid == cfg.DrainedRelayInstanceID {
					drainedIdxs = append(drainedIdxs, idx)
				} else {
					otherIdxs = append(otherIdxs, idx)
				}
			}
			mu.Unlock()
			wantDrained := max(1, cfg.PTYCount/2)
			for i := 0; i < wantDrained && i < len(drainedIdxs); i++ {
				ptyAgentIndices = append(ptyAgentIndices, drainedIdxs[i])
			}
			for i := 0; len(ptyAgentIndices) < cfg.PTYCount && i < len(otherIdxs); i++ {
				ptyAgentIndices = append(ptyAgentIndices, otherIdxs[i])
			}
		}
		for i := len(ptyAgentIndices); i < cfg.PTYCount; i++ {
			ptyAgentIndices = append(ptyAgentIndices, i%len(cfg.Agents))
		}
		for _, agentIdx := range ptyAgentIndices {
			target := cfg.Agents[agentIdx]
			wg.Add(1)
			go func(idx int, agentID string) {
				defer wg.Done()
				pr, err := cfg.PTYWorker(loadCtx, agentID)
				if err != nil {
					if shouldExcuseErr(idx, err) {
						drainExcusedPTYErr.Add(1)
					} else {
						ptyErr.Add(1)
						recordErr(fmt.Errorf("pty agent %s: %w", agentID, err))
					}
				}
				if pr != nil {
					ptyOK.Add(pr.EchoSucceeded)
					ptyErr.Add(pr.EchoErrors)
					drainExcusedPTYErr.Add(pr.DrainWindowErrors)
					if pr.PostDrainEchoSucceeded > 0 {
						postDrainWork.Add(pr.PostDrainEchoSucceeded)
						postDrainReplacementWork.Add(pr.PostDrainEchoSucceeded)
					}
					mu.Lock()
					res.PTYLatencies = append(res.PTYLatencies, pr.Latencies...)
					res.PTYCloseEvents = append(res.PTYCloseEvents, pr.CloseEvents...)
					if pr.Drain4503 {
						drain4503.Add(1)
						res.Drain4503Reasons = append(res.Drain4503Reasons, pr.CloseReason)
						if pr.CloseReason == "relay_restart" {
							drainRelayRestart.Add(1)
							if trigNS := drainTriggered.Load(); trigNS > 0 && !pr.ClosedAt.IsZero() {
								d := pr.ClosedAt.Sub(time.Unix(0, trigNS))
								if d < 0 {
									d = 0
								}
								res.Drain4503Delays = append(res.Drain4503Delays, d)
							}
						} else {
							drainOther.Add(1)
							res.Drain4503OtherReasons = append(res.Drain4503OtherReasons, pr.CloseReason)
						}
					}
					mu.Unlock()
				}
			}(agentIdx, target.AgentID)
		}
	}

	wg.Wait()
	// Snapshot stalled bulk bytes BEFORE resume-flow liveness check and before
	// closing the stalled tunnel.
	stalledBytesAtLoadEnd := bulkWritten.Load()
	if lostNS := bulkProducerLostAtNS.Load(); lostNS > 0 {
		res.StalledTunnelLostAt = time.Unix(0, lostNS).UTC()
		res.StalledTunnelLostInDrain = bulkProducerLostInDrain.Load()
	}
	if hasStalledHandle {
		res.StalledTunnelLivenessChecked = true
		if res.StalledTunnelLostAt.IsZero() && stalledHandle.ResumeAndRead != nil {
			rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
			readBytes, rerr := stalledHandle.ResumeAndRead(rctx)
			rcancel()
			res.StalledTunnelResumedBytes = readBytes
			// Wait briefly for WINDOW_UPDATE to unblock the live producer so
			// bulkWritten advances beyond stalledBytesAtLoadEnd.
			producerResumed := bulkWritten.Load() > stalledBytesAtLoadEnd
			if !producerResumed && rerr == nil && cfg.EnableBulkTunnelOnAgent0 {
				waitEnd := time.Now().Add(1500 * time.Millisecond)
				for time.Now().Before(waitEnd) {
					if bulkWritten.Load() > stalledBytesAtLoadEnd {
						producerResumed = true
						break
					}
					time.Sleep(25 * time.Millisecond)
				}
			}
			if rerr != nil {
				res.StalledTunnelLivenessErr = rerr.Error()
				res.StalledTunnelLiveAtEnd = false
			} else if cfg.EnableBulkTunnelOnAgent0 {
				res.StalledTunnelLiveAtEnd = readBytes > 0 && producerResumed && bulkProducerLostAtNS.Load() == 0
				if !res.StalledTunnelLiveAtEnd && res.StalledTunnelLivenessErr == "" {
					res.StalledTunnelLivenessErr = fmt.Sprintf("stream did not resume producer flow (read=%d, producer_resumed=%t)", readBytes, producerResumed)
				}
			} else {
				res.StalledTunnelLiveAtEnd = readBytes > 0
			}
		} else if res.StalledTunnelLostAt.IsZero() {
			res.StalledTunnelLiveAtEnd = true
		}
	}
	loadFinished.Store(true)
	if hasFlowingHandle {
		if flowingHandle.BytesRead != nil {
			res.FlowingBulkBytesRead = flowingHandle.BytesRead()
		}
		res.FlowingBulkDuration = time.Since(flowingStart)
		if flowingHandle.Err != nil {
			if ferr := flowingHandle.Err(); ferr != nil {
				res.FlowingBulkErr = ferr.Error()
			}
		}
		if flowingHandle.Close != nil {
			flowingHandle.Close()
		}
	}
	if cfg.OnLoadComplete != nil {
		drainCtx, drainCancel := context.WithTimeout(ctx, 30*time.Second)
		if err := cfg.OnLoadComplete(drainCtx); err != nil {
			recordErr(fmt.Errorf("on-load-complete: %w", err))
		}
		drainCancel()
	}
	sampleMemory()

	res.DeliverAttempts = deliverAttempt.Load()
	res.DeliverPeriodicAttempts = deliverPeriodicAttempt.Load()
	res.DeliverSucceeded = deliverOK.Load()
	res.DeliverNonDelivered = deliverNonDelivered.Load()
	res.Deliver429s = deliver429.Load()
	if cfg.FlusherAttemptStats != nil {
		f429, f503 := cfg.FlusherAttemptStats()
		res.FlusherDeliver429s = f429
		res.FlusherDeliver503s = f503
	}
	if cfg.FlusherDeliverCallStats != nil {
		all, reg, large := cfg.FlusherDeliverCallStats()
		res.LoadDeliverCallLatencies = all
		res.LoadDeliverCallRegular = reg
		res.LoadDeliverCall512K = large
	}
	if cfg.FlusherNotReachedStats != nil {
		exh, details := cfg.FlusherNotReachedStats()
		res.FlusherNotReachedExhausted = exh
		res.FlusherNotReachedDetails = details
	}
	res.DeliverErrors = deliverErr.Load()
	res.DrainExcusedDeliverErrors = drainExcusedDeliverErr.Load()
	res.LargeBodySucceeded = largeOK.Load()
	res.LargeBodyErrors = largeErr.Load()
	res.RotateTokenSucceeded = rotateOK.Load()
	res.RotateTokenErrors = rotateErr.Load()
	res.BrokerRPCSucceeded = brokerOK.Load()
	res.BrokerRPCErrors = brokerErr.Load()
	res.DrainExcusedBrokerRPCErrors = drainExcusedBrokerRPCErr.Load()
	res.BrokerRelocationErrors = brokerRelocErr.Load()
	if cfg.BrokerRelocationState != nil {
		_, relocWin, relocBudget := cfg.BrokerRelocationState()
		res.BrokerRelocationWindow = relocWin
		res.BrokerRelocationBudget = relocBudget
	}
	res.BrokerRPC429s = broker429.Load()
	res.BaselineControlErrors = baselineControlErr.Load()
	res.BaselineDeliverCallErrors = baselineDeliverCallErr.Load()
	res.ControlProbeSucceeded = controlOK.Load()
	res.ControlProbeOmittedTicks = controlProbeOmitted.Load()
	res.ControlProbeErrors = controlErr.Load()
	res.DrainExcusedControlErrors = drainExcusedControlErr.Load()
	res.Control429s = control429.Load()
	res.Total429s = res.Deliver429s + res.FlusherDeliver429s + res.BrokerRPC429s + res.Control429s
	res.MaxConcurrentBrokerRPCs = brokerHighWater.Load()
	if cfg.BrokerSessionHighWater != nil {
		res.MaxConcurrentBrokerSessionRPCs = cfg.BrokerSessionHighWater()
	}
	if len(brokerConcSamples) > 0 {
		minHW := int64(math.Ceil(0.9 * float64(conduit.DefaultMaxConcurrentRPCs)))
		cp := append([]int64(nil), brokerConcSamples...)
		slices.Sort(cp)
		atTarget := 0
		for _, v := range cp {
			if v >= minHW {
				atTarget++
			}
		}
		pctVal := func(p float64) int64 {
			idx := int(math.Ceil(p*float64(len(cp)))) - 1
			if idx < 0 {
				idx = 0
			}
			if idx >= len(cp) {
				idx = len(cp) - 1
			}
			return cp[idx]
		}
		res.BrokerSessionConcSamples = len(cp)
		res.BrokerSessionConcAtTarget = atTarget
		res.BrokerSessionConcRelocSkipped = brokerConcRelocSkipped
		res.BrokerSessionConcP10 = pctVal(0.10)
		res.BrokerSessionConcP50 = pctVal(0.50)
	}
	res.MaxConcurrentControls = controlHighWater.Load()
	res.PTYEchoSucceeded = ptyOK.Load()
	res.PTYEchoErrors = ptyErr.Load()
	res.DrainExcusedPTYErrors = drainExcusedPTYErr.Load()
	res.Drain4503Count = drain4503.Load()
	res.Drain4503RelayRestartCount = drainRelayRestart.Load()
	res.Drain4503OtherCount = drainOther.Load()
	res.DrainAcceptedStreamAttempted = drainAcceptedAttempted.Load()
	res.DrainAcceptedStreamEstablished = drainAcceptedEstablished.Load()
	res.DrainAcceptedStreamFinished = drainAcceptedFinished.Load()
	res.DrainRefuseAttempted = drainRefuseAttempted.Load()
	res.DrainRefuseObserved = drainRefuseObserved.Load()
	res.DrainRefuseInconclusive = drainRefuseInconclusive.Load()
	mu.Lock()
	res.DrainAcceptedStreamRelay = drainAcceptedRelay
	res.DrainAcceptedStreamErr = drainAcceptedErr
	res.DrainRefuseAgentID = drainRefuseAgentID
	res.DrainRefuseDetail = drainRefuseDetail
	res.DrainRefuseDrainedUpstreamDials = drainRefuseDrainedUpstreamDials
	res.DrainRefuseOtherErrorAttempts = drainRefuseOtherErrorAttempts
	mu.Unlock()
	if cfg.BrokerSessionStats != nil {
		cur, relays, reconn := cfg.BrokerSessionStats()
		res.BrokerCurrentRelay = cur
		res.BrokerRelays = relays
		if len(relays) > 0 {
			res.BrokerInitialRelay = relays[0]
		} else {
			res.BrokerInitialRelay = cur
		}
		res.BrokerReconnects = reconn
	}
	res.PostDrainWorkSucceeded = postDrainWork.Load()
	res.PostDrainReplacementWork = postDrainReplacementWork.Load()
	res.SessionReconnections = reconnections.Load()
	res.StalledBulkBytesWritten = stalledBytesAtLoadEnd
	res.SendToReceiptClamped = clampedDelays.Load()
	res.MemorySampleErrors = memSampleErrs.Load()
	return res, nil
}
