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

// Package c19cli implements the Criterion 19 live load driver CLI for Scion
// Conduit HA verification (v2.17 / v2.22 §6.2). It is non-shipped validation
// tooling and is never compiled into production binaries.
package c19cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/GoogleCloudPlatform/scion/hack/conduit-c19/c19driver"
	"github.com/GoogleCloudPlatform/scion/internal/conduittest"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/envelope"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/transport"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/transport/ws"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

// maxMessageChunkBytes stays below messages.MaxMessageLength (16,000 chars)
// with ~1,000 bytes of headroom per row for the Hub's structured DeliveryText
// framing so that 33 coalesced rows total ~498 KiB (509,947 B) and fit inside
// a single 512 KiB (524,288-byte) v2.22 /deliver flush without splitting.
const maxMessageChunkBytes = 15000

const largeBodyRowsPerDelivery = 33

type cliConfig struct {
	Mode                    c19driver.Mode
	RunTag                  string
	HubURL                  string
	HubURLs                 []string
	MessageHubURL           string
	BrokerHubURL            string
	AgentsFile              string
	AgentLimit              int
	UserToken               string
	UserID                  string
	BrokerID                string
	BrokerSecret            []byte
	Duration                time.Duration
	DeliverInterval         time.Duration
	LargeBodyCount          int
	LargeBodyPacing         time.Duration
	BrokerRPCCount          int
	BrokerRPCConcurrency    int
	BrokerRPCPacing         time.Duration
	BrokerRPCLatency        time.Duration
	BrokerMaxConcurrentRPCs int
	BrokerDebounce          time.Duration
	ControlConcurrency      int
	BaselineControlSamples  int
	ControlProbeRate        float64
	PTYCount                int
	StalledTunnel           bool
	StalledTunnelPort       int
	ExtraSubmits            int
	ExtraSubmitDelay        time.Duration
	ClockSkew               time.Duration
	HubRSSPIDs              []int
	HubRSSComm              []string
	DrainedHubPID           int
	HubRSSCmd               string
	MemoryBudgetBytes       int64
	MemoryBudgetSource      string
	DrainAfter              time.Duration
	DrainCmd                string
	HubShutdownGrace        time.Duration
	DrainDeadline           time.Duration
	DrainDeadlineTolerance  time.Duration
	DrainPOSTRetryBudget    time.Duration
	DrainedRelayID          string
	DrainedUpstream         string
	BrokerUpstream          string
	ExpectDrain             bool
	AllowUnevaluated        []string
	MessageIDsFile          string
	PGDSN                   string
	PGWaiverReason          string
	PGExternalFound         int64
	PGExternalDelivered     int64
	CandidateSHA            string
	OutputPath              string
	JSONStdout              bool
	InsecureSkipVerify      bool
}

// Main runs the conduit-c19 CLI with the given arguments and environment and
// returns the process exit code (0 on PASS / PASS_WITH_WAIVERS, 1 on
// FAIL/INCOMPLETE/runtime error, 2 on flag parse error).
func Main(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	report, err := RunArgs(ctx, args, getenv, stdout, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		var parseErr *flagParseError
		if errors.As(err, &parseErr) {
			_, _ = fmt.Fprintf(stderr, "conduit-c19: %v\n", parseErr.err)
			return 2
		}
		_, _ = fmt.Fprintf(stderr, "conduit-c19: %v\n", err)
		return 1
	}
	if (report.Verdict != c19driver.VerdictPass && report.Verdict != c19driver.VerdictPassWithWaivers) || !report.Pass {
		return 1
	}
	return 0
}

type flagParseError struct{ err error }

func (e *flagParseError) Error() string { return e.err.Error() }
func (e *flagParseError) Unwrap() error { return e.err }

// RunArgs parses CLI flags and runs the C19 load driver in-process, returning
// the evaluated Report. Used by both Main and integration tests.
func RunArgs(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) (c19driver.Report, error) {
	cfg, err := parseFlags(args, getenv, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return c19driver.Report{}, err
		}
		return c19driver.Report{}, &flagParseError{err: err}
	}
	return run(ctx, cfg, stdout, stderr)
}

