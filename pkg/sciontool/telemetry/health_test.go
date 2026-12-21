/*
Copyright 2026 The Scion Authors.
*/

package telemetry

// Tests for in-process telemetry diagnostics, usage-source settlement, and
// Hub meter_health supported_signals / schema_drift helpers (health.go).

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricpb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const stubUsageScope = "stub.scope"

type stubLogRule struct{}

func (stubLogRule) Harness() string { return "stub" }

func (stubLogRule) MatchLog(_, eventName string, _ *logspb.LogRecord) (usageIncrement, bool, error) {
	switch eventName {
	case "usage.ok":
		return usageIncrement{Status: "success", Calls: 1, Tokens: map[string]int64{"input": 3}}, true, nil
	case "usage.empty":
		return usageIncrement{}, true, nil
	case "usage.bad":
		return usageIncrement{Status: "success", Calls: 1}, true, errors.New("malformed token field")
	}
	return usageIncrement{}, false, nil
}

type stubMetricRule struct {
	increments []usageIncrement
	err        error
}

func (stubMetricRule) Harness() string { return "stub" }
func (stubMetricRule) MatchLog(string, string, *logspb.LogRecord) (usageIncrement, bool, error) {
	return usageIncrement{}, false, nil
}
func (r stubMetricRule) DeriveBatch(*metricpb.ResourceMetrics) ([]usageIncrement, map[string]bool, error) {
	return r.increments, map[string]bool{"stub.metric": true}, r.err
}

func namedRecord(name string, timeNanos uint64) *logspb.LogRecord {
	r := &logspb.LogRecord{TimeUnixNano: timeNanos}
	if name != "" {
		r.Attributes = []*commonpb.KeyValue{kvs("event.name", name)}
	}
	return r
}

func TestUsageDiagnosticsPopulations(t *testing.T) {
	d := bareUsageDeriver(stubLogRule{}, stubMetricRule{
		increments: []usageIncrement{
			{Status: "success", Calls: 1, dedupeKey: "a"},
			{dedupeKey: "zero"},
			{Status: "success", Calls: 1, dedupeKey: "a"},
		},
		err: errors.New("one malformed point"),
	})
	logs := []*logspb.ResourceLogs{{
		Resource: nil,
		ScopeLogs: []*logspb.ScopeLogs{{Scope: &commonpb.InstrumentationScope{Name: stubUsageScope}, LogRecords: []*logspb.LogRecord{
			namedRecord("tool_result", 1),
			namedRecord("user_prompt", 1),
			namedRecord("", 1),
			namedRecord("usage.ok", 10),
			namedRecord("usage.ok", 10),
			namedRecord("usage.ok", 20),
			namedRecord("usage.empty", 1),
			namedRecord("usage.bad", 30),
		}}},
	}}
	feed(d, logs)
	d.observeMetricBatch(context.Background(), d.rules[1].(metricBatchDeriver), &metricpb.ResourceMetrics{}, map[string]bool{})

	got := d.Diagnostics()
	want := UsageDiagnostics{
		Derived: 3 + 1, Duplicate: 1 + 1, Malformed: 1 + 1,
		LogRecordsReceived: 8, LogRecordsRecognized: 5, LogRecordsMalformed: 1,
		MetricBatchesReceived: 1, MetricBatchesMalformed: 1, MetricIncrements: 3,
		Ignored: 1 + 1,
	}
	if got != want {
		t.Fatalf("diagnostics\n got %+v\nwant %+v", got, want)
	}
	if obs := got.LogRecordsRecognized + got.MetricIncrements; obs != got.Ignored+got.Duplicate+got.Derived {
		t.Fatalf("observations %d != ignored+duplicate+derived %d", obs, got.Ignored+got.Duplicate+got.Derived)
	}
}

