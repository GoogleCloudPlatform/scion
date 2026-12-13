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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/lokilog"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"

	gcplog "cloud.google.com/go/logging"
	logv2 "cloud.google.com/go/logging/apiv2"
	loggingpb "cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/logging/logadmin"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"
)

// logQuerier is the subset of LogQueryService used by the hub handlers.
// Handler tests substitute a fake to record the options they build.
type logQuerier interface {
	Query(ctx context.Context, opts LogQueryOptions) (*LogQueryResult, error)
	Tail(ctx context.Context, opts LogQueryOptions) (<-chan CloudLogEntry, func(), error)
	GCPProjectID() string
	Close() error
}

// Log query backends: the values of LogQueryConfig.Backend and of the
// logBackend field of the diagnostics logs response.
const (
	LogBackendCloudLogging = "cloud_logging"
	LogBackendLoki         = "loki"
)

// LogQueryConfig selects the backend the hub reads logs from, for the
// agent log viewer, Admin Diagnostics and message logs.
type LogQueryConfig struct {
	// Backend is "" or LogBackendCloudLogging for Google Cloud Logging,
	// built when a GCP project ID is found in the environment (the behaviour
	// before other backends existed), or LogBackendLoki for Grafana Loki,
	// which serves only while the hub.loki_log_backend experiment is on.
	Backend string
	// Loki configures the Loki client when Backend is LogBackendLoki.
	Loki lokilog.Config
}

// Messages of the 501 answers when no log backend serves a request.
const (
	errMsgNoLogBackend            = "No log backend is configured (Cloud Logging or Loki)"
	errMsgNoDiagnosticsLogBackend = "No log backend is configured. Configure a GCP project ID for Cloud Logging (SCION_CLOUD_LOGGING=true), or start the hub with SCION_LOG_QUERY_BACKEND=loki and SCION_LOKI_URL and enable the " + experiments.LokiLogBackend + " experiment."
)

// logBackendNamer is implemented by a logQuerier that is not Cloud
// Logging. A querier without it (Cloud Logging, test fakes) is Cloud
// Logging.
type logBackendNamer interface {
	LogBackend() string
}

// logQueryBackend returns the backend name of q.
func logQueryBackend(q logQuerier) string {
	if n, ok := q.(logBackendNamer); ok {
		return n.LogBackend()
	}
	return LogBackendCloudLogging
}

// LogQueryService queries Google Cloud Logging for structured log entries.
type LogQueryService struct {
	client     *logadmin.Client
	tailClient *logv2.Client
	projectID  string
}

// CloudLogEntry represents a structured log entry from Cloud Logging.
type CloudLogEntry struct {
	Timestamp      time.Time              `json:"timestamp"`
	Severity       string                 `json:"severity"`
	Message        string                 `json:"message"`
	Labels         map[string]string      `json:"labels,omitempty"`
	Resource       map[string]interface{} `json:"resource,omitempty"`
	JSONPayload    map[string]interface{} `json:"jsonPayload,omitempty"`
	InsertID       string                 `json:"insertId"`
	SourceLocation *LogSourceLocation     `json:"sourceLocation,omitempty"`
	LogName        string                 `json:"logName,omitempty"` // Full Cloud Logging log name (e.g. "projects/my-project/logs/scion-server")
}

// LogSourceLocation identifies the source code location of a log entry.
type LogSourceLocation struct {
	File     string `json:"file,omitempty"`
	Line     string `json:"line,omitempty"`
	Function string `json:"function,omitempty"`
}

// LogQueryOptions configures a Cloud Logging query.
type LogQueryOptions struct {
	AgentID       string
	ProjectID     string
	BrokerID      string
	ParticipantID string // DEF-128b: when set, restrict message logs to entries where this user is a participant (sender or recipient)
	LogID         string // Cloud Logging log ID (e.g. "scion-messages"); empty = default log
	Tail          int
	Since         time.Time
	Until         time.Time
	Severity      string
	PageToken     string
	Sources       []string // optional: "hub", "broker", "agent", "messages", "artifacts" — restricts to matching logs/subsystems
	Search        string   // optional: substring match on jsonPayload.message
	HubName       string   // optional: filter by hub label to scope logs to this hub instance
}