func parseFlags(args []string, getenv func(string) string, stderr io.Writer) (*cliConfig, error) {
	fs := flag.NewFlagSet("conduit-c19", flag.ContinueOnError)
	if stderr != nil {
		fs.SetOutput(stderr)
	}
	cfg := &cliConfig{}

	var (
		modeStr             string
		hubURLsStr          string
		brokerSecretStr     string
		brokerSecretB64     string
		hubRSSPIDsStr       string
		hubRSSCommStr       string
		memoryBudgetMB      int64
		allowUnevaluatedStr string
	)

	// Non-secret flags may read env defaults; credential flags (--user-token,
	// --broker-secret, --broker-secret-b64, --pg-dsn) MUST register empty
	// defaults so -h / flag errors never print secrets via PrintDefaults.
	fs.StringVar(&modeStr, "mode", string(c19driver.ModeDeliver), "Traffic mode: phase2, broker-rpc, or deliver")
	fs.StringVar(&cfg.RunTag, "run-tag", "", "Unique tag included in message payloads and report (default: auto-generated)")
	fs.StringVar(&cfg.HubURL, "hub-url", getenv("C19_HUB_URL"), "Hub or load-balancer base URL (env: C19_HUB_URL)")
	fs.StringVar(&hubURLsStr, "hub-urls", getenv("C19_HUB_URLS"), "Optional comma-separated hub URLs to split agents across")
	fs.StringVar(&cfg.MessageHubURL, "message-hub-url", getenv("C19_MESSAGE_HUB_URL"), "Optional Hub URL for POST /message (defaults to --hub-url; echoed in report when pinned; env: C19_MESSAGE_HUB_URL)")
	fs.StringVar(&cfg.BrokerHubURL, "broker-hub-url", getenv("C19_BROKER_HUB_URL"), "Optional Hub URL for broker Conduit + control-channel dial (defaults to --hub-url; echoed in report when pinned; env: C19_BROKER_HUB_URL)")
	fs.StringVar(&cfg.AgentsFile, "agents-file", getenv("C19_AGENTS_FILE"), "Path to JSON file listing AgentTarget entries (env: C19_AGENTS_FILE)")
	fs.IntVar(&cfg.AgentLimit, "agents", 0, "Maximum number of agents to use from --agents-file (0 = all)")
	fs.StringVar(&cfg.UserToken, "user-token", "", "User/admin bearer token for Hub API calls (prefer env C19_USER_TOKEN)")
	fs.StringVar(&cfg.UserID, "user-id", getenv("C19_USER_ID"), "User principal ID for Conduit tunnel Hello (optional; resolved from GET /api/v1/auth/me when unset)")
	fs.StringVar(&cfg.BrokerID, "broker-id", getenv("C19_BROKER_ID"), "Runtime broker ID for Conduit broker session, control channel, and /deliver (env: C19_BROKER_ID)")
	fs.StringVar(&brokerSecretStr, "broker-secret", "", "Raw broker HMAC secret (prefer env C19_BROKER_SECRET over CLI flag)")
	fs.StringVar(&brokerSecretB64, "broker-secret-b64", "", "Base64-encoded broker HMAC secret (prefer env C19_BROKER_SECRET_B64)")
	fs.DurationVar(&cfg.Duration, "duration", 30*time.Second, "Active load duration")
	fs.DurationVar(&cfg.DeliverInterval, "deliver-interval", 2*time.Second, "Per-agent delivery cadence in deliver mode")
	fs.IntVar(&cfg.LargeBodyCount, "large-body-count", 10, "Number of 512 KiB deliveries to inject in deliver mode")
	fs.DurationVar(&cfg.LargeBodyPacing, "large-body-pacing", 0, "Delay between 512 KiB deliveries (0 = auto Duration/(count+1), negative = unpaced)")
	fs.IntVar(&cfg.BrokerRPCCount, "broker-rpc-count", 0, "Total broker RPCs (0 = continuous for --duration)")
	fs.IntVar(&cfg.BrokerRPCConcurrency, "rpc-concurrency", 128, "Client-side concurrent broker-RPC workers (default 128; session high-water is reported separately)")
	fs.DurationVar(&cfg.BrokerRPCPacing, "rpc-pacing", 0, "Optional per-worker delay between broker RPCs for smooth pacing")
	fs.DurationVar(&cfg.BrokerRPCLatency, "broker-rpc-latency", 0, "Simulated latency inside the fake broker RPC handler so in-flight RPCs overlap on the broker session")
	fs.IntVar(&cfg.BrokerMaxConcurrentRPCs, "broker-max-concurrent-rpcs", 0, "Override MaxConcurrentRPCs on the fake broker conduit session (0 = library default 128)")
	fs.DurationVar(&cfg.BrokerDebounce, "broker-debounce", 500*time.Millisecond, "Debounce window for the fake broker's mirrored v2.22 message flusher (production default is 2s; disclosed in report)")
	fs.IntVar(&cfg.ControlConcurrency, "control-concurrency", 8, "Concurrent control RPC workers")
	fs.IntVar(&cfg.BaselineControlSamples, "baseline-samples", 30, "Baseline agent-session control probes measured before load starts (after 2 warmup probes)")
	fs.Float64Var(&cfg.ControlProbeRate, "control-probe-rate", c19driver.DefaultControlProbeRate, "Under-load control probe frequency in probes/sec (default 4.0)")
	fs.IntVar(&cfg.PTYCount, "pty-count", 4, "Number of concurrent PTY echo/keepalive sessions in phase2 mode (or drain observers)")
	fs.BoolVar(&cfg.StalledTunnel, "stalled-tunnel", true, "Open a stalled bulk TCP tunnel on the selected non-drained candidate agent")
	fs.IntVar(&cfg.StalledTunnelPort, "stalled-tunnel-port", 8080, "Exposed port on candidate agents for the stalled bulk TCP tunnel")
	fs.IntVar(&cfg.ExtraSubmits, "extra-submits", 2, "Extra submit count for deliver-message (shipped default: 2)")
	fs.DurationVar(&cfg.ExtraSubmitDelay, "extra-submit-delay", 300*time.Millisecond, "Delay between extra submits (shipped default: 300ms)")
	fs.DurationVar(&cfg.ClockSkew, "clock-skew", 0, "Known agent-minus-hub clock skew subtracted from send-to-receipt delay")
	fs.StringVar(&hubRSSPIDsStr, "hub-rss-pids", getenv("C19_HUB_RSS_PIDS"), "Comma-separated hub PIDs to sum VmRSS from /proc/<pid>/status")
	fs.StringVar(&hubRSSCommStr, "hub-rss-comm", getenv("C19_HUB_RSS_COMM"), "Comma-separated allowed /proc/<pid>/comm hub binary names (default: scion; env: C19_HUB_RSS_COMM)")
	fs.IntVar(&cfg.DrainedHubPID, "drained-hub-pid", 0, "PID in --hub-rss-pids expected to exit after --drain-cmd (required when --drain-cmd is set with >= 2 PIDs; env: C19_DRAINED_HUB_PID)")
	fs.StringVar(&cfg.HubRSSCmd, "hub-rss-cmd", getenv("C19_HUB_RSS_CMD"), "Optional shell command printing aggregate hub RSS in bytes (labelled cmd_attested)")
	fs.Int64Var(&memoryBudgetMB, "memory-budget-mb", 0, "Peak hub RSS budget in MiB (required for PASS; non-waivable INCOMPLETE if unset)")
	fs.StringVar(&cfg.MemoryBudgetSource, "memory-budget-source", "operator_specified", "Provenance label for --memory-budget-mb echoed in report.memory.budget_source")
	fs.DurationVar(&cfg.DrainAfter, "drain-after", 0, "Delay into the load window before running --drain-cmd")
	fs.StringVar(&cfg.DrainCmd, "drain-cmd", "", "Shell command to trigger a planned hub drain")
	fs.DurationVar(&cfg.HubShutdownGrace, "hub-shutdown-grace", c19driver.L6HubShutdownGrace, "Hub graceful shutdown period (frozen L6 default: 15s; --drain-deadline must equal grace - 2s)")
	fs.DurationVar(&cfg.DrainDeadline, "drain-deadline", c19driver.L6DrainDeadline, "Expected hub drain deadline for 4503 relay_restart closes (frozen L6 default: 13s = 15s grace - 2s)")
	fs.DurationVar(&cfg.DrainDeadlineTolerance, "drain-deadline-tolerance", 5*time.Second, "Tolerance added to --drain-deadline when evaluating 4503 close timing")
	fs.DurationVar(&cfg.DrainPOSTRetryBudget, "drain-post-retry-budget", defaultDrainPOSTRetryBudget, "Total time budget for retrying pre-row drain-window HTTP 503 POST /message refusals from the verified drained upstream (default 12s)")
	fs.StringVar(&cfg.DrainedRelayID, "drained-relay-id", getenv("C19_DRAINED_RELAY_ID"), "Optional relay_instance_id being drained (defaults to --drained-upstream when set; env: C19_DRAINED_RELAY_ID)")
	fs.StringVar(&cfg.DrainedUpstream, "drained-upstream", getenv("C19_DRAINED_UPSTREAM"), "Optional LB upstream name (matched against X-Cdt-Upstream header) being drained; verified against learned upstream->relay map (env: C19_DRAINED_UPSTREAM)")
	fs.StringVar(&cfg.BrokerUpstream, "broker-upstream", getenv("C19_BROKER_UPSTREAM"), "Optional LB upstream name (matched against X-Cdt-Upstream) hosting the broker conduit session for broker-RPC relay-hop classification (env: C19_BROKER_UPSTREAM)")
	fs.BoolVar(&cfg.ExpectDrain, "expect-drain", false, "Evaluate planned_drain_4503 and planned_drain_refuses_new_streams")
	fs.StringVar(&allowUnevaluatedStr, "allow-unevaluated", "", "Comma-separated bar names to waive (allowlist: rotate_token_mix, pg_rows_delivered with --pg-waiver-reason + --pg-external-found/--pg-external-delivered)")
	fs.StringVar(&cfg.MessageIDsFile, "message-ids-file", "", "Path to write created Hub message IDs (one per line) for PG audit (required in deliver mode)")
	fs.StringVar(&cfg.PGDSN, "pg-dsn", "", "Optional Postgres DSN to directly verify pg_rows_delivered (prefer env C19_PG_DSN)")
	fs.StringVar(&cfg.PGWaiverReason, "pg-waiver-reason", "", "Explicit external-verification reason required when waiving pg_rows_delivered via --allow-unevaluated")
	fs.Int64Var(&cfg.PGExternalFound, "pg-external-found", 0, "External Postgres verification total row count (required with --pg-waiver-reason, checked == post_attempts)")
	fs.Int64Var(&cfg.PGExternalDelivered, "pg-external-delivered", 0, "External Postgres verification delivered row count (required with --pg-waiver-reason, checked == --pg-external-found)")
	fs.StringVar(&cfg.CandidateSHA, "candidate-sha", getenv("C19_CANDIDATE_SHA"), "Git commit SHA of the candidate build under test (required in L6 modes; echoed and cross-checked against binary build info; env: C19_CANDIDATE_SHA)")
	fs.StringVar(&cfg.OutputPath, "output", "", "Write machine-readable JSON report to this file path")
	fs.BoolVar(&cfg.JSONStdout, "json", false, "Print JSON report to stdout instead of the human table")
	fs.BoolVar(&cfg.InsecureSkipVerify, "insecure-skip-verify", false, "Skip TLS certificate verification (for self-signed testbed LB)")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	// Fill credential fields from env only AFTER fs.Parse succeeds so secrets
	// are never printed in usage output on -h or flag parse errors.
	if cfg.UserToken == "" {
		cfg.UserToken = getenv("C19_USER_TOKEN")
	}
	if brokerSecretB64 == "" {
		brokerSecretB64 = getenv("C19_BROKER_SECRET_B64")
	}
	if brokerSecretStr == "" {
		brokerSecretStr = getenv("C19_BROKER_SECRET")
	}
	if cfg.PGDSN == "" {
		cfg.PGDSN = getenv("C19_PG_DSN")
	}

	cfg.Mode = c19driver.Mode(modeStr)
	if !cfg.Mode.Valid() {
		return nil, fmt.Errorf("invalid --mode %q (want phase2, broker-rpc, or deliver)", modeStr)
	}
	if cfg.RunTag == "" {
		cfg.RunTag = "c19-" + uuid.NewString()[:8]
	}
	if hubURLsStr != "" {
		for _, u := range strings.Split(hubURLsStr, ",") {
			u = strings.TrimSpace(strings.TrimRight(u, "/"))
			if u != "" {
				cfg.HubURLs = append(cfg.HubURLs, u)
			}
		}
	}
	cfg.HubURL = strings.TrimRight(strings.TrimSpace(cfg.HubURL), "/")
	if cfg.HubURL == "" && len(cfg.HubURLs) > 0 {
		cfg.HubURL = cfg.HubURLs[0]
	}
	if cfg.HubURL == "" {
		return nil, errors.New("--hub-url (or C19_HUB_URL) is required")
	}
	cfg.MessageHubURL = strings.TrimRight(strings.TrimSpace(cfg.MessageHubURL), "/")
	if cfg.MessageHubURL == "" {
		cfg.MessageHubURL = cfg.HubURL
	}
	cfg.BrokerHubURL = strings.TrimRight(strings.TrimSpace(cfg.BrokerHubURL), "/")
	if cfg.BrokerHubURL == "" {
		cfg.BrokerHubURL = cfg.HubURL
	}
	cfg.DrainedUpstream = strings.TrimSpace(cfg.DrainedUpstream)
	cfg.DrainedRelayID = strings.TrimSpace(cfg.DrainedRelayID)
	if cfg.DrainedRelayID == "" && cfg.DrainedUpstream != "" {
		cfg.DrainedRelayID = cfg.DrainedUpstream
	}
	if cfg.AgentsFile == "" {
		return nil, errors.New("--agents-file (or C19_AGENTS_FILE) is required")
	}
	if cfg.UserToken == "" {
		return nil, errors.New("--user-token (or C19_USER_TOKEN) is required")
	}
	if cfg.Duration <= 0 {
		return nil, errors.New("--duration must be positive")
	}
	if cfg.BrokerRPCConcurrency <= 0 {
		return nil, errors.New("--rpc-concurrency must be positive")
	}
	if cfg.ControlProbeRate <= 0 {
		return nil, errors.New("--control-probe-rate must be positive")
	}
	if cfg.DrainPOSTRetryBudget <= 0 {
		return nil, errors.New("--drain-post-retry-budget must be positive")
	}
	if brokerSecretB64 != "" {
		b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(brokerSecretB64))
		if err != nil {
			return nil, fmt.Errorf("decode --broker-secret-b64: %w", err)
		}
		cfg.BrokerSecret = b
	} else if brokerSecretStr != "" {
		cfg.BrokerSecret = []byte(brokerSecretStr)
	}
	if cfg.Mode == c19driver.ModeDeliver || cfg.Mode == c19driver.ModeBrokerRPC {
		if cfg.BrokerID == "" {
			return nil, fmt.Errorf("--broker-id is required in %s mode", cfg.Mode)
		}
		if len(cfg.BrokerSecret) == 0 {
			return nil, fmt.Errorf("--broker-secret or --broker-secret-b64 is required in %s mode", cfg.Mode)
		}
	}
	if cfg.DrainedHubPID == 0 {
		if raw := strings.TrimSpace(getenv("C19_DRAINED_HUB_PID")); raw != "" {
			pid, err := strconv.Atoi(raw)
			if err != nil || pid <= 0 {
				return nil, fmt.Errorf("invalid C19_DRAINED_HUB_PID %q", raw)
			}
			cfg.DrainedHubPID = pid
		}
	}
	if hubRSSPIDsStr != "" {
		for _, p := range strings.Split(hubRSSPIDsStr, ",") {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			pid, err := strconv.Atoi(p)
			if err != nil || pid <= 0 {
				return nil, fmt.Errorf("invalid PID %q in --hub-rss-pids", p)
			}
			cfg.HubRSSPIDs = append(cfg.HubRSSPIDs, pid)
		}
	}
	if hubRSSCommStr != "" {
		for _, c := range strings.Split(hubRSSCommStr, ",") {
			if c = strings.TrimSpace(c); c != "" {
				cfg.HubRSSComm = append(cfg.HubRSSComm, c)
			}
		}
	}
	if len(cfg.HubRSSComm) == 0 {
		cfg.HubRSSComm = []string{"scion"}
	}
	if memoryBudgetMB > 0 {
		cfg.MemoryBudgetBytes = memoryBudgetMB * 1024 * 1024
	}
	if allowUnevaluatedStr != "" {
		for _, name := range strings.Split(allowUnevaluatedStr, ",") {
			name = strings.TrimSpace(name)
			if name != "" {
				if !c19driver.IsWaivableBarName(name) {
					return nil, fmt.Errorf("bar %q cannot be waived via --allow-unevaluated (only rotate_token_mix, and pg_rows_delivered with --pg-waiver-reason + --pg-external-found/--pg-external-delivered are waivable)", name)
				}
				cfg.AllowUnevaluated = append(cfg.AllowUnevaluated, name)
			}
		}
	}
	cfg.PGWaiverReason = strings.TrimSpace(cfg.PGWaiverReason)
	if slices.Contains(cfg.AllowUnevaluated, c19driver.BarPGRowsDelivered) && cfg.PGDSN == "" {
		if cfg.PGWaiverReason == "" || cfg.PGExternalFound <= 0 || cfg.PGExternalDelivered < 0 {
			return nil, errors.New("--allow-unevaluated=pg_rows_delivered requires --pg-waiver-reason, --pg-external-found (> 0), and --pg-external-delivered")
		}
	}
	if cfg.Mode == c19driver.ModeDeliver && cfg.MessageIDsFile == "" {
		return nil, errors.New("--message-ids-file is required in deliver mode so created Hub message IDs are preserved for Postgres verification")
	}
	if cfg.DrainCmd != "" && !cfg.ExpectDrain {
		cfg.ExpectDrain = true
	}
	if cfg.DrainCmd != "" && len(cfg.HubRSSPIDs) >= 2 {
		if cfg.DrainedHubPID <= 0 {
			return nil, errors.New("--drained-hub-pid (or C19_DRAINED_HUB_PID) is required when --drain-cmd is set with >= 2 --hub-rss-pids so a surviving hub crash cannot be mistaken for the drained hub")
		}
		if !slices.Contains(cfg.HubRSSPIDs, cfg.DrainedHubPID) {
			return nil, fmt.Errorf("--drained-hub-pid %d must be listed in --hub-rss-pids", cfg.DrainedHubPID)
		}
	}

	return cfg, nil
}