func TestUsageDiagnosticsHarnessVersion(t *testing.T) {
	d := bareUsageDeriver(claudeUsageRule{})
	res := []*commonpb.KeyValue{kvs("service.version", "2.1.0")}
	feed(d, []*logspb.ResourceLogs{{
		Resource:  nil,
		ScopeLogs: []*logspb.ScopeLogs{{Scope: &commonpb.InstrumentationScope{Name: claudeUsageScope}, LogRecords: []*logspb.LogRecord{namedRecord("tool_result", 1)}}},
	}})
	if v := d.Diagnostics().HarnessVersion; v != "" {
		t.Fatalf("version from a non-usage frame: %q", v)
	}
	d.observeRecord(context.Background(), claudeUsageScope, res, claudeRecord("req_011CUabcdefghijklmnopq", "1", 5, fullClaudeTokens))
	if v := d.Diagnostics().HarnessVersion; v != "2.1.0" {
		t.Fatalf("HarnessVersion = %q", v)
	}
}

func TestExportRetriesCounted(t *testing.T) {
	calls := 0
	logClient := &mockLogClient{exportFunc: func(context.Context, *collogspb.ExportLogsServiceRequest, ...grpc.CallOption) (*collogspb.ExportLogsServiceResponse, error) {
		calls++
		if calls < 3 {
			return nil, status.Error(codes.Unavailable, "try again")
		}
		return &collogspb.ExportLogsServiceResponse{}, nil
	}}
	metricCalls := 0
	metricClient := &mockMetricClient{exportFunc: func(context.Context, *colmetricpb.ExportMetricsServiceRequest, ...grpc.CallOption) (*colmetricpb.ExportMetricsServiceResponse, error) {
		metricCalls++
		if metricCalls == 1 {
			return nil, status.Error(codes.Unavailable, "try again")
		}
		return &colmetricpb.ExportMetricsServiceResponse{}, nil
	}}
	p := newTestPipelineWithExporter(nil, metricClient, logClient)
	p.retryConfig = fastRetryConfig()
	if err := p.handleLogs(context.Background(), []*logspb.ResourceLogs{{ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{{}}}}}}); err != nil {
		t.Fatal(err)
	}
	logsDiag := p.Diagnostics()["logs"]
	if logsDiag.Attempts != 3 || logsDiag.Retries != 2 || logsDiag.Failed != 0 || logsDiag.Delivered != 1 {
		t.Fatalf("logs diagnostics %+v, want attempts 3 retries 2 failed 0 delivered 1", logsDiag)
	}

	input := []*metricpb.ResourceMetrics{testMetricResource("native", "scope", "", "", testNumber("safe", metricpb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE, 1, 2, 1))}
	if err := p.handleMetrics(context.Background(), input); err != nil {
		t.Fatal(err)
	}
	if p.flushMetricBuffer(context.Background(), true) {
		t.Fatal("first flush should fail")
	}
	if !p.flushMetricBuffer(context.Background(), true) {
		t.Fatal("second flush should deliver")
	}
	m := p.Diagnostics()["metrics"]
	if m.Attempts != 2 || m.Failed != 1 || m.Retries != 1 || m.Delivered != 1 || m.Accepted != 1 {
		t.Fatalf("metric diagnostics %+v, want attempts 2 failed 1 retries 1 delivered 1", m)
	}
}

func TestMetricRejectReasonsExposed(t *testing.T) {
	p := newTestPipelineWithExporter(nil, &mockMetricClient{exportFunc: func(context.Context, *colmetricpb.ExportMetricsServiceRequest, ...grpc.CallOption) (*colmetricpb.ExportMetricsServiceResponse, error) {
		return &colmetricpb.ExportMetricsServiceResponse{}, nil
	}}, nil)
	p.ensureMetricStreamsLocked()
	p.metricStreams.rejected["b reason"] = 1
	p.metricStreams.rejected["a reason"] = 3
	p.metricStreams.rejected["c reason"] = 3
	if got := p.metricRejectReasons(2); got != `{"a reason":3,"c reason":3}` {
		t.Fatalf("reasons = %s", got)
	}
}

