/*
Copyright 2026 The Scion Authors.
*/

package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/proto"
)

// httpExport is one OTLP/HTTP logs request an httpCollector received.
type httpExport struct {
	path    string
	headers http.Header
	req     *collogspb.ExportLogsServiceRequest
}

// httpCollector is an OTLP/HTTP logs receiver that records every request.
type httpCollector struct {
	mu      sync.Mutex
	exports []httpExport
}

func (c *httpCollector) snapshot() []httpExport {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]httpExport(nil), c.exports...)
}

// startHTTPCollector serves an OTLP/HTTP logs receiver on 127.0.0.1.
func startHTTPCollector(t *testing.T) (*httptest.Server, *httpCollector) {
	t.Helper()
	rec := &httpCollector{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		req := &collogspb.ExportLogsServiceRequest{}
		if err := proto.Unmarshal(body, req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rec.mu.Lock()
		rec.exports = append(rec.exports, httpExport{path: r.URL.Path, headers: r.Header.Clone(), req: req})
		rec.mu.Unlock()
		resp, _ := proto.Marshal(&collogspb.ExportLogsServiceResponse{})
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(resp)
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

// flushProvider flushes lp's batch processor.
func flushProvider(t *testing.T, lp interface{}) {
	t.Helper()
	sdkProvider, ok := lp.(*sdklog.LoggerProvider)
	if !ok {
		t.Fatalf("provider is %T, want *sdklog.LoggerProvider", lp)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sdkProvider.ForceFlush(ctx); err != nil {
		t.Fatalf("ForceFlush: %v", err)
	}
}

// resourceAttr returns the string value of the resource attribute key in
// the first resource of req.
func resourceAttr(req *collogspb.ExportLogsServiceRequest, key string) string {
	rls := req.GetResourceLogs()
	if len(rls) == 0 {
		return ""
	}
	return kvString(rls[0].GetResource().GetAttributes(), key)
}

// firstRecordAttrs returns the string attributes of the first log record in req.
func firstRecordAttrs(req *collogspb.ExportLogsServiceRequest) map[string]string {
	out := map[string]string{}
	for _, rl := range req.GetResourceLogs() {
		for _, sl := range rl.GetScopeLogs() {
			if lrs := sl.GetLogRecords(); len(lrs) > 0 {
				for _, kv := range lrs[0].GetAttributes() {
					out[kv.GetKey()] = kv.GetValue().GetStringValue()
				}
				return out
			}
		}
	}
	return out
}

func kvString(kvs []*commonpb.KeyValue, key string) string {
	for _, kv := range kvs {
		if kv.GetKey() == key {
			return kv.GetValue().GetStringValue()
		}
	}
	return ""
}

func TestNormalizeOTelLogProtocol(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		wantErr  bool
	}{
		{"", OTelProtocolGRPC, false},
		{"grpc", OTelProtocolGRPC, false},
		{" GRPC ", OTelProtocolGRPC, false},
		{"http", OTelProtocolHTTP, false},
		{"http/protobuf", OTelProtocolHTTP, false},
		{"HTTP", OTelProtocolHTTP, false},
		{"http/json", "", true},
		{"udp", "", true},
	} {
		got, err := normalizeOTelLogProtocol(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("normalizeOTelLogProtocol(%q) error = %v, wantErr %v", tc.in, err, tc.wantErr)
			continue
		}
		if got != tc.want {
			t.Errorf("normalizeOTelLogProtocol(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestHTTPLogEndpointURL(t *testing.T) {
	for _, tc := range []struct {
		name          string
		endpoint      string
		insecure      bool
		want          string
		wantPlaintext bool
		wantErr       bool
	}{
		{name: "loki base path", endpoint: "http://loki:3100/otlp", want: "http://loki:3100/otlp/v1/logs", wantPlaintext: true},
		{name: "trailing slash", endpoint: "http://loki:3100/otlp/", want: "http://loki:3100/otlp/v1/logs", wantPlaintext: true},
		{name: "full path kept", endpoint: "https://logs.example.com/otlp/v1/logs", want: "https://logs.example.com/otlp/v1/logs"},
		{name: "host only https", endpoint: "https://collector:4318", want: "https://collector:4318/v1/logs"},
		{name: "no scheme defaults to TLS", endpoint: "collector:4318", want: "https://collector:4318/v1/logs"},
		{name: "no scheme insecure", endpoint: "collector:4318", insecure: true, want: "http://collector:4318/v1/logs", wantPlaintext: true},
		{name: "insecure with https", endpoint: "https://collector:4318", insecure: true, wantErr: true},
		{name: "bad scheme", endpoint: "ftp://collector", wantErr: true},
		{name: "userinfo refused", endpoint: "https://user:pass@collector", wantErr: true},
		{name: "userinfo with bad scheme", endpoint: "ftp://user:pass@collector", wantErr: true},
		{name: "query refused", endpoint: "https://collector/otlp?x=1", wantErr: true},
		{name: "no host", endpoint: "http:///otlp", wantErr: true},
		{name: "port without host", endpoint: "http://:3100/otlp", wantErr: true},
		{name: "empty query", endpoint: "https://collector/otlp?", wantErr: true},
		{name: "bare token", endpoint: "https://pass-token@collector/otlp", wantErr: true},
		{name: "bare token without scheme", endpoint: "pass-token@collector/otlp", wantErr: true},
		{name: "query token", endpoint: "https://collector/otlp?api_key=pass", wantErr: true},
		{name: "fragment", endpoint: "https://collector/otlp#pass", wantErr: true},
		{name: "undelimited credentials", endpoint: "https://p@ss/pass@collector/otlp", wantErr: true},
		{name: "token and https with insecure", endpoint: "https://pass@collector/otlp?k=pass", insecure: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, plaintext, err := OTLPHTTPLogsURL(tc.endpoint, tc.insecure)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				if strings.Contains(err.Error(), "pass") {
					t.Fatalf("error echoes credentials: %v", err)
				}
				return
			}
			if got != tc.want || plaintext != tc.wantPlaintext {
				t.Fatalf("got (%q, %v), want (%q, %v)", got, plaintext, tc.want, tc.wantPlaintext)
			}
		})
	}
}

// TestNewLoggerProvider_HTTPRedirectNotFollowed checks that the server's log
// bridge does not send its batch and headers on to a redirect's target.
func TestNewLoggerProvider_HTTPRedirectNotFollowed(t *testing.T) {
	clearSDKOTLPEnv(t)
	var origin, target atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { target.Add(1) }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin.Add(1)
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	lp, cleanup, err := NewLoggerProvider(context.Background(), OTelConfig{
		Endpoint: srv.URL, Protocol: "http", Headers: map[string]string{"X-API-Key": "k"},
	})
	if err != nil {
		t.Fatalf("NewLoggerProvider: %v", err)
	}
	slog.New(NewOTelHandler("scion-hub", lp)).Info("m")
	cleanup()
	if origin.Load() == 0 || target.Load() != 0 {
		t.Errorf("requests: origin %d, redirect target %d; want some and none", origin.Load(), target.Load())
	}
}

// TestNewLoggerProvider_HTTPStandardCertificate checks that the standard
// OpenTelemetry CA variable is used for an https endpoint.
func TestNewLoggerProvider_HTTPStandardCertificate(t *testing.T) {
	clearSDKOTLPEnv(t)
	var requests atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer srv.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_CERTIFICATE", ca)

	lp, cleanup, err := NewLoggerProvider(context.Background(), OTelConfig{Endpoint: srv.URL, Protocol: "http"})
	if err != nil {
		t.Fatalf("NewLoggerProvider: %v", err)
	}
	slog.New(NewOTelHandler("scion-hub", lp)).Info("m")
	cleanup()
	if requests.Load() == 0 {
		t.Error("the collector got no request")
	}
}

// TestHubAttrHandler_EmptyGroup checks that an empty group name, which slog
// ignores, does not fix the hub name.
func TestHubAttrHandler_EmptyGroup(t *testing.T) {
	t.Cleanup(func() { SetHubName("") })
	var buf bytes.Buffer
	h := withHubAttr(slog.NewTextHandler(&buf, nil), "startup-hub").WithGroup("")
	SetHubName("applied-hub")
	slog.New(h).Info("m")
	if got := buf.String(); !strings.Contains(got, "hub=applied-hub") || strings.Contains(got, "startup-hub") {
		t.Errorf("record = %q, want only the applied hub name", got)
	}
}

// TestNewLoggerProvider_HTTPExport checks the OTLP/HTTP path end to end: the
// request goes to <endpoint>/v1/logs with the configured headers, the
// resource names the service, and the bridge adds the hub attribute.
func TestNewLoggerProvider_HTTPExport(t *testing.T) {
	clearSDKOTLPEnv(t)
	SetHubName("")
	t.Cleanup(func() { SetHubName("") })
	srv, rec := startHTTPCollector(t)

	lp, cleanup, err := NewLoggerProvider(context.Background(), OTelConfig{
		Endpoint:    srv.URL + "/otlp",
		Protocol:    "http",
		Headers:     map[string]string{"X-Scope-OrgID": "tenant-a"},
		ServiceName: "scion-hub",
	})
	if err != nil {
		t.Fatalf("NewLoggerProvider: %v", err)
	}
	defer cleanup()

	logger := slog.New(withHubAttr(NewOTelHandler("scion-hub", lp), "hub-startup"))
	logger.Info("agent started", AttrAgentID, "agent-1", AttrSubsystem, "hub.agents")
	flushProvider(t, lp)

	exports := rec.snapshot()
	if len(exports) == 0 {
		t.Fatal("collector received no export")
	}
	got := exports[0]
	if got.path != "/otlp/v1/logs" {
		t.Errorf("path = %q, want /otlp/v1/logs", got.path)
	}
	if v := got.headers.Get("X-Scope-OrgID"); v != "tenant-a" {
		t.Errorf("X-Scope-OrgID = %q, want tenant-a", v)
	}
	if v := resourceAttr(got.req, "service.name"); v != "scion-hub" {
		t.Errorf("resource service.name = %q, want scion-hub", v)
	}
	if v := resourceAttr(got.req, "service.namespace"); v != OTelServiceNamespace {
		t.Errorf("resource service.namespace = %q, want %q", v, OTelServiceNamespace)
	}
	if v := resourceAttr(got.req, "service.version"); v == "" {
		t.Error("resource service.version is empty")
	}
	attrs := firstRecordAttrs(got.req)
	if attrs[AttrHub] != "hub-startup" || attrs[AttrAgentID] != "agent-1" || attrs[AttrSubsystem] != "hub.agents" {
		t.Errorf("record attributes = %v, want hub=hub-startup agent_id=agent-1 subsystem=hub.agents", attrs)
	}
}

// exportedRecords returns the attributes of every record the collector
// received, in order, with the record body under "body".
func exportedRecords(rec *httpCollector) []map[string]string {
	var out []map[string]string
	for _, e := range rec.snapshot() {
		for _, rl := range e.req.GetResourceLogs() {
			for _, sl := range rl.GetScopeLogs() {
				for _, lr := range sl.GetLogRecords() {
					attrs := map[string]string{"body": lr.GetBody().GetStringValue()}
					for _, kv := range lr.GetAttributes() {
						attrs[kv.GetKey()] = kv.GetValue().GetStringValue()
					}
					out = append(out, attrs)
				}
			}
		}
	}
	return out
}

// TestDedicatedLoggers_OTelBridge checks that the message and artifact
// loggers also export through the OTel bridge when given a provider: each
// record marked with its log name and the hub, and records below the
// logger's level left out.
func TestDedicatedLoggers_OTelBridge(t *testing.T) {
	clearSDKOTLPEnv(t)
	SetHubName("")
	t.Cleanup(func() { SetHubName("") })
	tests := []struct {
		name    string
		logName string
		newLog  func(lp log.LoggerProvider) (*slog.Logger, func(), error)
	}{
		{"messages", MessageLogID, func(lp log.LoggerProvider) (*slog.Logger, func(), error) {
			return NewMessageLogger(MessageLoggerConfig{Component: "scion-hub", HubName: "hub-a", Level: slog.LevelInfo, OTelProvider: lp})
		}},
		{"artifacts", ArtifactLogID, func(lp log.LoggerProvider) (*slog.Logger, func(), error) {
			return NewArtifactLogger(ArtifactLoggerConfig{Component: "scion-hub", HubName: "hub-a", Level: slog.LevelInfo, OTelProvider: lp})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, rec := startHTTPCollector(t)
			lp, cleanup, err := NewLoggerProvider(context.Background(), OTelConfig{
				Endpoint:    srv.URL + "/otlp",
				Protocol:    "http",
				ServiceName: "scion-hub",
			})
			if err != nil {
				t.Fatalf("NewLoggerProvider: %v", err)
			}
			defer cleanup()
			logger, logCleanup, err := tt.newLog(lp)
			if err != nil {
				t.Fatalf("new logger: %v", err)
			}
			if logCleanup != nil {
				defer logCleanup()
			}
			logger.Debug("below the floor")
			logger.Info("kept", AttrSender, "agent:a", AttrRecipientID, "user-1")
			flushProvider(t, lp)

			got := exportedRecords(rec)
			if len(got) != 1 {
				t.Fatalf("exported %d records (%v), want only the info record", len(got), got)
			}
			r := got[0]
			if r["body"] != "kept" || r[AttrLogName] != tt.logName || r[AttrHub] != "hub-a" ||
				r[AttrSender] != "agent:a" || r[AttrRecipientID] != "user-1" {
				t.Errorf("record = %v, want body kept, %s=%s, hub=hub-a and the sender attributes", r, AttrLogName, tt.logName)
			}
		})
	}
}

// TestNewLogBridgeHandler checks the server log's bridge handler: records
// carry the server log name, and a nil provider yields no handler.
func TestNewLogBridgeHandler(t *testing.T) {
	clearSDKOTLPEnv(t)
	SetHubName("")
	if h := newLogBridgeHandler("scion-hub", ServerLogID, "", nil, nil); h != nil {
		t.Fatalf("handler for a nil provider = %T, want nil", h)
	}
	srv, rec := startHTTPCollector(t)
	lp, cleanup, err := NewLoggerProvider(context.Background(), OTelConfig{Endpoint: srv.URL, Protocol: "http"})
	if err != nil {
		t.Fatalf("NewLoggerProvider: %v", err)
	}
	defer cleanup()
	slog.New(newLogBridgeHandler("scion-hub", ServerLogID, "", lp, nil)).WithGroup("g").Info("server line", "k", "v")
	flushProvider(t, lp)
	got := exportedRecords(rec)
	if len(got) != 1 || got[0][AttrLogName] != ServerLogID {
		t.Errorf("records = %v, want one with %s=%s at the top level", got, AttrLogName, ServerLogID)
	}
}

// TestNewLoggerProvider_ShutdownAfterCancel checks that the cleanup still
// exports the records buffered at shutdown when the context the provider was
// built with is already cancelled.
func TestNewLoggerProvider_ShutdownAfterCancel(t *testing.T) {
	clearSDKOTLPEnv(t)
	srv, rec := startHTTPCollector(t)

	ctx, cancel := context.WithCancel(context.Background())
	lp, cleanup, err := NewLoggerProvider(ctx, OTelConfig{
		Endpoint: srv.URL + "/otlp",
		Protocol: "http",
	})
	if err != nil {
		cancel()
		t.Fatalf("NewLoggerProvider: %v", err)
	}
	slog.New(NewOTelHandler("scion-hub", lp)).Info("buffered at shutdown")
	cancel()
	cleanup()

	records := 0
	for _, e := range rec.snapshot() {
		for _, rl := range e.req.GetResourceLogs() {
			for _, sl := range rl.GetScopeLogs() {
				records += len(sl.GetLogRecords())
			}
		}
	}
	if records != 1 {
		t.Errorf("collector received %d records, want the 1 buffered at shutdown", records)
	}
}

// TestNewLoggerProvider_HTTPConflicts checks that plaintext and TLS options
// are refused together on the HTTP path too.
func TestNewLoggerProvider_HTTPConflicts(t *testing.T) {
	for _, cfg := range []OTelConfig{
		{Endpoint: "http://loki:3100/otlp", Protocol: "http", SkipTLSVerify: true},
		{Endpoint: "http://loki:3100/otlp", Protocol: "http", CAFile: "/nonexistent/ca.pem"},
		{Endpoint: "https://loki:3100/otlp", Protocol: "http", Insecure: true},
		{Endpoint: "loki:3100", Protocol: "udp"},
	} {
		if _, _, err := NewLoggerProvider(context.Background(), cfg); err == nil {
			t.Errorf("NewLoggerProvider(%+v) succeeded, want an error", cfg)
		}
	}
}

// TestInitOTelLogging_LogOnlyEndpoint checks that SCION_OTEL_LOG_ENDPOINT
// enables the bridge on its own and that, with it set, the shared
// SCION_OTEL_* headers and TLS variables are not used: the shared
// collector's credential must not reach the log destination.
func TestInitOTelLogging_LogOnlyEndpoint(t *testing.T) {
	clearSDKOTLPEnv(t)
	srv, rec := startHTTPCollector(t)
	t.Setenv(EnvOTelLogEnable, "")
	t.Setenv(EnvOTelEndpoint, "127.0.0.1:1")
	t.Setenv(EnvOTelHeaders, `{"Authorization":"Bearer shared-collector-secret"}`)
	t.Setenv(EnvOTelCAFile, "/nonexistent/shared-ca.pem")
	t.Setenv(EnvOTelInsecure, "")
	t.Setenv(EnvOTelSkipTLSVerify, "")
	t.Setenv(EnvOTelCertFile, "")
	t.Setenv(EnvOTelKeyFile, "")
	t.Setenv(EnvOTelLogEndpoint, srv.URL+"/otlp")
	t.Setenv(EnvOTelLogProtocol, "http")
	t.Setenv(EnvOTelLogHeaders, `{"X-Scope-OrgID":"tenant-b"}`)
	t.Setenv(EnvOTelLogInsecure, "")

	lp, cleanup, err := InitOTelLogging(context.Background(), OTelConfig{ServiceName: "scion-broker"})
	if err != nil {
		t.Fatalf("InitOTelLogging: %v", err)
	}
	if lp == nil {
		t.Fatal("expected a LoggerProvider from SCION_OTEL_LOG_ENDPOINT alone")
	}
	defer cleanup()
	slog.New(NewOTelHandler("scion-broker", lp)).Info("broker ready")
	flushProvider(t, lp)

	exports := rec.snapshot()
	if len(exports) == 0 {
		t.Fatal("log destination received no export")
	}
	if v := exports[0].headers.Get("X-Scope-OrgID"); v != "tenant-b" {
		t.Errorf("X-Scope-OrgID = %q, want tenant-b", v)
	}
	if v := exports[0].headers.Get("Authorization"); v != "" {
		t.Errorf("shared SCION_OTEL_HEADERS reached the log destination: Authorization = %q", v)
	}
	if v := resourceAttr(exports[0].req, "service.name"); v != "scion-broker" {
		t.Errorf("resource service.name = %q, want scion-broker", v)
	}
}

// TestInitOTelLogging_LogOnlyEndpointBadProtocol checks that an unknown
// SCION_OTEL_LOG_PROTOCOL is an error rather than a silent gRPC fallback.
func TestInitOTelLogging_LogOnlyEndpointBadProtocol(t *testing.T) {
	clearSDKOTLPEnv(t)
	t.Setenv(EnvOTelLogEnable, "")
	t.Setenv(EnvOTelEndpoint, "")
	t.Setenv(EnvOTelLogEndpoint, "http://127.0.0.1:1/otlp")
	t.Setenv(EnvOTelLogProtocol, "http/json")
	t.Setenv(EnvOTelLogHeaders, "")
	t.Setenv(EnvOTelLogInsecure, "")
	if _, _, err := InitOTelLogging(context.Background(), OTelConfig{}); err == nil {
		t.Fatal("InitOTelLogging succeeded with SCION_OTEL_LOG_PROTOCOL=http/json")
	}
}

// TestHubAttrHandler checks the hub attribute: the applied hub name wins
// over the startup name per record, and WithGroup keeps it top-level.
func TestHubAttrHandler(t *testing.T) {
	SetHubName("")
	t.Cleanup(func() { SetHubName("") })
	var buf bytes.Buffer
	h := withHubAttr(slog.NewJSONHandler(&buf, nil), "startup-hub")
	logger := slog.New(h)

	decode := func() map[string]any {
		t.Helper()
		var m map[string]any
		if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
			t.Fatalf("decoding %q: %v", buf.String(), err)
		}
		buf.Reset()
		return m
	}

	logger.Info("one")
	if got := decode()[AttrHub]; got != "startup-hub" {
		t.Errorf("hub = %v, want startup-hub", got)
	}

	SetHubName("applied-hub")
	logger.With("k", "v").Info("two")
	if got := decode()[AttrHub]; got != "applied-hub" {
		t.Errorf("hub after SetHubName = %v, want applied-hub", got)
	}

	logger.WithGroup("g").Info("three", "k", "v")
	m := decode()
	if got := m[AttrHub]; got != "applied-hub" {
		t.Errorf("hub under WithGroup = %v (record %v), want a top-level applied-hub", got, m)
	}
	if g, ok := m["g"].(map[string]any); !ok || g["k"] != "v" || g[AttrHub] != nil {
		t.Errorf("group g = %v, want {k: v} without hub", m["g"])
	}

	SetHubName("")
	if withHubAttr(nil, "x") != nil {
		t.Error("withHubAttr(nil) should be nil")
	}
	var empty bytes.Buffer
	slog.New(withHubAttr(slog.NewJSONHandler(&empty, nil), "")).Info("no hub")
	if strings.Contains(empty.String(), `"hub"`) {
		t.Errorf("record without any hub name carries a hub attribute: %s", empty.String())
	}
}
