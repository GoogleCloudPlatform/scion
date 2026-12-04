/*
Copyright 2026 The Scion Authors.
*/

package telemetry

import (
	"context"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/logging"
	lp "cloud.google.com/go/logging/apiv2/loggingpb"
	otellog "go.opentelemetry.io/otel/log"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/api/option"
	mr "google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type slowCloudTraceServer struct {
	coltracepb.UnimplementedTraceServiceServer
	delay time.Duration
	mu    sync.Mutex
	spans int
}

func (s *slowCloudTraceServer) Export(ctx context.Context, req *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	timer := time.NewTimer(s.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	s.mu.Lock()
	s.spans += int(countSpans(req.ResourceSpans))
	s.mu.Unlock()
	return &coltracepb.ExportTraceServiceResponse{}, nil
}

type slowCloudLogsServer struct {
	collogspb.UnimplementedLogsServiceServer
	delay time.Duration
	mu    sync.Mutex
	logs  int
}

func (s *slowCloudLogsServer) Export(ctx context.Context, req *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error) {
	timer := time.NewTimer(s.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	s.mu.Lock()
	s.logs += int(countLogs(req.ResourceLogs))
	s.mu.Unlock()
	return &collogspb.ExportLogsServiceResponse{}, nil
}

type noopCloudMetricsServer struct {
	colmetricpb.UnimplementedMetricsServiceServer
}

func (s *noopCloudMetricsServer) Export(_ context.Context, _ *colmetricpb.ExportMetricsServiceRequest) (*colmetricpb.ExportMetricsServiceResponse, error) {
	return &colmetricpb.ExportMetricsServiceResponse{}, nil
}

// TestHookExportSurvivesSlowCloudExporter verifies that short-lived hook
// providers (bounded by HookExportTimeout = 250ms with retries disabled)
// succeed promptly over loopback even when every remote cloud trace/log RPC
// takes far longer than HookExportTimeout, and that Pipeline.Stop drains the
// accepted spans and logs cleanly without cancellation.
func TestHookExportSurvivesSlowCloudExporter(t *testing.T) {
	t.Setenv("SCION_USAGE_SOURCE", "")

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// Each backend RPC takes 1s, well past HookExportTimeout, so a hook that
	// waited for cloud export could not finish all three loopback operations
	// (span.End + Emit + Shutdown) before the backend replies.
	delay := time.Second
	traceBackend := &slowCloudTraceServer{delay: delay}
	logBackend := &slowCloudLogsServer{delay: delay}
	srv := grpc.NewServer()
	coltracepb.RegisterTraceServiceServer(srv, traceBackend)
	collogspb.RegisterLogsServiceServer(srv, logBackend)
	colmetricpb.RegisterMetricsServiceServer(srv, &noopCloudMetricsServer{})
	go func() { _ = srv.Serve(listener) }()
	defer srv.Stop()
	defer func() { _ = listener.Close() }()

	cfg := &Config{
		Enabled:      true,
		CloudEnabled: true,
		Endpoint:     listener.Addr().String(),
		Protocol:     "grpc",
		Insecure:     true,
		GRPCPort:     0,
		HTTPPort:     0,
	}
	p := NewWithConfig(cfg)
	if err := p.Start(context.Background()); err != nil {
		t.Fatalf("Pipeline.Start: %v", err)
	}
	// Stop is idempotent: this only unwinds workers when a check below fails.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = p.Stop(ctx)
	})

	hookProviders, err := NewHookProviders(context.Background(), p.Config())
	if err != nil {
		t.Fatalf("NewHookProviders: %v", err)
	}

	start := time.Now()
	_, span := hookProviders.TracerProvider.Tracer("hook.test").Start(context.Background(), "agent.tool.result")
	span.End()
	var rec otellog.Record
	rec.SetEventName("agent.tool.result")
	hookProviders.LoggerProvider.Logger("hook.test").Emit(context.Background(), rec)
	hookShutdownCtx, hookCancel := context.WithTimeout(context.Background(), HookShutdownTimeout)
	defer hookCancel()
	if err := hookProviders.Shutdown(hookShutdownCtx); err != nil {
		t.Fatalf("hookProviders.Shutdown: %v", err)
	}
	hookDuration := time.Since(start)

	// A successful hook Shutdown means every loopback export was acknowledged
	// within HookExportTimeout; finishing before a single backend RPC could
	// complete shows intake never waited on cloud export.
	if hookDuration >= delay {
		t.Fatalf("hook loopback export took %v (>= backend delay %v); intake blocked on slow cloud export", hookDuration, delay)
	}

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer stopCancel()
	if err := p.Stop(stopCtx); err != nil {
		t.Fatalf("Pipeline.Stop: %v; diagnostics=%+v", err, p.Diagnostics())
	}
	if depth := p.QueueDepth(); depth != (QueueDepth{}) {
		t.Fatalf("residual queue depth after Stop: %+v", depth)
	}

	d := p.Diagnostics()
	if got := d["spans"]; got.Accepted != 1 || got.Delivered != 1 || got.Canceled != 0 || got.Unconfirmed != 0 {
		t.Fatalf("spans diagnostics = %+v, want Accepted=1 Delivered=1 Canceled=0 Unconfirmed=0", got)
	}
	if got := d["logs"]; got.Accepted != 1 || got.Delivered != 1 || got.Canceled != 0 || got.Unconfirmed != 0 {
		t.Fatalf("logs diagnostics = %+v, want Accepted=1 Delivered=1 Canceled=0 Unconfirmed=0", got)
	}

	traceBackend.mu.Lock()
	gotSpans := traceBackend.spans
	traceBackend.mu.Unlock()
	logBackend.mu.Lock()
	gotLogs := logBackend.logs
	logBackend.mu.Unlock()
	if gotSpans != 1 || gotLogs != 1 {
		t.Fatalf("backend received spans=%d logs=%d, want 1 and 1", gotSpans, gotLogs)
	}
}

