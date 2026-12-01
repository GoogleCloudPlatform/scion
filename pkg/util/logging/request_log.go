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

package logging

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	gcplog "cloud.google.com/go/logging"
	"github.com/google/uuid"
)

// Environment variable for request log file path.
const EnvRequestLogPath = "SCION_SERVER_REQUEST_LOG_PATH"

// RequestLogID is the Cloud Logging log ID used for HTTP request logs.
const RequestLogID = "scion_request_log"

// HeaderScionClient is the optional client-identification header (for example
// "mcp") recorded on Hub request and audit logs. It is untrusted client
// metadata and must be used for logging only.
const HeaderScionClient = "X-Scion-Client"

// MaxClientTagBytes bounds the sanitised X-Scion-Client value recorded in
// request logs and audit events.
const MaxClientTagBytes = 64

// SanitizeClientTag cleans an untrusted X-Scion-Client header value for
// logging only. It trims whitespace, keeps only printable ASCII token
// characters ([A-Za-z0-9._/-]) so control characters, newlines, quotes,
// spaces, ANSI escapes, and non-ASCII bytes cannot inject into logs, and caps
// the result at MaxClientTagBytes bytes.
func SanitizeClientTag(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var b strings.Builder
	for i := 0; i < len(raw) && b.Len() < MaxClientTagBytes; i++ {
		c := raw[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == '-' || c == '/' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// HttpRequest mirrors google.logging.type.HttpRequest for structured JSON output.
type HttpRequest struct {
	RequestMethod string `json:"requestMethod"`
	RequestUrl    string `json:"requestUrl"`
	RequestSize   int64  `json:"requestSize,omitempty"`
	Status        int    `json:"status"`
	ResponseSize  int64  `json:"responseSize"`
	UserAgent     string `json:"userAgent,omitempty"`
	RemoteIp      string `json:"remoteIp"`
	ServerIp      string `json:"serverIp,omitempty"`
	Referer       string `json:"referer,omitempty"`
	Latency       string `json:"latency"`
	Protocol      string `json:"protocol"`
}

// RequestMeta holds mutable request-scoped metadata that handlers can enrich.
type RequestMeta struct {
	mu        sync.Mutex
	ProjectID string
	AgentID   string
	BrokerID  string
	RequestID string
	TraceID   string
	Component string
	Client    string

	// AuthType and AuthAttrs are set by the auth layer via SetRequestAuth
	// once it has classified (or rejected) the credential. Auth calls
	// SetRequestAuth on this shared, pointer-identical RequestMeta —
	// reachable from every context derived from the one RequestLogMiddleware
	// installs — and RequestLogMiddleware reads it back after next returns,
	// so a request auth rejects outright is logged too.
	AuthType  string
	AuthAttrs []slog.Attr

	// deferToNested is set when the RequestLogMiddleware that installed this
	// record was built with DeferToNestedRequestLog. nestedLogged is set by
	// a RequestLogMiddleware nested directly inside that one once this
	// request's line has been written (by it, or below it through loggers
	// that deferred in turn), so the deferring logger writes none.
	// nestedSlowLogged is set the same way once a slow-request line has
	// been written. All three are read and written under mu.
	deferToNested    bool
	nestedLogged     bool
	nestedSlowLogged bool
}

// InstrumentedResponseWriter captures status code and bytes written.
type InstrumentedResponseWriter struct {
	http.ResponseWriter
	statusCode   int
	bytesWritten int64
	wroteHeader  bool
}

func (w *InstrumentedResponseWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.statusCode = code
		w.wroteHeader = true
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *InstrumentedResponseWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytesWritten += int64(n)
	return n, err
}

// Hijack implements http.Hijacker for WebSocket support.
func (w *InstrumentedResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := w.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, fmt.Errorf("hijack not supported")
}

// Flush implements http.Flusher for streaming support.
func (w *InstrumentedResponseWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap returns the underlying ResponseWriter.
func (w *InstrumentedResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// Context key for RequestMeta.
type requestMetaKey struct{}

// AuthTypeKey is the context key for the authentication method.
// Defined here so both the auth middleware and request logger can use it
// without circular imports.
type AuthTypeKey struct{}

// ContextWithRequestMeta stores RequestMeta in the context.
func ContextWithRequestMeta(ctx context.Context, meta *RequestMeta) context.Context {
	return context.WithValue(ctx, requestMetaKey{}, meta)
}

// RequestMetaFromContext retrieves RequestMeta from the context.
func RequestMetaFromContext(ctx context.Context) *RequestMeta {
	meta, _ := ctx.Value(requestMetaKey{}).(*RequestMeta)
	return meta
}

// SetRequestProjectID sets the project ID on the request metadata in context.
func SetRequestProjectID(ctx context.Context, projectID string) {
	if meta := RequestMetaFromContext(ctx); meta != nil {
		meta.mu.Lock()
		meta.ProjectID = projectID
		meta.mu.Unlock()
	}
}

// SetRequestAgentID sets the agent ID on the request metadata in context.
func SetRequestAgentID(ctx context.Context, agentID string) {
	if meta := RequestMetaFromContext(ctx); meta != nil {
		meta.mu.Lock()
		meta.AgentID = agentID
		meta.mu.Unlock()
	}
}

// SetRequestBrokerID sets the broker ID on the request metadata in context.
func SetRequestBrokerID(ctx context.Context, brokerID string) {
	if meta := RequestMetaFromContext(ctx); meta != nil {
		meta.mu.Lock()
		meta.BrokerID = brokerID
		meta.mu.Unlock()
	}
}

// SetRequestAuth records the outcome of authentication for RequestLogMiddleware
// to render once the request completes: the coarse auth mechanism (authType,
// e.g. "uat", "agent", "jwt") plus any additional attributes the caller wants
// attached to the request-log line (for example a user_id, principal_kind, or
// a "credential" group). Logging does not interpret attrs — callers control
// exactly what is rendered, and nothing is logged if SetRequestAuth is never
// called (e.g. a request with no credential at all).
//
// Safe to call more than once per request (e.g. once per credential branch as
// auth narrows down the token type); the last call before the handler chain
// returns wins. See RequestMeta.AuthType/AuthAttrs for why this indirection
// through a shared, mutable, pointer-identity struct is necessary once
// RequestLogMiddleware wraps auth instead of being wrapped by it.
func SetRequestAuth(ctx context.Context, authType string, attrs ...slog.Attr) {
	if meta := RequestMetaFromContext(ctx); meta != nil {
		meta.mu.Lock()
		meta.AuthType = authType
		meta.AuthAttrs = attrs
		meta.mu.Unlock()
	}
}

// RequestLoggerConfig configures the dedicated request logger.
type RequestLoggerConfig struct {
	FilePath    string         // From SCION_SERVER_REQUEST_LOG_PATH
	CloudClient *gcplog.Client // Shared GCP client (nil if not enabled)
	CircuitOpen func() bool    // Returns true when circuit breaker is open (nil = never open)
	ProjectID   string         // For trace URL formatting
	Component   string         // "scion-server", "scion-hub", "scion-broker"
	HubName     string         // Logical hub identity for log labels
	HubID       string         // Stable unique hub instance ID for log labels
	UseGCP      bool           // Format output as GCP-compatible JSON
	Foreground  bool           // If true, suppress stdout output
	Level       slog.Leveler   // Floor, consulted per record (nil = info)
}

// NewRequestLogger creates a dedicated request logger with the configured outputs.
// Returns the logger, a cleanup function, and any error.
func NewRequestLogger(cfg RequestLoggerConfig) (*slog.Logger, func(), error) {
	var handlers []slog.Handler
	var cleanups []func()

	opts := &slog.HandlerOptions{Level: cfg.Level}

	// File handler
	if cfg.FilePath != "" {
		f, err := os.OpenFile(cfg.FilePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			return nil, nil, fmt.Errorf("opening request log file %s: %w", cfg.FilePath, err)
		}
		handlers = append(handlers, slog.NewJSONHandler(f, opts))
		cleanups = append(cleanups, func() {
			_ = f.Sync()
			_ = f.Close()
		})
	}

	// Cloud handler
	if cfg.CloudClient != nil {
		ch := NewCloudHandlerFromClient(cfg.CloudClient, RequestLogID, cfg.Component, cfg.HubName, cfg.HubID, cfg.Level)
		var cloudHandler slog.Handler = ch
		if cfg.CircuitOpen != nil {
			cloudHandler = &circuitGatedHandler{inner: ch, circuitOpen: cfg.CircuitOpen}
		}
		handlers = append(handlers, cloudHandler)
		cleanups = append(cleanups, func() {
			// Shutdown flush failure: counted (writer=cloud,
			// reason=flush_error); still no stderr line here.
			if err := ch.logger.Flush(); err != nil {
				CloudWriter().RecordFailure(CloudReasonFlushError)
			}
		})
	}

	// Stdout fallback: only if NOT foreground AND no other targets configured
	if !cfg.Foreground && len(handlers) == 0 {
		handlers = append(handlers, newStdoutHandler(stdoutWriter(), opts, cfg.Component, cfg.HubName, cfg.UseGCP, false))
	}

	// If no handlers at all (foreground with no file/cloud), use discard
	if len(handlers) == 0 {
		return slog.New(slog.DiscardHandler), nil, nil
	}

	var handler slog.Handler
	if len(handlers) == 1 {
		handler = handlers[0]
	} else {
		handler = newMultiHandler(handlers...)
	}

	cleanup := func() {
		for _, fn := range cleanups {
			fn()
		}
	}

	return slog.New(handler), cleanup, nil
}

// IsRequestLoggerEnabled reports whether l writes HTTP request logs to at
// least one sink (not nil and not slog.DiscardHandler).
func IsRequestLoggerEnabled(l *slog.Logger) bool {
	return l != nil && l.Handler() != slog.DiscardHandler
}

// PathPattern defines a URL pattern for extracting project/agent IDs.
type PathPattern struct {
	Prefix     string // e.g. "/api/v1/projects/"
	ProjectIdx int    // segment index after prefix for project ID (-1 if N/A)
	AgentIdx   int    // segment index after prefix for agent ID (-1 if N/A)
}

// HubPathPatterns returns the URL patterns for the Hub API.
func HubPathPatterns() []PathPattern {
	return []PathPattern{
		{Prefix: "/api/v1/projects/", ProjectIdx: 0, AgentIdx: -1},
		{Prefix: "/api/v1/agents/", ProjectIdx: -1, AgentIdx: 0},
	}
}

// BrokerPathPatterns returns the URL patterns for the Broker API.
func BrokerPathPatterns() []PathPattern {
	return []PathPattern{
		{Prefix: "/api/v1/projects/", ProjectIdx: 0, AgentIdx: -1},
		{Prefix: "/api/v1/agents/", ProjectIdx: -1, AgentIdx: 0},
	}
}

// extractIDsFromPath extracts project and agent IDs from the URL path
// using the provided patterns.
func extractIDsFromPath(path string, patterns []PathPattern) (projectID, agentID string) {
	for _, p := range patterns {
		if !strings.HasPrefix(path, p.Prefix) {
			continue
		}
		remainder := path[len(p.Prefix):]
		segments := strings.Split(strings.TrimSuffix(remainder, "/"), "/")

		if p.ProjectIdx >= 0 && p.ProjectIdx < len(segments) && segments[p.ProjectIdx] != "" {
			projectID = segments[p.ProjectIdx]
		}
		if p.AgentIdx >= 0 && p.AgentIdx < len(segments) && segments[p.AgentIdx] != "" {
			agentID = segments[p.AgentIdx]
		}
		return
	}
	return
}

// DefaultSlowRequestThreshold is the default duration after which an HTTP
// request is logged as slow when no explicit threshold is configured.
const DefaultSlowRequestThreshold = 10 * time.Second

// RequestLogOption configures RequestLogMiddleware.
type RequestLogOption func(*requestLogOptions)

type requestLogOptions struct {
	deferToNested bool
}

// DeferToNestedRequestLog makes a RequestLogMiddleware write no line for a
// request that a RequestLogMiddleware nested directly inside it has already
// logged (itself, or below it through loggers that deferred in turn). Use
// it on an outer chain that mounts a handler with its own request logger
// (the web server mounting the Hub API), so such a request is logged once,
// by the inner logger, which sees the inner chain's auth attribution. A
// request the outer chain answers without reaching an inner logger is
// still logged by the outer one. The deferring logger still writes the
// slow-request line when its own elapsed time is over its threshold and no
// nested logger wrote one, so time spent in the outer chain is not lost.
// Only the logger built with this option is ever suppressed: two nested
// loggers without it both log, each with its own request ID.
func DeferToNestedRequestLog() RequestLogOption {
	return func(o *requestLogOptions) { o.deferToNested = true }
}

// RequestLogMiddleware creates HTTP middleware that logs each request
// to the dedicated request logger using the HttpRequest format.
// slowThreshold controls when a request is logged as slow; zero uses
// DefaultSlowRequestThreshold. Streaming responses (Content-Type:
// text/event-stream) are exempt from the slow request check.
func RequestLogMiddleware(logger *slog.Logger, component string, patterns []PathPattern, slowThreshold time.Duration, opts ...RequestLogOption) func(http.Handler) http.Handler {
	if slowThreshold <= 0 {
		slowThreshold = DefaultSlowRequestThreshold
	}
	var o requestLogOptions
	for _, opt := range opts {
		opt(&o)
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()

			// The record of the request logger directly enclosing this
			// one, if any; told below when this line is written.
			enclosing := RequestMetaFromContext(r.Context())

			// Extract and normalize trace ID from headers.
			traceID := ExtractTraceIDFromHeaders(r)

			// Generate request ID if no trace header present
			requestID := uuid.New().String()

			// Best-effort extract project/agent IDs from path
			projectID, agentID := extractIDsFromPath(r.URL.Path, patterns)

			// Sanitise untrusted X-Scion-Client header for logging only.
			clientTag := SanitizeClientTag(r.Header.Get(HeaderScionClient))

			// Create request metadata and store in context
			meta := &RequestMeta{
				ProjectID: projectID,
				AgentID:   agentID,
				RequestID: requestID,
				TraceID:   traceID,
				Component: component,
				Client:    clientTag,

				deferToNested: o.deferToNested,
			}
			ctx := ContextWithRequestMeta(r.Context(), meta)
			r = r.WithContext(ctx)

			// Echo the request ID so a caller and this line can be joined
			// without parsing the body, and so APIError responses that choose
			// to surface it (writeErrorFromErr) agree with what got logged.
			w.Header().Set("X-Request-ID", requestID)

			// Wrap response writer
			wrapped := &InstrumentedResponseWriter{
				ResponseWriter: w,
				statusCode:     http.StatusOK,
			}

			aborted := ServeCatchingAbort(next, wrapped, r)

			// Read final metadata (handlers/auth may have enriched it).
			// auth_type and its attributes are read here, after next returns,
			// so that a request auth rejects outright (writing a response and
			// never calling next further down) still reaches this point with
			// wrapped.statusCode set to whatever auth wrote, and with
			// AuthType/AuthAttrs set if auth called SetRequestAuth before
			// rejecting. A request with no credential at all leaves AuthType
			// empty.
			meta.mu.Lock()
			finalProjectID := meta.ProjectID
			finalAgentID := meta.AgentID
			finalBrokerID := meta.BrokerID
			finalAuthType := meta.AuthType
			finalAuthAttrs := append([]slog.Attr(nil), meta.AuthAttrs...)
			nestedLogged := meta.nestedLogged
			slowLogged := meta.nestedSlowLogged
			meta.mu.Unlock()

			duration := time.Since(start)

			// Log slow requests via the default logger, exempting streaming
			// responses. This runs for a deferring logger too, so time spent
			// outside a nested logger still counts; a request a nested logger
			// already logged as slow gets no second slow-request line.
			contentType := strings.ToLower(wrapped.Header().Get("Content-Type"))
			isStreaming := strings.HasPrefix(contentType, "text/event-stream")
			isUpgrade := r.Header.Get("Upgrade") != ""
			if !isStreaming && !isUpgrade && duration > slowThreshold && !slowLogged {
				slog.Info("Slow request",
					slog.String("method", r.Method),
					slog.String("path", RequestPath(r)),
					slog.Duration("elapsed", duration),
					slog.Int("status", wrapped.statusCode),
				)
				slowLogged = true
			}

			// A nested request logger already wrote this request's line.
			if nestedLogged {
				tellEnclosingLogger(enclosing, slowLogged)
				if aborted {
					panic(http.ErrAbortHandler)
				}
				return
			}

			// Build HttpRequest struct
			httpReq := HttpRequest{
				RequestMethod: r.Method,
				RequestUrl:    RedactURL(r.URL),
				RequestSize:   r.ContentLength,
				Status:        wrapped.statusCode,
				ResponseSize:  wrapped.bytesWritten,
				UserAgent:     r.UserAgent(),
				RemoteIp:      r.RemoteAddr,
				Referer:       RedactReferer(r.Referer()),
				Latency:       fmt.Sprintf("%.3fs", duration.Seconds()),
				Protocol:      r.Proto,
			}

			// Determine log level
			level := slog.LevelInfo
			if wrapped.statusCode >= 500 {
				level = slog.LevelError
			} else if wrapped.statusCode >= 400 {
				level = slog.LevelWarn
			}

			// Build attrs
			attrs := []slog.Attr{
				slog.Group("httpRequest",
					slog.String("requestMethod", httpReq.RequestMethod),
					slog.String("requestUrl", httpReq.RequestUrl),
					slog.Int64("requestSize", httpReq.RequestSize),
					slog.Int("status", httpReq.Status),
					slog.Int64("responseSize", httpReq.ResponseSize),
					slog.String("userAgent", httpReq.UserAgent),
					slog.String("remoteIp", httpReq.RemoteIp),
					slog.String("referer", httpReq.Referer),
					slog.String("latency", httpReq.Latency),
					slog.String("protocol", httpReq.Protocol),
				),
				slog.String(AttrComponent, component),
				slog.String(AttrProjectID, finalProjectID),
				slog.String(AttrAgentID, finalAgentID),
				slog.String(AttrBrokerID, finalBrokerID),
				slog.String(AttrAuthType, finalAuthType),
				slog.String(AttrRequestID, requestID),
			}

			if traceID != "" {
				attrs = append(attrs, slog.String(AttrTraceID, traceID))
			}
			if clientTag != "" {
				attrs = append(attrs, slog.String(AttrClient, clientTag))
			}

			// E.2a: principal/credential attributes set by auth via
			// SetRequestAuth (e.g. user_id, principal_kind, a "credential"
			// decoration group). Emitted only when auth actually set them.
			attrs = append(attrs, finalAuthAttrs...)
			if aborted {
				attrs = append(attrs, slog.Bool(AttrAborted, true))
			}

			logger.LogAttrs(ctx, level, "", attrs...)
			tellEnclosingLogger(enclosing, slowLogged)
			if aborted {
				panic(http.ErrAbortHandler)
			}
		})
	}
}

// tellEnclosingLogger records on enclosing, the record of the request
// logger directly enclosing this one (nil if none), that this request's
// line has been written and, if slowLogged, that a slow-request line has
// been too. Only a logger built with DeferToNestedRequestLog is told.
func tellEnclosingLogger(enclosing *RequestMeta, slowLogged bool) {
	if enclosing == nil {
		return
	}
	enclosing.mu.Lock()
	if enclosing.deferToNested {
		enclosing.nestedLogged = true
		if slowLogged {
			enclosing.nestedSlowLogged = true
		}
	}
	enclosing.mu.Unlock()
}

// AttrAborted marks a request line whose response was aborted mid-way
// (the handler panicked with http.ErrAbortHandler).
const AttrAborted = "aborted"

// ServeCatchingAbort calls next.ServeHTTP and reports whether it ended by
// panicking with http.ErrAbortHandler, the net/http signal to cut the
// client connection without completing the response (a proxied stream
// that lost its upstream after the headers went out). A request logger
// uses it so the aborted request is still logged; it must then panic
// with http.ErrAbortHandler itself so the server still aborts the
// response. Any other panic propagates unchanged.
func ServeCatchingAbort(next http.Handler, w http.ResponseWriter, r *http.Request) (aborted bool) {
	defer func() {
		if !aborted {
			return
		}
		switch p := recover(); p {
		case nil: // runtime.Goexit: nothing to recover; unwinding continues and the caller never resumes
		case http.ErrAbortHandler: // compared by identity, as net/http does
		default:
			panic(p)
		}
	}()
	aborted = true
	next.ServeHTTP(w, r)
	aborted = false
	return false
}
