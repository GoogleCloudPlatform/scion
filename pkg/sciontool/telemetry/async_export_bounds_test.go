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
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricpb "go.opentelemetry.io/proto/otlp/metrics/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/api/option"
	mr "google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// blockingLoggingServer holds its first WriteLogEntries call until release is
// closed, standing in for a Cloud Logging backend that stalls Logger.Flush.
type blockingLoggingServer struct {
	lp.UnimplementedLoggingServiceV2Server
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int64
}

func (s *blockingLoggingServer) WriteLogEntries(ctx context.Context, _ *lp.WriteLogEntriesRequest) (*lp.WriteLogEntriesResponse, error) {
	if s.calls.Add(1) == 1 {
		close(s.entered)
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &lp.WriteLogEntriesResponse{}, nil
}

func asyncTestSpans(n int) []*tracepb.ResourceSpans {
	spans := make([]*tracepb.Span, n)
	for i := range spans {
		spans[i] = &tracepb.Span{Name: "safe"}
	}
	return []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: spans}}}}
}

func asyncTestLogs() []*logspb.ResourceLogs {
	return []*logspb.ResourceLogs{{ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{{EventName: "safe"}}}}}}
}

func hasRetryInfo(err error) bool {
	st, _ := status.FromError(err)
	for _, detail := range st.Details() {
		if _, ok := detail.(*errdetails.RetryInfo); ok {
			return true
		}
	}
	return false
}

// stalledSpanClient blocks every span export until release is closed or the
// export context ends, and signals started on the first call.
func stalledSpanClient(started chan<- struct{}, release <-chan struct{}) *mockTraceClient {
	var once sync.Once
	return &mockTraceClient{exportFunc: func(ctx context.Context, _ *coltracepb.ExportTraceServiceRequest, _ ...grpc.CallOption) (*coltracepb.ExportTraceServiceResponse, error) {
		once.Do(func() { close(started) })
		select {
		case <-release:
			return &coltracepb.ExportTraceServiceResponse{}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not happen", what)
	}
}

// TestAsyncExportStopIncompleteWhileLoggingFlushBlocked drives the real
// GCPExporter into a Cloud Logging Logger.Flush that ignores context
// cancellation. Stop must return an incomplete result promptly, keep the
// pipeline running and the Logging client open, and a later Stop must finish
// cleanup once the backend unblocks.
func TestAsyncExportStopIncompleteWhileLoggingFlushBlocked(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	backend := &blockingLoggingServer{entered: make(chan struct{}), release: make(chan struct{})}
	srv := grpc.NewServer()
	lp.RegisterLoggingServiceV2Server(srv, backend)
	go func() { _ = srv.Serve(listener) }()
	defer srv.Stop()
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(backend.release) }) }
	defer release()

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	client, err := logging.NewClient(context.Background(), "async-stop-project", option.WithGRPCConn(conn))
	if err != nil {
		t.Fatal(err)
	}
	// Like NewGCPExporter: no logging.ContextFunc, so Flush has no deadline.
	logger := client.Logger("async-stop-log", logging.CommonResource(&mr.MonitoredResource{Type: "global", Labels: map[string]string{"project_id": "async-stop-project"}}))
	g := &GCPExporter{traceExporter: &slowSDKTraceExporter{}, logClient: client, logger: logger, projectID: "async-stop-project"}

	p := NewWithConfig(&Config{Enabled: true, CloudEnabled: true})
	p.running = true
	p.exporter = &CloudExporter{gcpExporter: g}
	p.startAsyncExporters()
	t.Cleanup(func() {
		release()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = p.Stop(ctx)
	})

	if err := p.handleLogs(context.Background(), asyncTestLogs()); err != nil {
		t.Fatalf("handleLogs: %v", err)
	}
	waitClosed(t, backend.entered, "Logger.Flush reaching WriteLogEntries")

	short, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = p.Stop(short)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "async span/log export workers still active") {
		t.Fatalf("Stop during blocked Flush = %v, want incomplete async shutdown", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Stop during blocked Flush took %v; want prompt incomplete result", elapsed)
	}
	if !p.running || g.logClient == nil || p.DeliveryState() != "degraded" {
		t.Fatalf("incomplete Stop released ownership: running=%v client=%v state=%s", p.running, g.logClient, p.DeliveryState())
	}
	if err := p.beginIntake(); err == nil {
		p.endIntake()
		t.Fatal("intake reopened after incomplete Stop")
	}

	release()
	ctx, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	if err := p.Stop(ctx); err != nil {
		t.Fatalf("follow-up Stop: %v; diagnostics=%+v", err, p.Diagnostics()["logs"])
	}
	if p.running || g.logClient != nil {
		t.Fatalf("follow-up Stop left ownership: running=%v client=%v", p.running, g.logClient)
	}
	if got := p.Diagnostics()["logs"]; got.Accepted != 1 || got.Delivered != 1 || got.Unconfirmed != 0 {
		t.Fatalf("logs diagnostics = %+v, want Accepted=1 Delivered=1 Unconfirmed=0", got)
	}
	if depth := p.QueueDepth(); depth != (QueueDepth{}) {
		t.Fatalf("residual queue depth: %+v", depth)
	}
}

