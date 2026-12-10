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

// Package lokilog queries the Scion logs from Grafana Loki: the server,
// message and artifact logs the hub and broker export through their OTel
// log bridge (pkg/util/logging), and the agent log the agents' telemetry
// pipeline forwards (pkg/sciontool/telemetry), all to Loki's native OTLP
// endpoint. It is the Loki counterpart of the hub's Cloud Logging query
// service, and returns entries in the same shape.
package lokilog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Config configures a Client.
type Config struct {
	// URL is Loki's base URL, for example "http://loki:3100" or a Grafana
	// Cloud logs URL. Query paths (/loki/api/v1/...) are appended to it.
	URL string
	// TenantID is sent as X-Scope-OrgID, for a multi-tenant Loki. Empty
	// sends no tenant header.
	TenantID string
	// Username and Password are sent as HTTP basic auth (Grafana Cloud: the
	// user ID and an access policy token). Set both or neither.
	Username string
	Password string

	// HTTPClient sends the requests; nil uses a client with a 30s timeout.
	HTTPClient *http.Client
	// TailInterval is how often Tail polls; 0 means 2s.
	TailInterval time.Duration
	// TailWindow is how far back each Tail poll looks, to pick up entries
	// that reach Loki late (the bridge exports in batches); 0 means 30s.
	TailWindow time.Duration
	// Now returns the current time; nil uses time.Now.
	Now func() time.Time
}

// Defaults for Config.
const (
	defaultHTTPTimeout  = 30 * time.Second
	defaultTailInterval = 2 * time.Second
	defaultTailWindow   = 30 * time.Second
	// defaultLookback is the start of a query without Since: Cloud Logging
	// reads the last 24 hours when a filter has no timestamp clause, while
	// Loki would read only one hour.
	defaultLookback = 24 * time.Hour
	// maxResponseBytes bounds a query_range response body.
	maxResponseBytes = 32 << 20
	// maxErrorBodyBytes bounds the part of an error response kept in the
	// returned error.
	maxErrorBodyBytes = 512
)

// ErrInvalidSeverity is returned for an Options.Severity that is not a
// canonical Cloud Logging severity name.
var ErrInvalidSeverity = errors.New("lokilog: unknown severity")

// Entry is one log entry, in the shape of the hub's CloudLogEntry.
type Entry struct {
	Timestamp time.Time
	Severity  string
	Message   string
	// Labels holds the labels the Cloud Logging handlers promote: agent_id,
	// project_id, broker_id, hub and component (the service name), and the
	// message and artifact attributes of those logs.
	Labels map[string]string
	// Payload holds the other attributes (subsystem, request_id, error,
	// ...) and message, like Cloud Logging's jsonPayload.
	Payload map[string]interface{}
	// ID is stable for an entry across queries, so a viewer can tell
	// entries apart and drop the ones it already shows.
	ID      string
	LogName string
}

// Client queries Loki.
type Client struct {
	base         *url.URL
	tenantID     string
	username     string
	password     string
	http         *http.Client
	tailInterval time.Duration
	tailWindow   time.Duration
	now          func() time.Time
}