func loadAgentsFile(path string, limit int, hubURLs []string, defaultHubURL string) ([]c19driver.AgentTarget, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read agents file %s: %w", path, err)
	}
	var targets []c19driver.AgentTarget
	if err := json.Unmarshal(raw, &targets); err != nil {
		return nil, fmt.Errorf("parse agents file %s: %w", path, err)
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("agents file %s contains no agents", path)
	}
	if limit > 0 && limit < len(targets) {
		targets = targets[:limit]
	}
	for i := range targets {
		if targets[i].AgentID == "" || targets[i].Token == "" {
			return nil, fmt.Errorf("agent entry %d missing agent_id or token", i)
		}
		if targets[i].HubURL == "" {
			if len(hubURLs) > 0 {
				targets[i].HubURL = hubURLs[i%len(hubURLs)]
			} else {
				targets[i].HubURL = defaultHubURL
			}
		}
	}
	return targets, nil
}

func resolveUserID(ctx context.Context, hc *http.Client, hubURL, userToken string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, hubURL+"/api/v1/auth/me", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+userToken)
	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("GET /api/v1/auth/me: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GET /api/v1/auth/me answered %d: %s (pass --user-id or C19_USER_ID if /auth/me is unavailable)", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var me struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &me); err != nil {
		return "", fmt.Errorf("decode /api/v1/auth/me: %w", err)
	}
	if me.ID == "" {
		return "", errors.New("GET /api/v1/auth/me returned empty id; pass --user-id or C19_USER_ID")
	}
	return me.ID, nil
}

func resolveAgentSlugs(ctx context.Context, hc *http.Client, hubURL, userToken string, targets []c19driver.AgentTarget) map[string]string {
	slugToID := make(map[string]string, len(targets)*2)
	for _, t := range targets {
		slugToID[t.AgentID] = t.AgentID
		if t.Slug != "" {
			slugToID[t.Slug] = t.AgentID
			continue
		}
		// Best-effort resolve slug from Hub GET /api/v1/agents/{id}.
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, hubURL+"/api/v1/agents/"+t.AgentID, nil)
		if err != nil {
			continue
		}
		req.Header.Set("Authorization", "Bearer "+userToken)
		resp, err := hc.Do(req)
		if err != nil {
			continue
		}
		var info struct {
			Slug string `json:"slug"`
		}
		if resp.StatusCode == http.StatusOK {
			_ = json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&info)
		}
		_ = resp.Body.Close()
		if info.Slug != "" {
			slugToID[info.Slug] = t.AgentID
		}
	}
	return slugToID
}

func updateAtomicHighWater(high *atomic.Int64, cur int64) {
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

func run(ctx context.Context, cfg *cliConfig, stdout, stderr io.Writer) (c19driver.Report, error) {
	targets, err := loadAgentsFile(cfg.AgentsFile, cfg.AgentLimit, cfg.HubURLs, cfg.HubURL)
	if err != nil {
		return c19driver.Report{}, err
	}

	var tlsCfg *tls.Config
	if cfg.InsecureSkipVerify {
		tlsCfg = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // explicit opt-in flag for self-signed testbed LB
	}
	httpClient := &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:        256,
			MaxIdleConnsPerHost: 256,
			IdleConnTimeout:     90 * time.Second,
			TLSClientConfig:     tlsCfg,
		},
		Timeout: 120 * time.Second,
	}

	// resolve authenticated user principal ID from Hub /api/v1/auth/me
	// when --user-id is omitted and the stalled tunnel is enabled.
	userID := cfg.UserID
	if cfg.StalledTunnel && userID == "" {
		resolveCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		userID, err = resolveUserID(resolveCtx, httpClient, cfg.HubURL, cfg.UserToken)
		cancel()
		if err != nil {
			return c19driver.Report{}, fmt.Errorf("resolve user id for stalled tunnel: %w", err)
		}
	}

	var (
		broker                 *conduittest.Broker
		flusher                *c19BrokerFlusher
		brokerSessionInFlight  atomic.Int64
		brokerSessionHighWater atomic.Int64
	)
	if cfg.BrokerID != "" && len(cfg.BrokerSecret) > 0 {
		rpcHandler := conduit.RPCHandlerFunc(func(rctx context.Context, req *conduitv1.RpcRequest) *conduitv1.RpcResponse {
			cur := brokerSessionInFlight.Add(1)
			updateAtomicHighWater(&brokerSessionHighWater, cur)
			defer brokerSessionInFlight.Add(-1)

			envReq := envelope.RPCToRequest(req)
			if cfg.BrokerRPCLatency > 0 && strings.HasSuffix(envReq.Path, "/logs") {
				select {
				case <-rctx.Done():
					return envelope.ResponseToRPC(wsprotocol.NewResponseEnvelope(
						envReq.RequestID, http.StatusGatewayTimeout,
						map[string]string{"Content-Type": "application/json"},
						[]byte(`{"error":"cancelled"}`),
					))
				case <-time.After(cfg.BrokerRPCLatency):
				}
			}
			switch {
			case strings.HasSuffix(envReq.Path, "/logs"):
				return envelope.ResponseToRPC(wsprotocol.NewResponseEnvelope(
					envReq.RequestID, http.StatusOK,
					map[string]string{"Content-Type": "application/json"},
					[]byte(`{"logs":"c19-broker-rpc-ok"}`),
				))
			case req.GetPath() == "/v1/broker/list", req.GetPath() == "/v1/broker/status":
				return &conduitv1.RpcResponse{Status: http.StatusOK, Body: []byte(`{"ok":true}`)}
			default:
				return envelope.ResponseToRPC(wsprotocol.NewResponseEnvelope(
					envReq.RequestID, http.StatusOK,
					map[string]string{"Content-Type": "application/json"},
					[]byte(`{"ok":true}`),
				))
			}
		})
		var sessCfg conduit.Config
		if cfg.BrokerMaxConcurrentRPCs > 0 {
			sessCfg.MaxConcurrentRPCs = cfg.BrokerMaxConcurrentRPCs
		}

		// in deliver mode, also connect the broker's real
		// control channel so Hub HybridBrokerClient.MessageAgent dispatches
		// reach c19BrokerFlusher, which mirrors v2.22 flush/batching and calls
		// /deliver itself (never racing /deliver from the CLI).
		var ccHandler http.Handler
		if cfg.Mode == c19driver.ModeDeliver {
			slugCtx, slugCancel := context.WithTimeout(ctx, 15*time.Second)
			slugToID := resolveAgentSlugs(slugCtx, httpClient, cfg.HubURL, cfg.UserToken, targets)
			slugCancel()
			flusher = newC19BrokerFlusher(slugToID, cfg.BrokerDebounce, cfg.ExtraSubmits, cfg.ExtraSubmitDelay)
			ccHandler = flusher
		}

		broker, err = conduittest.StartBroker(conduittest.BrokerOptions{
			HubURL:                cfg.BrokerHubURL,
			BrokerID:              cfg.BrokerID,
			BrokerSecret:          cfg.BrokerSecret,
			RPCHandler:            rpcHandler,
			Session:               sessCfg,
			ControlChannelHandler: ccHandler,
			HTTPClient:            httpClient,
			TLSClientConfig:       tlsCfg,
		})
		if err != nil {
			return c19driver.Report{}, fmt.Errorf("start fake broker: %w", err)
		}
		if flusher != nil {
			flusher.SetBroker(broker)
		}
		defer func() { _ = broker.Close() }()

		waitCtx, waitCancel := context.WithTimeout(ctx, 30*time.Second)
		err = broker.WaitHealthy(waitCtx)
		waitCancel()
		if err != nil {
			return c19driver.Report{}, fmt.Errorf("wait for broker conduit/control channel: %w", err)
		}
	}

	var (
		msgRowsCreated      atomic.Int64
		msgPOSTAttempts     atomic.Int64
		msgPOSTDrainRetries atomic.Int64
		msgIDsMu            sync.Mutex
		createdMsgIDs       []string
		drainTriggered      atomic.Bool
		drainTriggeredNS    atomic.Int64
	)
	recordMsgID := func(id string) {
		if id == "" {
			return
		}
		msgRowsCreated.Add(1)
		if cfg.MessageIDsFile != "" {
			msgIDsMu.Lock()
			createdMsgIDs = append(createdMsgIDs, id)
			msgIDsMu.Unlock()
		}
	}
	// flush recorded message IDs in a defer so IDs are preserved even if
	// Run returns a runtime error.
	writeIDsFile := func() error {
		if cfg.MessageIDsFile == "" {
			return nil
		}
		msgIDsMu.Lock()
		idsCopy := append([]string(nil), createdMsgIDs...)
		msgIDsMu.Unlock()
		content := strings.Join(idsCopy, "\n")
		if len(idsCopy) > 0 {
			content += "\n"
		}
		return os.WriteFile(cfg.MessageIDsFile, []byte(content), 0o644)
	}
	defer func() { _ = writeIDsFile() }()

	runStartUTC := time.Now().UTC()

	upstreamRelayMap := discoverUpstreamRelayMap(ctx, cfg.HubURL, cfg.UserToken, userID, tlsCfg)
	brokerHubPinned := verifyBrokerHubPinned(ctx, cfg.HubURL, cfg.BrokerHubURL, cfg.UserToken, userID, tlsCfg)

	driverCfg := c19driver.Config{
		Mode:                     cfg.Mode,
		RunTag:                   cfg.RunTag,
		Agents:                   targets,
		DefaultHubURL:            cfg.HubURL,
		HTTPClient:               httpClient,
		TLSClientConfig:          tlsCfg,
		Duration:                 cfg.Duration,
		DeliverInterval:          cfg.DeliverInterval,
		LargeBodyCount:           cfg.LargeBodyCount,
		LargeBodyPacing:          cfg.LargeBodyPacing,
		BrokerRPCCount:           cfg.BrokerRPCCount,
		BrokerRPCContinuous:      cfg.Mode == c19driver.ModeBrokerRPC || (cfg.Mode == c19driver.ModeDeliver && cfg.BrokerRPCCount == 0 && broker != nil),
		BrokerRPCConcurrency:     cfg.BrokerRPCConcurrency,
		BrokerRPCPacing:          cfg.BrokerRPCPacing,
		BrokerRPCLatency:         cfg.BrokerRPCLatency,
		BrokerMaxConcurrentRPCs:  cfg.BrokerMaxConcurrentRPCs,
		ExtraSubmits:             cfg.ExtraSubmits,
		ExtraSubmitDelay:         cfg.ExtraSubmitDelay,
		BrokerSessionHighWater:   func() int64 { return brokerSessionHighWater.Load() },
		BrokerSessionInFlight:    func() int64 { return brokerSessionInFlight.Load() },
		ControlConcurrency:       cfg.ControlConcurrency,
		BaselineControlSamples:   cfg.BaselineControlSamples,
		ControlProbeRate:         cfg.ControlProbeRate,
		EnableBulkTunnelOnAgent0: cfg.StalledTunnel,
		EnableFlowingBulkTunnel:  cfg.Mode == c19driver.ModePhase2 && cfg.StalledTunnel,
		EnablePTY:                true, // PTY is used by the agent-session control probe in all modes
		ClockSkew:                cfg.ClockSkew,
		DrainAfter:               cfg.DrainAfter,
		DrainDeadline:            cfg.DrainDeadline,
		DrainDeadlineTolerance:   cfg.DrainDeadlineTolerance,
		DrainedRelayInstanceID:   cfg.DrainedRelayID,
		DrainedUpstream:          cfg.DrainedUpstream,
		UpstreamRelayMap:         upstreamRelayMap,
		MemorySampler:            makeMemorySampler(cfg.HubRSSPIDs, cfg.HubRSSCmd, cfg.DrainedHubPID, cfg.HubRSSComm, &drainTriggered),
		// Control probe crosses the selected non-drained candidate agent's
		// conduit session (shared with the stalled bulk tunnel) and is
		// completely off the broker-RPC churn path.
		ControlProbe: makeLiveAgentSessionProbe(cfg, tlsCfg),
	}

	if cfg.Mode == c19driver.ModeDeliver {
		postRetryPolicy := buildPostRetryPolicy(cfg, upstreamRelayMap, &drainTriggeredNS, &msgPOSTDrainRetries)
		driverCfg.Deliver = makeLiveDeliver(httpClient, cfg, flusher, recordMsgID, &msgPOSTAttempts, postRetryPolicy)
		driverCfg.DeliverBaselineProbe = makeLiveDeliverBaselineProbe(httpClient, cfg, flusher, recordMsgID, &msgPOSTAttempts)
		driverCfg.FlusherAttemptStats = flusher.AttemptStats
		driverCfg.FlusherDeliverCallStats = flusher.DeliverCallStats
		driverCfg.ResetDeliverCallStats = flusher.ResetDeliverCallStats
		driverCfg.FlusherNotReachedStats = flusher.NotReachedExhaustedStats
		driverCfg.OnLoadComplete = flusher.FlushAll
	}
	if broker != nil {
		driverCfg.BrokerRPCWithUpstream = makeLiveBrokerRPCWithUpstream(httpClient, cfg, targets)
		driverCfg.BrokerUpstream = cfg.BrokerUpstream
		driverCfg.BrokerSessionStats = func() (string, []string, int64) {
			return broker.RelayInstanceID(), broker.Relays(), broker.Reconnects()
		}
		driverCfg.BrokerRelocationState = broker.RelocationState
	}
	if cfg.StalledTunnel {
		driverCfg.StalledTunnel = makeLiveStalledTunnel(cfg, userID, tlsCfg)
		if cfg.Mode == c19driver.ModePhase2 {
			driverCfg.FlowingBulkTunnel = makeLiveFlowingBulkTunnel(cfg, userID, tlsCfg)
		}
	}
	if cfg.Mode == c19driver.ModePhase2 || cfg.ExpectDrain {
		ptyCount := cfg.PTYCount
		if cfg.ExpectDrain && ptyCount < 8 {
			// Ensure multiple PTY workers span both hubs behind a round-robin LB
			// so the drained hub always has long-lived PTY streams to close with 4503.
			ptyCount = min(8, len(targets))
		}
		if ptyCount <= 0 {
			ptyCount = 1
		}
		driverCfg.PTYCount = ptyCount
		driverCfg.PTYWorker = makeLivePTYWorker(cfg, tlsCfg, &drainTriggeredNS)
	}
	if cfg.DrainCmd != "" {
		driverCfg.DrainAcceptedStream = makeLiveAcceptedStreamProbe(cfg, tlsCfg)
		driverCfg.DrainRefuseProbe = makeLiveAgentSessionProbe(cfg, tlsCfg)
		driverCfg.OnDrainTrigger = func(dctx context.Context) error {
			drainTriggered.Store(true)
			drainTriggeredNS.Store(time.Now().UnixNano())
			cmd := exec.CommandContext(dctx, "sh", "-c", cfg.DrainCmd)
			out, err := cmd.CombinedOutput()
			if err != nil {
				return fmt.Errorf("drain-cmd failed: %w: %s", err, strings.TrimSpace(string(out)))
			}
			return nil
		}
	}

	res, err := c19driver.Run(ctx, driverCfg)
	if err != nil {
		return c19driver.Report{}, err
	}

	if err := writeIDsFile(); err != nil {
		return c19driver.Report{}, fmt.Errorf("write message IDs file %s: %w", cfg.MessageIDsFile, err)
	}

	evalOpts := c19driver.EvalOptions{
		MemoryBudgetBytes:        cfg.MemoryBudgetBytes,
		MemoryBudgetSource:       cfg.MemoryBudgetSource,
		ExpectDrain:              cfg.ExpectDrain,
		DrainAfter:               cfg.DrainAfter,
		DrainCmd:                 cfg.DrainCmd,
		HubShutdownGrace:         cfg.HubShutdownGrace,
		DrainDeadline:            cfg.DrainDeadline,
		DrainDeadlineTolerance:   cfg.DrainDeadlineTolerance,
		DrainedRelayInstanceID:   cfg.DrainedRelayID,
		DrainedUpstream:          cfg.DrainedUpstream,
		BrokerUpstream:           cfg.BrokerUpstream,
		AllowUnevaluated:         cfg.AllowUnevaluated,
		ClockSkew:                cfg.ClockSkew,
		HubURL:                   cfg.HubURL,
		MessageHubURL:            cfg.MessageHubURL,
		BrokerHubURL:             cfg.BrokerHubURL,
		BrokerHubPinned:          brokerHubPinned,
		RunTag:                   cfg.RunTag,
		MessageRowsCreated:       msgRowsCreated.Load(),
		MessagePOSTAttempts:      msgPOSTAttempts.Load(),
		MessagePOSTDrainRetries:  msgPOSTDrainRetries.Load(),
		DrainPOSTRetryBudget:     cfg.DrainPOSTRetryBudget,
		CandidateSHA:             cfg.CandidateSHA,
		LargeBodyRowsPerDelivery: largeBodyRowsPerDelivery,
		ExpectedLargeBodyCount:   cfg.LargeBodyCount,
		ExtraSubmits:             &cfg.ExtraSubmits,
		ExtraSubmitDelay:         &cfg.ExtraSubmitDelay,
		PGWaiverReason:           cfg.PGWaiverReason,
		PGExternalFound:          cfg.PGExternalFound,
		PGExternalDelivered:      cfg.PGExternalDelivered,
	}
	if cfg.Mode == c19driver.ModeDeliver {
		evalOpts.BrokerFlushMode = "mirrored_v2_22_short_debounce_with_large_group_coalesce"
		evalOpts.BrokerDebounceMS = cfg.BrokerDebounce.Milliseconds()
		if cfg.PGDSN != "" {
			evalOpts.PGRowsChecked = true
			recipientIDs := make([]string, len(targets))
			for i, t := range targets {
				recipientIDs[i] = t.AgentID
			}
			pgCtx, pgCancel := context.WithTimeout(ctx, 15*time.Second)
			delivered, total, stateBreakdown, nonDeliveredIDs, qerr := queryPGRowsDelivered(pgCtx, cfg.PGDSN, cfg.RunTag, recipientIDs, runStartUTC.Add(-5*time.Second))
			pgCancel()
			if qerr != nil {
				evalOpts.PGRowsQueryErr = qerr.Error()
			} else {
				evalOpts.PGRowsDelivered = delivered
				evalOpts.PGRowsTotal = total
				evalOpts.PGStateBreakdown = stateBreakdown
				evalOpts.PGNonDeliveredIDs = nonDeliveredIDs
			}
		}
	}
	report := c19driver.BuildReport(res, evalOpts)

	jsonBytes, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return report, fmt.Errorf("marshal report: %w", err)
	}
	jsonBytes = append(jsonBytes, '\n')

	if cfg.OutputPath != "" {
		if err := os.WriteFile(cfg.OutputPath, jsonBytes, 0o644); err != nil {
			return report, fmt.Errorf("write report %s: %w", cfg.OutputPath, err)
		}
		_, _ = fmt.Fprintf(stderr, "Wrote JSON report to %s\n", cfg.OutputPath)
	}

	if cfg.JSONStdout {
		_, _ = stdout.Write(jsonBytes)
	} else {
		_, _ = io.WriteString(stdout, c19driver.FormatTable(report))
	}
	return report, nil
}

