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

// Bridge between the hub's logQuerier and pkg/hub/lokilog: the Loki query
// service the handlers read from, and the experiment gate in front of it.
// Backend selection lives in logquery.go next to the Cloud Logging service.

import (
	"context"
	"log/slog"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/lokilog"
)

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

// lokiLogQuerier serves the Scion logs from Grafana Loki through lokilog:
// the server, message and artifact logs the hub and broker export, and the
// agent log the agents forward. It reports no GCP project, so the web UI
// shows no Cloud Logging links.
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

func (q *lokiLogQuerier) LogBackend() string   { return LogBackendLoki }
func (q *lokiLogQuerier) GCPProjectID() string { return "" }
func (q *lokiLogQuerier) Close() error         { return nil }

// lokiOptions converts the hub's options. Severity is canonicalized. The
// log IDs are the Cloud Logging ones, which lokilog's log names repeat.
func lokiOptions(opts LogQueryOptions) (lokilog.Options, error) {
	if err := validateLogQueryOptions(opts); err != nil {
		return lokilog.Options{}, err
	}
	severity := ""
	if opts.Severity != "" {
		severity, _ = normalizeLogSeverity(opts.Severity)
	}
	return lokilog.Options{
		LogID:         opts.LogID,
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

// Query returns the log entries opts selects, newest first.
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

// Tail streams new log entries opts selects. Since and Until are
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
