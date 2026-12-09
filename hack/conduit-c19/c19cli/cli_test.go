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

package c19cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/hack/conduit-c19/c19driver"
	"github.com/GoogleCloudPlatform/scion/internal/conduittest"
	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/clock"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/envelope"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/transport/ws"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

func TestParseFlags_ValidationAndEnvFallback(t *testing.T) {
	emptyEnv := func(string) string { return "" }

	_, err := parseFlags([]string{"--mode=phase2"}, emptyEnv, io.Discard)
	require.ErrorContains(t, err, "--hub-url")

	_, err = parseFlags([]string{"--mode=bogus", "--hub-url=http://h", "--agents-file=a.json", "--user-token=t"}, emptyEnv, io.Discard)
	require.ErrorContains(t, err, "invalid --mode")

	_, err = parseFlags([]string{"--mode=deliver", "--hub-url=http://h", "--agents-file=a.json", "--user-token=t"}, emptyEnv, io.Discard)
	require.ErrorContains(t, err, "--broker-id")

	// Strict waiver allowlist: non-allowlisted bars must be rejected at parse time,
	// and pg_rows_delivered requires --pg-waiver-reason when --pg-dsn is omitted.
	for _, disallowed := range []string{"hub_rss_peak", "planned_drain_4503", "stalled_tunnel_backpressure", "control_p99_added", "deliver_paste_p99", "offered_load"} {
		_, err = parseFlags([]string{
			"--mode=phase2", "--hub-url=http://h", "--agents-file=a.json", "--user-token=t",
			"--allow-unevaluated=" + disallowed,
		}, emptyEnv, io.Discard)
		require.ErrorContains(t, err, "cannot be waived", "bar %s must be rejected at parse time", disallowed)
	}
	_, err = parseFlags([]string{
		"--mode=deliver", "--hub-url=http://h", "--agents-file=a.json", "--user-token=t",
		"--broker-id=b", "--broker-secret=s", "--message-ids-file=/tmp/ids.txt",
		"--allow-unevaluated=pg_rows_delivered",
	}, emptyEnv, io.Discard)
	require.ErrorContains(t, err, "--pg-waiver-reason")

	// Free-text --pg-waiver-reason alone without numeric counts must be rejected.
	_, err = parseFlags([]string{
		"--mode=deliver", "--hub-url=http://h", "--agents-file=a.json", "--user-token=t",
		"--broker-id=b", "--broker-secret=s", "--message-ids-file=/tmp/ids.txt",
		"--allow-unevaluated=pg_rows_delivered",
		"--pg-waiver-reason=x",
	}, emptyEnv, io.Discard)
	require.ErrorContains(t, err, "--pg-external-found")

	// planned_drain_refuses_new_streams is now measured and cannot be waived.
	_, err = parseFlags([]string{
		"--mode=phase2", "--hub-url=http://h", "--agents-file=a.json", "--user-token=t",
		"--allow-unevaluated=planned_drain_refuses_new_streams",
	}, emptyEnv, io.Discard)
	require.ErrorContains(t, err, "cannot be waived")

	_, err = parseFlags([]string{
		"--mode=deliver", "--hub-url=http://h", "--agents-file=a.json", "--user-token=t",
		"--broker-id=b", "--broker-secret=s", "--message-ids-file=/tmp/ids.txt",
		"--allow-unevaluated=rotate_token_mix,pg_rows_delivered",
		"--pg-waiver-reason=verified via psql",
		"--pg-external-found=1455",
		"--pg-external-delivered=1455",
	}, emptyEnv, io.Discard)
	require.NoError(t, err)

	// --drain-cmd with >= 2 PIDs requires --drained-hub-pid.
	_, err = parseFlags([]string{
		"--mode=phase2", "--hub-url=http://h", "--agents-file=a.json", "--user-token=t",
		"--hub-rss-pids=12,34", "--memory-budget-mb=512", "--drain-cmd=true",
	}, emptyEnv, io.Discard)
	require.ErrorContains(t, err, "--drained-hub-pid")

	// --message-ids-file is mandatory in deliver mode.
	b64 := base64.StdEncoding.EncodeToString([]byte("secret-bytes"))
	envMap := map[string]string{
		"C19_HUB_URL":           "http://hub.local/",
		"C19_AGENTS_FILE":       "/tmp/agents.json",
		"C19_USER_TOKEN":        "tok-1",
		"C19_BROKER_ID":         "brk-1",
		"C19_BROKER_SECRET_B64": b64,
		"C19_HUB_RSS_PIDS":      "12, 34",
		"C19_PG_DSN":            "postgres://u:p@host/db",
	}
	_, err = parseFlags([]string{
		"--mode=deliver", "--duration=10s", "--memory-budget-mb=512", "--expect-drain",
	}, func(k string) string { return envMap[k] }, io.Discard)
	require.ErrorContains(t, err, "--message-ids-file")

	cfg, err := parseFlags([]string{
		"--mode=deliver",
		"--duration=10s",
		"--clock-skew=25ms",
		"--memory-budget-mb=512",
		"--expect-drain",
		"--message-ids-file=/tmp/ids.txt",
	}, func(k string) string { return envMap[k] }, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, c19driver.ModeDeliver, cfg.Mode)
	assert.Equal(t, "http://hub.local", cfg.HubURL)
	assert.Equal(t, "tok-1", cfg.UserToken)
	assert.Empty(t, cfg.UserID, "must not set a misleading default user-id")
	assert.Equal(t, "brk-1", cfg.BrokerID)
	assert.Equal(t, []byte("secret-bytes"), cfg.BrokerSecret)
	assert.Equal(t, "postgres://u:p@host/db", cfg.PGDSN)
	assert.Equal(t, 128, cfg.BrokerRPCConcurrency, "default --rpc-concurrency must be 128")
	assert.Equal(t, 25*time.Millisecond, cfg.ClockSkew)
	assert.Equal(t, []int{12, 34}, cfg.HubRSSPIDs)
	assert.Equal(t, int64(512*1024*1024), cfg.MemoryBudgetBytes)
	assert.NotEmpty(t, cfg.RunTag)
}

// Secrets in environment variables must NEVER appear in usage output on -h
// or any flag parse error.
func TestParseFlags_NoSecretsInUsageOrErrors(t *testing.T) {
	sentinels := map[string]string{
		"C19_USER_TOKEN":        "SENTINEL-USER-BEARER-TOKEN",
		"C19_BROKER_SECRET":     "SENTINEL-RAW-BROKER-SECRET",
		"C19_BROKER_SECRET_B64": "U0VOVElORUwtQjY0LVNFQ1JFVA==",
		"C19_PG_DSN":            "postgres://sentinel:secretpass@db.internal/scion",
	}
	getenv := func(k string) string { return sentinels[k] }

	for _, args := range [][]string{{"-h"}, {"--bogus-flag"}} {
		var stdout, stderr bytes.Buffer
		_, err := RunArgs(context.Background(), args, getenv, &stdout, &stderr)
		require.Error(t, err)
		combined := stdout.String() + "\n" + stderr.String() + "\n" + err.Error()
		for k, v := range sentinels {
			assert.NotContains(t, combined, v, "args=%v leaked %s into output", args, k)
		}
	}
}

// decodeTunnelStreamID uses shared relay.TunnelResponseStreamIDKey ("streamId")
// and resolveUserID resolves the principal ID from GET /api/v1/auth/me.
func TestR2_DecodeStreamIDAndResolveUserID(t *testing.T) {
	id, err := decodeTunnelStreamID([]byte(`{"streamId":42,"kind":"tcp"}`))
	require.NoError(t, err)
	assert.Equal(t, uint32(42), id)

	_, err = decodeTunnelStreamID([]byte(`{"stream_id":42}`))
	require.ErrorContains(t, err, `missing "streamId"`)

	_, err = decodeTunnelStreamID([]byte(`{"streamId":0}`))
	require.ErrorContains(t, err, "stream id 0")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/auth/me" && r.Header.Get("Authorization") == "Bearer good-tok" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"user-real-123"}`))
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer srv.Close()

	uid, err := resolveUserID(context.Background(), srv.Client(), srv.URL, "good-tok")
	require.NoError(t, err)
	assert.Equal(t, "user-real-123", uid)

	_, err = resolveUserID(context.Background(), srv.Client(), srv.URL, "bad-tok")
	require.ErrorContains(t, err, "401")
}

// No self/MemStats fallback; unreadable non-drained PID fails the sample;
// pid(comm) is echoed, mismatched comm is flagged, and --hub-rss-cmd is
// labelled cmd_attested.
func TestMemorySampler_NoSelfFallbackAndUnreadablePIDFails(t *testing.T) {
	assert.Nil(t, makeMemorySampler(nil, "", 0, nil, nil), "must not fall back to driver self RSS")

	sampler := makeMemorySampler([]int{999999999}, "", 0, nil, nil)
	require.NotNil(t, sampler)
	_, err := sampler(context.Background())
	require.Error(t, err, "unreadable PID must fail sample rather than returning partial sum")

	selfComm := readProcComm(os.Getpid())
	validSampler := makeMemorySampler([]int{os.Getpid()}, "", 0, []string{selfComm}, nil)
	require.NotNil(t, validSampler)
	s, err := validSampler(context.Background())
	require.NoError(t, err)
	assert.Greater(t, s.Bytes, int64(0))
	assert.Equal(t, "proc_hub_pids", s.Source)
	assert.Equal(t, 1, s.PIDCount)
	require.Len(t, s.PIDDetails, 1)
	assert.Equal(t, fmt.Sprintf("%d(%s)", os.Getpid(), selfComm), s.PIDDetails[0], "PIDDetails must echo pid(comm)")
	assert.Empty(t, s.CommMismatches)

	mismatchSampler := makeMemorySampler([]int{os.Getpid()}, "", 0, []string{"scion"}, nil)
	sm, err := mismatchSampler(context.Background())
	require.NoError(t, err)
	assert.NotEmpty(t, sm.CommMismatches, "non-matching comm must be flagged in CommMismatches")

	cmdSampler := makeMemorySampler(nil, "echo 1048576", 0, nil, nil)
	sc, err := cmdSampler(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "cmd_attested", sc.Source)
	assert.Equal(t, int64(1048576), sc.Bytes)
}

