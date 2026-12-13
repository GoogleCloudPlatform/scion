/*
Copyright 2026 The Scion Authors.
*/

package telemetry

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// logHTTPReceiver is an OTLP/HTTP logs endpoint that records each request
// and answers with status and body.
type logHTTPReceiver struct {
	mu       sync.Mutex
	requests []logHTTPRequest
	status   int
	body     []byte
}

type logHTTPRequest struct {
	path    string
	headers http.Header
	req     *collogspb.ExportLogsServiceRequest
}

func (r *logHTTPReceiver) snapshot() []logHTTPRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]logHTTPRequest(nil), r.requests...)
}

// startLogHTTPReceiver serves a logHTTPReceiver answering 200 with an empty
// body, unless the test changes status and body.
func startLogHTTPReceiver(t *testing.T) (*httptest.Server, *logHTTPReceiver) {
	t.Helper()
	rec := &logHTTPReceiver{status: http.StatusOK}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		req := &collogspb.ExportLogsServiceRequest{}
		if err := proto.Unmarshal(data, req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rec.mu.Lock()
		rec.requests = append(rec.requests, logHTTPRequest{path: r.URL.Path, headers: r.Header.Clone(), req: req})
		status, body := rec.status, rec.body
		rec.mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func kv(key, value string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: stringProtoValue(value)}
}

// attrMap returns attrs as a map of string values.
func attrMap(attrs []*commonpb.KeyValue) map[string]string {
	out := map[string]string{}
	for _, a := range attrs {
		out[a.GetKey()] = a.GetValue().GetStringValue()
	}
	return out
}

// spoofingLogs is a batch whose producer tries to pass its record off as a
// message of another agent on another hub.
func spoofingLogs() []*logspb.ResourceLogs {
	return []*logspb.ResourceLogs{{
		Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{
			kv("service.name", "claude-code"),
			kv("scion.agent.id", "agent-1"), // as the receiver policy stamps it
			kv("scion_agent_id", "agent-2"),
			kv("service.namespace", "other"),
			kv("log_name", "scion-server"),
		}},
		ScopeLogs: []*logspb.ScopeLogs{{
			Scope: &commonpb.InstrumentationScope{Name: "s", Attributes: []*commonpb.KeyValue{kv("hub", "hub-b"), kv("scope.keep", "v")}},
			LogRecords: []*logspb.LogRecord{{
				Body: stringProtoValue("api_request"),
				Attributes: []*commonpb.KeyValue{
					kv("log_name", "scion-messages"),
					kv("log.name", "scion-messages"),
					kv("scion.project.id", "project-2"),
					kv("sender", "user:x"),
					kv("keep", "v"),
				},
			}},
		}},
	}}
}

func TestLogDestination_HTTPExport(t *testing.T) {
	t.Setenv("SCION_HUB_NAME", "hub-a")
	srv, rec := startLogHTTPReceiver(t)
	exp, err := NewCloudExporter(context.Background(), &Config{
		Enabled:      true,
		CloudEnabled: true,
		LogEndpoint:  srv.URL + "/otlp",
		LogProtocol:  "http",
		LogHeaders:   map[string]string{"X-Scope-OrgID": "tenant-a"},
	})
	if err != nil {
		t.Fatalf("NewCloudExporter: %v", err)
	}
	t.Cleanup(func() { _ = exp.Shutdown(context.Background()) })
	if exp.routesSpans() || exp.routesMetrics() {
		t.Errorf("a log-only exporter routes spans %v, metrics %v; want neither", exp.routesSpans(), exp.routesMetrics())
	}

	input := spoofingLogs()
	before := proto.Clone(input[0])
	if err := exp.ExportProtoLogs(context.Background(), input); err != nil {
		t.Fatalf("ExportProtoLogs: %v", err)
	}
	if !proto.Equal(before, input[0]) {
		t.Error("ExportProtoLogs changed the caller's batch")
	}

	reqs := rec.snapshot()
	if len(reqs) != 1 {
		t.Fatalf("requests = %d, want 1", len(reqs))
	}
	got := reqs[0]
	if got.path != "/otlp/v1/logs" {
		t.Errorf("path = %q, want /otlp/v1/logs", got.path)
	}
	if v := got.headers.Get("X-Scope-OrgID"); v != "tenant-a" {
		t.Errorf("X-Scope-OrgID = %q", v)
	}
	if v := got.headers.Get("Content-Type"); v != "application/x-protobuf" {
		t.Errorf("Content-Type = %q", v)
	}
	rl := got.req.GetResourceLogs()[0]
	res := attrMap(rl.GetResource().GetAttributes())
	want := map[string]string{
		"service.name":      "claude-code",
		"scion.agent.id":    "agent-1",
		"service.namespace": "scion",
		"log_name":          "scion-agents",
		"hub":               "hub-a",
	}
	if len(res) != len(want) {
		t.Errorf("resource attributes = %v, want %v", res, want)
	}
	for k, v := range want {
		if res[k] != v {
			t.Errorf("resource %s = %q, want %q (all %v)", k, res[k], v, res)
		}
	}
	scope := attrMap(rl.GetScopeLogs()[0].GetScope().GetAttributes())
	if _, ok := scope["hub"]; ok || scope["scope.keep"] != "v" {
		t.Errorf("scope attributes = %v, want hub dropped and scope.keep kept", scope)
	}
	record := attrMap(rl.GetScopeLogs()[0].GetLogRecords()[0].GetAttributes())
	if len(record) != 2 || record["sender"] != "user:x" || record["keep"] != "v" {
		t.Errorf("record attributes = %v, want only sender and keep", record)
	}
}