// LogQueryResult contains the result of a log query.
type LogQueryResult struct {
	Entries       []CloudLogEntry `json:"entries"`
	NextPageToken string          `json:"nextPageToken,omitempty"`
	HasMore       bool            `json:"hasMore"`
}

// NewLogQueryService creates a LogQueryService. Returns an error if the
// logadmin client cannot be created.
func NewLogQueryService(ctx context.Context, projectID string) (*LogQueryService, error) {
	if projectID == "" {
		return nil, fmt.Errorf("GCP project ID is required")
	}

	client, err := logadmin.NewClient(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("creating logadmin client: %w", err)
	}

	// Create the apiv2 client for TailLogEntries streaming.
	tailClient, err := logv2.NewClient(ctx)
	if err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("creating logging apiv2 client: %w", err)
	}

	return &LogQueryService{
		client:     client,
		tailClient: tailClient,
		projectID:  projectID,
	}, nil
}

// GCPProjectID returns the GCP project the service queries.
func (s *LogQueryService) GCPProjectID() string { return s.projectID }

// Close releases resources held by the LogQueryService.
func (s *LogQueryService) Close() error {
	var firstErr error
	if err := s.tailClient.Close(); err != nil {
		firstErr = err
	}
	if err := s.client.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// Query returns log entries matching the given options.
func (s *LogQueryService) Query(ctx context.Context, opts LogQueryOptions) (*LogQueryResult, error) {
	if err := validateLogQueryOptions(opts); err != nil {
		return nil, err
	}
	filter := BuildLogFilter(opts, s.projectID)

	tail := opts.Tail
	if tail <= 0 {
		tail = 200
	}
	if tail > 1000 {
		tail = 1000
	}

	slog.Debug("querying cloud logs", "filter", filter, "tail", tail)

	it := s.client.Entries(ctx,
		logadmin.Filter(filter),
		logadmin.NewestFirst(),
	)

	var entries []CloudLogEntry
	for len(entries) < tail {
		entry, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("reading log entries: %w", err)
		}
		entries = append(entries, ConvertLogEntry(entry))
	}

	return &LogQueryResult{
		Entries: entries,
	}, nil
}

// logSeverityNames is the closed set of Cloud Logging severity names a log
// query accepts. It is the one table behind the request check
// (logSeverityParam), the service check (validateLogQueryOptions) and the
// severity clause of BuildLogFilter.
var logSeverityNames = []string{
	"DEFAULT", "DEBUG", "INFO", "NOTICE", "WARNING", "ERROR", "CRITICAL", "ALERT", "EMERGENCY",
}

// errInvalidLogSeverity is returned for a severity outside logSeverityNames.
var errInvalidLogSeverity = errors.New("severity must be one of: " + strings.Join(logSeverityNames, ", "))

// normalizeLogSeverity returns the logSeverityNames entry that s names,
// ignoring ASCII case. A value with any non-ASCII byte is refused before
// matching, so Unicode case folding can never turn it into a name; the
// result is always the table constant, never the caller's bytes.
func normalizeLogSeverity(s string) (string, bool) {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return "", false
		}
	}
	for _, name := range logSeverityNames {
		if strings.EqualFold(s, name) {
			return name, true
		}
	}
	return "", false
}

// validateLogQueryOptions checks the options before a filter is built.
// An empty severity means no severity filter.
func validateLogQueryOptions(opts LogQueryOptions) error {
	if opts.Severity != "" {
		if _, ok := normalizeLogSeverity(opts.Severity); !ok {
			return errInvalidLogSeverity
		}
	}
	return nil
}

// messageRecordFilter restricts message log queries to message records:
// entries tagged log_kind=event (lifecycle and delivery acknowledgement
// lines) are left out, as are entries with neither a sender nor a
// recipient label (older lifecycle lines written before the tag).
// "NOT x = v" also matches entries without the label; "x:*" tests that
// the label is present.
var messageRecordFilter = fmt.Sprintf(
	`NOT labels.%s = %q AND (labels.%s:* OR labels.%s:*)`,
	logging.AttrLogKind, logging.LogKindEvent, logging.AttrSender, logging.AttrRecipient)