const (
	// defaultDrainPOSTRetryBudget is the default total wall-clock budget for
	// retrying pre-row drain-window HTTP 503 POST /message refusals from the
	// verified drained upstream. It is sized (>= 10s) to outlast the frozen
	// LB's 5s /healthz interval + 2s timeout during the hub's 8s lame-duck
	// window.
	defaultDrainPOSTRetryBudget     = 12 * time.Second
	defaultDrainPOSTRetryMaxBackoff = 1 * time.Second
)

var defaultDrainPOSTRetryBackoffs = []time.Duration{
	100 * time.Millisecond,
	250 * time.Millisecond,
	500 * time.Millisecond,
	1 * time.Second,
}

// postDrainRetryPolicy bounds retries for POST /message calls refused with
// HTTP 503 inside the planned drain window by the verified drained upstream
// before any message row has been persisted.
type postDrainRetryPolicy struct {
	inDrainWindow           func() bool
	verifiedDrainedUpstream string
	retryHubURL             string
	retryBudget             time.Duration
	maxBackoff              time.Duration
	backoffs                []time.Duration
	now                     func() time.Time
	sleep                   func(context.Context, time.Duration) error
	onRetry                 func()
}

// buildPostRetryPolicy constructs the production drain-window POST /message
// retry policy used by run(), binding the drain-window time check against
// drainTriggeredNS and cross-validating cfg.DrainedUpstream against
// upstreamRelayMap before permitting any retry.
func buildPostRetryPolicy(cfg *cliConfig, upstreamRelayMap map[string]string, drainTriggeredNS *atomic.Int64, retries *atomic.Int64) *postDrainRetryPolicy {
	verifiedDrainedUpstream, _ := c19driver.VerifiedDrainedUpstream(cfg.DrainedUpstream, cfg.DrainedRelayID, upstreamRelayMap)
	drainTol := cfg.DrainDeadlineTolerance
	if drainTol <= 0 {
		drainTol = 5 * time.Second
	}
	excusalWindow := cfg.DrainDeadline + drainTol
	if cfg.DrainDeadline <= 0 {
		excusalWindow = 0
	}
	retryBudget := cfg.DrainPOSTRetryBudget
	if retryBudget <= 0 {
		retryBudget = defaultDrainPOSTRetryBudget
	}
	return &postDrainRetryPolicy{
		inDrainWindow: func() bool {
			if drainTriggeredNS == nil {
				return false
			}
			trig := drainTriggeredNS.Load()
			if trig <= 0 || excusalWindow <= 0 {
				return false
			}
			return time.Since(time.Unix(0, trig)) <= excusalWindow
		},
		verifiedDrainedUpstream: verifiedDrainedUpstream,
		retryHubURL:             cfg.HubURL,
		retryBudget:             retryBudget,
		maxBackoff:              defaultDrainPOSTRetryMaxBackoff,
		backoffs:                defaultDrainPOSTRetryBackoffs,
		onRetry: func() {
			if retries != nil {
				retries.Add(1)
			}
		},
	}
}