type slowSDKTraceExporter struct {
	delay time.Duration
	count atomic.Int64
}

func (e *slowSDKTraceExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	timer := time.NewTimer(e.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return ctx.Err()
	}
	e.count.Add(int64(len(spans)))
	return nil
}

func (e *slowSDKTraceExporter) Shutdown(context.Context) error { return nil }

type slowGCPLoggingServer struct {
	lp.UnimplementedLoggingServiceV2Server
	delay   time.Duration
	entries atomic.Int64
}

func (s *slowGCPLoggingServer) WriteLogEntries(ctx context.Context, req *lp.WriteLogEntriesRequest) (*lp.WriteLogEntriesResponse, error) {
	timer := time.NewTimer(s.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	for _, entry := range req.Entries {
		// Skip the Cloud Logging Go SDK's automatic one-time diagnostic-log entry.
		if entry.GetJsonPayload().GetFields()["event.name"].GetStringValue() == "agent.tool.result" {
			s.entries.Add(1)
		}
	}
	return &lp.WriteLogEntriesResponse{}, nil
}

// TestSlowGCPExporterDoesNotCancelHookCtx exercises the real GCPExporter
// (Cloud Trace SpanExporter + Cloud Logging SDK with logSlot serialization)
// behind the loopback OTLP gRPC receiver with concurrent 250ms hook deadlines.
func TestSlowGCPExporterDoesNotCancelHookCtx(t *testing.T) {
	t.Setenv("SCION_USAGE_SOURCE", "")

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	delay := time.Second // every Cloud Trace/Logging RPC far exceeds HookExportTimeout
	fakeLogging := &slowGCPLoggingServer{delay: delay}
	srv := grpc.NewServer()
	lp.RegisterLoggingServiceV2Server(srv, fakeLogging)
	go func() { _ = srv.Serve(listener) }()
	defer srv.Stop()
	defer func() { _ = listener.Close() }()

	logConn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logConn.Close() }()

	baseCtx, baseCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer baseCancel()
	logClient, err := logging.NewClient(baseCtx, "async-test-project", option.WithGRPCConn(logConn))
	if err != nil {
		t.Fatal(err)
	}
	logger := logClient.Logger(
		"async-test-log",
		logging.CommonResource(&mr.MonitoredResource{Type: "global", Labels: map[string]string{"project_id": "async-test-project"}}),
		logging.ContextFunc(func() (context.Context, func()) { return context.WithTimeout(baseCtx, 5*time.Second) }),
	)

	slowTrace := &slowSDKTraceExporter{delay: delay}
	gcpExp := &GCPExporter{
		traceExporter: slowTrace,
		logClient:     logClient,
		logger:        logger,
		projectID:     "async-test-project",
	}

	p := NewWithConfig(&Config{Enabled: true, CloudEnabled: true, CloudProvider: "gcp", ProjectID: "async-test-project", GRPCPort: 0, HTTPPort: 0})
	p.exporter = &CloudExporter{gcpExporter: gcpExp}
	p.startAsyncExporters()
	p.receiver = NewReceiver(p.config, p.acceptSpans, WithMetricHandler(p.acceptMetrics), WithLogHandler(p.acceptLogs))
	if err := p.receiver.Start(baseCtx); err != nil {
		p.drainAsyncExports(baseCtx)
		t.Fatalf("receiver.Start: %v", err)
	}
	p.running = true
	// Stop is idempotent: this only unwinds workers when a check below fails.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = p.Stop(ctx)
	})

	conn, err := grpc.NewClient(p.receiver.grpcListenAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	traceClient := coltracepb.NewTraceServiceClient(conn)
	logsClient := collogspb.NewLogsServiceClient(conn)

	// Send two concurrent hook-bounded (250ms) span + log exports to exercise
	// both slow Cloud Trace/Logging RPCs and GCPExporter.logSlot serialization.
	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	for i := 0; i < 2; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), HookExportTimeout)
			defer cancel()
			_, err := traceClient.Export(ctx, &coltracepb.ExportTraceServiceRequest{
				ResourceSpans: []*tracepb.ResourceSpans{{
					ScopeSpans: []*tracepb.ScopeSpans{{
						Spans: []*tracepb.Span{{
							Name:    "agent.tool.result",
							TraceId: []byte("1234567890123456"),
							SpanId:  []byte("12345678"),
						}},
					}},
				}},
			})
			if err != nil {
				errCh <- err
			}
		}()
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), HookExportTimeout)
			defer cancel()
			_, err := logsClient.Export(ctx, &collogspb.ExportLogsServiceRequest{
				ResourceLogs: []*logspb.ResourceLogs{{
					ScopeLogs: []*logspb.ScopeLogs{{
						LogRecords: []*logspb.LogRecord{{EventName: "agent.tool.result"}},
					}},
				}},
			})
			if err != nil {
				errCh <- err
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("hook-bounded loopback export failed: %v", err)
	}

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer stopCancel()
	if err := p.Stop(stopCtx); err != nil {
		t.Fatalf("Pipeline.Stop: %v; diagnostics=%+v", err, p.Diagnostics())
	}
	if depth := p.QueueDepth(); depth != (QueueDepth{}) {
		t.Fatalf("residual queue depth after Stop: %+v", depth)
	}
	if got := p.Diagnostics()["spans"]; got.Accepted != 2 || got.Delivered != 2 || got.Canceled != 0 || got.Unconfirmed != 0 {
		t.Fatalf("spans diagnostics = %+v, want Accepted=2 Delivered=2 Canceled=0 Unconfirmed=0", got)
	}
	if got := p.Diagnostics()["logs"]; got.Accepted != 2 || got.Delivered != 2 || got.Canceled != 0 || got.Unconfirmed != 0 {
		t.Fatalf("logs diagnostics = %+v, want Accepted=2 Delivered=2 Canceled=0 Unconfirmed=0", got)
	}
	if slowTrace.count.Load() != 2 || fakeLogging.entries.Load() != 2 {
		t.Fatalf("GCP backends received spans=%d logs=%d, want 2 and 2", slowTrace.count.Load(), fakeLogging.entries.Load())
	}
}