// Two configured hub PIDs, explicitly designated drainedPID exits
// after drain trigger -> sampler records the exact exited PID and continues
// summing surviving PIDs (no false FAIL). Exiting a non-drained PID or exiting
// before drain trigger still fails the sample.
func TestMemorySampler_DrainedPIDExitsCleanly(t *testing.T) {
	child := exec.Command("sleep", "30")
	require.NoError(t, child.Start())
	childPID := child.Process.Pid
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})

	var drainTriggered atomic.Bool
	sampler := makeMemorySampler([]int{os.Getpid(), childPID}, "", childPID, nil, &drainTriggered)
	require.NotNil(t, sampler)

	// Pre-drain: both PIDs readable.
	s1, err := sampler(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, s1.PIDCount)
	assert.Equal(t, 0, s1.ExitedAfterDrainPIDs)
	assert.Equal(t, 0, s1.ExitedAfterDrainPID)

	// Trigger drain, then kill and reap the designated drained PID.
	drainTriggered.Store(true)
	require.NoError(t, child.Process.Kill())
	_ = child.Wait()

	s2, err := sampler(context.Background())
	require.NoError(t, err, "designated drained PID exiting after drain trigger must not fail hub_rss_peak")
	assert.Greater(t, s2.Bytes, int64(0))
	assert.Equal(t, 1, s2.PIDCount)
	assert.Equal(t, 1, s2.ExitedAfterDrainPIDs)
	assert.Equal(t, childPID, s2.ExitedAfterDrainPID)

	// Contrast: killing a NON-drained PID (drainedPID points to self, not child2)
	// must FAIL even after drain trigger.
	child2 := exec.Command("sleep", "30")
	require.NoError(t, child2.Start())
	child2PID := child2.Process.Pid
	var drained2 atomic.Bool
	sampler2 := makeMemorySampler([]int{os.Getpid(), child2PID}, "", os.Getpid(), nil, &drained2)
	_, err = sampler2(context.Background())
	require.NoError(t, err)
	drained2.Store(true)
	require.NoError(t, child2.Process.Kill())
	_ = child2.Wait()
	_, err = sampler2(context.Background())
	require.Error(t, err, "non-drained PID exiting after drain trigger must fail the sample")
}

// A /deliver 429 that succeeds on retry must still be counted
// in AttemptStats and fail http_429_count; pre-send connection errors (status 0)
// are retryable when the parent context is alive.
func TestFlusherRetried429StillCountedAndPreSendRetry(t *testing.T) {
	assert.True(t, isRetryablePrePaste(0, "", errors.New("connection refused"), true))
	assert.False(t, isRetryablePrePaste(0, "", errors.New("cancelled"), false))
	assert.True(t, isRetryablePrePaste(http.StatusTooManyRequests, "", nil, true))
	assert.False(t, isRetryablePrePaste(http.StatusBadRequest, "", nil, true))

	var deliverCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/deliver") {
			n := deliverCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":"rate limited"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"v":1,"delivery_id":"d1","outcome":"delivered"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	// Construct a conduittest.Broker pointed at srv (no conduit WS needed for DeliverMessage HTTP call).
	b, err := conduittest.StartBroker(conduittest.BrokerOptions{
		HubURL:       srv.URL,
		BrokerID:     "b-test",
		BrokerSecret: []byte("01234567890123456789012345678901"),
		HTTPClient:   srv.Client(),
	})
	require.NoError(t, err)
	defer func() { _ = b.Close() }()

	flusher := newC19BrokerFlusher(map[string]string{"ag-slug": "ag-1"}, 20*time.Millisecond, 0, 0)
	flusher.SetBroker(b)
	flusher.enqueue("ag-1", queuedMsg{id: "m-1", text: "hello"}, true)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, outcome, werr := flusher.WaitForMessages(ctx, []string{"m-1"})
	require.NoError(t, werr)
	assert.Equal(t, http.StatusOK, st)
	assert.Equal(t, string(agentcontrol.OutcomeDelivered), outcome)
	assert.Equal(t, int32(2), deliverCalls.Load(), "should have retried once after 429")

	c429, c503 := flusher.AttemptStats()
	assert.Equal(t, int64(1), c429, "retried 429 must still be counted")
	assert.Equal(t, int64(0), c503)

	// Feed into BuildReport: http_429_count must FAIL even though Deliver429s == 0.
	rep := c19driver.BuildReport(&c19driver.Result{
		Mode:                     c19driver.ModePhase2,
		Duration:                 5 * time.Second,
		AgentCount:               1,
		BaselineControlLatencies: make([]time.Duration, 30),
		LoadControlLatencies:     []time.Duration{2 * time.Millisecond},
		FlusherDeliver429s:       c429,
		PeakMemoryBytes:          10 * 1024 * 1024,
		MemorySource:             "proc_hub_pids",
		MemoryPIDCount:           1,
	}, c19driver.EvalOptions{
		MemoryBudgetBytes: 512 * 1024 * 1024,
		AllowUnevaluated:  []string{c19driver.BarPlannedDrain4503},
	})
	assert.Equal(t, c19driver.VerdictFail, rep.Verdict)
	assert.Equal(t, int64(1), rep.Counts.Total429s)
}

// Exhausting all 3 pre-paste retries on HTTP 503 must increment
// NotReachedExhaustedStats so stranded rows are attributed in the report.
func TestFlusherNotReachedExhaustedCounted(t *testing.T) {
	var deliverCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/deliver") {
			deliverCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"v":1,"delivery_id":"d1","outcome":"not_reached"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	b, err := conduittest.StartBroker(conduittest.BrokerOptions{
		HubURL:       srv.URL,
		BrokerID:     "b-test",
		BrokerSecret: []byte("01234567890123456789012345678901"),
		HTTPClient:   srv.Client(),
	})
	require.NoError(t, err)
	defer func() { _ = b.Close() }()

	flusher := newC19BrokerFlusher(map[string]string{"ag-slug": "ag-1"}, 20*time.Millisecond, 0, 0)
	flusher.SetBroker(b)
	flusher.enqueue("ag-1", queuedMsg{id: "m-503", text: "hello"}, true)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, _, _ := flusher.WaitForMessages(ctx, []string{"m-503"})
	assert.Equal(t, http.StatusServiceUnavailable, st)
	assert.Equal(t, int32(brokerFlushMaxAttempts), deliverCalls.Load())
	exh, details := flusher.NotReachedExhaustedStats()
	assert.Equal(t, int64(1), exh, "exhausting 3x 503 must increment FlusherNotReachedExhausted")
	assert.Len(t, details, 1)
}

// 512 KiB chunking with "\n\n" join fits inside MaxDeliverText
// (512 KiB) in a single sub-flush; 33 chunks of 15,000 raw bytes plus Hub
// DeliveryText framing (~450 B/row) land at ~510 KiB (>= LargeBodyMinBytes).
func TestSplitChunksForJoinAndSubFlushes(t *testing.T) {
	body := strings.Repeat("A", c19driver.LargeBodyBytes)
	chunks := splitChunksForJoin(body, maxMessageChunkBytes, brokerFlushSeparator)
	assert.GreaterOrEqual(t, len(chunks), largeBodyRowsPerDelivery)
	for _, c := range chunks {
		assert.LessOrEqual(t, len(c), maxMessageChunkBytes)
	}
	joined := strings.Join(chunks, brokerFlushSeparator)
	assert.Equal(t, c19driver.LargeBodyBytes, len(joined))

	msgs := make([]queuedMsg, len(chunks))
	for i, c := range chunks {
		msgs[i] = queuedMsg{id: fmt.Sprintf("m-%d", i), text: c}
	}
	sub := splitSubFlushes(msgs)
	assert.Len(t, sub, 1, "chunks joined with \\n\\n must fit in one 512 KiB sub-flush")

	// Adding one more message overflows 512 KiB and splits into 2 sub-flushes.
	msgs = append(msgs, queuedMsg{id: "m-extra", text: "overflow"})
	sub2 := splitSubFlushes(msgs)
	assert.Len(t, sub2, 2)
	assert.Len(t, sub2[0], len(chunks))
	assert.Len(t, sub2[1], 1)
}

type fakeAdmitter struct {
	mu    sync.Mutex
	hello *conduitv1.Hello
}

func (a *fakeAdmitter) Admit(_ context.Context, hello *conduitv1.Hello) (*conduitv1.Welcome, error) {
	a.mu.Lock()
	a.hello = hello
	a.mu.Unlock()
	return &conduitv1.Welcome{
		SessionId:       "sess-" + uuid.NewString()[:8],
		RelayInstanceId: "fake-hub-a",
	}, nil
}

func (a *fakeAdmitter) Refresh(_ context.Context, _ *conduitv1.AuthRefresh) error {
	return nil
}

// fakePlumbingHub is a minimal in-process HTTP + Conduit WS stub used strictly
// for unit/plumbing tests of broker-session concurrency, broker-session
// 429 -> 502 detection, agent-session control-probe delay sensitivity,
// and planned-drain 4503 reason handling. Real Hub wire compatibility for
// all three modes (including control channel, stalled tunnel, and PG rows) is
// covered by TestConduitHA_C19_LiveCLI in pkg/hub/conduit_ha_c19_test.go.
type fakePlumbingHub struct {
	server *httptest.Server

	mu                sync.Mutex
	brokerSession     conduit.LocalSession
	agentSessions     []conduit.LocalSession
	drainedPTY        map[string]bool
	drainPTYAfter     int
	drainPTYReason    string
	ptyEchoDelayNS    atomic.Int64
	ptyDialDelayNS    atomic.Int64
	ptyDialFailStatus atomic.Int32
	brokerRPCCalls    atomic.Int64
}