func TestCountingSendRetries(t *testing.T) {
	fail := true
	c := newCountingBatchSend(func(context.Context, [][]byte) (BatchSendOutcome, error) {
		if fail {
			return BatchSendOutcome{}, errors.New("down")
		}
		return BatchSendOutcome{}, nil
	})
	ctx := context.Background()
	_, _ = c.SendBatch(ctx, [][]byte{[]byte("a")}) // first attempt, fails
	_, _ = c.SendBatch(ctx, [][]byte{[]byte("a")}) // retry 1, fails
	fail = false
	_, _ = c.SendBatch(ctx, [][]byte{[]byte("a")}) // retry 2, succeeds
	_, _ = c.SendBatch(ctx, [][]byte{[]byte("b")}) // new batch
	_, _ = c.SendBatch(ctx, [][]byte{[]byte("b")}) // resend after success is not a retry
	if got := c.Retries(); got != 2 {
		t.Fatalf("retries = %d, want 2", got)
	}
	var nilSend *countingSend
	if nilSend.Retries() != 0 {
		t.Fatal("nil countingSend")
	}
}

func TestResolveUsageSelection(t *testing.T) {
	env := func(m map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
	}
	cases := []struct {
		name    string
		env     map[string]string
		overlay map[string]string
		want    UsageSourceSelection
	}{
		{"runtime env wins even empty", map[string]string{"SCION_USAGE_SOURCE": ""}, map[string]string{"SCION_USAGE_SOURCE": "native"},
			UsageSourceSelection{Settled: true, Source: "", Origin: telemetrycontract.UsageSourceOriginRuntimeEnv, NativePolicy: "enabled"}},
		{"overlay", nil, map[string]string{"SCION_USAGE_SOURCE": "hooks"},
			UsageSourceSelection{Settled: true, Source: "hooks", Origin: telemetrycontract.UsageSourceOriginOverlay, NativePolicy: "enabled"}},
		{"unset", nil, nil,
			UsageSourceSelection{Settled: true, Origin: telemetrycontract.UsageSourceOriginUnset, NativePolicy: "enabled"}},
	}
	for _, c := range cases {
		if got := resolveUsageSelection(env(c.env), c.overlay, "enabled"); got != c.want {
			t.Errorf("%s: got %+v want %+v", c.name, got, c.want)
		}
	}
}

func TestOfferedEventsEqualDerivedPlusDuplicate(t *testing.T) {
	setAnalyticsEnv(t, "claude")
	d, o := analyticsDeriver(t, filepath.Join(t.TempDir(), "ob"), claudeUsageRule{})
	rid := "req_011CUabcdefghijklmnopq"
	feed(d, claudeLogs(
		claudeRecord(rid, "1", 10, fullClaudeTokens),
		claudeRecord(rid, "1", 10, fullClaudeTokens),
		claudeRecord("", "2", 20, fullClaudeTokens),
		claudeRecord("", "2", 20, fullClaudeTokens),
		namedRecord("tool_result", 30),
	))
	diag := d.Diagnostics()
	s := o.Stats()
	offered := s.Appended + s.CertainDuplicates + s.Overflow + s.AppendFailed + d.analytics.DroppedNoIdentity()
	if diag.Derived != 2 || diag.Duplicate != 2 || offered != diag.Derived+diag.Duplicate {
		t.Fatalf("derived %d duplicate %d offered %d (appended %d certain dup %d)", diag.Derived, diag.Duplicate, offered, s.Appended, s.CertainDuplicates)
	}
	if s.Appended != 3 || s.CertainDuplicates != 1 {
		t.Fatalf("appended %d certain duplicates %d, want 3 and 1", s.Appended, s.CertainDuplicates)
	}
}