// TestAsyncExportQueueBackpressureRejectsOverload verifies that when the
// bounded async export queue fills while the cloud backend is stalled, intake
// rejects excess batches immediately with ResourceExhausted + RetryInfo without
// leaking admission budget, and drains all accepted items on Stop.
func TestAsyncExportQueueBackpressureRejectsOverload(t *testing.T) {
	spanStarted := make(chan struct{})
	spanRelease := make(chan struct{})
	logStarted := make(chan struct{})
	logRelease := make(chan struct{})
	var spanOnce, logOnce sync.Once

	p := NewWithConfig(&Config{Enabled: true, CloudEnabled: true})
	p.asyncExportQueueCap = 3 // per-signal entry cap, counting the batch in flight
	p.running = true
	p.exporter = &CloudExporter{
		grpcClient: &mockTraceClient{exportFunc: func(ctx context.Context, _ *coltracepb.ExportTraceServiceRequest, _ ...grpc.CallOption) (*coltracepb.ExportTraceServiceResponse, error) {
			spanOnce.Do(func() { close(spanStarted) })
			select {
			case <-spanRelease:
				return &coltracepb.ExportTraceServiceResponse{}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}},
		logClient: &mockLogClient{exportFunc: func(ctx context.Context, _ *collogspb.ExportLogsServiceRequest, _ ...grpc.CallOption) (*collogspb.ExportLogsServiceResponse, error) {
			logOnce.Do(func() { close(logStarted) })
			select {
			case <-logRelease:
				return &collogspb.ExportLogsServiceResponse{}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}},
	}
	p.startAsyncExporters()

	spanBatch := []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{Name: "safe"}}}}}}
	logBatch := []*logspb.ResourceLogs{{ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{{EventName: "safe"}}}}}}

	// 1st batch enters worker and blocks in exporter.
	if err := p.handleSpans(context.Background(), spanBatch); err != nil {
		t.Fatalf("first span batch: %v", err)
	}
	if err := p.handleLogs(context.Background(), logBatch); err != nil {
		t.Fatalf("first log batch: %v", err)
	}
	select {
	case <-spanStarted:
	case <-time.After(time.Second):
		t.Fatal("span worker did not start export")
	}
	select {
	case <-logStarted:
	case <-time.After(time.Second):
		t.Fatal("log worker did not start export")
	}

	// 2nd and 3rd batches fill the queue's 3-entry share.
	for i := 0; i < 2; i++ {
		if err := p.handleSpans(context.Background(), spanBatch); err != nil {
			t.Fatalf("queued span batch %d: %v", i, err)
		}
		if err := p.handleLogs(context.Background(), logBatch); err != nil {
			t.Fatalf("queued log batch %d: %v", i, err)
		}
	}

	// 4th batch must be rejected immediately with transient overload + RetryInfo.
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"spans", p.handleSpans(context.Background(), spanBatch)},
		{"logs", p.handleLogs(context.Background(), logBatch)},
	} {
		if status.Code(tc.err) != codes.ResourceExhausted {
			t.Fatalf("%s overflow error = %v, want ResourceExhausted", tc.name, tc.err)
		}
		st, _ := status.FromError(tc.err)
		hasRetryInfo := false
		for _, detail := range st.Details() {
			if _, ok := detail.(*errdetails.RetryInfo); ok {
				hasRetryInfo = true
			}
		}
		if !hasRetryInfo {
			t.Fatalf("%s overflow error lacks RetryInfo: %v", tc.name, tc.err)
		}
	}

	if depth := p.QueueDepth(); depth.Entries != 6 || depth.Records != 6 {
		t.Fatalf("saturated queue depth = %+v, want 6 entries / 6 records (3 spans + 3 logs)", depth)
	}

	close(spanRelease)
	close(logRelease)

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer stopCancel()
	if err := p.Stop(stopCtx); err != nil {
		t.Fatalf("Pipeline.Stop: %v", err)
	}
	if depth := p.QueueDepth(); depth != (QueueDepth{}) {
		t.Fatalf("residual queue depth after Stop: %+v", depth)
	}
	for _, signal := range []string{"spans", "logs"} {
		got := p.Diagnostics()[signal]
		if got.Accepted != 3 || got.Queued != 3 || got.Delivered != 3 || got.Rejected != 1 || got.Unconfirmed != 0 {
			t.Fatalf("%s diagnostics = %+v, want Accepted=3 Queued=3 Delivered=3 Rejected=1 Unconfirmed=0", signal, got)
		}
	}
}

