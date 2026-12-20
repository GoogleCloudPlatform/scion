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
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"time"

	gcplog "cloud.google.com/go/logging"
	logpb "cloud.google.com/go/logging/apiv2/loggingpb"

	"github.com/GoogleCloudPlatform/scion/pkg/util/logging/loglevel"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
)

// Environment variable names for Cloud Logging configuration.
const (
	EnvCloudLogging       = "SCION_CLOUD_LOGGING"
	EnvCloudLoggingLogID  = "SCION_CLOUD_LOGGING_LOG_ID"
	EnvGCPProjectID       = "SCION_GCP_PROJECT_ID"
	EnvGoogleCloudProject = "GOOGLE_CLOUD_PROJECT"
)

// Default buffer limits for Cloud Logging.
const (
	// DefaultBufferedByteLimit is the maximum bytes the Cloud Logging
	// client will buffer before dropping entries (8 MiB).
	DefaultBufferedByteLimit = 8 << 20
	// DefaultClientTimeout is the timeout for creating a Cloud Logging
	// client (covers initial connection and credential fetch).
	DefaultClientTimeout = 15 * time.Second
)

// CloudLoggingConfig holds configuration for direct Cloud Logging.
type CloudLoggingConfig struct {
	// ProjectID is the GCP project ID.
	ProjectID string
	// LogID is the log name within Cloud Logging.
	LogID string
	// Component is the server component name (e.g., "scion-hub").
	Component string
	// HubName is the logical hub identity used in the "hub" log label.
	HubName string
	// HubID is the stable unique hub instance ID used in the "hub_id" log label.
	HubID string
	// BufferedByteLimit is the maximum bytes the Cloud Logging client
	// will buffer. Prevents unbounded memory growth when Cloud Logging
	// is temporarily unavailable. Default: 8 MiB.
	BufferedByteLimit int
	// ClientTimeout is the timeout for creating the Cloud Logging client.
	// Default: 15s.
	ClientTimeout time.Duration
}

// CloudHandler is a slog.Handler that sends log entries directly to
// Google Cloud Logging using the client library.
type CloudHandler struct {
	logger    *gcplog.Logger
	client    *gcplog.Client
	level     slog.Leveler // nil means info
	component string
	hubName   string
	hubID     string
	hostname  string
	projectID string
	version   string
	attrs     []slog.Attr
	groups    []string

	// logHook, when non-nil, receives each entry instead of sending
	// it to the Cloud Logging API. Used only in tests.
	logHook func(gcplog.Entry)
	// stats receives the writer=cloud write count; nil means CloudWriter().
	// Set only in tests. Shared by derived handlers.
	stats *CloudWriteStats
}

// writeStats returns the writer=cloud counters this handler reports to.
func (h *CloudHandler) writeStats() *CloudWriteStats {
	if h.stats != nil {
		return h.stats
	}
	return CloudWriter()
}

// NewCloudHandler creates a new CloudHandler that sends logs to Cloud Logging.
// level is consulted on every record, so a slog.Leveler that tracks the
// shared level state (see ResolveLogLeveler) follows later level changes; a
// plain slog.Level gives a fixed floor.
// Returns the handler, a cleanup function to flush and close the client, and any error.
func NewCloudHandler(ctx context.Context, config CloudLoggingConfig, level slog.Leveler) (*CloudHandler, func(), error) {
	projectID := config.ProjectID
	if projectID == "" {
		projectID = resolveProjectID()
	}
	if projectID == "" {
		return nil, nil, fmt.Errorf("GCP project ID is required: set SCION_GCP_PROJECT_ID or GOOGLE_CLOUD_PROJECT")
	}

	logID := config.LogID
	if logID == "" {
		logID = resolveLogID()
	}

	// Apply a timeout to client creation so we don't hang indefinitely
	// when the GCP metadata service is unreachable.
	clientTimeout := config.ClientTimeout
	if clientTimeout <= 0 {
		clientTimeout = DefaultClientTimeout
	}
	clientCtx, clientCancel := context.WithTimeout(ctx, clientTimeout)
	defer clientCancel()

	client, err := gcplog.NewClient(clientCtx, projectID)
	if err != nil {
		return nil, nil, fmt.Errorf("creating Cloud Logging client: %w", err)
	}
	// Count client-reported errors under writer=cloud before any other
	// client method is called (gcplog requires OnError to be set first).
	// The hook prints the client's line directly to stderr, not through
	// slog or the Cloud handler (owner-approved, ptone 17dd4ceb).
	stats := CloudWriter()
	client.OnError = cloudClientOnError(stats, os.Stderr)

	// Apply a bounded buffer to prevent unbounded memory growth when
	// Cloud Logging is temporarily unavailable.
	bufLimit := config.BufferedByteLimit
	if bufLimit <= 0 {
		bufLimit = DefaultBufferedByteLimit
	}
	logger := client.Logger(logID, gcplog.BufferedByteLimit(bufLimit))

	hostname, _ := os.Hostname()

	handler := &CloudHandler{
		logger:    logger,
		client:    client,
		level:     level,
		component: config.Component,
		hubName:   config.HubName,
		hubID:     config.HubID,
		hostname:  hostname,
		projectID: projectID,
		version:   version.Short(),
	}

	cleanup := func() {
		if err := logger.Flush(); err != nil {
			stats.RecordFailure(CloudReasonFlushError)
			fmt.Fprintf(os.Stderr, "error flushing Cloud Logging: %v\n", err)
		}
		if err := client.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "error closing Cloud Logging client: %v\n", err)
		}
	}

	return handler, cleanup, nil
}