func TestLogDestination_HTTPStatus(t *testing.T) {
	srv, rec := startLogHTTPReceiver(t)
	dest, err := newLogDestination(&Config{LogEndpoint: srv.URL, LogProtocol: "http"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		status    int
		wantCode  codes.Code
		retryable bool
	}{
		{http.StatusBadRequest, codes.InvalidArgument, false},
		{http.StatusUnauthorized, codes.Unauthenticated, false},
		{http.StatusForbidden, codes.PermissionDenied, false},
		{http.StatusNotFound, codes.NotFound, false},
		{http.StatusTooManyRequests, codes.ResourceExhausted, true},
		{http.StatusServiceUnavailable, codes.Unavailable, true},
		{http.StatusInternalServerError, codes.Internal, true},
	} {
		rec.mu.Lock()
		rec.status, rec.body = tc.status, []byte("tenant\nlimit")
		rec.mu.Unlock()
		err := dest.export(context.Background(), spoofingLogs())
		if got := status.Code(err); got != tc.wantCode {
			t.Errorf("HTTP %d: code = %v (%v), want %v", tc.status, got, err, tc.wantCode)
		}
		if got := isRetryable(err); got != tc.retryable {
			t.Errorf("HTTP %d: retryable = %v, want %v", tc.status, got, tc.retryable)
		}
	}

	partial, _ := proto.Marshal(&collogspb.ExportLogsServiceResponse{
		PartialSuccess: &collogspb.ExportLogsPartialSuccess{RejectedLogRecords: 1},
	})
	rec.mu.Lock()
	rec.status, rec.body = http.StatusOK, partial
	rec.mu.Unlock()
	var pe *partialSuccessError
	if err := dest.export(context.Background(), spoofingLogs()); !errors.As(err, &pe) || pe.rejected != 1 {
		t.Errorf("partial success error = %v, want a partialSuccessError rejecting 1", err)
	}
}

func TestNewLogDestination_Errors(t *testing.T) {
	for name, cfg := range map[string]*Config{
		"unknown protocol":     {LogEndpoint: "loki:3100", LogProtocol: "kafka"},
		"gRPC endpoint is URL": {LogEndpoint: "http://loki:3100", LogProtocol: "grpc"},
		"https and insecure":   {LogEndpoint: "https://loki:3100/otlp", LogProtocol: "http", LogInsecure: true},
		"credentials in URL":   {LogEndpoint: "http://u:p@loki:3100/otlp", LogProtocol: "http"},
		"bad headers":          {LogEndpoint: "loki:3100", logHeadersErr: errors.New("not JSON")},
	} {
		if _, err := newLogDestination(cfg); err == nil {
			t.Errorf("%s: newLogDestination succeeded, want an error", name)
		}
	}
}

// logsGRPCRecorder is an OTLP gRPC logs service that records each request
// with its incoming metadata.
type logsGRPCRecorder struct {
	collogspb.UnimplementedLogsServiceServer
	mu   sync.Mutex
	reqs []*collogspb.ExportLogsServiceRequest
	md   []metadata.MD
}

func (s *logsGRPCRecorder) Export(ctx context.Context, req *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reqs = append(s.reqs, req)
	s.md = append(s.md, md)
	return &collogspb.ExportLogsServiceResponse{}, nil
}

func TestLogDestination_GRPCExport(t *testing.T) {
	t.Setenv("SCION_HUB_NAME", "")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	rec := &logsGRPCRecorder{}
	srv := grpc.NewServer()
	collogspb.RegisterLogsServiceServer(srv, rec)
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(srv.Stop)

	dest, err := newLogDestination(&Config{
		LogEndpoint: listener.Addr().String(),
		LogInsecure: true,
		LogHeaders:  map[string]string{"x-scope-orgid": "tenant-a"},
	})
	if err != nil {
		t.Fatalf("newLogDestination: %v", err)
	}
	t.Cleanup(func() { _ = dest.shutdown() })
	if err := dest.export(context.Background(), spoofingLogs()); err != nil {
		t.Fatalf("export: %v", err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.reqs) != 1 {
		t.Fatalf("requests = %d, want 1", len(rec.reqs))
	}
	if got := rec.md[0].Get("x-scope-orgid"); len(got) != 1 || got[0] != "tenant-a" {
		t.Errorf("x-scope-orgid metadata = %v", got)
	}
	res := attrMap(rec.reqs[0].GetResourceLogs()[0].GetResource().GetAttributes())
	if res["log_name"] != "scion-agents" || res["service.namespace"] != "scion" {
		t.Errorf("resource attributes = %v, want the stamp", res)
	}
	if _, ok := res["hub"]; ok {
		t.Errorf("resource has a hub attribute without SCION_HUB_NAME: %v", res)
	}
}

// TestPipeline_LogOnlyDestination checks that with only a log destination,
// logs are exported to it and spans are dropped as unrouted rather than
// failing.
func TestPipeline_LogOnlyDestination(t *testing.T) {
	srv, rec := startLogHTTPReceiver(t)
	dest, err := newLogDestination(&Config{LogEndpoint: srv.URL, LogProtocol: "http"})
	if err != nil {
		t.Fatal(err)
	}
	p := NewWithConfig(&Config{Enabled: true, CloudEnabled: true, LogEndpoint: srv.URL})
	p.retryConfig.MaxRetries = 0
	p.running = true
	p.exporter = &CloudExporter{logDest: dest, logsOnly: true}

	if err := p.handleSpans(context.Background(), asyncTestSpans(2)); err != nil {
		t.Fatalf("handleSpans: %v", err)
	}
	if got := p.spanDiagnostics.dropped.Load(); got != 2 {
		t.Errorf("dropped spans = %d, want 2", got)
	}
	if err := p.handleLogs(context.Background(), asyncTestLogs()); err != nil {
		t.Fatalf("handleLogs: %v", err)
	}
	if n := len(rec.snapshot()); n != 1 {
		t.Errorf("log destination requests = %d, want 1", n)
	}
}

func TestLoadConfig_LogDestination(t *testing.T) {
	t.Cleanup(SetTelemetryTestSandboxed())
	for _, key := range []string{EnvEndpoint, EnvCloudProvider, EnvProjectID, EnvGCPCredentials} {
		t.Setenv(key, "")
	}
	t.Setenv(EnvLogEndpoint, " http://loki:3100/otlp ")
	t.Setenv(EnvLogProtocol, "http")
	t.Setenv(EnvLogHeaders, `{"X-Scope-OrgID":"tenant-a"}`)
	t.Setenv(EnvLogInsecure, "true")
	cfg := LoadConfig()
	if cfg.LogEndpoint != "http://loki:3100/otlp" || cfg.LogProtocol != "http" || !cfg.LogInsecure ||
		cfg.LogHeaders["X-Scope-OrgID"] != "tenant-a" || cfg.logHeadersErr != nil {
		t.Errorf("config = endpoint %q protocol %q insecure %v headers %v (err %v)",
			cfg.LogEndpoint, cfg.LogProtocol, cfg.LogInsecure, cfg.LogHeaders, cfg.logHeadersErr)
	}
	if !cfg.IsCloudConfigured() {
		t.Error("a log destination alone does not count as configured cloud export")
	}
}
