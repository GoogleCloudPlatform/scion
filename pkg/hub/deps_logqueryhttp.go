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

// Bridge between the hub's logQuerier and pkg/hub/logqueryhttp: the log
// query adapter the handlers read from while its experiment is on.

import (
	"context"
	"log/slog"
	"net/url"
	"slices"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/logqueryhttp"
)

// Messages of the 501 responses when no log backend serves a request.
const (
	errMsgNoLogBackend            = "No log backend is configured"
	errMsgNoDiagnosticsLogBackend = "No log backend is configured. For Cloud Logging, set SCION_CLOUD_LOGGING=true and configure a GCP project ID. For a log query adapter, set SCION_LOG_QUERY_URL and SCION_LOG_QUERY_TOKEN and enable the " + experiments.LogQueryHTTP + " experiment."
)

// logQuery returns the log query service the log handlers read from, or nil
// when there is none: the configured adapter while its experiment is on,
// else Cloud Logging. Handlers call it once per request, so an experiment
// change cannot switch the service between the nil check and the call.
func (s *Server) logQuery() logQuerier {
	if s.logQueryAdapter != nil && s.experimentEnabled(experiments.LogQueryHTTP) {
		return s.logQueryAdapter
	}
	return s.logQueryService
}

// newLogQueryAdapter builds the adapter client for cfg, or returns nil when
// no URL is configured or cfg is invalid, which is logged.
func newLogQueryAdapter(cfg logqueryhttp.Config) logQuerier {
	if cfg.URL == "" {
		return nil
	}
	client, err := logqueryhttp.New(cfg)
	if err != nil {
		slog.Warn("Failed to initialize the log query adapter client", "error", err)
		return nil
	}
	slog.Info("Log query adapter configured; it is used while the experiment is on",
		"url", client.URL(), "experiment", experiments.LogQueryHTTP)
	if u, err := url.Parse(client.URL()); err == nil && u.Scheme == "http" && !IsLoopbackHost(u.Hostname()) {
		slog.Warn("The log query adapter URL uses http, so the token and the logs are sent unencrypted; use https unless the network is trusted",
			"url", client.URL())
	}
	return &httpLogQuerier{client: client}
}

// httpLogQuerier is the logQuerier of a log query adapter.
type httpLogQuerier struct {
	client *logqueryhttp.Client
}

// GCPProjectID returns "": the adapter has no Cloud Logging links.
func (q *httpLogQuerier) GCPProjectID() string { return "" }

func (q *httpLogQuerier) Close() error {
	q.client.Close()
	return nil
}

// Query returns the entries opts selects, newest first.
func (q *httpLogQuerier) Query(ctx context.Context, opts LogQueryOptions) (*LogQueryResult, error) {
	filter, err := logQueryFilter(opts)
	if err != nil {
		return nil, err
	}
	entries, err := q.client.Query(ctx, logqueryhttp.QueryRequest{
		Filter: filter,
		Since:  timeOrNil(opts.Since),
		Until:  timeOrNil(opts.Until),
		Limit:  opts.Tail,
	})
	if err != nil {
		return nil, err
	}
	result := &LogQueryResult{Entries: make([]CloudLogEntry, 0, len(entries))}
	for _, e := range entries {
		result.Entries = append(result.Entries, fromAdapterEntry(e))
	}
	return result, nil
}

// Tail streams new entries opts selects. Since, Until and Tail are ignored,
// as by the Cloud Logging tail.
func (q *httpLogQuerier) Tail(ctx context.Context, opts LogQueryOptions) (<-chan CloudLogEntry, func(), error) {
	filter, err := logQueryFilter(opts)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	src, stop, err := q.client.Tail(ctx, filter)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	out := make(chan CloudLogEntry)
	go func() {
		defer close(out)
		defer stop()
		for e := range src {
			select {
			case out <- fromAdapterEntry(e):
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, cancel, nil
}

// logQuerySources are the source names the contract defines.
var logQuerySources = []string{"hub", "broker", "agent", "messages", "artifacts"}

// logQueryFilter converts opts to the contract's filter. Source names the
// contract does not define are left out, as BuildLogFilter does.
func logQueryFilter(opts LogQueryOptions) (logqueryhttp.Filter, error) {
	if err := validateLogQueryOptions(opts); err != nil {
		return logqueryhttp.Filter{}, err
	}
	severity, _ := normalizeLogSeverity(opts.Severity)
	var sources []string
	for _, src := range opts.Sources {
		if slices.Contains(logQuerySources, src) {
			sources = append(sources, src)
		}
	}
	return logqueryhttp.Filter{
		Log:           opts.LogID,
		AgentID:       opts.AgentID,
		ProjectID:     opts.ProjectID,
		BrokerID:      opts.BrokerID,
		ParticipantID: opts.ParticipantID,
		Hub:           opts.HubName,
		Sources:       sources,
		MinSeverity:   severity,
		Search:        opts.Search,
	}, nil
}

// timeOrNil returns t in UTC, as BuildLogFilter sends it, or nil when it is
// zero.
func timeOrNil(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

func fromAdapterEntry(e logqueryhttp.Entry) CloudLogEntry {
	var loc *LogSourceLocation
	if e.SourceLocation != nil {
		loc = &LogSourceLocation{
			File:     e.SourceLocation.File,
			Line:     e.SourceLocation.Line,
			Function: e.SourceLocation.Function,
		}
	}
	return CloudLogEntry{
		Timestamp:      e.Timestamp,
		Severity:       e.Severity,
		Message:        e.Message,
		Labels:         e.Labels,
		Resource:       e.Resource,
		JSONPayload:    e.JSONPayload,
		InsertID:       e.InsertID,
		SourceLocation: loc,
		LogName:        e.LogName,
	}
}