func newFakePlumbingHub(t *testing.T, drainPTYAfter int, drainPTYReason string) *fakePlumbingHub {
	t.Helper()
	if drainPTYReason == "" {
		drainPTYReason = "relay_restart"
	}
	h := &fakePlumbingHub{
		drainedPTY:     make(map[string]bool),
		drainPTYAfter:  drainPTYAfter,
		drainPTYReason: drainPTYReason,
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"fake-user-1"}`))
	})
	mux.HandleFunc("/api/v1/conduit", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		tr := ws.New(conn, ws.Options{})
		adm := &fakeAdmitter{}
		sess, err := conduit.Accept(r.Context(), tr, conduit.Config{Clock: clock.Real()}, adm)
		if err != nil {
			_ = conn.Close()
			return
		}
		ls := sess.(conduit.LocalSession)
		adm.mu.Lock()
		hello := adm.hello
		adm.mu.Unlock()
		h.mu.Lock()
		switch hello.GetPrincipalKind() {
		case conduitv1.PrincipalKind_PRINCIPAL_KIND_BROKER:
			h.brokerSession = ls
		case conduitv1.PrincipalKind_PRINCIPAL_KIND_AGENT:
			h.agentSessions = append(h.agentSessions, ls)
		}
		h.mu.Unlock()
		<-ls.Done()
	})

	mux.HandleFunc("/api/v1/runtime-brokers/connect", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	mux.HandleFunc("/api/v1/runtime-brokers/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/deliver") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"v":1,"delivery_id":"d","outcome":"delivered"}`))
			return
		}
		http.NotFound(w, r)
	})
	mux.HandleFunc("/api/v1/agents/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/api/v1/agents/")
		parts := strings.Split(rest, "/")
		if len(parts) == 1 && r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"id":%q,"slug":%q}`, parts[0], parts[0])
			return
		}
		if len(parts) != 2 {
			http.NotFound(w, r)
			return
		}
		agentID, sub := parts[0], parts[1]
		switch sub {
		case "message":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"message_id":%q}`, "msg-"+uuid.NewString()[:8])
			return
		case "logs":
			h.brokerRPCCalls.Add(1)
			h.mu.Lock()
			bs := h.brokerSession
			h.mu.Unlock()
			if bs == nil {
				http.Error(w, "no broker session", http.StatusServiceUnavailable)
				return
			}
			rpcReq := envelope.RequestToRPC(wsprotocol.NewRequestEnvelope(
				"log-"+uuid.NewString()[:8], http.MethodGet, "/api/v1/agents/"+agentID+"/logs", "", nil, nil,
			))
			resp, err := bs.Call(r.Context(), rpcReq)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			if resp.GetStatus() >= 400 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadGateway)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{
						"code":    "internal_error",
						"message": fmt.Sprintf("Failed to retrieve logs from broker: runtime broker returned error %d", resp.GetStatus()),
					},
				})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(int(resp.GetStatus()))
			_, _ = w.Write(resp.GetBody())
		case "pty":
			if !websocket.IsWebSocketUpgrade(r) {
				http.Error(w, "upgrade required", http.StatusUpgradeRequired)
				return
			}
			if d := time.Duration(h.ptyDialDelayNS.Load()); d > 0 {
				time.Sleep(d)
			}
			if st := int(h.ptyDialFailStatus.Load()); st >= 400 {
				w.Header().Set("X-Cdt-Upstream", "fake-hub-a")
				http.Error(w, "injected pty dial failure", st)
				return
			}
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			echoes := 0
			for {
				var msg wsprotocol.PTYDataMessage
				if err := conn.ReadJSON(&msg); err != nil {
					return
				}
				if d := time.Duration(h.ptyEchoDelayNS.Load()); d > 0 {
					time.Sleep(d)
				}
				if err := conn.WriteJSON(wsprotocol.NewPTYDataMessage(msg.Data)); err != nil {
					return
				}
				echoes++
				// Only close the first long-lived PTY worker per agent (not control
				// probes, bounded accepted-stream checks, or replacement streams).
				if h.drainPTYAfter > 0 && echoes >= h.drainPTYAfter &&
					!strings.Contains(string(msg.Data), "c19-ctrl-probe") &&
					!strings.Contains(string(msg.Data), "c19-accepted-") {
					h.mu.Lock()
					alreadyDrained := h.drainedPTY[agentID]
					if !alreadyDrained {
						h.drainedPTY[agentID] = true
					}
					h.mu.Unlock()
					if !alreadyDrained {
						_ = conn.WriteControl(websocket.CloseMessage,
							websocket.FormatCloseMessage(wsprotocol.ClosePTYUpstreamUnavailable, h.drainPTYReason),
							time.Now().Add(time.Second))
						return
					}
				}
			}
		default:
			http.NotFound(w, r)
		}
	})

	h.server = httptest.NewServer(mux)
	t.Cleanup(h.server.Close)
	return h
}

func writeAgentsFixture(t *testing.T, count int) string {
	t.Helper()
	targets := make([]c19driver.AgentTarget, count)
	for i := 0; i < count; i++ {
		targets[i] = c19driver.AgentTarget{
			AgentID:   "agent-" + uuid.NewString()[:8],
			Slug:      fmt.Sprintf("agent-slug-%d", i),
			ProjectID: "proj-1",
			LaunchID:  "run-" + uuid.NewString()[:8],
			Token:     "agent-tok",
		}
	}
	raw, err := json.Marshal(targets)
	require.NoError(t, err)
	p := filepath.Join(t.TempDir(), "agents.json")
	require.NoError(t, os.WriteFile(p, raw, 0o600))
	return p
}

// Broker-side handler latency proves real in-flight concurrency on the
// broker conduit session reaches >= 0.9 * DefaultMaxConcurrentRPCs (128).
func TestCLI_Plumbing_BrokerRPCConcurrency(t *testing.T) {
	hub := newFakePlumbingHub(t, 0, "")
	agentsFile := writeAgentsFixture(t, 4)

	const wantConc = 128
	// Use a 600ms handler hold over a 2s window so the per-RPC duty cycle
	// (hold / (hold + HTTP+WS turnaround)) stays well above 116/128 (90.6%)
	// even under -race and CPU contention, and so the 100ms steady-state
	// sampler collects ~14 samples after the 600ms ramp-up. Keep the default
	// 4 Hz control-probe rate (~8 probes over 2s, matching the original 800ms
	// run's ~8 probes).
	cfg, err := parseFlags([]string{
		"--mode=broker-rpc",
		"--hub-url=" + hub.server.URL,
		"--agents-file=" + agentsFile,
		"--user-token=user-tok",
		"--broker-id=broker-1",
		"--broker-secret=super-secret-key",
		"--duration=2s",
		"--rpc-concurrency=" + strconv.Itoa(wantConc),
		"--broker-rpc-latency=600ms",
		"--baseline-samples=25",
		"--control-probe-rate=4",
		"--stalled-tunnel=false",
	}, func(string) string { return "" }, io.Discard)
	require.NoError(t, err)

	var stdout, stderr bytes.Buffer
	rep, err := run(context.Background(), cfg, &stdout, &stderr)
	require.NoError(t, err)
	assert.Equal(t, c19driver.VerdictIncomplete, rep.Verdict, "downscaled non-drain run must be INCOMPLETE:\n%s", stdout.String())
	assert.Contains(t, rep.Workload.ProfileDeviations, "agents=4<50")
	const minExpected int64 = 116 // ceil(0.9 * 128)
	assert.GreaterOrEqual(t, rep.Counts.MaxConcurrentBrokerSessionRPCs, minExpected,
		"broker-side session high-water must reach >= 0.9x default 128 (%d), got %d", minExpected, rep.Counts.MaxConcurrentBrokerSessionRPCs)
	assert.GreaterOrEqual(t, rep.Counts.BrokerSessionConcSustainedShare, c19driver.L6MinSustainedConcShare,
		"sustained concurrency share must reach >= 70%%")
	assert.Greater(t, rep.Counts.BrokerRPCSucceeded, int64(wantConc))
	assert.Equal(t, int64(0), rep.Counts.BrokerRPCErrors)
	assert.Equal(t, int64(0), rep.Counts.Total429s)
}

// Broker-session 429s (triggered by low MaxConcurrentRPCs on the broker
// conduit session and mapped by Hub /logs to HTTP 502) must be counted in
// http_429_count and FAIL the run.
func TestCLI_Plumbing_BrokerSession429Detected(t *testing.T) {
	hub := newFakePlumbingHub(t, 0, "")
	agentsFile := writeAgentsFixture(t, 2)

	cfg, err := parseFlags([]string{
		"--mode=broker-rpc",
		"--hub-url=" + hub.server.URL,
		"--agents-file=" + agentsFile,
		"--user-token=user-tok",
		"--broker-id=broker-1",
		"--broker-secret=super-secret-key",
		"--duration=600ms",
		"--rpc-concurrency=16",
		"--broker-rpc-latency=30ms",
		"--broker-max-concurrent-rpcs=2",
		"--baseline-samples=25",
		"--stalled-tunnel=false",
	}, func(string) string { return "" }, io.Discard)
	require.NoError(t, err)

	var stdout, stderr bytes.Buffer
	rep, err := run(context.Background(), cfg, &stdout, &stderr)
	require.NoError(t, err)
	assert.Equal(t, c19driver.VerdictFail, rep.Verdict, "table:\n%s", stdout.String())
	assert.False(t, rep.Pass)
	assert.Greater(t, rep.Counts.BrokerRPC429s, int64(0), "broker-session 429 mapped via hub 502 must be counted")
	assert.Greater(t, rep.Counts.Total429s, int64(0), "total 429 count must reflect broker-session 429s")
	assert.Greater(t, rep.Counts.BrokerRPCErrors, int64(0))
}