// makeLiveDeliver posts real user messages via POST /api/v1/agents/{id}/message
// (posting 33 x 15,000-byte rows sequentially for 512 KiB deliveries while the
// broker flusher holds a bounded deterministic group window so all 33 rows
// coalesce with Hub RenderDeliveryText envelopes into a single ~498 KiB
// (~509,947 B) v2.22 /deliver flush) and waits for the fake broker (which
// receives the Hub's control-channel dispatch) to flush and call /deliver
// itself. The CLI never calls /deliver directly. Each created message ID is
// recorded via onID immediately after its POST succeeds so partial failures
// still populate --message-ids-file.
func makeLiveDeliver(hc *http.Client, cfg *cliConfig, flusher *c19BrokerFlusher, onID func(string), postAttempts *atomic.Int64, retryPolicy *postDrainRetryPolicy) func(context.Context, string, string) (int, string, error) {
	// Serialize only the POST /message phase per agent (so 33-row large
	// groups do not interleave with periodic POSTs), while WaitForMessages runs
	// unlocked so open-loop periodic ticks never block on debounce or /deliver.
	var postMuMap sync.Map // agentID -> *sync.Mutex
	getPostMu := func(agentID string) *sync.Mutex {
		v, _ := postMuMap.LoadOrStore(agentID, &sync.Mutex{})
		return v.(*sync.Mutex)
	}

	return func(ctx context.Context, agentID, body string) (int, string, error) {
		var chunks []string
		if len(body) >= c19driver.LargeBodyMinBytes {
			// Produce 33 x 15,000-byte rows (495,000 raw bytes), each tagged
			// with cfg.RunTag for PG auditability. Combined with the Hub's
			// RenderDeliveryText envelope per row, the coalesced flush lands
			// around ~498 KiB (~509,947 bytes, >= LargeBodyMinBytes and <= 512 KiB cap).
			chunks = make([]string, largeBodyRowsPerDelivery)
			for i := range chunks {
				prefix := fmt.Sprintf("[%s large %02d/%02d] ", cfg.RunTag, i+1, largeBodyRowsPerDelivery)
				pad := maxMessageChunkBytes - len(prefix)
				if pad < 0 {
					pad = 0
				}
				chunks[i] = prefix + strings.Repeat("X", pad)
			}
		} else {
			chunks = splitChunksForJoin(body, maxMessageChunkBytes, brokerFlushSeparator)
		}

		pmu := getPostMu(agentID)
		pmu.Lock()
		// For multi-row 512 KiB deliveries, hold the flusher's debounce
		// (bounded to 45s) until all 33 rows arrive so slow /message POSTs
		// under 128-way churn cannot split a large body into sub-threshold flushes.
		if len(chunks) > 1 {
			flusher.BeginGroup(agentID, len(chunks), 45*time.Second)
		}
		// Post chunks sequentially so chunk order is preserved and small
		// single-host testbeds are not CPU-stampeded.
		msgIDs := make([]string, 0, len(chunks))
		var postErr error
		var postStatus int
		for _, ch := range chunks {
			if postAttempts != nil {
				postAttempts.Add(1)
			}
			id, st, err := postHubMessageWithDrainRetry(ctx, hc, cfg.MessageHubURL, cfg.UserToken, agentID, ch, false, retryPolicy)
			if err != nil {
				postStatus = st
				postErr = err
				break
			}
			if onID != nil {
				onID(id)
			}
			msgIDs = append(msgIDs, id)
		}
		if postErr != nil {
			if len(chunks) > 1 {
				flusher.EndGroup(agentID)
			}
			pmu.Unlock()
			return postStatus, "", postErr
		}
		pmu.Unlock()
		return flusher.WaitForMessages(ctx, msgIDs)
	}
}

func makeLiveDeliverBaselineProbe(hc *http.Client, cfg *cliConfig, flusher *c19BrokerFlusher, onID func(string), postAttempts *atomic.Int64) func(context.Context, string) (time.Duration, error) {
	var seq atomic.Int64
	return func(ctx context.Context, agentID string) (time.Duration, error) {
		n := seq.Add(1)
		body := fmt.Sprintf("[%s deliver-baseline %d]", cfg.RunTag, n)
		if postAttempts != nil {
			postAttempts.Add(1)
		}
		id, _, err := createHubMessageRowWithInterrupt(ctx, hc, cfg.MessageHubURL, cfg.UserToken, agentID, body, true)
		if err != nil {
			return 0, err
		}
		if onID != nil {
			onID(id)
		}
		return flusher.WaitForMessageCallDuration(ctx, id)
	}
}

func createHubMessageRowWithInterrupt(ctx context.Context, hc *http.Client, hubURL, userToken, agentID, chunk string, interrupt bool) (string, int, error) {
	id, st, _, _, err := createHubMessageRowRaw(ctx, hc, hubURL, userToken, agentID, chunk, interrupt)
	return id, st, err
}

func createHubMessageRowRaw(ctx context.Context, hc *http.Client, hubURL, userToken, agentID, chunk string, interrupt bool) (string, int, []byte, string, error) {
	bodyMap := map[string]any{"message": chunk}
	if interrupt {
		bodyMap["interrupt"] = true
	}
	payload, err := json.Marshal(bodyMap)
	if err != nil {
		return "", 0, nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hubURL+"/api/v1/agents/"+agentID+"/message", bytes.NewReader(payload))
	if err != nil {
		return "", 0, nil, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+userToken)

	resp, err := hc.Do(req)
	if err != nil {
		return "", 0, nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	retryAfter := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", resp.StatusCode, raw, retryAfter, &c19driver.HTTPStatusError{
			Status:   resp.StatusCode,
			Upstream: resp.Header.Get("X-Cdt-Upstream"),
			Err:      fmt.Errorf("POST /api/v1/agents/%s/message: %s", agentID, strings.TrimSpace(string(raw))),
		}
	}
	var out struct {
		MessageID string `json:"message_id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", resp.StatusCode, raw, retryAfter, fmt.Errorf("decode message response: %w", err)
	}
	if out.MessageID == "" {
		return "", resp.StatusCode, raw, retryAfter, errors.New("POST /message response missing message_id")
	}
	return out.MessageID, resp.StatusCode, raw, retryAfter, nil
}

// parseRetryAfter parses an HTTP Retry-After header (delta-seconds or
// HTTP-date) relative to now.
func parseRetryAfter(val string, now time.Time) (time.Duration, bool) {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0, false
	}
	if secs, err := strconv.ParseInt(val, 10, 64); err == nil {
		if secs < 0 {
			return 0, false
		}
		const maxSecs = math.MaxInt64 / int64(time.Second)
		if secs >= maxSecs {
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(secs) * time.Second, true
	} else if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(val, "-") {
		return time.Duration(math.MaxInt64), true
	}
	if t, err := http.ParseTime(val); err == nil {
		d := t.Sub(now)
		if d < 0 {
			d = 0
		}
		return d, true
	}
	return 0, false
}

// responseBodyHasMessageID reports whether a non-2xx Hub error payload
// indicates a message row was already persisted in Postgres (e.g.
// shuttingDownDMError(msgID) or dispatchFailedError(msgID) setting
// error.details.message_id). Retrying such a response would create a duplicate
// row and is strictly forbidden.
func responseBodyHasMessageID(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	var payload struct {
		MessageID string `json:"message_id"`
		Details   struct {
			MessageID string `json:"message_id"`
		} `json:"details"`
		Error struct {
			MessageID string `json:"message_id"`
			Details   struct {
				MessageID string `json:"message_id"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return false
	}
	return strings.TrimSpace(payload.MessageID) != "" ||
		strings.TrimSpace(payload.Details.MessageID) != "" ||
		strings.TrimSpace(payload.Error.MessageID) != "" ||
		strings.TrimSpace(payload.Error.Details.MessageID) != ""
}

// postHubMessageWithDrainRetry posts one message row and, ONLY when refused
// with HTTP 503 inside the planned drain window by the verified drained
// upstream before any message row exists (no message_id in error body),
// retries with capped backoff (honoring Retry-After up to maxBackoff) through
// policy.retryHubURL (--hub-url) until policy.retryBudget is exhausted.
// Any refusal outside the drain window, from a non-drained/unverified upstream,
// with a persisted message_id, or after retry exhaustion is returned with
// NonExcused=true so it always FAILS deliver_errors and never silently drops.
func postHubMessageWithDrainRetry(
	ctx context.Context,
	hc *http.Client,
	initialHubURL, userToken, agentID, chunk string,
	interrupt bool,
	policy *postDrainRetryPolicy,
) (string, int, error) {
	retryURL := initialHubURL
	var retryBudget time.Duration
	maxBackoff := defaultDrainPOSTRetryMaxBackoff
	nowFn := time.Now
	sleepFn := func(ctx context.Context, d time.Duration) error {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return nil
		}
	}
	if policy != nil {
		retryBudget = policy.retryBudget
		if policy.maxBackoff > 0 {
			maxBackoff = policy.maxBackoff
		}
		if policy.retryHubURL != "" {
			retryURL = policy.retryHubURL
		}
		if policy.now != nil {
			nowFn = policy.now
		}
		if policy.sleep != nil {
			sleepFn = policy.sleep
		}
	}
	startedAt := nowFn()
	for attempt := 0; ; attempt++ {
		targetURL := initialHubURL
		if attempt > 0 {
			targetURL = retryURL
		}
		id, st, raw, retryAfterHeader, err := createHubMessageRowRaw(ctx, hc, targetURL, userToken, agentID, chunk, interrupt)
		if err == nil {
			return id, st, nil
		}
		var se *c19driver.HTTPStatusError
		hasSE := errors.As(err, &se)
		eligible := policy != nil &&
			policy.inDrainWindow != nil && policy.inDrainWindow() &&
			st == http.StatusServiceUnavailable &&
			hasSE &&
			policy.verifiedDrainedUpstream != "" &&
			se.Upstream == policy.verifiedDrainedUpstream &&
			!responseBodyHasMessageID(raw)

		now := nowFn()
		elapsed := now.Sub(startedAt)
		remaining := retryBudget - elapsed
		if eligible && retryBudget > 0 && remaining > 0 {
			var delay time.Duration
			if len(policy.backoffs) > 0 {
				idx := attempt
				if idx >= len(policy.backoffs) {
					idx = len(policy.backoffs) - 1
				}
				delay = policy.backoffs[idx]
			} else {
				delay = maxBackoff
			}
			if ra, ok := parseRetryAfter(retryAfterHeader, now); ok && ra > delay {
				delay = ra
			}
			if delay > maxBackoff {
				delay = maxBackoff
			}
			if delay > remaining {
				delay = remaining
			}
			if policy.onRetry != nil {
				policy.onRetry()
			}
			if delay > 0 {
				if sleepErr := sleepFn(ctx, delay); sleepErr != nil {
					return "", 0, &c19driver.HTTPStatusError{
						Status:     0,
						NonExcused: true,
						Err:        fmt.Errorf("POST /message drain retry canceled after %d retry(s): %w", attempt+1, sleepErr),
					}
				}
			}
			continue
		}

		// Not eligible for retry, or retry budget exhausted: mark NonExcused so
		// c19driver never silently excuses a dropped or failed message POST.
		if hasSE {
			se.NonExcused = true
			if eligible && attempt > 0 {
				se.Err = fmt.Errorf("drain retry budget exhausted after %d retries (%s): %w", attempt, elapsed.Round(time.Millisecond), se.Err)
			}
			return "", st, se
		}
		return "", st, &c19driver.HTTPStatusError{
			Status:     st,
			NonExcused: true,
			Err:        err,
		}
	}
}