// BuildLogFilter constructs a Cloud Logging filter string from the options.
// When projectID is provided and opts.LogID is set, a logName filter is added
// to restrict results to the specific Cloud Logging log.
func BuildLogFilter(opts LogQueryOptions, projectID ...string) string {
	var parts []string

	if opts.LogID != "" && len(projectID) > 0 && projectID[0] != "" {
		parts = append(parts, fmt.Sprintf(`logName = "projects/%s/logs/%s"`, projectID[0], opts.LogID))
	} else if len(projectID) > 0 && projectID[0] != "" {
		// Restrict to known Scion log names (whitelist). This excludes Cloud SQL,
		// GCE audit, load balancer, and all other non-Scion logs in the project.
		// The request log (scion_request_log) is excluded implicitly since it is
		// not in the whitelist.
		pid := projectID[0]
		parts = append(parts, fmt.Sprintf(
			`(logName = "projects/%s/logs/%s" OR logName = "projects/%s/logs/%s" OR logName = "projects/%s/logs/%s" OR logName = "projects/%s/logs/%s")`,
			pid, logging.ServerLogID, pid, logging.AgentLogID, pid, logging.MessageLogID, pid, logging.ArtifactLogID))
	}
	if opts.AgentID != "" && opts.LogID == logging.MessageLogID {
		// For message logs, match where this agent is either the recipient
		// (recipient_id) or the sender (sender_id). Uses unique IDs rather
		// than slugs to prevent cross-agent leakage when agents share a name.
		parts = append(parts, fmt.Sprintf(
			`(labels.recipient_id = %q OR labels.sender_id = %q)`,
			opts.AgentID, opts.AgentID))
	} else if opts.AgentID != "" {
		parts = append(parts, fmt.Sprintf(`labels.agent_id = %q`, opts.AgentID))
	}
	if opts.LogID == logging.MessageLogID {
		parts = append(parts, messageRecordFilter)
	}
	// DEF-128b: participant scoping. When ParticipantID is set, restrict
	// results to entries where that user is either the sender or the
	// recipient. This mirrors the hub-store ParticipantID filter
	// (handlers_messages.go:258-260).
	//
	// Unconditional on LogID: an access-control constraint must not be
	// conditional on a log-routing value set by a different author at a
	// different layer. If ParticipantID is set, it applies.
	if opts.ParticipantID != "" {
		parts = append(parts, fmt.Sprintf(
			`(labels.recipient_id = %q OR labels.sender_id = %q)`,
			opts.ParticipantID, opts.ParticipantID))
	}
	if opts.ProjectID != "" {
		parts = append(parts, fmt.Sprintf(`labels.project_id = %q`, opts.ProjectID))
	}
	if opts.BrokerID != "" {
		parts = append(parts, fmt.Sprintf(`labels.broker_id = %q`, opts.BrokerID))
	}
	if !opts.Since.IsZero() {
		parts = append(parts, fmt.Sprintf(`timestamp >= %q`, opts.Since.UTC().Format(time.RFC3339Nano)))
	}
	if !opts.Until.IsZero() {
		parts = append(parts, fmt.Sprintf(`timestamp < %q`, opts.Until.UTC().Format(time.RFC3339Nano)))
	}
	if opts.Severity != "" {
		// Defence in depth only: Query and Tail refuse an unknown severity
		// (validateLogQueryOptions) before they build a filter, so the clause
		// is never dropped silently on their path. The clause carries the
		// table constant, never the caller's bytes.
		if sev, ok := normalizeLogSeverity(opts.Severity); ok {
			parts = append(parts, "severity >= "+sev)
		}
	}
	if opts.HubName != "" {
		parts = append(parts, fmt.Sprintf(`labels.hub = %q`, opts.HubName))
	}

	if len(opts.Sources) > 0 && len(projectID) > 0 && projectID[0] != "" {
		pid := projectID[0]
		var srcParts []string
		for _, src := range opts.Sources {
			switch src {
			case "hub":
				srcParts = append(srcParts, fmt.Sprintf(
					`(logName = "projects/%s/logs/%s" AND jsonPayload.subsystem =~ "^hub\\.")`, pid, logging.ServerLogID))
			case "broker":
				srcParts = append(srcParts, fmt.Sprintf(
					`(logName = "projects/%s/logs/%s" AND jsonPayload.subsystem =~ "^broker\\.")`, pid, logging.ServerLogID))
			case "agent":
				srcParts = append(srcParts, fmt.Sprintf(
					`logName = "projects/%s/logs/%s"`, pid, logging.AgentLogID))
			case "messages":
				srcParts = append(srcParts, fmt.Sprintf(
					`logName = "projects/%s/logs/%s"`, pid, logging.MessageLogID))
			case "artifacts":
				srcParts = append(srcParts, fmt.Sprintf(
					`logName = "projects/%s/logs/%s"`, pid, logging.ArtifactLogID))
			}
		}
		if len(srcParts) > 0 {
			parts = append(parts, "("+strings.Join(srcParts, " OR ")+")")
		}
	}

	if opts.Search != "" {
		// Escape backslashes first, then double quotes, to avoid double-escaping.
		escaped := strings.ReplaceAll(opts.Search, `\`, `\\`)
		escaped = strings.ReplaceAll(escaped, `"`, `\"`)
		parts = append(parts, fmt.Sprintf(`jsonPayload.message:"%s"`, escaped))
	}

	return strings.Join(parts, " AND ")
}

// ConvertLogEntry converts a Cloud Logging Entry to a CloudLogEntry.
func ConvertLogEntry(entry *gcplog.Entry) CloudLogEntry {
	e := CloudLogEntry{
		Timestamp: entry.Timestamp,
		Severity:  entry.Severity.String(),
		Labels:    entry.Labels,
		InsertID:  entry.InsertID,
		LogName:   entry.LogName,
	}

	// Extract payload
	switch p := entry.Payload.(type) {
	case string:
		e.Message = p
	case map[string]interface{}:
		e.JSONPayload = p
		if msg, ok := p["message"].(string); ok {
			e.Message = msg
		}
	default:
		// For other types, try JSON marshaling to extract a map
		if p != nil {
			data, err := json.Marshal(p)
			if err == nil {
				payload := make(map[string]interface{})
				if json.Unmarshal(data, &payload) == nil {
					e.JSONPayload = payload
					if msg, ok := payload["message"].(string); ok {
						e.Message = msg
					}
				}
			}
		}
	}

	// Extract resource info
	if res := entry.Resource; res != nil {
		resMap := map[string]interface{}{
			"type": res.GetType(),
		}
		if labels := res.GetLabels(); len(labels) > 0 {
			labelsMap := make(map[string]interface{}, len(labels))
			for k, v := range labels {
				labelsMap[k] = v
			}
			resMap["labels"] = labelsMap
		}
		e.Resource = resMap
	}

	// Extract source location
	if sl := entry.SourceLocation; sl != nil {
		e.SourceLocation = &LogSourceLocation{
			File:     sl.GetFile(),
			Line:     fmt.Sprintf("%d", sl.GetLine()),
			Function: sl.GetFunction(),
		}
	}

	return e
}

// Tail opens a streaming session using the Cloud Logging TailLogEntries API.
// It sends matching log entries to the returned channel. The caller must call
// the returned cancel function to stop the stream and release resources.
func (s *LogQueryService) Tail(ctx context.Context, opts LogQueryOptions) (<-chan CloudLogEntry, func(), error) {
	if err := validateLogQueryOptions(opts); err != nil {
		return nil, nil, err
	}
	filter := BuildLogFilter(opts, s.projectID)

	stream, err := s.tailClient.TailLogEntries(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("opening tail stream: %w", err)
	}

	req := &loggingpb.TailLogEntriesRequest{
		ResourceNames: []string{fmt.Sprintf("projects/%s", s.projectID)},
		Filter:        filter,
		BufferWindow:  durationpb.New(2 * time.Second),
	}
	if err := stream.Send(req); err != nil {
		_ = stream.CloseSend()
		return nil, nil, fmt.Errorf("sending tail request: %w", err)
	}

	ch := make(chan CloudLogEntry, 64)
	cancel := func() {
		_ = stream.CloseSend()
	}

	go func() {
		defer close(ch)
		for {
			resp, err := stream.Recv()
			if err == io.EOF {
				return
			}
			if err != nil {
				if ctx.Err() != nil {
					return // context cancelled
				}
				slog.Error("tail stream recv error", "error", err)
				return
			}
			for _, entry := range resp.GetEntries() {
				converted := ConvertProtoLogEntry(entry)
				select {
				case ch <- converted:
				case <-ctx.Done():
					return
				}
			}
		}
	}()

	return ch, cancel, nil
}

// ConvertProtoLogEntry converts a proto LogEntry (from TailLogEntries) to a CloudLogEntry.
func ConvertProtoLogEntry(entry *loggingpb.LogEntry) CloudLogEntry {
	e := CloudLogEntry{
		Severity: entry.GetSeverity().String(),
		Labels:   entry.GetLabels(),
		InsertID: entry.GetInsertId(),
		LogName:  entry.GetLogName(),
	}

	if ts := entry.GetTimestamp(); ts != nil {
		e.Timestamp = ts.AsTime()
	}

	// Extract payload
	switch p := entry.GetPayload().(type) {
	case *loggingpb.LogEntry_TextPayload:
		e.Message = p.TextPayload
	case *loggingpb.LogEntry_JsonPayload:
		// Convert structpb to map via JSON round-trip
		data, err := protojson.Marshal(p.JsonPayload)
		if err == nil {
			payload := make(map[string]interface{})
			if json.Unmarshal(data, &payload) == nil {
				e.JSONPayload = payload
				if msg, ok := payload["message"].(string); ok {
					e.Message = msg
				}
			}
		}
	}

	// Extract resource info
	if res := entry.GetResource(); res != nil {
		resMap := map[string]interface{}{
			"type": res.GetType(),
		}
		if labels := res.GetLabels(); len(labels) > 0 {
			labelsMap := make(map[string]interface{}, len(labels))
			for k, v := range labels {
				labelsMap[k] = v
			}
			resMap["labels"] = labelsMap
		}
		e.Resource = resMap
	}

	// Extract source location
	if sl := entry.GetSourceLocation(); sl != nil {
		e.SourceLocation = &LogSourceLocation{
			File:     sl.GetFile(),
			Line:     fmt.Sprintf("%d", sl.GetLine()),
			Function: sl.GetFunction(),
		}
	}

	return e
}

// newLogQueryService builds the log query service cfg selects, or returns
// nil when none applies: Cloud Logging needs a GCP project ID in the
// environment (logging.ResolveProjectID) and DisableCloudLogQuery unset,
// Loki a URL. A failure is logged and leaves the hub without a log backend.
func newLogQueryService(ctx context.Context, cfg ServerConfig) logQuerier {
	switch strings.ToLower(strings.TrimSpace(cfg.LogQuery.Backend)) {
	case "", LogBackendCloudLogging:
		projectID := cloudLogQueryProjectID(cfg)
		if projectID == "" {
			return nil
		}
		svc, err := NewLogQueryService(ctx, projectID)
		if err != nil {
			slog.Warn("Failed to initialize Cloud Logging query service", "error", err)
			return nil
		}
		slog.Info("Cloud Logging query service initialized", "project", projectID)
		return svc
	case LogBackendLoki:
		svc, err := newLokiLogQuerier(cfg.LogQuery.Loki)
		if err != nil {
			slog.Warn("Failed to initialize Loki log query service", "error", err)
			return nil
		}
		slog.Info("Loki log query service initialized; it serves while the experiment is on",
			"loki_url", svc.client.URL(), "experiment", experiments.LokiLogBackend)
		return svc
	default:
		slog.Warn("Unknown log query backend; no log query service configured",
			"backend", cfg.LogQuery.Backend, "supported", []string{LogBackendCloudLogging, LogBackendLoki})
		return nil
	}
}