// Injecting delay into agent 0's PTY session during load must move
// control_p99_added past 100ms and FAIL the bar.
func TestCLI_Plumbing_ControlProbeDetectsSessionDelay(t *testing.T) {
	hub := newFakePlumbingHub(t, 0, "")
	agentsFile := writeAgentsFixture(t, 2)

	// Start with 0ms delay during baseline; inject 140ms delay on agent-0 PTY
	// once the load window begins.
	cfg, err := parseFlags([]string{
		"--mode=phase2",
		"--hub-url=" + hub.server.URL,
		"--agents-file=" + agentsFile,
		"--user-token=user-tok",
		"--duration=1200ms",
		"--pty-count=1",
		"--baseline-samples=25",
		"--control-probe-rate=8",
		"--stalled-tunnel=false",
	}, func(string) string { return "" }, io.Discard)
	require.NoError(t, err)

	// Inject 140ms delay into agent-0 PTY right after baseline finishes (~100ms).
	go func() {
		time.Sleep(150 * time.Millisecond)
		hub.ptyEchoDelayNS.Store(int64(140 * time.Millisecond))
	}()

	var stdout, stderr bytes.Buffer
	rep, err := run(context.Background(), cfg, &stdout, &stderr)
	require.NoError(t, err)
	assert.Equal(t, c19driver.VerdictFail, rep.Verdict, "table:\n%s", stdout.String())
	assert.GreaterOrEqual(t, rep.Latencies.ControlP99AddedMS, 100.0,
		"injected agent-session delay must move control_p99_added >= 100ms (got %.2fms)", rep.Latencies.ControlP99AddedMS)
}

// Planned drain tests — verifies negative cases (zero
// reconnects, non-relay_restart 4503) FAIL and positive case (4503 in deadline
// window + accepted stream completes + agent reconnects + PTY re-dials) PASSES.
func TestCLI_Plumbing_PlannedDrain4503(t *testing.T) {
	t.Run("full_drain_passes", func(t *testing.T) {
		hub := newFakePlumbingHub(t, 2, "relay_restart")
		agentsFile := writeAgentsFixture(t, 2)

		cfg, err := parseFlags([]string{
			"--mode=phase2",
			"--hub-url=" + hub.server.URL,
			"--agents-file=" + agentsFile,
			"--user-token=user-tok",
			"--duration=2500ms",
			"--pty-count=2",
			"--baseline-samples=25",
			"--control-probe-rate=8",
			"--stalled-tunnel=false",
			"--drain-after=200ms",
			"--drain-cmd=true",
			"--drain-deadline=500ms",
			"--drain-deadline-tolerance=250ms",
			"--drained-relay-id=fake-hub-a",
			"--expect-drain",
		}, func(string) string { return "" }, io.Discard)
		require.NoError(t, err)

		// Simulate hub-b closing an agent's Conduit session shortly after drain
		// trigger so the fake agent reconnects (re-admits) after DrainTriggeredAt.
		go func() {
			time.Sleep(350 * time.Millisecond)
			hub.mu.Lock()
			for _, s := range hub.agentSessions {
				_ = s.Close()
				break
			}
			hub.mu.Unlock()
		}()

		var stdout, stderr bytes.Buffer
		rep, err := run(context.Background(), cfg, &stdout, &stderr)
		require.NoError(t, err)
		var drainBar c19driver.BarResult
		for _, b := range rep.Bars {
			if b.Name == c19driver.BarPlannedDrain4503 {
				drainBar = b
			}
		}
		// All four drain clauses pass; the short 500ms unit-test deadline is
		// downgraded from PASS to non-waivable INCOMPLETE solely by the frozen
		// L6 drain_deadline profile check (never a FAIL).
		assert.False(t, drainBar.Evaluated, "short unit-test deadline must be downgraded to INCOMPLETE by profile gate:\n%s", stdout.String())
		assert.Contains(t, drainBar.Observed, "profile_deviations: drain_deadline_ms=500!=13000")
		assert.GreaterOrEqual(t, rep.Drain.RelayRestartCount, int64(1))
		assert.True(t, rep.Drain.AcceptedStreamAttempted)
		assert.True(t, rep.Drain.AcceptedStreamFinished)
		assert.GreaterOrEqual(t, rep.Drain.Reconnects, int64(1))
		assert.GreaterOrEqual(t, rep.Drain.ReplacementWork, int64(1))
	})

	t.Run("relay_restart_without_reconnect_fails", func(t *testing.T) {
		hub := newFakePlumbingHub(t, 2, "relay_restart")
		agentsFile := writeAgentsFixture(t, 2)

		cfg, err := parseFlags([]string{
			"--mode=phase2",
			"--hub-url=" + hub.server.URL,
			"--agents-file=" + agentsFile,
			"--user-token=user-tok",
			"--duration=1200ms",
			"--pty-count=2",
			"--baseline-samples=25",
			"--control-probe-rate=10",
			"--stalled-tunnel=false",
			"--drain-after=100ms",
			"--drain-cmd=true",
			"--drain-deadline=5s",
			"--drained-relay-id=fake-hub-a",
			"--expect-drain",
		}, func(string) string { return "" }, io.Discard)
		require.NoError(t, err)

		var stdout, stderr bytes.Buffer
		rep, err := run(context.Background(), cfg, &stdout, &stderr)
		require.NoError(t, err)
		assert.Equal(t, c19driver.VerdictFail, rep.Verdict, "0 reconnects must FAIL planned_drain_4503:\n%s", stdout.String())
		assert.GreaterOrEqual(t, rep.Drain.RelayRestartCount, int64(2))
		assert.Equal(t, int64(0), rep.Drain.Reconnects)
	})

	t.Run("non_relay_restart_4503_fails", func(t *testing.T) {
		hub := newFakePlumbingHub(t, 2, "broker_disconnected")
		agentsFile := writeAgentsFixture(t, 2)

		cfg, err := parseFlags([]string{
			"--mode=phase2",
			"--hub-url=" + hub.server.URL,
			"--agents-file=" + agentsFile,
			"--user-token=user-tok",
			"--duration=1200ms",
			"--pty-count=2",
			"--baseline-samples=25",
			"--control-probe-rate=10",
			"--stalled-tunnel=false",
			"--drain-after=100ms",
			"--drain-cmd=true",
			"--drain-deadline=5s",
			"--drained-relay-id=fake-hub-a",
			"--expect-drain",
		}, func(string) string { return "" }, io.Discard)
		require.NoError(t, err)

		var stdout, stderr bytes.Buffer
		rep, err := run(context.Background(), cfg, &stdout, &stderr)
		require.NoError(t, err)
		assert.Equal(t, c19driver.VerdictFail, rep.Verdict, "table:\n%s", stdout.String())
		assert.Equal(t, int64(0), rep.Drain.RelayRestartCount)
		assert.GreaterOrEqual(t, rep.Drain.OtherCount, int64(2))
		assert.Contains(t, rep.Drain.OtherReasons, "broker_disconnected")
	})
}

// Any PTY close other than an in-window 4503 relay_restart on the primary
// stream (e.g. 1011 internal error, or 4503 outside drain, or any close on the
// replacement stream) must increment EchoErrors, record CloseEvents, and FAIL
// session_stall.
func TestPTYNon4503CloseAndReplacementCloseAreErrors(t *testing.T) {
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	t.Run("non_4503_1011_primary_close_fails", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := up.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
			for i := 0; i < 2; i++ {
				var m wsprotocol.PTYDataMessage
				if err := c.ReadJSON(&m); err != nil {
					return
				}
				_ = c.WriteJSON(wsprotocol.NewPTYDataMessage(m.Data))
			}
			_ = c.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseInternalServerErr, "boom"),
				time.Now().Add(time.Second))
			time.Sleep(200 * time.Millisecond)
		}))
		defer srv.Close()

		cfg := &cliConfig{HubURL: srv.URL, UserToken: "x"}
		w := makeLivePTYWorker(cfg, nil, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		pr, err := w(ctx, "agent-0")
		require.NoError(t, err)
		assert.GreaterOrEqual(t, pr.EchoErrors, int64(1), "1011 close must increment EchoErrors")
		require.Len(t, pr.CloseEvents, 1)
		assert.Equal(t, websocket.CloseInternalServerErr, pr.CloseEvents[0].Code)
		assert.Equal(t, "boom", pr.CloseEvents[0].Reason)
		assert.Equal(t, "primary", pr.CloseEvents[0].Stream)
		assert.False(t, pr.CloseEvents[0].Excused)

		rep := c19driver.BuildReport(&c19driver.Result{
			Mode:             c19driver.ModePhase2,
			PTYEchoSucceeded: pr.EchoSucceeded,
			PTYEchoErrors:    pr.EchoErrors,
			PTYCloseEvents:   pr.CloseEvents,
		}, c19driver.EvalOptions{})
		assert.Equal(t, c19driver.VerdictFail, rep.Verdict)
	})

	t.Run("4503_close_on_replacement_stream_fails", func(t *testing.T) {
		var connNum atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := up.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
			_ = connNum.Add(1)
			var m wsprotocol.PTYDataMessage
			if err := c.ReadJSON(&m); err != nil {
				return
			}
			_ = c.WriteJSON(wsprotocol.NewPTYDataMessage(m.Data))
			_ = c.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(wsprotocol.ClosePTYUpstreamUnavailable, "relay_restart"),
				time.Now().Add(time.Second))
			time.Sleep(150 * time.Millisecond)
		}))
		defer srv.Close()

		var trigNS atomic.Int64
		trigNS.Store(time.Now().UnixNano())
		cfg := &cliConfig{HubURL: srv.URL, UserToken: "x", DrainDeadline: 5 * time.Second, DrainDeadlineTolerance: 2 * time.Second}
		w := makeLivePTYWorker(cfg, nil, &trigNS)
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		pr, err := w(ctx, "agent-0")
		require.NoError(t, err)
		assert.GreaterOrEqual(t, pr.EchoErrors, int64(1), "close on replacement stream must be an error")
		require.Len(t, pr.CloseEvents, 2)
		assert.True(t, pr.CloseEvents[0].Excused, "first in-window 4503 relay_restart is excused")
		assert.False(t, pr.CloseEvents[1].Excused, "replacement stream close is NEVER excused")
		assert.Equal(t, "replacement", pr.CloseEvents[1].Stream)
	})

	// A header-less PTY replacement re-dial failure (no X-Cdt-Upstream)
	// inside the drain window must count as EchoErrors, never DrainWindowErrors.
	t.Run("headerless_replacement_redial_failure_is_error", func(t *testing.T) {
		var connNum atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := connNum.Add(1)
			if n > 1 {
				// Hijack and drop TCP conn with no HTTP response / no X-Cdt-Upstream.
				if hj, ok := w.(http.Hijacker); ok {
					nc, _, herr := hj.Hijack()
					if herr == nil {
						_ = nc.Close()
						return
					}
				}
				http.Error(w, "no header", http.StatusBadGateway)
				return
			}
			c, err := up.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
			var m wsprotocol.PTYDataMessage
			if err := c.ReadJSON(&m); err != nil {
				return
			}
			_ = c.WriteJSON(wsprotocol.NewPTYDataMessage(m.Data))
			_ = c.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(wsprotocol.ClosePTYUpstreamUnavailable, "relay_restart"),
				time.Now().Add(time.Second))
			time.Sleep(100 * time.Millisecond)
		}))
		defer srv.Close()

		var trigNS atomic.Int64
		trigNS.Store(time.Now().UnixNano())
		cfg := &cliConfig{
			HubURL:                 srv.URL,
			UserToken:              "x",
			DrainDeadline:          5 * time.Second,
			DrainDeadlineTolerance: 2 * time.Second,
			DrainedRelayID:         "hub-b",
			DrainedUpstream:        "hub-b",
		}
		w := makeLivePTYWorker(cfg, nil, &trigNS)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		pr, err := w(ctx, "agent-0")
		require.NoError(t, err)
		assert.GreaterOrEqual(t, pr.EchoErrors, int64(1), "header-less replacement re-dial failure must count as EchoErrors")
		assert.Equal(t, int64(0), pr.DrainWindowErrors, "header-less replacement re-dial failure must NOT be excused")
	})
}