// TestAsyncExportStopCancelsUnexportedItemsAtDeadline verifies that Pipeline.Stop
// bounds draining of stalled async exports by its context deadline, unwinds all
// worker goroutines cleanly, releases admission budget, and reports unconfirmed
// canceled records.
func TestAsyncExportStopCancelsUnexportedItemsAtDeadline(t *testing.T) {
	spanStarted := make(chan struct{})
	spanFinished := make(chan struct{})
	logStarted := make(chan struct{})
	logFinished := make(chan struct{})
	var spanOnce, logOnce sync.Once

	p := NewWithConfig(&Config{Enabled: true, CloudEnabled: true})
	p.retryConfig.MaxRetries = 0
	p.running = true
	p.exporter = &CloudExporter{
		grpcClient: &mockTraceClient{exportFunc: func(ctx context.Context, _ *coltracepb.ExportTraceServiceRequest, _ ...grpc.CallOption) (*coltracepb.ExportTraceServiceResponse, error) {
			spanOnce.Do(func() { close(spanStarted) })
			defer close(spanFinished)
			<-ctx.Done()
			return nil, ctx.Err()
		}},
		logClient: &mockLogClient{exportFunc: func(ctx context.Context, _ *collogspb.ExportLogsServiceRequest, _ ...grpc.CallOption) (*collogspb.ExportLogsServiceResponse, error) {
			logOnce.Do(func() { close(logStarted) })
			defer close(logFinished)
			<-ctx.Done()
			return nil, ctx.Err()
		}},
	}
	p.startAsyncExporters()

	spanBatch := []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{Name: "safe"}}}}}}
	logBatch := []*logspb.ResourceLogs{{ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{{EventName: "safe"}}}}}}

	for i := 0; i < 3; i++ {
		if err := p.handleSpans(context.Background(), spanBatch); err != nil {
			t.Fatalf("handleSpans %d: %v", i, err)
		}
		if err := p.handleLogs(context.Background(), logBatch); err != nil {
			t.Fatalf("handleLogs %d: %v", i, err)
		}
	}
	select {
	case <-spanStarted:
	case <-time.After(time.Second):
		t.Fatal("span export never started")
	}
	select {
	case <-logStarted:
	case <-time.After(time.Second):
		t.Fatal("log export never started")
	}

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer stopCancel()
	start := time.Now()
	err := p.Stop(stopCtx)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "unconfirmed") {
		t.Fatalf("Stop(short) = %v, want unconfirmed delivery error", err)
	}
	if elapsed > time.Second {
		t.Fatalf("Stop(short) exceeded deadline bound: %v", elapsed)
	}
	select {
	case <-spanFinished:
	default:
		t.Fatal("in-flight span export still running after Stop returned")
	}
	select {
	case <-logFinished:
	default:
		t.Fatal("in-flight log export still running after Stop returned")
	}
	if depth := p.QueueDepth(); depth != (QueueDepth{}) {
		t.Fatalf("residual queue depth after canceled Stop: %+v", depth)
	}
	for _, signal := range []string{"spans", "logs"} {
		got := p.Diagnostics()[signal]
		if got.Accepted != 3 || got.Delivered != 0 || got.Unconfirmed != 3 || got.Canceled != 3 {
			t.Fatalf("%s diagnostics = %+v, want Accepted=3 Delivered=0 Unconfirmed=3 Canceled=3", signal, got)
		}
	}
}