// TestAsyncExportDrainDoesNotStarveMetricFlush stalls the span and log
// backends past the whole Stop deadline and checks that a buffered metric
// still flushes, while the stalled spans and logs are canceled within the
// drain's capped share of the deadline.
func TestAsyncExportDrainDoesNotStarveMetricFlush(t *testing.T) {
	spanStarted, logStarted := make(chan struct{}), make(chan struct{})
	never := make(chan struct{})
	var logOnce sync.Once
	var metricExports atomic.Int32
	p := NewWithConfig(&Config{Enabled: true, CloudEnabled: true})
	p.retryConfig.MaxRetries = 0
	p.running = true
	p.exporter = &CloudExporter{
		grpcClient: stalledSpanClient(spanStarted, never),
		logClient: &mockLogClient{exportFunc: func(ctx context.Context, _ *collogspb.ExportLogsServiceRequest, _ ...grpc.CallOption) (*collogspb.ExportLogsServiceResponse, error) {
			logOnce.Do(func() { close(logStarted) })
			<-ctx.Done()
			return nil, ctx.Err()
		}},
		metricClient: &mockMetricClient{exportFunc: func(context.Context, *colmetricpb.ExportMetricsServiceRequest, ...grpc.CallOption) (*colmetricpb.ExportMetricsServiceResponse, error) {
			metricExports.Add(1)
			return &colmetricpb.ExportMetricsServiceResponse{}, nil
		}},
	}
	p.startAsyncExporters()

	if err := p.handleSpans(context.Background(), asyncTestSpans(1)); err != nil {
		t.Fatalf("handleSpans: %v", err)
	}
	if err := p.handleLogs(context.Background(), asyncTestLogs()); err != nil {
		t.Fatalf("handleLogs: %v", err)
	}
	waitClosed(t, spanStarted, "span export start")
	waitClosed(t, logStarted, "log export start")
	if err := p.handleMetrics(context.Background(), []*metricpb.ResourceMetrics{stopTestMetric(7, 2)}); err != nil {
		t.Fatalf("handleMetrics: %v", err)
	}

	const stopBudget = 2 * time.Second
	stopCtx, cancel := context.WithTimeout(context.Background(), stopBudget)
	defer cancel()
	start := time.Now()
	err := p.Stop(stopCtx)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "unconfirmed") {
		t.Fatalf("Stop = %v, want unconfirmed span/log delivery", err)
	}
	if elapsed >= stopBudget {
		t.Fatalf("Stop took %v; the span/log drain must use only a share of the %v deadline", elapsed, stopBudget)
	}
	if p.running {
		t.Fatal("context-aware workers unwound, but Stop left the pipeline running")
	}
	if got := p.Diagnostics()["metrics"]; got.Delivered != 1 || got.Unconfirmed != 0 || metricExports.Load() != 1 {
		t.Fatalf("metric diagnostics = %+v exports=%d, want the buffered point delivered", got, metricExports.Load())
	}
	for _, signal := range []string{"spans", "logs"} {
		if got := p.Diagnostics()[signal]; got.Delivered != 0 || got.Unconfirmed != 1 || got.Canceled != 1 {
			t.Fatalf("%s diagnostics = %+v, want Unconfirmed=1 Canceled=1", signal, got)
		}
	}
	if depth := p.QueueDepth(); depth != (QueueDepth{}) {
		t.Fatalf("residual queue depth: %+v", depth)
	}
}

