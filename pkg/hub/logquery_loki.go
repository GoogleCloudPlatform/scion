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
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/lokilog"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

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
	errMsgNoMessageLogBackend     = "Message logs require Cloud Logging, which is not configured"
	errMsgNoDiagnosticsLogBackend = "No log backend is configured. Configure a GCP project ID for Cloud Logging (SCION_CLOUD_LOGGING=true), or start the hub with SCION_LOG_QUERY_BACKEND=loki and SCION_LOKI_URL and enable the " + experiments.LokiLogBackend + " experiment."
)

// logBackendNamer is implemented by a logQuerier that is not Cloud
// Logging. A querier without it (Cloud Logging, test fakes) is Cloud
// Logging.
type logBackendNamer interface {
	LogBackend() string
}

// messageLogSupporter is implemented by a logQuerier that may not hold the
// message log (scion-messages). A querier without it holds it.
type messageLogSupporter interface {
	SupportsMessageLogs() bool
}

// logQueryBackend returns the backend name of q.
func logQueryBackend(q logQuerier) string {
	if n, ok := q.(logBackendNamer); ok {
		return n.LogBackend()
	}
	return LogBackendCloudLogging
}

// logQuerySupportsMessageLogs reports whether q holds the message log.
func logQuerySupportsMessageLogs(q logQuerier) bool {
	if m, ok := q.(messageLogSupporter); ok {
		return m.SupportsMessageLogs()
	}
	return true
}

// logQuery returns the log query service the log handlers read from, or
// nil when none is configured or the configured backend's experiment is
// off. Handlers call it once per request and use the returned value, so a
// concurrent experiment change cannot turn it nil between the check and
// the call.
func (s *Server) logQuery() logQuerier {
	q := s.logQueryService
	if q == nil {
		return nil
	}
	if logQueryBackend(q) == LogBackendLoki && !s.experimentEnabled(experiments.LokiLogBackend) {
		return nil
	}
	return q
}

// messageLogQuery is logQuery for the message log handlers: nil also when
// the backend does not hold the message log.
func (s *Server) messageLogQuery() logQuerier {
	q := s.logQuery()
	if q == nil || !logQuerySupportsMessageLogs(q) {
		return nil
	}
	return q
}

// errLogNotInLoki is returned for a query of a log Loki does not hold.
var errLogNotInLoki = errors.New("log is not available from Loki")

// lokiLogQuerier serves the server log (hub and broker) from Grafana Loki
// through lokilog. It reports no GCP project, so the web UI shows no Cloud
// Logging links, and no message log, so message log endpoints answer 501.
type lokiLogQuerier struct {
	client *lokilog.Client
}

// newLokiLogQuerier builds the Loki query service for cfg.
func newLokiLogQuerier(cfg lokilog.Config) (*lokiLogQuerier, error) {
	client, err := lokilog.New(cfg)
	if err != nil {
		return nil, err
	}
	return &lokiLogQuerier{client: client}, nil
}

func (q *lokiLogQuerier) LogBackend() string        { return LogBackendLoki }
func (q *lokiLogQuerier) SupportsMessageLogs() bool { return false }
func (q *lokiLogQuerier) GCPProjectID() string      { return "" }
func (q *lokiLogQuerier) Close() error              { return nil }

// lokiOptions converts the hub's options for the server log. Severity is
// canonicalized; a log ID other than the server log is errLogNotInLoki.
func lokiOptions(opts LogQueryOptions) (lokilog.Options, error) {
	if err := validateLogQueryOptions(opts); err != nil {
		return lokilog.Options{}, err
	}
	if opts.LogID != "" && opts.LogID != logging.ServerLogID {
		return lokilog.Options{}, fmt.Errorf("%w: %s", errLogNotInLoki, opts.LogID)
	}
	severity := ""
	if opts.Severity != "" {
		severity, _ = normalizeLogSeverity(opts.Severity)
	}
	return lokilog.Options{
		AgentID:       opts.AgentID,
		ProjectID:     opts.ProjectID,
		BrokerID:      opts.BrokerID,
		ParticipantID: opts.ParticipantID,
		HubName:       opts.HubName,
		Severity:      severity,
		Sources:       opts.Sources,
		Search:        opts.Search,
		Limit:         opts.Tail,
	}, nil
}

// Query returns the server log entries opts selects, newest first.
func (q *lokiLogQuerier) Query(ctx context.Context, opts LogQueryOptions) (*LogQueryResult, error) {
	lo, err := lokiOptions(opts)
	if err != nil {
		return nil, err
	}
	slog.Debug("querying loki logs", "limit", lo.Limit)
	entries, err := q.client.Query(ctx, lo, opts.Since, opts.Until)
	if err != nil {
		return nil, err
	}
	result := &LogQueryResult{Entries: make([]CloudLogEntry, 0, len(entries))}
	for _, e := range entries {
		result.Entries = append(result.Entries, lokiEntryToCloudLogEntry(e))
	}
	return result, nil
}

// Tail streams new server log entries opts selects. Since and Until are
// ignored, as for the Cloud Logging tail. The returned cancel function stops
// the stream; the channel closes once it has.
func (q *lokiLogQuerier) Tail(ctx context.Context, opts LogQueryOptions) (<-chan CloudLogEntry, func(), error) {
	lo, err := lokiOptions(opts)
	if err != nil {
		return nil, nil, err
	}
	tailCtx, stop := context.WithCancel(ctx)
	src, stopSrc, err := q.client.Tail(tailCtx, lo)
	if err != nil {
		stop()
		return nil, nil, err
	}
	cancel := func() {
		stop()
		stopSrc()
	}
	out := make(chan CloudLogEntry, cap(src))
	go func() {
		defer close(out)
		for e := range src {
			select {
			case out <- lokiEntryToCloudLogEntry(e):
			case <-tailCtx.Done():
				// The source closes its channel once it sees tailCtx done;
				// drain it so it never blocks on a send.
				drainLokiEntries(src)
				return
			}
		}
	}()
	return out, cancel, nil
}

// drainLokiEntries reads ch until it is closed.
func drainLokiEntries(ch <-chan lokilog.Entry) {
	for range ch {
		continue
	}
}

// lokiEntryToCloudLogEntry converts a Loki entry to the response shape.
// The log name keeps the bare log ID, which classifySource matches.
func lokiEntryToCloudLogEntry(e lokilog.Entry) CloudLogEntry {
	entry := CloudLogEntry{
		Timestamp:   e.Timestamp,
		Severity:    e.Severity,
		Message:     e.Message,
		JSONPayload: e.Payload,
		InsertID:    e.ID,
		LogName:     e.LogName,
	}
	if len(e.Labels) > 0 {
		entry.Labels = e.Labels
	}
	return entry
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