// New returns a Client for cfg. It refuses a URL that is not an absolute
// http or https URL, or that carries credentials, a query or a fragment.
func New(cfg Config) (*Client, error) {
	raw := strings.TrimSpace(cfg.URL)
	if raw == "" {
		return nil, errors.New("lokilog: URL is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("lokilog: URL is malformed")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("lokilog: URL %q: scheme must be http or https", u.Redacted())
	}
	if u.Host == "" {
		return nil, fmt.Errorf("lokilog: URL %q has no host", u.Redacted())
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("lokilog: URL %q: credentials, query and fragment are not allowed (set the username and password instead)", u.Redacted())
	}
	if (cfg.Username == "") != (cfg.Password == "") {
		return nil, errors.New("lokilog: set both username and password, or neither")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""

	c := &Client{
		base:         u,
		tenantID:     cfg.TenantID,
		username:     cfg.Username,
		password:     cfg.Password,
		http:         cfg.HTTPClient,
		tailInterval: cfg.TailInterval,
		tailWindow:   cfg.TailWindow,
		now:          cfg.Now,
	}
	if c.http == nil {
		c.http = &http.Client{Timeout: defaultHTTPTimeout}
	}
	if c.tailInterval <= 0 {
		c.tailInterval = defaultTailInterval
	}
	if c.tailWindow <= 0 {
		c.tailWindow = defaultTailWindow
	}
	if c.now == nil {
		c.now = time.Now
	}
	return c, nil
}

// URL returns the configured base URL, without credentials.
func (c *Client) URL() string { return c.base.Redacted() }

// Query returns the entries opts selects between since and until, newest
// first. A zero since means 24 hours before now; a zero until means now.
func (c *Client) Query(ctx context.Context, opts Options, since, until time.Time) ([]Entry, error) {
	if !validSeverity(opts.Severity) {
		return nil, ErrInvalidSeverity
	}
	query, ok := BuildQuery(opts)
	if !ok {
		return nil, nil
	}
	now := c.now()
	if until.IsZero() {
		until = now
	}
	if since.IsZero() {
		since = until.Add(-defaultLookback)
	}
	limit := opts.limit()
	entries, err := c.queryRange(ctx, query, since, until, "backward", limit)
	if err != nil {
		return nil, err
	}
	sortNewestFirst(entries)
	if len(entries) > limit {
		entries = entries[:limit]
	}
	return entries, nil
}

// queryResponse is the query_range response for a log query.
type queryResponse struct {
	Status string `json:"status"`
	Data   struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Stream map[string]string `json:"stream"`
			// Values are [timestamp, line] pairs; a third element
			// (categorized labels) is ignored.
			Values [][]json.RawMessage `json:"values"`
		} `json:"result"`
	} `json:"data"`
}