// Enabled implements slog.Handler.
func (h *CloudHandler) Enabled(_ context.Context, level slog.Level) bool {
	floor := slog.LevelInfo
	if h.level != nil {
		floor = h.level.Level()
	}
	return level >= floor
}

// Handle implements slog.Handler.
func (h *CloudHandler) Handle(_ context.Context, r slog.Record) error {
	// Build the payload map
	payload := make(map[string]any)
	payload["message"] = r.Message
	payload["component"] = h.component

	// Add pre-configured attrs
	target := payload
	for _, group := range h.groups {
		sub := make(map[string]any)
		target[group] = sub
		target = sub
	}
	topLevel := len(h.groups) == 0
	for _, a := range h.attrs {
		if topLevel {
			a = renameTopLevelMessageAttr(a)
		}
		addAttrToMap(target, a)
	}

	// Add record attrs
	r.Attrs(func(a slog.Attr) bool {
		if topLevel {
			a = renameTopLevelMessageAttr(a)
		}
		addAttrToMap(target, a)
		return true
	})

	// Build source location
	var sourceLocation *logpb.LogEntrySourceLocation
	if r.PC != 0 {
		fs := runtime.CallersFrames([]uintptr{r.PC})
		f, _ := fs.Next()
		sourceLocation = &logpb.LogEntrySourceLocation{
			File:     f.File,
			Line:     int64(f.Line),
			Function: f.Function,
		}
	}

	// Add serviceContext for GCP Error Reporting (all levels)
	payload["serviceContext"] = map[string]any{
		"service": h.component,
		"version": h.version,
	}

	// ERROR+ only: stack trace and @type for GCP Error Reporting
	if r.Level >= slog.LevelError {
		if _, hasST := payload["stack_trace"]; !hasST {
			payload["stack_trace"] = string(debug.Stack())
		}
		if _, hasType := payload["@type"]; !hasType {
			payload["@type"] = errorReportingType
		}
	}

	// Map slog level to Cloud Logging severity
	severity := slogLevelToSeverity(r.Level)

	// Build labels, promoting agent_id/project_id from attrs
	labels := map[string]string{
		"component": h.component,
	}
	addHubLabel(labels, h.hubName)
	if h.hubID != "" {
		labels["hub_id"] = h.hubID
	}
	if h.hostname != "" {
		labels["node"] = h.hostname
	}
	for _, a := range h.attrs {
		promoteAttrToLabels(labels, a)
	}
	r.Attrs(func(a slog.Attr) bool {
		promoteAttrToLabels(labels, a)
		return true
	})

	entry := gcplog.Entry{
		Severity:       severity,
		Payload:        payload,
		SourceLocation: sourceLocation,
		Labels:         labels,
		Timestamp:      r.Time,
	}
	if traceID, ok := payload[AttrTraceID].(string); ok {
		if normalized := NormalizeTraceID(traceID); normalized != "" {
			payload[AttrTraceID] = normalized
			entry.Trace = FormatCloudTraceResource(h.projectID, normalized)
			entry.Labels[gcpTraceIDLabelKey] = normalized
		}
	}

	// Promote httpRequest to top-level entry field if present.
	if reqMap, ok := payload["httpRequest"].(map[string]any); ok {
		entry.HTTPRequest = mapToCloudHTTPRequest(reqMap)
		delete(payload, "httpRequest")
		delete(payload, "message")
	}

	// The failure ratio's denominator, counted before the test hook so tests
	// see it.
	h.writeStats().RecordWrite()
	if h.logHook != nil {
		h.logHook(entry)
		return nil
	}
	h.logger.Log(entry)
	return nil
}