// Accepted-stream probe waits for its first echo before firing --drain-cmd
// (defeating a 400ms slow PTY dial), and reports INCOMPLETE with dial HTTP
// status when the stream never establishes.
func TestAcceptedStreamSlowDialWaitsAndDialFailIsIncomplete(t *testing.T) {
	t.Run("slow_400ms_pty_dial_waits_and_passes", func(t *testing.T) {
		hub := newFakePlumbingHub(t, 2, "relay_restart")
		agentsFile := writeAgentsFixture(t, 2)

		var drainFired atomic.Bool
		ctl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			drainFired.Store(true)
			// Refuse any NEW accepted-stream PTY dials after drain fires (simulating
			// a real draining hub) — kills any mutant that drops the ready-wait back
			// to a fixed 100ms sleep! Only refuse for 250ms so post-4503 replacement
			// PTY re-dials still succeed.
			hub.ptyDialFailStatus.Store(http.StatusServiceUnavailable)
			go func() {
				time.Sleep(250 * time.Millisecond)
				hub.ptyDialFailStatus.Store(0)
			}()
			w.WriteHeader(http.StatusOK)
		}))
		defer ctl.Close()

		// Inject a 400ms slow PTY dial before the run starts (so baseline and
		// load share the same dial latency) — would have raced the old 100ms pause.
		hub.ptyDialDelayNS.Store(int64(400 * time.Millisecond))
		// Close an agent session after drain fires so it reconnects.
		go func() {
			for !drainFired.Load() {
				time.Sleep(25 * time.Millisecond)
			}
			hub.mu.Lock()
			for _, s := range hub.agentSessions {
				_ = s.Close()
				break
			}
			hub.mu.Unlock()
		}()

		cfg, err := parseFlags([]string{
			"--mode=phase2",
			"--hub-url=" + hub.server.URL,
			"--agents-file=" + agentsFile,
			"--user-token=user-tok",
			"--duration=4s",
			"--pty-count=2",
			"--baseline-samples=25",
			"--control-probe-rate=4",
			"--stalled-tunnel=false",
			"--drain-after=300ms",
			"--drain-cmd=curl -fsS " + ctl.URL,
			"--drain-deadline=500ms",
			"--drain-deadline-tolerance=250ms",
			"--drained-relay-id=fake-hub-a",
			"--expect-drain",
		}, func(string) string { return "" }, io.Discard)
		require.NoError(t, err)

		var stdout, stderr bytes.Buffer
		rep, err := run(context.Background(), cfg, &stdout, &stderr)
		require.NoError(t, err)
		assert.True(t, rep.Drain.AcceptedStreamEstablished, "slow dial must establish before trigger:\n%s", stdout.String())
		assert.True(t, rep.Drain.AcceptedStreamFinished, "established accepted stream must finish:\n%s", stdout.String())
		var drainBar c19driver.BarResult
		for _, b := range rep.Bars {
			if b.Name == c19driver.BarPlannedDrain4503 {
				drainBar = b
			}
		}
		// All four drain clauses pass; the short 500ms unit-test deadline is
		// downgraded from PASS to INCOMPLETE solely by the frozen L6 profile gate.
		assert.False(t, drainBar.Evaluated, "short unit-test deadline must be downgraded to INCOMPLETE by profile gate:\n%s", stdout.String())
		assert.Contains(t, drainBar.Observed, "profile_deviations: drain_deadline_ms=500!=13000")
	})

	t.Run("dial_503_never_establishes_yields_incomplete_with_status", func(t *testing.T) {
		hub := newFakePlumbingHub(t, 2, "relay_restart")
		agentsFile := writeAgentsFixture(t, 2)

		// Direct probe test via makeLiveAcceptedStreamProbe + BuildReport:
		hub.ptyDialFailStatus.Store(http.StatusServiceUnavailable)
		probe := makeLiveAcceptedStreamProbe(&cliConfig{
			HubURL:        hub.server.URL,
			UserToken:     "user-tok",
			DrainDeadline: 2 * time.Second,
		}, nil)
		ready := make(chan struct{})
		perr := probe(context.Background(), "agent-0", ready)
		require.Error(t, perr)
		assert.Contains(t, perr.Error(), "HTTP 503", "dial error must include HTTP status code")
		select {
		case <-ready:
			t.Fatal("ready must not be closed when dial fails")
		default:
		}

		// When Driver records Established=false + Err, planned_drain_4503 is INCOMPLETE.
		_ = agentsFile
		rep := c19driver.BuildReport(&c19driver.Result{
			Mode:                           c19driver.ModePhase2,
			Duration:                       5 * time.Second,
			AgentCount:                     2,
			BaselineControlLatencies:       make([]time.Duration, 30),
			LoadControlLatencies:           []time.Duration{2 * time.Millisecond},
			PTYEchoSucceeded:               4,
			DrainTriggeredAt:               time.Now().Add(-2 * time.Second),
			Drain4503Count:                 1,
			Drain4503RelayRestartCount:     1,
			Drain4503Delays:                []time.Duration{1 * time.Second},
			DrainAcceptedStreamAttempted:   true,
			DrainAcceptedStreamEstablished: false,
			DrainAcceptedStreamRelay:       "fake-hub-a",
			DrainAcceptedStreamErr:         perr.Error(),
			SessionReconnections:           1,
			PostDrainReplacementWork:       1,
		}, c19driver.EvalOptions{
			ExpectDrain:            true,
			DrainDeadline:          2 * time.Second,
			DrainDeadlineTolerance: 2 * time.Second,
			DrainedRelayInstanceID: "fake-hub-a",
			AllowUnevaluated:       []string{c19driver.BarHubRSSPeak, c19driver.BarStalledTunnel, c19driver.BarPlannedDrainRefusesNew},
		})
		assert.Equal(t, c19driver.VerdictIncomplete, rep.Verdict, "unestablished accepted stream must yield INCOMPLETE:\n%s", c19driver.FormatTable(rep))
		assert.Contains(t, rep.Drain.AcceptedStreamErr, "HTTP 503")
	})
}