// queryRange calls GET /loki/api/v1/query_range and converts the streams in
// the response to entries, in no particular order. start is inclusive and
// end exclusive.
func (c *Client) queryRange(ctx context.Context, query string, start, end time.Time, direction string, limit int) ([]Entry, error) {
	u := *c.base
	u.Path += "/loki/api/v1/query_range"
	params := url.Values{}
	params.Set("query", query)
	params.Set("start", strconv.FormatInt(start.UnixNano(), 10))
	params.Set("end", strconv.FormatInt(end.UnixNano(), 10))
	params.Set("direction", direction)
	params.Set("limit", strconv.Itoa(limit))
	u.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("lokilog: building request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if c.tenantID != "" {
		req.Header.Set("X-Scope-OrgID", c.tenantID)
	}
	if c.username != "" {
		req.SetBasicAuth(c.username, c.password)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("lokilog: query_range: %w", redactURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return nil, fmt.Errorf("lokilog: query_range: HTTP %d: %s", resp.StatusCode, oneLine(string(body)))
	}

	var parsed queryResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("lokilog: decoding query_range response: %w", err)
	}
	if parsed.Status != "success" {
		return nil, fmt.Errorf("lokilog: query_range status %q", parsed.Status)
	}
	if parsed.Data.ResultType != "streams" {
		return nil, fmt.Errorf("lokilog: query_range result type %q, want streams", parsed.Data.ResultType)
	}

	var entries []Entry
	for _, stream := range parsed.Data.Result {
		for _, value := range stream.Values {
			entry, err := convertValue(stream.Stream, value)
			if err != nil {
				return nil, err
			}
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

// redactURLError drops the request URL from a transport error: it holds the
// query, which carries request input such as a search string.
func redactURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// oneLine trims s and replaces control characters, so an error body cannot
// break log lines.
func oneLine(s string) string {
	s = strings.TrimSpace(s)
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

// convertValue converts one [timestamp, line] pair of a stream.
func convertValue(labels map[string]string, value []json.RawMessage) (Entry, error) {
	if len(value) < 2 {
		return Entry{}, errors.New("lokilog: query_range value has fewer than two elements")
	}
	var tsText, line string
	if err := json.Unmarshal(value[0], &tsText); err != nil {
		return Entry{}, fmt.Errorf("lokilog: query_range timestamp: %w", err)
	}
	if err := json.Unmarshal(value[1], &line); err != nil {
		return Entry{}, fmt.Errorf("lokilog: query_range line: %w", err)
	}
	ns, err := strconv.ParseInt(tsText, 10, 64)
	if err != nil {
		return Entry{}, fmt.Errorf("lokilog: query_range timestamp %q: %w", tsText, err)
	}
	return newEntry(time.Unix(0, ns).UTC(), line, labels), nil
}

// identityLabels are copied to Entry.Labels, as the Cloud Logging handler
// promotes them to labels. On the agent log, an identity the server's
// attribute leaves empty is read from the identity the agents' pipeline
// stamps (scionIdentity).
var identityLabels = []string{labelAgentID, labelProjectID, labelBrokerID, labelHub}

// scionIdentity maps an identity label to the stamped attribute that holds
// it on the agent log.
var scionIdentity = map[string]string{
	labelAgentID:   labelScionAgentID,
	labelProjectID: labelScionProjectID,
	labelBrokerID:  labelScionBrokerID,
}

// promotedLabels are the attributes the Cloud Logging handler of a
// dedicated log also promotes to labels (pkg/util/logging message_log.go and
// artifact_log.go), which the web message viewer reads from the labels.
var promotedLabels = map[string][]string{
	MessageLogName: {
		labelSender, labelSenderID, labelRecipient, labelRecipientID, "msg_type", labelLogKind,
		"urgent", "broadcasted", "cross_project", "sender_project_id", "recipient_project_id",
	},
	ArtifactLogName: {"artifact_id", "action", "outcome", "reason", "principal_kind", "principal_id"},
}

// internalLabels are Loki or OTel bookkeeping that Entry.Payload leaves out.
var internalLabels = map[string]bool{
	labelServiceName:         true,
	labelServiceNamespace:    true,
	labelSeverityNumber:      true,
	labelSeverityText:        true,
	labelDetectedLevel:       true,
	labelLogName:             true,
	"level":                  true,
	"service_version":        true,
	"service_instance_id":    true,
	"observed_timestamp":     true,
	"flags":                  true,
	"scope_name":             true,
	"scope_version":          true,
	"telemetry_sdk_language": true,
	"telemetry_sdk_name":     true,
	"telemetry_sdk_version":  true,
	"__stream_shard__":       true,
}

// newEntry builds the entry for one line of a stream with the given labels.
// Its log name is the line's log_name, or the server log for a line without
// one.
func newEntry(ts time.Time, line string, labels map[string]string) Entry {
	logName := labels[labelLogName]
	if logName == "" {
		logName = ServerLogName
	}
	entry := Entry{
		Timestamp: ts,
		Severity:  SeverityName(labels),
		Message:   line,
		Labels:    map[string]string{},
		Payload:   map[string]interface{}{"message": line},
		ID:        entryID(ts, line, labels),
		LogName:   logName,
	}
	for _, key := range identityLabels {
		v := labels[key]
		if stamped, ok := scionIdentity[key]; ok && logName == AgentLogName {
			// The agent log's identity is the one the pipeline stamps:
			// a record attribute of the same name is the harness's own
			// data and stays in the payload.
			v = labels[stamped]
		}
		if v != "" {
			entry.Labels[key] = v
		}
	}
	for _, key := range promotedLabels[logName] {
		if v := labels[key]; v != "" {
			entry.Labels[key] = v
		}
	}
	if svc := labels[labelServiceName]; svc != "" {
		entry.Labels["component"] = svc
	}
	for k, v := range labels {
		if internalLabels[k] || k == labelHub {
			continue
		}
		entry.Payload[k] = v
	}
	return entry
}

// entryID returns a stable ID for an entry from its timestamp, line and
// labels.
func entryID(ts time.Time, line string, labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := fnv.New64a()
	_, _ = io.WriteString(h, strconv.FormatInt(ts.UnixNano(), 10))
	_, _ = h.Write([]byte{0})
	_, _ = io.WriteString(h, line)
	for _, k := range keys {
		_, _ = h.Write([]byte{0})
		_, _ = io.WriteString(h, k)
		_, _ = h.Write([]byte{'='})
		_, _ = io.WriteString(h, labels[k])
	}
	return "loki-" + strconv.FormatUint(h.Sum64(), 16)
}

// sortNewestFirst orders entries by timestamp, newest first, with ID as a
// tie-breaker so the order is deterministic.
func sortNewestFirst(entries []Entry) {
	sort.Slice(entries, func(i, j int) bool {
		if !entries[i].Timestamp.Equal(entries[j].Timestamp) {
			return entries[i].Timestamp.After(entries[j].Timestamp)
		}
		return entries[i].ID < entries[j].ID
	})
}

// sortOldestFirst orders entries by timestamp, oldest first.
func sortOldestFirst(entries []Entry) {
	sort.Slice(entries, func(i, j int) bool {
		if !entries[i].Timestamp.Equal(entries[j].Timestamp) {
			return entries[i].Timestamp.Before(entries[j].Timestamp)
		}
		return entries[i].ID < entries[j].ID
	})
}
