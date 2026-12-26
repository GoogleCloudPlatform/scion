/*
Copyright 2026 The Scion Authors.
*/

package telemetry

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

// TestLogDestination_RedirectNotFollowed checks that the batch and the
// headers are not sent on to a redirect's target.
func TestLogDestination_RedirectNotFollowed(t *testing.T) {
	target, rec := startLogHTTPReceiver(t)
	for _, code := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, code)
		}))
		dest, err := newLogDestination(&Config{LogEndpoint: origin.URL, LogProtocol: "http", LogHeaders: map[string]string{"X-API-Key": "k"}})
		if err != nil {
			t.Fatal(err)
		}
		err = dest.export(context.Background(), spoofingLogs())
		if status.Code(err) != codes.InvalidArgument || isRetryable(err) {
			t.Errorf("HTTP %d: err = %v, want a permanent error", code, err)
		}
		_ = dest.shutdown()
		origin.Close()
	}
	if n := len(rec.snapshot()); n != 0 {
		t.Errorf("the redirect target got %d requests, want none", n)
	}
}

func TestLogDestination_ContentTypeNotOverridden(t *testing.T) {
	srv, rec := startLogHTTPReceiver(t)
	dest, err := newLogDestination(&Config{LogEndpoint: srv.URL, LogProtocol: "http", LogHeaders: map[string]string{"content-type": "text/plain"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := dest.export(context.Background(), spoofingLogs()); err != nil {
		t.Fatal(err)
	}
	if got := rec.snapshot()[0].headers.Get("Content-Type"); got != "application/x-protobuf" {
		t.Errorf("Content-Type = %q", got)
	}
}

// TestNewCloudExporter_LogDestinationWithUnusableCloud checks that a cloud
// destination that cannot be used, or is misconfigured, does not stop the
// log destination.
func TestNewCloudExporter_LogDestinationWithUnusableCloud(t *testing.T) {
	for name, cfg := range map[string]*Config{
		"gcp without project ID":   {CloudProvider: "gcp"},
		"gcp blocked":              {CloudProvider: "gcp", ProjectID: "p", MetadataMode: metadataModeBlock},
		"gcp ignores the endpoint": {CloudProvider: "gcp", Endpoint: "collector:4317", Protocol: "grpc"},
		"gcp with TLS overrides":   {CloudProvider: "gcp", CAFile: "ca.pem"},
		"bad cloud headers":        {headersErr: errors.New("not JSON")},
		"conflicting cloud TLS":    {Insecure: true, CAFile: "ca.pem"},
	} {
		t.Run(name, func(t *testing.T) {
			srv, rec := startLogHTTPReceiver(t)
			cfg.CloudEnabled, cfg.LogEndpoint, cfg.LogProtocol = true, srv.URL, "http"
			if !cfg.IsCloudConfigured() {
				t.Fatal("IsCloudConfigured() = false")
			}
			exp, err := NewCloudExporter(context.Background(), cfg)
			if err != nil {
				t.Fatalf("NewCloudExporter: %v", err)
			}
			defer func() { _ = exp.Shutdown(context.Background()) }()
			if exp.routesSpans() || exp.routesMetrics() || exp.gcpExporter != nil {
				t.Error("the exporter is not log-only")
			}
			if err := exp.ExportProtoLogs(context.Background(), spoofingLogs()); err != nil || len(rec.snapshot()) != 1 {
				t.Errorf("ExportProtoLogs = %v, %d requests; want one", err, len(rec.snapshot()))
			}
			cfg.CloudEnabled = false
			if cfg.IsCloudConfigured() {
				t.Error("IsCloudConfigured() = true with cloud export off")
			}
		})
	}
}

// TestNewCloudExporter_GCPWithLogDestination checks that GCP keeps traces and
// metrics, and that no Cloud Logging client is made for the logs it does not
// get.
func TestNewCloudExporter_GCPWithLogDestination(t *testing.T) {
	srv, rec := startLogHTTPReceiver(t)
	exp, err := NewCloudExporter(context.Background(), &Config{
		CloudEnabled: true, CloudProvider: "gcp", ProjectID: "p", GCPCredentialsFile: writeFakeGCPCredentials(t),
		LogEndpoint: srv.URL, LogProtocol: "http",
	})
	if err != nil {
		t.Fatalf("NewCloudExporter: %v", err)
	}
	if exp.gcpExporter == nil || !exp.routesSpans() || !exp.routesMetrics() {
		t.Fatal("GCP does not get the traces and metrics")
	}
	if exp.gcpExporter.logClient != nil || exp.gcpExporter.logger != nil {
		t.Error("a Cloud Logging client was created")
	}
	if err := exp.ExportProtoLogs(context.Background(), spoofingLogs()); err != nil || len(rec.snapshot()) != 1 {
		t.Errorf("ExportProtoLogs = %v, %d requests; want one", err, len(rec.snapshot()))
	}
	if err := exp.Shutdown(context.Background()); err != nil {
		t.Errorf("Shutdown: %v", err)
	}
	if !exp.shutdownComplete() {
		t.Error("shutdown is not complete")
	}
}

// writeFakeGCPCredentials writes a service account key file with a throwaway
// key, so GCP clients can be built without a network call.
func writeFakeGCPCredentials(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]string{
		"type": "service_account", "project_id": "p", "private_key_id": "k", "client_id": "1",
		"client_email": "test@p.iam.gserviceaccount.com",
		"token_uri":    "http://127.0.0.1:1/token",
		"private_key":  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "key.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestLoadConfig_LogDestinationClearedUnderTest checks that a test that has
// not sandboxed the telemetry environment gets no log destination.
func TestLoadConfig_LogDestinationClearedUnderTest(t *testing.T) {
	saved := telemetryTestSandboxed
	telemetryTestSandboxed = false
	t.Cleanup(func() { telemetryTestSandboxed = saved })
	t.Setenv(EnvLogEndpoint, "http://loki:3100/otlp")
	for _, headers := range []string{`{"X-Scope-OrgID":"tenant-a"}`, "{bad"} {
		t.Setenv(EnvLogHeaders, headers)
		if cfg := LoadConfig(); cfg.LogEndpoint != "" || cfg.LogHeaders != nil || cfg.logHeadersErr != nil {
			t.Errorf("headers %q: log destination = %q %v (err %v), want none", headers, cfg.LogEndpoint, cfg.LogHeaders, cfg.logHeadersErr)
		}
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