func TestAnalyticsStatsFailureReported(t *testing.T) {
	setAnalyticsEnv(t, "claude")
	dir := filepath.Join(t.TempDir(), "ob")
	o, err := OpenAnalyticsOutbox(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cursor"), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := analyticsHandles{native: NewUsageAnalytics(o, telemetrycontract.UsageSourceNative)}.counters(time.Now())
	if !c.StatsFailed || c.PendingBytes != 0 {
		t.Fatalf("stats failed %v pending %d", c.StatsFailed, c.PendingBytes)
	}
}

func TestUsageMalformedCountersRaceFree(t *testing.T) {
	d := bareUsageDeriver(stubLogRule{}, stubMetricRule{err: errors.New("bad point")})
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			d.observeMetricBatch(context.Background(), d.rules[1].(metricBatchDeriver), &metricpb.ResourceMetrics{}, map[string]bool{})
			d.observe(context.Background(), stubUsageScope, namedRecord("usage.bad", uint64(i+1)))
		}
	}()
	go func() {
		defer wg.Done()
		<-time.After(100 * time.Millisecond)
		close(stop)
	}()
	for i := 0; i < 2000; i++ {
		diag := d.Diagnostics()
		if diag.LogRecordsMalformed < 0 || diag.MetricBatchesMalformed < 0 {
			t.Fatalf("snapshot %d negative malformed count: %+v", i, diag)
		}
	}
	wg.Wait()
	diag := d.Diagnostics()
	if diag.LogRecordsMalformed+diag.MetricBatchesMalformed != diag.Malformed {
		t.Fatalf("quiescent: log %d + metric %d != malformed %d", diag.LogRecordsMalformed, diag.MetricBatchesMalformed, diag.Malformed)
	}
}

func TestAnalyticsHeldReported(t *testing.T) {
	setAnalyticsEnv(t, "claude")
	dir := filepath.Join(t.TempDir(), "ob")
	o, err := OpenAnalyticsOutbox(dir)
	if err != nil {
		t.Fatal(err)
	}
	h := analyticsHandles{native: NewUsageAnalytics(o, telemetrycontract.UsageSourceNative)}
	if c := h.counters(time.Now()); c.Held || c.StatsFailed {
		t.Fatalf("healthy outbox: held %v stats_failed %v", c.Held, c.StatsFailed)
	}
	o.crashAt = "intent"
	_, _ = o.AppendUsage(draftUsage(telemetrycontract.SourceIdentityComposite, "cmp1:held", 1))
	o.crashAt = ""
	c := h.counters(time.Now())
	if !c.Held {
		t.Fatal("intent on disk must report held")
	}
}

func TestRetainedMatchesOutbox(t *testing.T) {
	setAnalyticsEnv(t, "claude")
	o, err := OpenAnalyticsOutbox(filepath.Join(t.TempDir(), "ob"))
	if err != nil {
		t.Fatal(err)
	}
	native := NewUsageAnalytics(o, telemetrycontract.UsageSourceNative)
	obs := claudeObservation("api_request", claudeRecord("req_011CUabcdefghijklmnopq", "1", 5, fullClaudeTokens).Attributes)
	obs.Identity, obs.SourceEventID, obs.SourceKind, obs.Status, obs.Calls = telemetrycontract.SourceIdentityComposite, "cmp1:cc", "claude.api_request", "success", 1
	if _, err := native.Record(obs); err != nil {
		t.Fatal(err)
	}
	if err := o.deadLetter([]byte(`{"x":1}`)); err != nil {
		t.Fatal(err)
	}
	c := analyticsHandles{native: native}.counters(time.Now())
	ledger, err := o.LedgerSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if c.StatsFailed || c.RetainedBytes != ledger.RetainedBytes || c.PendingBytes != ledger.PendingBytes || c.PendingBytes == 0 {
		t.Fatalf("retained %d/%d pending %d/%d failed %v", c.RetainedBytes, ledger.RetainedBytes, c.PendingBytes, ledger.PendingBytes, c.StatsFailed)
	}
	if c.RetainedBytes <= c.PendingBytes {
		t.Fatalf("retained %d must exceed pending %d by the dead-lettered line", c.RetainedBytes, c.PendingBytes)
	}
}