// TestAsyncExportQueueCapsIsolateStalledSignal uses the default caps: a
// stalled span backend fills only the span queue's share of admissionBudget
// (by entries, records or bytes), and logs and metrics are still admitted.
func TestAsyncExportQueueCapsIsolateStalledSignal(t *testing.T) {
	newPipeline := func(t *testing.T) (*Pipeline, chan struct{}) {
		started, release := make(chan struct{}), make(chan struct{})
		p := NewWithConfig(&Config{Enabled: true, CloudEnabled: true})
		p.running = true
		p.exporter = &CloudExporter{
			grpcClient: stalledSpanClient(started, release),
			logClient: &mockLogClient{exportFunc: func(context.Context, *collogspb.ExportLogsServiceRequest, ...grpc.CallOption) (*collogspb.ExportLogsServiceResponse, error) {
				return &collogspb.ExportLogsServiceResponse{}, nil
			}},
			metricClient: &mockMetricClient{exportFunc: func(context.Context, *colmetricpb.ExportMetricsServiceRequest, ...grpc.CallOption) (*colmetricpb.ExportMetricsServiceResponse, error) {
				return &colmetricpb.ExportMetricsServiceResponse{}, nil
			}},
		}
		p.startAsyncExporters()
		t.Cleanup(func() {
			close(release)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := p.Stop(ctx); err != nil {
				t.Errorf("Stop: %v", err)
			}
			if depth := p.QueueDepth(); depth != (QueueDepth{}) {
				t.Errorf("residual queue depth: %+v", depth)
			}
		})
		if p.asyncExportQueueCap != 0 {
			t.Fatal("test must use the default queue caps")
		}
		if err := p.handleSpans(context.Background(), asyncTestSpans(1)); err != nil {
			t.Fatalf("first span batch: %v", err)
		}
		waitClosed(t, started, "span export start")
		return p, release
	}
	wantQueueFull := func(t *testing.T, err error) {
		t.Helper()
		if status.Code(err) != codes.ResourceExhausted || !strings.Contains(err.Error(), "telemetry span export queue full") || !hasRetryInfo(err) {
			t.Fatalf("overflow = %v, want span export queue full with RetryInfo", err)
		}
	}
	siblingsStillAdmitted := func(t *testing.T, p *Pipeline) {
		t.Helper()
		if err := p.handleLogs(context.Background(), asyncTestLogs()); err != nil {
			t.Fatalf("log batch rejected while only spans are stalled: %v", err)
		}
		if err := p.handleMetrics(context.Background(), []*metricpb.ResourceMetrics{stopTestMetric(3, 2)}); err != nil {
			t.Fatalf("metric batch rejected while only spans are stalled: %v", err)
		}
	}

	t.Run("entries", func(t *testing.T) {
		p, _ := newPipeline(t)
		for i := 1; i < asyncExportQueueEntries; i++ {
			if err := p.handleSpans(context.Background(), asyncTestSpans(1)); err != nil {
				t.Fatalf("span batch %d within the entry share: %v", i, err)
			}
		}
		wantQueueFull(t, p.handleSpans(context.Background(), asyncTestSpans(1)))
		if got := p.QueueDepth().Entries; got != asyncExportQueueEntries {
			t.Fatalf("budget entries = %d, want only the span share %d", got, asyncExportQueueEntries)
		}
		siblingsStillAdmitted(t, p)
	})

	t.Run("records", func(t *testing.T) {
		p, _ := newPipeline(t)
		batch := asyncExportQueueRecords / 2
		if err := p.handleSpans(context.Background(), asyncTestSpans(batch)); err != nil {
			t.Fatalf("span batch within the record share: %v", err)
		}
		wantQueueFull(t, p.handleSpans(context.Background(), asyncTestSpans(batch)))
		siblingsStillAdmitted(t, p)
	})

	t.Run("bytes", func(t *testing.T) {
		p, _ := newPipeline(t)
		// Synthetic byte sizes exercise the byte cap without multi-MiB
		// payloads; the budget is reserved exactly as handleSpans does.
		enqueue := func(bytes int) error {
			if err := p.budget.reserve(bytes, 1); err != nil {
				return err
			}
			_, committed, err := p.tryEnqueueSpanExport(spanExportItem{spans: asyncTestSpans(1), bytes: bytes, count: 1})
			if !committed {
				p.budget.release(bytes, 1, 1)
			}
			return err
		}
		if err := enqueue(asyncExportQueueBytes / 2); err != nil {
			t.Fatalf("span batch within the byte share: %v", err)
		}
		wantQueueFull(t, enqueue(asyncExportQueueBytes/2))
		siblingsStillAdmitted(t, p)
	})

	t.Run("oversized batch", func(t *testing.T) {
		p, _ := newPipeline(t)
		err := p.handleSpans(context.Background(), asyncTestSpans(asyncExportQueueRecords+1))
		if status.Code(err) != codes.ResourceExhausted || hasRetryInfo(err) {
			t.Fatalf("oversized batch = %v, want ResourceExhausted without RetryInfo", err)
		}
		siblingsStillAdmitted(t, p)
	})
}