// isBrokerSession429Body detects a broker conduit session 429 refusal that the
// Hub's handleAgentLogs maps to HTTP 502 with brokerStatusError's text
// ("runtime broker returned error 429").
func isBrokerSession429Body(status int, body string) bool {
	if status == http.StatusTooManyRequests {
		return true
	}
	return status == http.StatusBadGateway && strings.Contains(body, "runtime broker returned error 429")
}

func makeLiveBrokerRPCWithUpstream(hc *http.Client, cfg *cliConfig, targets []c19driver.AgentTarget) func(context.Context, int) (string, error) {
	return func(ctx context.Context, seq int) (string, error) {
		agentID := targets[seq%len(targets)].AgentID
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.HubURL+"/api/v1/agents/"+agentID+"/logs?tail=1", nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+cfg.UserToken)
		resp, err := hc.Do(req)
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		upstream := resp.Header.Get("X-Cdt-Upstream")
		if resp.StatusCode == http.StatusOK {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
			return upstream, nil
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		bodyStr := strings.TrimSpace(string(raw))
		return upstream, &c19driver.HTTPStatusError{
			Status:     resp.StatusCode,
			Session429: isBrokerSession429Body(resp.StatusCode, bodyStr),
			Upstream:   upstream,
			Err:        fmt.Errorf("GET /api/v1/agents/%s/logs answered %d: %s", agentID, resp.StatusCode, bodyStr),
		}
	}
}

// makeLiveAgentSessionProbe opens a PTY WebSocket to agentID (the selected
// non-drained candidate agent, sharing its conduit session with the stalled
// bulk TCP tunnel and off the broker-RPC churn path), sends one echo frame,
// waits for the echo from the agent's fake PTY, and closes cleanly. This
// measures real agent-session responsiveness and detects session-window /
// head-of-line stalls.
func makeLiveAgentSessionProbe(cfg *cliConfig, tlsCfg *tls.Config) func(context.Context, string) error {
	dialer := &websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
		TLSClientConfig:  tlsCfg,
	}
	return func(ctx context.Context, agentID string) error {
		u := httpToWSURL(cfg.HubURL) + "/api/v1/agents/" + agentID + "/pty?cols=80&rows=24"
		conn, resp, err := dialer.DialContext(ctx, u, http.Header{"Authorization": {"Bearer " + cfg.UserToken}})
		if err != nil {
			if resp != nil {
				defer func() { _ = resp.Body.Close() }()
				return &c19driver.HTTPStatusError{
					Status:   resp.StatusCode,
					Upstream: resp.Header.Get("X-Cdt-Upstream"),
					Err:      fmt.Errorf("pty probe dial: %w", err),
				}
			}
			return err
		}
		defer func() {
			_ = conn.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, "probe-done"),
				time.Now().Add(time.Second))
			_ = conn.Close()
		}()

		const probePayload = "c19-ctrl-probe"
		deadline := time.Now().Add(5 * time.Second)
		if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
			deadline = dl
		}
		_ = conn.SetWriteDeadline(deadline)
		if err := conn.WriteJSON(wsprotocol.NewPTYDataMessage([]byte(probePayload))); err != nil {
			return err
		}
		_ = conn.SetReadDeadline(deadline)
		var got strings.Builder
		for !strings.Contains(got.String(), probePayload) {
			var msg wsprotocol.PTYDataMessage
			if err := conn.ReadJSON(&msg); err != nil {
				return err
			}
			if msg.Type == wsprotocol.TypeData {
				got.Write(msg.Data)
			}
		}
		return nil
	}
}

func httpToWSURL(httpURL string) string {
	if strings.HasPrefix(httpURL, "https://") {
		return "wss://" + strings.TrimPrefix(httpURL, "https://")
	}
	return "ws://" + strings.TrimPrefix(httpURL, "http://")
}

// decodeTunnelStreamID decodes the user-side stream ID from a POST /v1/tunnels
// JSON response using the shared relay.TunnelResponseStreamIDKey ("streamId").
func decodeTunnelStreamID(body []byte) (uint32, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return 0, fmt.Errorf("decode tunnel response: %w", err)
	}
	raw, ok := fields[relay.TunnelResponseStreamIDKey]
	if !ok {
		return 0, fmt.Errorf("tunnel response missing %q field: %s", relay.TunnelResponseStreamIDKey, strings.TrimSpace(string(body)))
	}
	var id uint32
	if err := json.Unmarshal(raw, &id); err != nil {
		return 0, fmt.Errorf("decode %q: %w", relay.TunnelResponseStreamIDKey, err)
	}
	if id == 0 {
		return 0, fmt.Errorf("tunnel response returned stream id 0")
	}
	return id, nil
}