// WithAttrs implements slog.Handler.
func (h *CloudHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	newAttrs := make([]slog.Attr, len(h.attrs)+len(attrs))
	copy(newAttrs, h.attrs)
	copy(newAttrs[len(h.attrs):], attrs)
	return &CloudHandler{
		logger:    h.logger,
		client:    h.client,
		level:     h.level,
		component: h.component,
		hubName:   h.hubName,
		hubID:     h.hubID,
		hostname:  h.hostname,
		projectID: h.projectID,
		version:   h.version,
		attrs:     newAttrs,
		groups:    h.groups,
		logHook:   h.logHook,
		stats:     h.stats,
	}
}

// WithGroup implements slog.Handler.
func (h *CloudHandler) WithGroup(name string) slog.Handler {
	newGroups := make([]string, len(h.groups)+1)
	copy(newGroups, h.groups)
	newGroups[len(h.groups)] = name
	return &CloudHandler{
		logger:    h.logger,
		client:    h.client,
		level:     h.level,
		component: h.component,
		hubName:   h.hubName,
		hubID:     h.hubID,
		hostname:  h.hostname,
		projectID: h.projectID,
		version:   h.version,
		attrs:     h.attrs,
		groups:    newGroups,
		logHook:   h.logHook,
		stats:     h.stats,
	}
}

// Client returns the underlying Cloud Logging client.
// This allows reuse of the same client connection for multiple loggers.
func (h *CloudHandler) Client() *gcplog.Client {
	return h.client
}

// NewCloudHandlerFromClient creates a CloudHandler from an existing client.
// This avoids opening a second connection for the request log stream.
// hubID is optional — when non-empty, it is emitted as the "hub_id" label.
func NewCloudHandlerFromClient(client *gcplog.Client, logID, component, hubName, hubID string, level slog.Leveler) *CloudHandler {
	logger := client.Logger(logID)
	hostname, _ := os.Hostname()
	return &CloudHandler{
		logger:    logger,
		client:    client,
		level:     level,
		component: component,
		hubName:   hubName,
		hubID:     hubID,
		hostname:  hostname,
		projectID: resolveProjectID(),
		version:   version.Short(),
	}
}

// slogLevelToSeverity maps slog.Level to Cloud Logging severity.
func slogLevelToSeverity(level slog.Level) gcplog.Severity {
	switch {
	case level >= slog.LevelError:
		return gcplog.Error
	case level >= slog.LevelWarn:
		return gcplog.Warning
	case level >= slog.LevelInfo:
		return gcplog.Info
	default:
		return gcplog.Debug
	}
}

// renameTopLevelMessageAttr renames a top-level "message" attribute (directly
// or inside an inlined empty-key group) to gcpAttrMessageKey so it does not
// overwrite CloudHandler's payload["message"] set from r.Message.
func renameTopLevelMessageAttr(a slog.Attr) slog.Attr {
	if a.Key == GCPKeyMessage {
		return slog.Attr{Key: gcpAttrMessageKey, Value: a.Value}
	}
	if a.Key == "" {
		v := a.Value.Resolve()
		if v.Kind() == slog.KindGroup {
			members := v.Group()
			renamed := make([]slog.Attr, len(members))
			for i, m := range members {
				renamed[i] = renameTopLevelMessageAttr(m)
			}
			return slog.Attr{Value: slog.GroupValue(renamed...)}
		}
	}
	return a
}

// addAttrToMap adds a slog.Attr to a map, handling nested groups. Every
// Cloud Logging handler renders its attributes here, through cloudAttrValue.
func addAttrToMap(m map[string]any, a slog.Attr) {
	val := a.Value.Resolve()
	if val.Kind() == slog.KindGroup {
		sub := make(map[string]any)
		for _, ga := range val.Group() {
			addAttrToMap(sub, ga)
		}
		if a.Key == "" {
			// Inline group (no key)
			for k, v := range sub {
				m[k] = v
			}
		} else {
			m[a.Key] = sub
		}
		return
	}
	m[a.Key] = cloudAttrValue(val)
}

// promoteAttrToLabels checks if a slog.Attr should be promoted to a GCP label.
func promoteAttrToLabels(labels map[string]string, a slog.Attr) {
	switch a.Key {
	case AttrAgentID, AttrProjectID, AttrBrokerID:
		if v := a.Value.String(); v != "" {
			labels[a.Key] = v
		}
	}
}

// resolveProjectID returns the GCP project ID from environment variables.
// Priority: SCION_GCP_PROJECT_ID > GOOGLE_CLOUD_PROJECT
func resolveProjectID() string {
	if v := os.Getenv(EnvGCPProjectID); v != "" {
		return v
	}
	return os.Getenv(EnvGoogleCloudProject)
}