func TestAnalyticsCountersNilOutbox(t *testing.T) {
	setAnalyticsEnv(t, "claude")
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	lazy := NewLazyUsageAnalytics(filepath.Join(blocker, "ob"), nil, telemetrycontract.UsageSourceHooks)
	c := analyticsHandles{native: lazy}.counters(time.Now())
	if !c.StatsFailed {
		t.Fatal("unavailable outbox must report stats_failed")
	}
}

func TestAnalyticsLedgerLockTimeoutIsStatsFailure(t *testing.T) {
	setAnalyticsEnv(t, "claude")
	o := testOutbox(t)
	holdOutboxLock(t, o.Dir())
	o.lockWait = 50 * time.Millisecond
	c := analyticsHandles{native: NewUsageAnalytics(o, telemetrycontract.UsageSourceNative)}.counters(time.Now())
	if !c.StatsFailed {
		t.Fatal("a lock timeout must be a stats failure")
	}
}

func TestAnalyticsDiagnosticsDisabledWithFailingProducer(t *testing.T) {
	setAnalyticsEnv(t, "claude")
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	handles := analyticsHandles{
		native:         NewLazyUsageAnalytics(filepath.Join(blocker, "ob"), nil, telemetrycontract.UsageSourceNative),
		disabledReason: telemetrycontract.AnalyticsDisabledOutboxUnavailable,
	}
	p := NewWithConfig(&Config{Enabled: true})
	p.health.analyticsHandles = handles
	if _, ok, reason := p.AnalyticsDiagnostics(); ok || reason != telemetrycontract.AnalyticsDisabledOutboxUnavailable {
		t.Fatalf("ok %v reason %q", ok, reason)
	}
}

func TestDegradedSnapshotNeverWaitsOnOutboxLock(t *testing.T) {
	setAnalyticsEnv(t, "claude")
	o := testOutbox(t)
	p := NewWithConfig(&Config{Enabled: true})
	p.health.analyticsHandles = analyticsHandles{native: NewUsageAnalytics(o, telemetrycontract.UsageSourceNative), send: newCountingBatchSend(nil)}
	release := holdOutboxLock(t, o.Dir())

	periodicDone := make(chan struct{})
	p.diagnosticLast = time.Now().Add(-2 * diagnosticSnapshotInterval)
	go func() {
		defer close(periodicDone)
		p.logDeliverySnapshotDisk(false, true)
	}()
	time.Sleep(50 * time.Millisecond)

	start := time.Now()
	p.markDeliveryDegraded()
	p.diagnosticMu.Lock()
	p.diagnosticLast = time.Now().Add(-2 * diagnosticSnapshotInterval)
	p.diagnosticMu.Unlock()
	p.markDeliveryDegraded()
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("degraded snapshots took %s with the outbox lock held; they must not read the ledger", d)
	}
	select {
	case <-periodicDone:
		t.Fatal("the periodic snapshot finished early; the overlap was not exercised")
	default:
	}
	release()
	<-periodicDone
}

func TestSupportedUsageSignals_DegradesOnSchemaDrift(t *testing.T) {
	t.Setenv("SCION_HARNESS", "antigravity")
	t.Setenv("SCION_USAGE_SOURCE", "")
	_ = os.Unsetenv("SCION_USAGE_SOURCE")

	p := NewWithConfig(&Config{Enabled: true})
	p.SettleUsageSource(map[string]string{"SCION_USAGE_SOURCE": telemetrycontract.UsageSourceSQLiteNative}, "")

	wantFull := []string{"calls", "input", "output", "cache_read", "cache_write", "reasoning"}
	if got := p.supportedUsageSignals(); !reflect.DeepEqual(got, wantFull) {
		t.Fatalf("before drift: supportedUsageSignals() = %v, want %v", got, wantFull)
	}

	p.driftLatched.Store(true)
	wantDegraded := []string{"calls"}
	if got := p.supportedUsageSignals(); !reflect.DeepEqual(got, wantDegraded) {
		t.Fatalf("after drift: supportedUsageSignals() = %v, want %v", got, wantDegraded)
	}
}