func makeLiveStalledTunnel(cfg *cliConfig, userID string, tlsCfg *tls.Config) func(context.Context, string) (c19driver.StalledTunnelHandle, error) {
	return func(ctx context.Context, agentID string) (c19driver.StalledTunnelHandle, error) {
		var (
			mu      sync.Mutex
			streams = map[uint32]conduit.Stream{}
		)
		sessCfg := conduit.Config{
			Clock: clock.Real(),
			StreamHandler: conduit.StreamHandlerFunc(func(_ context.Context, _ *conduitv1.StreamOpen, ps conduit.PendingStream) error {
				st, err := ps.Accept()
				if err != nil {
					return nil
				}
				mu.Lock()
				streams[st.ID()] = st
				mu.Unlock()
				return nil
			}),
		}
		wsDialer := &websocket.Dialer{
			HandshakeTimeout: 10 * time.Second,
			TLSClientConfig:  tlsCfg,
		}
		d := &ws.Dialer{
			URL: httpToWSURL(cfg.HubURL) + "/api/v1/conduit",
			WS:  wsDialer,
			Header: func(context.Context) (http.Header, error) {
				return http.Header{"Authorization": {"Bearer " + cfg.UserToken}}, nil
			},
		}
		hello := &conduitv1.Hello{
			PrincipalKind: conduitv1.PrincipalKind_PRINCIPAL_KIND_USER,
			PrincipalId:   userID,
		}
		dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		var ls conduit.LocalSession
		// If --drained-relay-id is set and the round-robin LB placed the user
		// Conduit session on the draining hub, re-dial through --hub-url up to
		// 3 times so the stalled tunnel's user session sits on a surviving hub.
		for attempt := 0; attempt < 4; attempt++ {
			s, w, err := conduit.Dial(dialCtx, d, sessCfg, hello)
			if err != nil {
				return c19driver.StalledTunnelHandle{}, fmt.Errorf("dial user conduit: %w", err)
			}
			cand := s.(conduit.LocalSession)
			if cfg.DrainedRelayID != "" && w.GetRelayInstanceId() == cfg.DrainedRelayID && attempt < 3 {
				_ = cand.Close()
				continue
			}
			ls = cand
			break
		}

		body, err := json.Marshal(map[string]any{
			"agent":  agentID,
			"kind":   "tcp",
			"params": map[string]string{"port": strconv.Itoa(cfg.StalledTunnelPort)},
		})
		if err != nil {
			_ = ls.Close()
			return c19driver.StalledTunnelHandle{}, err
		}
		resp, err := ls.Call(dialCtx, &conduitv1.RpcRequest{
			Method: http.MethodPost,
			Path:   relay.TunnelsRPCPath,
			Body:   body,
		})
		if err != nil {
			_ = ls.Close()
			return c19driver.StalledTunnelHandle{}, fmt.Errorf("open tcp tunnel RPC: %w", err)
		}
		if resp.GetStatus() != http.StatusOK {
			_ = ls.Close()
			return c19driver.StalledTunnelHandle{}, fmt.Errorf("open tcp tunnel answered %d: %s", resp.GetStatus(), string(resp.GetBody()))
		}
		streamID, err := decodeTunnelStreamID(resp.GetBody())
		if err != nil {
			_ = ls.Close()
			return c19driver.StalledTunnelHandle{}, err
		}

		deadline := time.Now().Add(10 * time.Second)
		var stream conduit.Stream
		for time.Now().Before(deadline) {
			mu.Lock()
			stream = streams[streamID]
			mu.Unlock()
			if stream != nil {
				break
			}
			select {
			case <-ctx.Done():
				_ = ls.Close()
				return c19driver.StalledTunnelHandle{}, ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
		}
		if stream == nil {
			_ = ls.Close()
			return c19driver.StalledTunnelHandle{}, fmt.Errorf("tunnel stream %d did not arrive", streamID)
		}
		return c19driver.StalledTunnelHandle{
			// Read >= DefaultStreamWindow + 64 KiB at load end to trigger
			// WINDOW_UPDATE and prove the stream and user session are still
			// alive and resume flowing when the reader unblocks.
			ResumeAndRead: func(rctx context.Context) (int64, error) {
				select {
				case <-ls.Done():
					return 0, errors.New("stalled tunnel user session closed before load end")
				default:
				}
				const targetBytes = int64(conduit.DefaultStreamWindow) + 64*1024
				type readRes struct {
					n   int64
					err error
				}
				done := make(chan readRes, 1)
				go func() {
					buf := make([]byte, 32*1024)
					var total int64
					for total < targetBytes {
						n, rerr := stream.Read(buf)
						total += int64(n)
						if rerr != nil {
							done <- readRes{n: total, err: rerr}
							return
						}
					}
					done <- readRes{n: total}
				}()
				select {
				case res := <-done:
					if res.err != nil {
						return res.n, fmt.Errorf("resume read stalled tunnel after %d bytes: %w", res.n, res.err)
					}
					return res.n, nil
				case <-rctx.Done():
					return 0, fmt.Errorf("resume read stalled tunnel timed out: %w", rctx.Err())
				}
			},
			Close: func() {
				_ = stream.Close()
				_ = ls.Close()
			},
		}, nil
	}
}

func makeLivePTYWorker(cfg *cliConfig, tlsCfg *tls.Config, drainTriggeredNS *atomic.Int64) func(context.Context, string) (*c19driver.PTYResult, error) {
	inDrainWindow := func() bool {
		if drainTriggeredNS == nil {
			return false
		}
		trig := drainTriggeredNS.Load()
		if trig <= 0 {
			return false
		}
		dl := cfg.DrainDeadline
		if dl <= 0 {
			dl = 30 * time.Second
		}
		tol := cfg.DrainDeadlineTolerance
		if tol <= 0 {
			tol = 5 * time.Second
		}
		return time.Since(time.Unix(0, trig)) <= dl+tol
	}

	return func(ctx context.Context, agentID string) (*c19driver.PTYResult, error) {
		dialer := &websocket.Dialer{
			HandshakeTimeout: 10 * time.Second,
			TLSClientConfig:  tlsCfg,
		}
		u := httpToWSURL(cfg.HubURL) + "/api/v1/agents/" + agentID + "/pty?cols=80&rows=24"
		pr := &c19driver.PTYResult{}

		handleClose := func(ce *websocket.CloseError, isReplacement bool) (excusedDrain4503 bool) {
			streamName := "primary"
			if isReplacement {
				streamName = "replacement"
			}
			// ONLY a 4503 relay_restart close on the primary stream inside
			// the planned-drain window is excused. Every other close (1011,
			// 1001, 4401, 4502, 4503 outside drain, or ANY close on the
			// replacement stream) is counted as a PTY error and reported.
			excused := !isReplacement &&
				ce.Code == wsprotocol.ClosePTYUpstreamUnavailable &&
				ce.Text == "relay_restart" &&
				inDrainWindow()
			pr.CloseEvents = append(pr.CloseEvents, c19driver.PTYCloseEvent{
				Code:    ce.Code,
				Reason:  ce.Text,
				Stream:  streamName,
				Excused: excused,
			})
			if !isReplacement && ce.Code == wsprotocol.ClosePTYUpstreamUnavailable {
				recordPTYClose(pr, ce)
			}
			if !excused {
				pr.EchoErrors++
			}
			return excused
		}

		runStream := func(conn *websocket.Conn, isReplacement bool) (gotExcused4503 bool) {
			defer func() { _ = conn.Close() }()
			tick := time.NewTicker(250 * time.Millisecond)
			defer tick.Stop()
			seq := 0
			for {
				select {
				case <-ctx.Done():
					return false
				case <-tick.C:
					payload := fmt.Sprintf("c19-pty-%d", seq)
					seq++
					start := time.Now()
					_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
					if err := conn.WriteJSON(wsprotocol.NewPTYDataMessage([]byte(payload))); err != nil {
						if ce, ok := asCloseError(err); ok {
							return handleClose(ce, isReplacement)
						}
						if ctx.Err() != nil {
							return false
						}
						pr.EchoErrors++
						return false
					}
					_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
					var got strings.Builder
					for !strings.Contains(got.String(), payload) {
						var msg wsprotocol.PTYDataMessage
						if err := conn.ReadJSON(&msg); err != nil {
							if ce, ok := asCloseError(err); ok {
								return handleClose(ce, isReplacement)
							}
							if ctx.Err() != nil {
								return false
							}
							pr.EchoErrors++
							return false
						}
						if msg.Type == wsprotocol.TypeData {
							got.Write(msg.Data)
						}
					}
					pr.EchoSucceeded++
					if isReplacement {
						pr.PostDrainEchoSucceeded++
					}
					pr.Latencies = append(pr.Latencies, time.Since(start))
				}
			}
		}

		conn, resp, err := dialer.DialContext(ctx, u, http.Header{"Authorization": {"Bearer " + cfg.UserToken}})
		if err != nil {
			if resp != nil {
				defer func() { _ = resp.Body.Close() }()
				return nil, &c19driver.HTTPStatusError{
					Status:   resp.StatusCode,
					Upstream: resp.Header.Get("X-Cdt-Upstream"),
					Err:      fmt.Errorf("pty dial: %w", err),
				}
			}
			return nil, err
		}
		gotExcused4503 := runStream(conn, false)
		if !gotExcused4503 || ctx.Err() != nil {
			return pr, nil
		}

		// After an excused 4503 relay_restart close, re-dial once (with brief
		// backoff while the agent re-admits on the replacement hub) to verify
		// the replacement session carries new PTY echoes. Serving-node errors
		// from the drained upstream (X-Cdt-Upstream == DrainedUpstream) are
		// excused into DrainWindowErrors; surviving-node errors count as EchoErrors.
		var replConn *websocket.Conn
		for attempt := 0; attempt < 8 && ctx.Err() == nil; attempt++ {
			if attempt > 0 {
				select {
				case <-ctx.Done():
					return pr, nil
				case <-time.After(350 * time.Millisecond):
				}
			}
			c, r, derr := dialer.DialContext(ctx, u, http.Header{"Authorization": {"Bearer " + cfg.UserToken}})
			if derr == nil {
				replConn = c
				break
			}
			dialErr := derr
			if r != nil {
				_ = r.Body.Close()
				dialErr = &c19driver.HTTPStatusError{
					Status:   r.StatusCode,
					Upstream: r.Header.Get("X-Cdt-Upstream"),
					Err:      derr,
				}
			}
			// Pass empty agentRelayID on replacement PTY re-dial so header-less
			// re-dial failures are NEVER silently excused; only responses carrying
			// X-Cdt-Upstream == DrainedUpstream inside the drain window are excused.
			if c19driver.ShouldExcuseServingNodeError(inDrainWindow(), dialErr, "", cfg.DrainedRelayID, cfg.DrainedUpstream) {
				pr.DrainWindowErrors++
			} else {
				pr.EchoErrors++
			}
		}
		if replConn != nil {
			runStream(replConn, true)
		}
		return pr, nil
	}
}

func asCloseError(err error) (*websocket.CloseError, bool) {
	var ce *websocket.CloseError
	if errors.As(err, &ce) {
		return ce, true
	}
	return nil, false
}

func recordPTYClose(pr *c19driver.PTYResult, ce *websocket.CloseError) {
	pr.CloseCode = ce.Code
	pr.CloseReason = ce.Text
	pr.ClosedAt = time.Now()
	if ce.Code == wsprotocol.ClosePTYUpstreamUnavailable {
		pr.Drain4503 = true
	}
}

// makeMemorySampler returns a hub RSS sampler for --hub-rss-cmd or
// --hub-rss-pids. It never falls back to the driver's own RSS: when neither
// hub source is configured it returns nil so hub_rss_peak stays unevaluated.
// When --hub-rss-pids is set, every configured PID must be readable on each
// sample or the sample fails, EXCEPT after drainTriggered is true when the
// explicitly configured drainedPID disappears with ENOENT after having been
// readable pre-drain; surviving PIDs continue to be summed and the exited PID
// is recorded in MemorySample.ExitedAfterDrainPID.
func makeMemorySampler(pids []int, cmdStr string, drainedPID int, allowedComms []string, drainTriggered *atomic.Bool) func(context.Context) (c19driver.MemorySample, error) {
	if cmdStr != "" {
		return func(ctx context.Context) (c19driver.MemorySample, error) {
			out, err := exec.CommandContext(ctx, "sh", "-c", cmdStr).Output()
			if err != nil {
				return c19driver.MemorySample{}, fmt.Errorf("hub-rss-cmd: %w", err)
			}
			val, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
			if err != nil || val <= 0 {
				return c19driver.MemorySample{}, fmt.Errorf("hub-rss-cmd invalid byte count %q", strings.TrimSpace(string(out)))
			}
			return c19driver.MemorySample{
				Timestamp: time.Now().UTC(),
				Bytes:     val,
				Source:    "cmd_attested",
				Cmd:       cmdStr,
			}, nil
		}
	}
	if len(pids) > 0 {
		var (
			mu               sync.Mutex
			seenReadable     = make(map[int]bool, len(pids))
			exitedAfterDrain = make(map[int]bool)
			lastExitedPID    int
		)
		return func(_ context.Context) (c19driver.MemorySample, error) {
			mu.Lock()
			defer mu.Unlock()
			var (
				total          int64
				aliveCount     int
				pidDetails     []string
				commMismatches []string
			)
			drained := drainTriggered != nil && drainTriggered.Load()
			for _, pid := range pids {
				if exitedAfterDrain[pid] {
					continue
				}
				b, err := readProcVmRSS(fmt.Sprintf("/proc/%d/status", pid))
				if err != nil {
					canExcuseExit := drained &&
						drainedPID > 0 &&
						pid == drainedPID &&
						errors.Is(err, os.ErrNotExist) &&
						seenReadable[pid]
					if canExcuseExit {
						exitedAfterDrain[pid] = true
						lastExitedPID = pid
						continue
					}
					return c19driver.MemorySample{}, fmt.Errorf("read VmRSS for pid %d: %w", pid, err)
				}
				seenReadable[pid] = true
				total += b
				aliveCount++
				comm := readProcComm(pid)
				if comm != "" {
					pidDetails = append(pidDetails, fmt.Sprintf("%d(%s)", pid, comm))
				} else {
					pidDetails = append(pidDetails, strconv.Itoa(pid))
				}
				if len(allowedComms) > 0 && !slices.Contains(allowedComms, comm) {
					commMismatches = append(commMismatches, fmt.Sprintf("pid=%d comm=%q want=%v", pid, comm, allowedComms))
				}
			}
			if aliveCount == 0 {
				return c19driver.MemorySample{}, errors.New("all configured hub PIDs exited")
			}
			return c19driver.MemorySample{
				Timestamp:            time.Now().UTC(),
				Bytes:                total,
				Source:               "proc_hub_pids",
				PIDCount:             aliveCount,
				PIDDetails:           pidDetails,
				ExitedAfterDrainPIDs: len(exitedAfterDrain),
				ExitedAfterDrainPID:  lastExitedPID,
				CommMismatches:       commMismatches,
			}, nil
		}
	}
	return nil
}

type oneShotTransportDialer struct {
	tr transport.Conn
}

func (d oneShotTransportDialer) Dial(_ context.Context) (transport.Conn, error) {
	return d.tr, nil
}

// dialConduitWithUpstream opens a single user-principal Conduit session against
// baseURL and returns both the HTTP upgrade response's X-Cdt-Upstream header
// and the authenticated Welcome.relay_instance_id, closing the session immediately.
func dialConduitWithUpstream(ctx context.Context, baseURL, userToken, userID string, tlsCfg *tls.Config) (upstream, relayID string, err error) {
	if baseURL == "" || userToken == "" || userID == "" {
		return "", "", errors.New("missing baseURL, userToken, or userID")
	}
	wsDialer := &websocket.Dialer{
		HandshakeTimeout: 5 * time.Second,
		TLSClientConfig:  tlsCfg,
	}
	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, resp, err := wsDialer.DialContext(dctx, httpToWSURL(baseURL)+"/api/v1/conduit", http.Header{
		"Authorization": {"Bearer " + userToken},
	})
	if err != nil {
		return "", "", err
	}
	if resp != nil {
		upstream = resp.Header.Get("X-Cdt-Upstream")
	}
	tr := ws.New(conn, ws.Options{})
	s, w, derr := conduit.Dial(dctx, oneShotTransportDialer{tr: tr}, conduit.Config{Clock: clock.Real()}, &conduitv1.Hello{
		PrincipalKind: conduitv1.PrincipalKind_PRINCIPAL_KIND_USER,
		PrincipalId:   userID,
	})
	if derr != nil {
		_ = conn.Close()
		return upstream, "", derr
	}
	relayID = w.GetRelayInstanceId()
	_ = s.(conduit.LocalSession).Close()
	return upstream, relayID, nil
}

// discoverUpstreamRelayMap learns the authenticated LB X-Cdt-Upstream ->
// Welcome.relay_instance_id mapping before load starts by making up to 6 quick
// user-principal Conduit handshakes against hubURL.
func discoverUpstreamRelayMap(ctx context.Context, hubURL, userToken, userID string, tlsCfg *tls.Config) map[string]string {
	out := make(map[string]string)
	for i := 0; i < 6; i++ {
		up, rid, err := dialConduitWithUpstream(ctx, hubURL, userToken, userID, tlsCfg)
		if err != nil {
			continue
		}
		if up != "" && rid != "" {
			out[up] = rid
		}
		if len(out) >= 2 && i >= 3 {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// verifyBrokerHubPinned verifies that brokerHubURL (when distinct from hubURL)
// resolves to a single Hub relay_instance_id across 2 consecutive Conduit
// handshakes, defeating an LB URL alias masquerading as a pinned hub URL.
func verifyBrokerHubPinned(ctx context.Context, hubURL, brokerHubURL, userToken, userID string, tlsCfg *tls.Config) bool {
	if brokerHubURL == "" || brokerHubURL == hubURL {
		return false
	}
	var seen string
	for i := 0; i < 3; i++ {
		_, rid, err := dialConduitWithUpstream(ctx, brokerHubURL, userToken, userID, tlsCfg)
		if err != nil || rid == "" {
			return false
		}
		if seen == "" {
			seen = rid
		} else if rid != seen {
			return false
		}
	}
	return seen != ""
}

// makeLiveFlowingBulkTunnel opens a continuously flowing bulk TCP tunnel on a
// non-probe, non-drained agent in ModePhase2 (L6a) and drains bytes in a
// background goroutine until Close is called at load end.
func makeLiveFlowingBulkTunnel(cfg *cliConfig, userID string, tlsCfg *tls.Config) func(context.Context, string) (c19driver.FlowingBulkTunnelHandle, error) {
	return func(ctx context.Context, agentID string) (c19driver.FlowingBulkTunnelHandle, error) {
		var (
			mu      sync.Mutex
			streams = map[uint32]conduit.Stream{}
		)
		sessCfg := conduit.Config{
			Clock: clock.Real(),
			StreamHandler: conduit.StreamHandlerFunc(func(_ context.Context, _ *conduitv1.StreamOpen, ps conduit.PendingStream) error {
				st, err := ps.Accept()
				if err != nil {
					return nil
				}
				mu.Lock()
				streams[st.ID()] = st
				mu.Unlock()
				return nil
			}),
		}
		wsDialer := &websocket.Dialer{
			HandshakeTimeout: 10 * time.Second,
			TLSClientConfig:  tlsCfg,
		}
		d := &ws.Dialer{
			URL: httpToWSURL(cfg.HubURL) + "/api/v1/conduit",
			WS:  wsDialer,
			Header: func(context.Context) (http.Header, error) {
				return http.Header{"Authorization": {"Bearer " + cfg.UserToken}}, nil
			},
		}
		hello := &conduitv1.Hello{
			PrincipalKind: conduitv1.PrincipalKind_PRINCIPAL_KIND_USER,
			PrincipalId:   userID,
		}
		dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		var ls conduit.LocalSession
		for attempt := 0; attempt < 4; attempt++ {
			s, w, err := conduit.Dial(dialCtx, d, sessCfg, hello)
			if err != nil {
				return c19driver.FlowingBulkTunnelHandle{}, fmt.Errorf("dial user conduit for flowing bulk: %w", err)
			}
			cand := s.(conduit.LocalSession)
			if cfg.DrainedRelayID != "" && w.GetRelayInstanceId() == cfg.DrainedRelayID && attempt < 3 {
				_ = cand.Close()
				continue
			}
			ls = cand
			break
		}

		body, err := json.Marshal(map[string]any{
			"agent":  agentID,
			"kind":   "tcp",
			"params": map[string]string{"port": strconv.Itoa(cfg.StalledTunnelPort)},
		})
		if err != nil {
			_ = ls.Close()
			return c19driver.FlowingBulkTunnelHandle{}, err
		}
		resp, err := ls.Call(dialCtx, &conduitv1.RpcRequest{
			Method: http.MethodPost,
			Path:   relay.TunnelsRPCPath,
			Body:   body,
		})
		if err != nil {
			_ = ls.Close()
			return c19driver.FlowingBulkTunnelHandle{}, fmt.Errorf("open flowing tcp tunnel RPC: %w", err)
		}
		if resp.GetStatus() != http.StatusOK {
			_ = ls.Close()
			return c19driver.FlowingBulkTunnelHandle{}, fmt.Errorf("open flowing tcp tunnel answered %d: %s", resp.GetStatus(), string(resp.GetBody()))
		}
		streamID, err := decodeTunnelStreamID(resp.GetBody())
		if err != nil {
			_ = ls.Close()
			return c19driver.FlowingBulkTunnelHandle{}, err
		}
		var st conduit.Stream
		waitEnd := time.Now().Add(5 * time.Second)
		for time.Now().Before(waitEnd) {
			mu.Lock()
			st = streams[streamID]
			mu.Unlock()
			if st != nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if st == nil {
			_ = ls.Close()
			return c19driver.FlowingBulkTunnelHandle{}, fmt.Errorf("flowing tcp tunnel stream %d did not arrive", streamID)
		}

		var (
			bytesRead atomic.Int64
			closed    atomic.Bool
			errMu     sync.Mutex
			readErr   error
		)
		go func() {
			buf := make([]byte, 32*1024)
			for {
				n, rerr := st.Read(buf)
				if n > 0 {
					bytesRead.Add(int64(n))
				}
				if rerr != nil {
					if !closed.Load() && !errors.Is(rerr, io.EOF) {
						errMu.Lock()
						readErr = rerr
						errMu.Unlock()
					}
					return
				}
			}
		}()

		return c19driver.FlowingBulkTunnelHandle{
			BytesRead: func() int64 { return bytesRead.Load() },
			Err: func() error {
				errMu.Lock()
				defer errMu.Unlock()
				return readErr
			},
			Close: func() {
				closed.Store(true)
				_ = st.Close()
				_ = ls.Close()
			},
		}, nil
	}
}

// makeLiveAcceptedStreamProbe opens a bounded PTY exchange on an agent whose
// session is owned by the drained relay before the planned drain trigger. After
// the first echo round-trip succeeds it closes ready so Run can fire
// --drain-cmd without racing the stream open, then keeps exchanging echoes for
// min(max(500ms, DrainDeadline/2), 4s) before closing cleanly.
func makeLiveAcceptedStreamProbe(cfg *cliConfig, tlsCfg *tls.Config) func(context.Context, string, chan<- struct{}) error {
	return func(ctx context.Context, agentID string, ready chan<- struct{}) error {
		dialer := &websocket.Dialer{
			HandshakeTimeout: 10 * time.Second,
			TLSClientConfig:  tlsCfg,
		}
		u := httpToWSURL(cfg.HubURL) + "/api/v1/agents/" + agentID + "/pty?cols=80&rows=24"
		conn, resp, err := dialer.DialContext(ctx, u, http.Header{"Authorization": {"Bearer " + cfg.UserToken}})
		if err != nil {
			if resp != nil {
				defer func() { _ = resp.Body.Close() }()
				return fmt.Errorf("dial accepted stream PTY (HTTP %d, upstream=%q): %w", resp.StatusCode, resp.Header.Get("X-Cdt-Upstream"), err)
			}
			return fmt.Errorf("dial accepted stream PTY: %w", err)
		}
		defer func() { _ = conn.Close() }()

		targetDur := cfg.DrainDeadline / 2
		if targetDur > 4*time.Second {
			targetDur = 4 * time.Second
		}
		if targetDur < 500*time.Millisecond {
			targetDur = 500 * time.Millisecond
		}
		var endAt time.Time
		var readyOnce sync.Once
		signalReady := func() {
			readyOnce.Do(func() {
				if ready != nil {
					close(ready)
				}
			})
		}

		for i := 0; i == 0 || time.Now().Before(endAt); i++ {
			if i > 0 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(250 * time.Millisecond):
				}
			}
			payload := fmt.Sprintf("c19-accepted-%d", i)
			_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := conn.WriteJSON(wsprotocol.NewPTYDataMessage([]byte(payload))); err != nil {
				return fmt.Errorf("write accepted stream echo %d: %w", i, err)
			}
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			var got strings.Builder
			for !strings.Contains(got.String(), payload) {
				var msg wsprotocol.PTYDataMessage
				if err := conn.ReadJSON(&msg); err != nil {
					return fmt.Errorf("read accepted stream echo %d: %w", i, err)
				}
				if msg.Type == wsprotocol.TypeData {
					got.Write(msg.Data)
				}
			}
			if i == 0 {
				endAt = time.Now().Add(targetDur)
				signalReady()
			}
		}
		_ = conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, "done"),
			time.Now().Add(time.Second))
		return nil
	}
}

// queryPGRowsDelivered selects all messages for this run independently of
// client-side HTTP success (by recipient_id set, run window, and run_tag in msg)
// so rows persisted by the Hub on 504/timeout are never hidden from pg_rows_delivered.
// It also returns a per-state breakdown (dispatch_state + delivery_outcome) and
// up to 20 non-delivered row IDs for diagnosing stranded rows (e.g. dispatched vs partial).
func queryPGRowsDelivered(ctx context.Context, dsn, runTag string, recipientIDs []string, sinceUTC time.Time) (delivered, total int64, stateBreakdown map[string]int64, nonDeliveredIDs []string, err error) {
	if len(recipientIDs) == 0 || runTag == "" {
		return 0, 0, nil, nil, nil
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return 0, 0, nil, nil, fmt.Errorf("open postgres: %w", err)
	}
	defer func() { _ = db.Close() }()

	const qBreakdown = `SELECT dispatch_state, COALESCE(delivery_outcome, ''), COUNT(*) FROM messages WHERE recipient_id = ANY($1) AND created >= $2 AND msg LIKE '%' || $3 || '%' GROUP BY dispatch_state, COALESCE(delivery_outcome, '')`
	rows, err := db.QueryContext(ctx, qBreakdown, recipientIDs, sinceUTC, runTag)
	if err != nil {
		return 0, 0, nil, nil, fmt.Errorf("query messages dispatch_state breakdown: %w", err)
	}
	defer func() { _ = rows.Close() }()
	stateBreakdown = make(map[string]int64)
	for rows.Next() {
		var st, outcome string
		var cnt int64
		if err := rows.Scan(&st, &outcome, &cnt); err != nil {
			return 0, 0, nil, nil, fmt.Errorf("scan dispatch_state breakdown: %w", err)
		}
		key := st
		if outcome != "" {
			key = st + ":" + outcome
		}
		stateBreakdown[key] += cnt
		total += cnt
		if st == "delivered" {
			delivered += cnt
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, nil, nil, fmt.Errorf("iterate dispatch_state breakdown: %w", err)
	}

	if delivered < total {
		const qNonDel = `SELECT id, dispatch_state, COALESCE(delivery_outcome, '') FROM messages WHERE recipient_id = ANY($1) AND created >= $2 AND msg LIKE '%' || $3 || '%' AND dispatch_state <> 'delivered' ORDER BY created ASC LIMIT 20`
		ndRows, err := db.QueryContext(ctx, qNonDel, recipientIDs, sinceUTC, runTag)
		if err != nil {
			return delivered, total, stateBreakdown, nil, fmt.Errorf("query non-delivered message ids: %w", err)
		}
		defer func() { _ = ndRows.Close() }()
		for ndRows.Next() {
			var id, st, outcome string
			if err := ndRows.Scan(&id, &st, &outcome); err != nil {
				return delivered, total, stateBreakdown, nil, fmt.Errorf("scan non-delivered message id: %w", err)
			}
			entry := fmt.Sprintf("%s(%s)", id, st)
			if outcome != "" {
				entry = fmt.Sprintf("%s(%s:%s)", id, st, outcome)
			}
			nonDeliveredIDs = append(nonDeliveredIDs, entry)
		}
		if err := ndRows.Err(); err != nil {
			return delivered, total, stateBreakdown, nonDeliveredIDs, fmt.Errorf("iterate non-delivered message ids: %w", err)
		}
	}
	return delivered, total, stateBreakdown, nonDeliveredIDs, nil
}

func readProcComm(pid int) string {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func readProcVmRSS(path string) (int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "VmRSS:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		kb, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return 0, err
		}
		return kb * 1024, nil
	}
	return 0, errors.New("VmRSS not found")
}