// Cloud Logging log IDs for the server's log streams.
const (
	// ServerLogID is the Cloud Logging log ID for the main server log.
	ServerLogID = "scion-server"
	// AgentLogID is the Cloud Logging log ID for the agent log.
	AgentLogID = "scion-agents"
)

// resolveLogID returns the Cloud Logging log ID from environment variables.
// Defaults to ServerLogID if not set.
func resolveLogID() string {
	if v := os.Getenv(EnvCloudLoggingLogID); v != "" {
		return v
	}
	return ServerLogID
}

// isCloudLoggingEnabled checks if direct Cloud Logging is enabled via env var.
func isCloudLoggingEnabled() bool {
	val := os.Getenv(EnvCloudLogging)
	return val == "true" || val == "1" || val == "yes"
}

// IsCloudLoggingEnabled is the exported version for use in cmd/.
func IsCloudLoggingEnabled() bool {
	return isCloudLoggingEnabled()
}

// ResolveProjectID returns the GCP project ID from environment variables.
// Returns empty string if no project is configured.
func ResolveProjectID() string {
	return resolveProjectID()
}

// ResolveLogLevel returns the current level floor for the main CloudHandler,
// the request logger and the message logger. It is debug when the debug flag
// is set; otherwise it is the most verbose level in the shared level spec
// (SCION_LOG_LEVEL, server.log_level, including per-component levels),
// clamped so it is never above info.
//
// The clamp matters because the request and message logs are an access and
// audit trail that the shared level filter does not gate: the level spec may
// lower their floor (debug) but must not raise it, or warn/error would
// silently drop every successful request entry. The main CloudHandler is
// still raised to the configured level by the filter that Setup and
// SetupWithOTel install around it.
//
// ResolveLogLevel is a snapshot; use ResolveLogLeveler for a handler that
// must follow later changes such as a settings reload.
func ResolveLogLevel(debug bool) slog.Level {
	if debug {
		return slog.LevelDebug
	}
	return min(loglevel.MinLevel().Level(), slog.LevelInfo)
}

// ResolveLogLeveler returns a slog.Leveler that evaluates ResolveLogLevel on
// every call, so a handler built with it follows changes to the shared level
// state (for example server.log_level applied on a settings reload) instead
// of keeping the floor it was constructed with.
func ResolveLogLeveler(debug bool) slog.Leveler {
	return resolvedLeveler{debug: debug}
}

type resolvedLeveler struct{ debug bool }

func (l resolvedLeveler) Level() slog.Level { return ResolveLogLevel(l.debug) }

// FormatLogID returns the configured log ID (for display purposes).
func FormatLogID() string {
	return resolveLogID()
}

// FormatProjectID returns the resolved project ID (for display purposes).
func FormatProjectID() string {
	id := resolveProjectID()
	if id == "" {
		return "(auto-detect)"
	}
	// Redact to show only partial for security
	if len(id) > 8 {
		return id[:4] + "..." + strconv.Itoa(len(id)) + " chars"
	}
	return id
}

// mapToCloudHTTPRequest converts a map (from slog.Group attrs) to a
// gcplog.HTTPRequest for promotion to a top-level LogEntry field.
func mapToCloudHTTPRequest(m map[string]any) *gcplog.HTTPRequest {
	getString := func(key string) string {
		if v, ok := m[key].(string); ok {
			return v
		}
		return ""
	}
	getInt := func(key string) int {
		switch v := m[key].(type) {
		case int:
			return v
		case int64:
			return int(v)
		case float64:
			return int(v)
		}
		return 0
	}
	getInt64 := func(key string) int64 {
		switch v := m[key].(type) {
		case int64:
			return v
		case int:
			return int64(v)
		case float64:
			return int64(v)
		}
		return 0
	}

	method := getString("requestMethod")
	rawURL := getString("requestUrl")
	userAgent := getString("userAgent")
	referer := getString("referer")
	protocol := getString("protocol")
	latencyStr := getString("latency")

	// Build a minimal *http.Request for the Cloud Logging client.
	parsedURL, _ := url.Parse(rawURL)
	if parsedURL == nil {
		parsedURL = &url.URL{}
	}
	req := &http.Request{
		Method: method,
		URL:    parsedURL,
		Proto:  protocol,
		Header: http.Header{},
	}
	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}
	if referer != "" {
		req.Header.Set("Referer", referer)
	}

	var latency time.Duration
	if latencyStr != "" {
		latency, _ = time.ParseDuration(latencyStr)
	}

	return &gcplog.HTTPRequest{
		Request:      req,
		RequestSize:  getInt64("requestSize"),
		Status:       getInt("status"),
		ResponseSize: getInt64("responseSize"),
		Latency:      latency,
		RemoteIP:     getString("remoteIp"),
	}
}