// TestAsyncExportEnqueueNeverBlocks checks the enqueue is non-blocking on its
// own: a channel without free capacity yields queue full immediately.
func TestAsyncExportEnqueueNeverBlocks(t *testing.T) {
	p := NewWithConfig(&Config{Enabled: true, CloudEnabled: true})
	p.spanExportCh = make(chan spanExportItem) // unbuffered and never read
	p.logExportCh = make(chan logExportItem)
	done := make(chan struct{})
	var spanErr, logErr error
	go func() {
		defer close(done)
		_, _, spanErr = p.tryEnqueueSpanExport(spanExportItem{count: 1, bytes: 1})
		_, _, logErr = p.tryEnqueueLogExport(logExportItem{count: 1, bytes: 1})
	}()
	waitClosed(t, done, "non-blocking enqueue")
	for name, err := range map[string]error{"span": spanErr, "log": logErr} {
		if status.Code(err) != codes.ResourceExhausted || !hasRetryInfo(err) {
			t.Fatalf("%s enqueue on a full channel = %v, want queue full with RetryInfo", name, err)
		}
	}
	if p.spanQueueUsage != (asyncQueueUsage{}) || p.logQueueUsage != (asyncQueueUsage{}) {
		t.Fatalf("rejected enqueue changed queue usage: spans=%+v logs=%+v", p.spanQueueUsage, p.logQueueUsage)
	}
}

// TestAsyncExportDropsItemsPastMaxAge checks that a batch which waited past
// asyncExportMaxAge behind a stalled export is dropped as age-limited.
func TestAsyncExportDropsItemsPastMaxAge(t *testing.T) {
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	started, release := make(chan struct{}), make(chan struct{})
	var exported atomic.Int32
	p := NewWithConfig(&Config{Enabled: true, CloudEnabled: true})
	p.running = true
	p.metricNow = func() time.Time { return time.Unix(0, clock.Load()) }
	inner := stalledSpanClient(started, release)
	p.exporter = &CloudExporter{grpcClient: &mockTraceClient{exportFunc: func(ctx context.Context, req *coltracepb.ExportTraceServiceRequest, opts ...grpc.CallOption) (*coltracepb.ExportTraceServiceResponse, error) {
		resp, err := inner.exportFunc(ctx, req, opts...)
		if err == nil {
			exported.Add(1)
		}
		return resp, err
	}}}
	p.startAsyncExporters()

	if err := p.handleSpans(context.Background(), asyncTestSpans(1)); err != nil {
		t.Fatalf("first span batch: %v", err)
	}
	waitClosed(t, started, "span export start")
	if err := p.handleSpans(context.Background(), asyncTestSpans(1)); err != nil {
		t.Fatalf("queued span batch: %v", err)
	}
	clock.Add(int64(asyncExportMaxAge + time.Second))
	close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.Stop(ctx); err == nil || !strings.Contains(err.Error(), "unconfirmed") {
		t.Fatalf("Stop = %v, want unconfirmed age-limited batch", err)
	}
	if got := p.Diagnostics()["spans"]; got.Accepted != 2 || got.Delivered != 1 || got.AgeLimit != 1 || got.Unconfirmed != 1 || exported.Load() != 1 {
		t.Fatalf("spans diagnostics = %+v exports=%d, want Delivered=1 AgeLimit=1 Unconfirmed=1", got, exported.Load())
	}
	if depth := p.QueueDepth(); depth != (QueueDepth{}) {
		t.Fatalf("residual queue depth: %+v", depth)
	}
}