// Deterministic large-body group coalescing holds the flusher until all 33
// chunks arrive even when inter-chunk gaps exceed the short sliding debounce.
func TestR2_LargeGroupDeterministicCoalescing(t *testing.T) {
	var deliverCalls atomic.Int32
	var lastTextLen atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/deliver") {
			deliverCalls.Add(1)
			var req agentcontrol.DeliverRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Text != nil {
				lastTextLen.Store(int64(len(*req.Text)))
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"v":1,"delivery_id":"d1","outcome":"delivered"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	b, err := conduittest.StartBroker(conduittest.BrokerOptions{
		HubURL:       srv.URL,
		BrokerID:     "b-r2",
		BrokerSecret: []byte("01234567890123456789012345678901"),
		HTTPClient:   srv.Client(),
	})
	require.NoError(t, err)
	defer func() { _ = b.Close() }()

	// Short 20ms debounce, but 35ms gaps between chunks inside BeginGroup:
	// without deterministic coalescing this would split into 5 flushes!
	flusher := newC19BrokerFlusher(map[string]string{"ag-0": "ag-0"}, 20*time.Millisecond, 0, 0)
	flusher.SetBroker(b)
	const nChunks = 5
	flusher.BeginGroup("ag-0", nChunks, 5*time.Second)
	ids := make([]string, nChunks)
	for i := 0; i < nChunks; i++ {
		if i > 0 {
			time.Sleep(35 * time.Millisecond)
		}
		id := fmt.Sprintf("grp-%d", i)
		ids[i] = id
		flusher.enqueue("ag-0", queuedMsg{id: id, text: strings.Repeat("Z", 100)}, false)
	}
	flusher.EndGroup("ag-0")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, outcome, werr := flusher.WaitForMessages(ctx, ids)
	require.NoError(t, werr)
	assert.Equal(t, http.StatusOK, st)
	assert.Equal(t, string(agentcontrol.OutcomeDelivered), outcome)
	assert.Equal(t, int32(1), deliverCalls.Load(), "all grouped chunks must coalesce into a single /deliver call")
	assert.GreaterOrEqual(t, lastTextLen.Load(), int64(nChunks*100))
}

// Open-loop periodic delivery schedule must reach >= 90% offered_load even
// with the production 2s broker debounce (longer than the 1s deliver interval)
// and slow within-spec deliveries (2.5s end-to-end).
func TestR3_OpenLoopOfferedLoadWith2sDebounce(t *testing.T) {
	hub := newFakePlumbingHub(t, 0, "")
	agentsFile := writeAgentsFixture(t, 2)
	rawAgents, err := os.ReadFile(agentsFile)
	require.NoError(t, err)
	var targets []c19driver.AgentTarget
	require.NoError(t, json.Unmarshal(rawAgents, &targets))

	// Wire a real c19BrokerFlusher with production 2s debounce + 200ms /deliver latency.
	deliverSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/deliver") {
			time.Sleep(200 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"v":1,"delivery_id":"d-r3","outcome":"delivered"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer deliverSrv.Close()

	b, err := conduittest.StartBroker(conduittest.BrokerOptions{
		HubURL:       deliverSrv.URL,
		BrokerID:     "brk-r3",
		BrokerSecret: []byte("01234567890123456789012345678901"),
		HTTPClient:   deliverSrv.Client(),
	})
	require.NoError(t, err)
	defer func() { _ = b.Close() }()

	flusher := newC19BrokerFlusher(map[string]string{
		targets[0].AgentID: targets[0].AgentID,
		targets[1].AgentID: targets[1].AgentID,
	}, 2*time.Second, 0, 0)
	flusher.SetBroker(b)

	res, err := c19driver.Run(context.Background(), c19driver.Config{
		Mode:            c19driver.ModeDeliver,
		Agents:          targets,
		DefaultHubURL:   hub.server.URL,
		Duration:        3 * time.Second,
		DeliverInterval: 1 * time.Second,
		Deliver: func(ctx context.Context, agentID, body string) (int, string, error) {
			id := "m-" + uuid.NewString()[:8]
			flusher.enqueue(agentID, queuedMsg{id: id, text: body}, false)
			return flusher.WaitForMessages(ctx, []string{id})
		},
		OnLoadComplete: flusher.FlushAll,
	})
	require.NoError(t, err)
	// Expected periodic attempts = 2 agents * (3s / 1s) = 6; 90% = 6.
	assert.GreaterOrEqual(t, res.DeliverPeriodicAttempts, int64(6),
		"open-loop schedule must reach >= 90%% offered_load even at 2s production debounce (got %d)", res.DeliverPeriodicAttempts)
	assert.Equal(t, res.DeliverPeriodicAttempts, res.DeliverSucceeded, "all scheduled deliveries must complete")

	rep := c19driver.BuildReport(res, c19driver.EvalOptions{})
	assert.Contains(t, rep.Workload.ProfileDeviations, "agents=2<50")
	for _, bar := range rep.Bars {
		if bar.Name == c19driver.BarOfferedLoad {
			assert.Contains(t, bar.Observed, "100% of 6", "open-loop schedule must reach 100%% of 6 at 2s debounce:\n%s", c19driver.FormatTable(rep))
		}
	}
}

// Broker /logs RPCs succeeding after drain trigger MUST
// NEVER count as agent replacement work (PostDrainReplacementWork == 0 when no
// agent PTY/probe/deliver work ran after drain).
func TestR3_BrokerRPCsNeverCountAsAgentReplacementWork(t *testing.T) {
	hub := newFakePlumbingHub(t, 0, "")
	agentsFile := writeAgentsFixture(t, 2)

	// Start broker so /logs RPCs succeed, and run c19driver.Run directly with
	// ONLY BrokerRPC (no ControlProbe, no PTYWorker, no Deliver) + an agent
	// session reconnect after drain trigger.
	broker, err := conduittest.StartBroker(conduittest.BrokerOptions{
		HubURL:       hub.server.URL,
		BrokerID:     "brk-ma",
		BrokerSecret: []byte("01234567890123456789012345678901"),
		RPCHandler: conduit.RPCHandlerFunc(func(_ context.Context, req *conduitv1.RpcRequest) *conduitv1.RpcResponse {
			envReq := envelope.RPCToRequest(req)
			return envelope.ResponseToRPC(wsprotocol.NewResponseEnvelope(
				envReq.RequestID, http.StatusOK,
				map[string]string{"Content-Type": "application/json"},
				[]byte(`{"logs":"ok"}`),
			))
		}),
	})
	require.NoError(t, err)
	defer func() { _ = broker.Close() }()
	wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
	require.NoError(t, broker.WaitHealthy(wctx))
	wcancel()

	rawAgents, err := os.ReadFile(agentsFile)
	require.NoError(t, err)
	var targets []c19driver.AgentTarget
	require.NoError(t, json.Unmarshal(rawAgents, &targets))

	res, err := c19driver.Run(context.Background(), c19driver.Config{
		Mode:                 c19driver.ModeBrokerRPC,
		Agents:               targets,
		DefaultHubURL:        hub.server.URL,
		Duration:             1500 * time.Millisecond,
		BrokerRPCContinuous:  true,
		BrokerRPCConcurrency: 4,
		BrokerRPCPacing:      50 * time.Millisecond,
		DrainAfter:           300 * time.Millisecond,
		DrainDeadline:        1 * time.Second,
		BrokerRPC: func(ctx context.Context, _ int) error {
			req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, hub.server.URL+"/api/v1/agents/"+targets[0].AgentID+"/logs?tail=1", nil)
			if rerr != nil {
				return rerr
			}
			resp, derr := http.DefaultClient.Do(req)
			if derr != nil {
				return derr
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("status %d", resp.StatusCode)
			}
			return nil
		},
		OnDrainTrigger: func(_ context.Context) error {
			hub.mu.Lock()
			for _, s := range hub.agentSessions {
				_ = s.Close()
			}
			hub.mu.Unlock()
			return nil
		},
	})
	require.NoError(t, err)
	assert.Greater(t, res.BrokerRPCSucceeded, int64(0), "broker RPCs must succeed")
	assert.Greater(t, res.PostDrainWorkSucceeded, int64(0), "post-drain broker RPCs ran")
	assert.GreaterOrEqual(t, res.SessionReconnections, int64(1), "agents must have re-admitted after drain")
	assert.Equal(t, int64(0), res.PostDrainReplacementWork,
		"broker /logs RPCs must NEVER be credited as agent replacement work")
}

func TestParseFlags_CandidateSHA(t *testing.T) {
	emptyEnv := func(string) string { return "" }
	cfg, err := parseFlags([]string{
		"--mode=phase2",
		"--hub-url=http://lb.test",
		"--agents-file=/tmp/agents.json",
		"--user-token=tok",
		"--candidate-sha=c91627855dbffde889053aa49f3c0f0b5397c7fc",
	}, emptyEnv, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "c91627855dbffde889053aa49f3c0f0b5397c7fc", cfg.CandidateSHA)

	envMap := map[string]string{
		"C19_CANDIDATE_SHA": "abcdef1234567890",
	}
	cfgEnv, err := parseFlags([]string{
		"--mode=phase2",
		"--hub-url=http://lb.test",
		"--agents-file=/tmp/agents.json",
		"--user-token=tok",
	}, func(k string) string { return envMap[k] }, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "abcdef1234567890", cfgEnv.CandidateSHA)
}

// TestPostHubMessageWithDrainRetry verifies all O3/T1 semantics:
//   - live case: 2 drain-window pre-row 503s from verified drained upstream are
//     retried through --hub-url, succeeding with retries counted separately and
//     creating exactly 1 row per intended message;
//   - 503 from surviving hub is NOT retried and returned NonExcused;
//   - 503 outside drain window is NOT retried and returned NonExcused;
//   - exhausted retry budget returns NonExcused (never excused in deliver_errors);
//   - a POST that created a row (error body carries message_id) is NOT retried,
//     preventing duplicate rows.
func TestPostHubMessageWithDrainRetry(t *testing.T) {
	ctx := context.Background()

	t.Run("live_case_two_drain_window_503s_retried_through_hub_url", func(t *testing.T) {
		var calls atomic.Int32
		var rowsCreated atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			if n <= 2 {
				w.Header().Set("X-Cdt-Upstream", "hub-b")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"error":{"code":"unavailable","message":"the server is shutting down; retry shortly"}}`)
				return
			}
			rowsCreated.Add(1)
			w.Header().Set("X-Cdt-Upstream", "hub-a")
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"message_id":"msg-ok-1"}`)
		}))
		defer srv.Close()

		var retries atomic.Int64
		policy := &postDrainRetryPolicy{
			inDrainWindow:           func() bool { return true },
			verifiedDrainedUpstream: "hub-b",
			retryHubURL:             srv.URL,
			retryBudget:             5 * time.Second,
			backoffs:                []time.Duration{time.Millisecond, time.Millisecond},
			onRetry:                 func() { retries.Add(1) },
		}

		id, st, err := postHubMessageWithDrainRetry(ctx, srv.Client(), srv.URL, "tok", "agent-1", "hello", false, policy)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, st)
		assert.Equal(t, "msg-ok-1", id)
		assert.Equal(t, int64(2), retries.Load(), "must count and disclose exactly 2 retries")
		assert.Equal(t, int32(1), rowsCreated.Load(), "must create exactly 1 row")
		assert.Equal(t, int32(3), calls.Load())
	})

	t.Run("503_from_surviving_hub_not_retried_and_not_excused", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("X-Cdt-Upstream", "hub-a") // surviving hub, NOT hub-b
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"code":"unavailable","message":"surviving hub 503"}}`)
		}))
		defer srv.Close()

		var retries atomic.Int64
		policy := &postDrainRetryPolicy{
			inDrainWindow:           func() bool { return true },
			verifiedDrainedUpstream: "hub-b",
			retryHubURL:             srv.URL,
			retryBudget:             5 * time.Second,
			backoffs:                []time.Duration{time.Millisecond},
			onRetry:                 func() { retries.Add(1) },
		}

		_, st, err := postHubMessageWithDrainRetry(ctx, srv.Client(), srv.URL, "tok", "agent-1", "hello", false, policy)
		require.Error(t, err)
		assert.Equal(t, http.StatusServiceUnavailable, st)
		assert.Equal(t, int64(0), retries.Load(), "surviving hub 503 must never be retried")
		assert.Equal(t, int32(1), calls.Load())
		assert.False(t, c19driver.ShouldExcuseServingNodeError(true, err, "hub-b", "hub-b", "hub-b"),
			"surviving hub POST 503 must NEVER be excused even when agent was on drained relay")
	})

	t.Run("503_outside_drain_window_not_retried_and_not_excused", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("X-Cdt-Upstream", "hub-b")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"code":"unavailable","message":"shutting down"}}`)
		}))
		defer srv.Close()

		var retries atomic.Int64
		policy := &postDrainRetryPolicy{
			inDrainWindow:           func() bool { return false },
			verifiedDrainedUpstream: "hub-b",
			retryHubURL:             srv.URL,
			retryBudget:             5 * time.Second,
			backoffs:                []time.Duration{time.Millisecond},
			onRetry:                 func() { retries.Add(1) },
		}

		_, _, err := postHubMessageWithDrainRetry(ctx, srv.Client(), srv.URL, "tok", "agent-1", "hello", false, policy)
		require.Error(t, err)
		assert.Equal(t, int64(0), retries.Load())
		assert.Equal(t, int32(1), calls.Load())
		assert.False(t, c19driver.ShouldExcuseServingNodeError(true, err, "hub-b", "hub-b", "hub-b"))
	})

	t.Run("retries_exhausted_returns_non_excused_error", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("X-Cdt-Upstream", "hub-b")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"code":"unavailable","message":"shutting down"}}`)
		}))
		defer srv.Close()

		var retries atomic.Int64
		curTime := time.Unix(1_700_000_000, 0)
		policy := &postDrainRetryPolicy{
			inDrainWindow:           func() bool { return true },
			verifiedDrainedUpstream: "hub-b",
			retryHubURL:             srv.URL,
			retryBudget:             850 * time.Millisecond,
			backoffs:                []time.Duration{100 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond},
			now:                     func() time.Time { return curTime },
			sleep: func(_ context.Context, d time.Duration) error {
				curTime = curTime.Add(d)
				return nil
			},
			onRetry: func() { retries.Add(1) },
		}

		_, st, err := postHubMessageWithDrainRetry(ctx, srv.Client(), srv.URL, "tok", "agent-1", "hello", false, policy)
		require.Error(t, err)
		assert.Equal(t, http.StatusServiceUnavailable, st)
		assert.Equal(t, int64(3), retries.Load())
		assert.Equal(t, int32(4), calls.Load(), "1 initial attempt + 3 retries within 850ms budget")
		assert.Contains(t, err.Error(), "drain retry budget exhausted")
		assert.False(t, c19driver.ShouldExcuseServingNodeError(true, err, "hub-b", "hub-b", "hub-b"),
			"exhausted drain retries must NEVER be excused")
	})

	t.Run("post_that_created_row_and_errored_must_not_retry_or_duplicate", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("X-Cdt-Upstream", "hub-b")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			// Matches Hub shuttingDownDMError(msgID) shape: row was already
			// persisted before shutdown fired, so error.details.message_id is set.
			_, _ = io.WriteString(w, `{"error":{"code":"unavailable","message":"the server is shutting down; retry shortly","details":{"message_id":"msg-persisted-1"}}}`)
		}))
		defer srv.Close()

		var retries atomic.Int64
		policy := &postDrainRetryPolicy{
			inDrainWindow:           func() bool { return true },
			verifiedDrainedUpstream: "hub-b",
			retryHubURL:             srv.URL,
			retryBudget:             5 * time.Second,
			backoffs:                []time.Duration{time.Millisecond},
			onRetry:                 func() { retries.Add(1) },
		}

		_, st, err := postHubMessageWithDrainRetry(ctx, srv.Client(), srv.URL, "tok", "agent-1", "hello", false, policy)
		require.Error(t, err)
		assert.Equal(t, http.StatusServiceUnavailable, st)
		assert.Equal(t, int64(0), retries.Load(), "post-persist 503 with message_id must NEVER retry")
		assert.Equal(t, int32(1), calls.Load(), "must not issue a second POST that would create a duplicate row")
		assert.False(t, c19driver.ShouldExcuseServingNodeError(true, err, "hub-b", "hub-b", "hub-b"))
	})

	t.Run("lb_stub_draining_for_7s_old_budget_fails_new_budget_succeeds", func(t *testing.T) {
		const lbDetectDelay = 7 * time.Second
		t0 := time.Unix(1_700_000_000, 0)
		var clockMu sync.Mutex
		curTime := t0
		nowFn := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return curTime
		}

		var rowsCreated atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if nowFn().Sub(t0) < lbDetectDelay {
				w.Header().Set("X-Cdt-Upstream", "hub-b")
				// Retry-After: 2 tests both honoring Retry-After and capping at 1s.
				w.Header().Set("Retry-After", "2")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"error":{"code":"unavailable","message":"the server is shutting down; retry shortly"}}`)
				return
			}
			n := rowsCreated.Add(1)
			w.Header().Set("X-Cdt-Upstream", "hub-a")
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"message_id":"msg-after-lb-switch-%d"}`, n)
		}))
		defer srv.Close()

		// 1. Old 850ms budget exhausts before the 7s LB /healthz switch and fails.
		var oldRetries atomic.Int64
		oldPolicy := &postDrainRetryPolicy{
			inDrainWindow:           func() bool { return true },
			verifiedDrainedUpstream: "hub-b",
			retryHubURL:             srv.URL,
			retryBudget:             850 * time.Millisecond,
			maxBackoff:              defaultDrainPOSTRetryMaxBackoff,
			backoffs:                []time.Duration{100 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond},
			now:                     nowFn,
			sleep: func(_ context.Context, d time.Duration) error {
				clockMu.Lock()
				curTime = curTime.Add(d)
				clockMu.Unlock()
				return nil
			},
			onRetry: func() { oldRetries.Add(1) },
		}
		_, st, err := postHubMessageWithDrainRetry(ctx, srv.Client(), srv.URL, "tok", "agent-1", "hello", false, oldPolicy)
		require.Error(t, err)
		assert.Equal(t, http.StatusServiceUnavailable, st)
		assert.Contains(t, err.Error(), "drain retry budget exhausted")
		assert.Equal(t, int32(0), rowsCreated.Load(), "no row should be created before LB switches")
		assert.False(t, c19driver.ShouldExcuseServingNodeError(true, err, "hub-b", "hub-b", "hub-b"))

		// 2. New default budget (12s >= 10s) outlasts the 7s LB switch, honors
		// Retry-After capped at 1s, and creates exactly one delivered row.
		clockMu.Lock()
		curTime = t0
		clockMu.Unlock()
		var trigNS, newRetries atomic.Int64
		trigNS.Store(time.Now().UnixNano())
		cfg := &cliConfig{
			HubURL:                 srv.URL,
			DrainedUpstream:        "hub-b",
			DrainedRelayID:         "hub-b",
			DrainDeadline:          13 * time.Second,
			DrainDeadlineTolerance: 5 * time.Second,
			DrainPOSTRetryBudget:   defaultDrainPOSTRetryBudget,
		}
		newPolicy := buildPostRetryPolicy(cfg, map[string]string{"hub-a": "hub-a", "hub-b": "hub-b"}, &trigNS, &newRetries)
		var sleeps []time.Duration
		newPolicy.now = nowFn
		newPolicy.sleep = func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			clockMu.Lock()
			curTime = curTime.Add(d)
			clockMu.Unlock()
			return nil
		}

		id, st, err := postHubMessageWithDrainRetry(ctx, srv.Client(), srv.URL, "tok", "agent-1", "hello", false, newPolicy)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, st)
		assert.Equal(t, "msg-after-lb-switch-1", id)
		assert.Equal(t, int32(1), rowsCreated.Load(), "must create exactly one row once LB switches")
		assert.Equal(t, int64(7), newRetries.Load(), "7s LB switch with Retry-After:2 capped at 1s takes 7 retries")
		require.Len(t, sleeps, 7)
		for i, d := range sleeps {
			assert.Equal(t, time.Second, d, "sleep %d must honor Retry-After capped at 1s", i)
		}
	})

	t.Run("flag_and_workload_echo_drain_post_retry_budget", func(t *testing.T) {
		emptyEnv := func(string) string { return "" }
		cfgDefault, err := parseFlags([]string{
			"--mode=phase2", "--hub-url=http://h", "--agents-file=a.json", "--user-token=t",
		}, emptyEnv, io.Discard)
		require.NoError(t, err)
		assert.Equal(t, defaultDrainPOSTRetryBudget, cfgDefault.DrainPOSTRetryBudget)
		assert.GreaterOrEqual(t, cfgDefault.DrainPOSTRetryBudget, 10*time.Second)

		cfgCustom, err := parseFlags([]string{
			"--mode=phase2", "--hub-url=http://h", "--agents-file=a.json", "--user-token=t",
			"--drain-post-retry-budget=15s",
		}, emptyEnv, io.Discard)
		require.NoError(t, err)
		assert.Equal(t, 15*time.Second, cfgCustom.DrainPOSTRetryBudget)

		_, err = parseFlags([]string{
			"--mode=phase2", "--hub-url=http://h", "--agents-file=a.json", "--user-token=t",
			"--drain-post-retry-budget=0s",
		}, emptyEnv, io.Discard)
		require.ErrorContains(t, err, "--drain-post-retry-budget must be positive")

		rep := c19driver.BuildReport(&c19driver.Result{Mode: c19driver.ModeDeliver}, c19driver.EvalOptions{
			DrainPOSTRetryBudget: cfgCustom.DrainPOSTRetryBudget,
		})
		assert.Equal(t, int64(15000), rep.Workload.DrainPOSTRetryBudgetMS)
	})

	t.Run("huge_retry_after_clamped_without_overflow", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0)
		for _, huge := range []string{"99999999999999", "99999999999999999999999999"} {
			d, ok := parseRetryAfter(huge, now)
			require.True(t, ok, "huge Retry-After %q must parse", huge)
			assert.Greater(t, d, time.Duration(0), "huge Retry-After %q must not overflow negative", huge)
		}
		for _, neg := range []string{"-1", "-99999999999999999999999999"} {
			_, ok := parseRetryAfter(neg, now)
			assert.False(t, ok, "negative Retry-After %q must be rejected", neg)
		}

		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.Header().Set("X-Cdt-Upstream", "hub-b")
				w.Header().Set("Retry-After", "99999999999999")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"error":{"code":"unavailable","message":"shutting down"}}`)
				return
			}
			w.Header().Set("X-Cdt-Upstream", "hub-a")
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"message_id":"msg-huge-ra-1"}`)
		}))
		defer srv.Close()

		var sleeps []time.Duration
		curTime := now
		policy := &postDrainRetryPolicy{
			inDrainWindow:           func() bool { return true },
			verifiedDrainedUpstream: "hub-b",
			retryHubURL:             srv.URL,
			retryBudget:             defaultDrainPOSTRetryBudget,
			maxBackoff:              defaultDrainPOSTRetryMaxBackoff,
			backoffs:                defaultDrainPOSTRetryBackoffs,
			now:                     func() time.Time { return curTime },
			sleep: func(_ context.Context, d time.Duration) error {
				sleeps = append(sleeps, d)
				curTime = curTime.Add(d)
				return nil
			},
		}

		id, st, err := postHubMessageWithDrainRetry(ctx, srv.Client(), srv.URL, "tok", "agent-1", "hello", false, policy)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, st)
		assert.Equal(t, "msg-huge-ra-1", id)
		require.Len(t, sleeps, 1)
		assert.Greater(t, sleeps[0], time.Duration(0))
		assert.LessOrEqual(t, sleeps[0], defaultDrainPOSTRetryMaxBackoff)
	})
}

// TestBuildPostRetryPolicy_WindowAndVerifiedUpstream pins the production
// buildPostRetryPolicy wiring used by run():
//   - before drain trigger -> 0 retries, NonExcused error;
//   - after drain window (deadline + tolerance) -> 0 retries, NonExcused error (kills M4);
//   - empty or mislabelled upstream_relay_map -> 0 retries, NonExcused error (kills M5);
//   - inside drain window with verified upstream mapping -> retries through --hub-url and succeeds.
func TestBuildPostRetryPolicy_WindowAndVerifiedUpstream(t *testing.T) {
	ctx := context.Background()

	newMockLB := func(t *testing.T) (*httptest.Server, *atomic.Int32) {
		t.Helper()
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.Header().Set("X-Cdt-Upstream", "hub-b")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"error":{"code":"unavailable","message":"the server is shutting down; retry shortly"}}`)
				return
			}
			w.Header().Set("X-Cdt-Upstream", "hub-a")
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"message_id":"msg-retried-1"}`)
		}))
		t.Cleanup(srv.Close)
		return srv, &calls
	}

	verifiedMap := map[string]string{"hub-a": "hub-a", "hub-b": "hub-b"}

	t.Run("before_drain_trigger_no_retry_and_not_excused", func(t *testing.T) {
		srv, calls := newMockLB(t)
		var trigNS, retries atomic.Int64 // trigNS == 0 (drain not triggered)
		cfg := &cliConfig{
			HubURL:                 srv.URL,
			DrainedUpstream:        "hub-b",
			DrainedRelayID:         "hub-b",
			DrainDeadline:          200 * time.Millisecond,
			DrainDeadlineTolerance: 100 * time.Millisecond,
		}
		policy := buildPostRetryPolicy(cfg, verifiedMap, &trigNS, &retries)
		policy.backoffs = []time.Duration{time.Millisecond}

		_, st, err := postHubMessageWithDrainRetry(ctx, srv.Client(), srv.URL, "tok", "agent-1", "hi", false, policy)
		require.Error(t, err)
		assert.Equal(t, http.StatusServiceUnavailable, st)
		assert.Equal(t, int64(0), retries.Load())
		assert.Equal(t, int32(1), calls.Load())
		assert.False(t, c19driver.ShouldExcuseServingNodeError(false, err, "hub-b", "hub-b", "hub-b"))
	})

	t.Run("after_drain_window_expired_no_retry_and_not_excused", func(t *testing.T) {
		srv, calls := newMockLB(t)
		var trigNS, retries atomic.Int64
		// Triggered 500ms ago, window is 200ms + 100ms = 300ms -> outside window.
		trigNS.Store(time.Now().Add(-500 * time.Millisecond).UnixNano())
		cfg := &cliConfig{
			HubURL:                 srv.URL,
			DrainedUpstream:        "hub-b",
			DrainedRelayID:         "hub-b",
			DrainDeadline:          200 * time.Millisecond,
			DrainDeadlineTolerance: 100 * time.Millisecond,
		}
		policy := buildPostRetryPolicy(cfg, verifiedMap, &trigNS, &retries)
		policy.backoffs = []time.Duration{time.Millisecond}

		_, st, err := postHubMessageWithDrainRetry(ctx, srv.Client(), srv.URL, "tok", "agent-1", "hi", false, policy)
		require.Error(t, err)
		assert.Equal(t, http.StatusServiceUnavailable, st)
		assert.Equal(t, int64(0), retries.Load(), "refusal after drain window must never retry")
		assert.Equal(t, int32(1), calls.Load())
		assert.False(t, c19driver.ShouldExcuseServingNodeError(true, err, "hub-b", "hub-b", "hub-b"))
	})

	t.Run("unverified_empty_upstream_map_no_retry_and_not_excused", func(t *testing.T) {
		srv, calls := newMockLB(t)
		var trigNS, retries atomic.Int64
		trigNS.Store(time.Now().UnixNano())
		cfg := &cliConfig{
			HubURL:                 srv.URL,
			DrainedUpstream:        "hub-b",
			DrainedRelayID:         "hub-b",
			DrainDeadline:          2 * time.Second,
			DrainDeadlineTolerance: 1 * time.Second,
		}
		policy := buildPostRetryPolicy(cfg, nil, &trigNS, &retries)
		policy.backoffs = []time.Duration{time.Millisecond}

		_, st, err := postHubMessageWithDrainRetry(ctx, srv.Client(), srv.URL, "tok", "agent-1", "hi", false, policy)
		require.Error(t, err)
		assert.Equal(t, http.StatusServiceUnavailable, st)
		assert.Equal(t, int64(0), retries.Load(), "unverified drained upstream (empty map) must never retry")
		assert.Equal(t, int32(1), calls.Load())
		assert.False(t, c19driver.ShouldExcuseServingNodeError(true, err, "hub-b", "hub-b", ""))
	})

	t.Run("mislabelled_upstream_map_no_retry_and_not_excused", func(t *testing.T) {
		srv, calls := newMockLB(t)
		var trigNS, retries atomic.Int64
		trigNS.Store(time.Now().UnixNano())
		cfg := &cliConfig{
			HubURL:                 srv.URL,
			DrainedUpstream:        "hub-b",
			DrainedRelayID:         "hub-b",
			DrainDeadline:          2 * time.Second,
			DrainDeadlineTolerance: 1 * time.Second,
		}
		mislabelled := map[string]string{"hub-b": "hub-a"}
		policy := buildPostRetryPolicy(cfg, mislabelled, &trigNS, &retries)
		policy.backoffs = []time.Duration{time.Millisecond}

		_, st, err := postHubMessageWithDrainRetry(ctx, srv.Client(), srv.URL, "tok", "agent-1", "hi", false, policy)
		require.Error(t, err)
		assert.Equal(t, http.StatusServiceUnavailable, st)
		assert.Equal(t, int64(0), retries.Load(), "mislabelled drained upstream must never retry")
		assert.Equal(t, int32(1), calls.Load())
		assert.False(t, c19driver.ShouldExcuseServingNodeError(true, err, "hub-b", "hub-b", ""))
	})

	t.Run("inside_window_and_verified_upstream_retries_and_succeeds", func(t *testing.T) {
		srv, calls := newMockLB(t)
		var trigNS, retries atomic.Int64
		trigNS.Store(time.Now().UnixNano())
		cfg := &cliConfig{
			HubURL:                 srv.URL,
			DrainedUpstream:        "hub-b",
			DrainedRelayID:         "hub-b",
			DrainDeadline:          2 * time.Second,
			DrainDeadlineTolerance: 1 * time.Second,
		}
		policy := buildPostRetryPolicy(cfg, verifiedMap, &trigNS, &retries)
		policy.backoffs = []time.Duration{time.Millisecond}

		id, st, err := postHubMessageWithDrainRetry(ctx, srv.Client(), srv.URL, "tok", "agent-1", "hi", false, policy)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, st)
		assert.Equal(t, "msg-retried-1", id)
		assert.Equal(t, int64(1), retries.Load())
		assert.Equal(t, int32(2), calls.Load())
	})
}
