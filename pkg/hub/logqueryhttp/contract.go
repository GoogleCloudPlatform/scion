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

// Package logqueryhttp is the hub's side of the log query HTTP contract
// (GoogleCloudPlatform/scion#7833): the wire types and the client the hub
// reads logs with. Each log backend is an adapter that serves the contract
// outside the hub. The contract is described in
// .design/hosted/log-query-http-contract.md; conformance/v1 holds its JSON
// Schema and the examples adapters are checked against.
package logqueryhttp

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// Version is the contract version this client speaks. An adapter that
// reports another version is refused.
const Version = 1

// Paths of the contract, relative to the adapter's base URL.
const (
	PathCapabilities = "/v1/capabilities"
	PathQuery        = "/v1/query"
	PathTail         = "/v1/tail"
)

// Limits on QueryRequest.Limit. The client always sends an explicit limit.
const (
	DefaultLimit = 200
	MaxLimit     = 1000
)

// Capabilities is the response of GET /v1/capabilities.
type Capabilities struct {
	Version int `json:"version"`
	// Filters lists the supported filters by their JSON field name, for
	// example "agentId".
	Filters []string `json:"filters"`
}

// Filter selects log entries. It is the body of POST /v1/tail. Clauses are
// combined with AND, and an empty field is no clause.
type Filter struct {
	// Log is one Scion log: "scion-server", "scion-agents",
	// "scion-messages" or "scion-artifacts". Empty means all four.
	Log string `json:"log,omitempty"`
	// AgentID matches the sender or the recipient on the message log, and
	// the agent_id label otherwise.
	AgentID   string `json:"agentId,omitempty"`
	ProjectID string `json:"projectId,omitempty"`
	BrokerID  string `json:"brokerId,omitempty"`
	// ParticipantID matches the sender or the recipient, on any log.
	ParticipantID string `json:"participantId,omitempty"`
	Hub           string `json:"hub,omitempty"`
	// Sources matches entries from any of the named origins: "hub",
	// "broker", "agent", "messages", "artifacts".
	Sources []string `json:"sources,omitempty"`
	// MinSeverity is a Cloud Logging severity name; it matches entries at
	// that severity or above.
	MinSeverity string `json:"minSeverity,omitempty"`
	// Search is a case-insensitive substring of the message.
	Search string `json:"search,omitempty"`
}

// QueryRequest is the body of POST /v1/query.
type QueryRequest struct {
	Filter
	Since *time.Time `json:"since,omitempty"` // inclusive
	Until *time.Time `json:"until,omitempty"` // exclusive
	Limit int        `json:"limit"`
}

// QueryResponse is the response of POST /v1/query, newest entry first.
type QueryResponse struct {
	Entries []Entry `json:"entries"`
}

// TailLine is one line of the POST /v1/tail response. It holds an entry, or
// the error that ends the stream. Blank lines are keepalives.
type TailLine struct {
	Entry *Entry     `json:"entry,omitempty"`
	Error *ErrorBody `json:"error,omitempty"`
}

// ErrorResponse is the body of a non-2xx response.
type ErrorResponse struct {
	Error ErrorBody `json:"error"`
}

// ErrorBody describes an adapter error.
type ErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Entry is one log entry, in the JSON shape of the hub's CloudLogEntry.
// Labels carry identities under their canonical names (agent_id,
// project_id, broker_id, sender, sender_id, recipient, recipient_id, hub).
type Entry struct {
	Timestamp      time.Time              `json:"timestamp"`
	Severity       string                 `json:"severity"`
	Message        string                 `json:"message"`
	Labels         map[string]string      `json:"labels,omitempty"`
	Resource       map[string]interface{} `json:"resource,omitempty"`
	JSONPayload    map[string]interface{} `json:"jsonPayload,omitempty"`
	InsertID       string                 `json:"insertId"`
	SourceLocation *SourceLocation        `json:"sourceLocation,omitempty"`
	// LogName is the exact name of one of the four Scion logs, as in
	// Filter.Log.
	LogName string `json:"logName"`
}

// SourceLocation is the source code location of an entry.
type SourceLocation struct {
	File     string `json:"file,omitempty"`
	Line     string `json:"line,omitempty"`
	Function string `json:"function,omitempty"`
}

// names returns the JSON names of the filters f sets.
func (f Filter) names() []string {
	var out []string
	add := func(set bool, name string) {
		if set {
			out = append(out, name)
		}
	}
	add(f.Log != "", "log")
	add(f.AgentID != "", "agentId")
	add(f.ProjectID != "", "projectId")
	add(f.BrokerID != "", "brokerId")
	add(f.ParticipantID != "", "participantId")
	add(f.Hub != "", "hub")
	add(len(f.Sources) > 0, "sources")
	add(f.MinSeverity != "", "minSeverity")
	add(f.Search != "", "search")
	return out
}

// names returns the JSON names of the filters r sets. The limit is part of
// every query, so it is not one of them.
func (r QueryRequest) names() []string {
	out := r.Filter.names()
	if r.Since != nil {
		out = append(out, "since")
	}
	if r.Until != nil {
		out = append(out, "until")
	}
	return out
}

// scionLogs are the names Entry.LogName and Filter.Log can have.
var scionLogs = []string{logging.ServerLogID, logging.AgentLogID, logging.MessageLogID, logging.ArtifactLogID}

// labelHub is the label that names the hub an entry comes from.
const labelHub = "hub"

// permits reports whether e satisfies the filters that limit what the
// caller may read: log, agent, project, participant and hub. The hub applies
// it to every entry an adapter returns, so an adapter that gets one of them
// wrong shows too little rather than another caller's logs.
func (f Filter) permits(e Entry) bool {
	if !slices.Contains(scionLogs, e.LogName) || (f.Log != "" && e.LogName != f.Log) {
		return false
	}
	if f.Log == logging.MessageLogID && !isMessageRecord(e) {
		return false
	}
	party := func(id string) bool {
		return e.Labels[logging.AttrSenderID] == id || e.Labels[logging.AttrRecipientID] == id
	}
	if f.AgentID != "" {
		if f.Log == logging.MessageLogID {
			if !party(f.AgentID) {
				return false
			}
		} else if e.Labels[logging.AttrAgentID] != f.AgentID || e.LogName == logging.MessageLogID {
			// Reading an agent's logs does not include its messages, and
			// message log entries can carry both an agent_id label and the
			// message text.
			return false
		}
	}
	if f.ProjectID != "" && e.Labels[logging.AttrProjectID] != f.ProjectID {
		return false
	}
	if f.Hub != "" && e.Labels[labelHub] != f.Hub {
		return false
	}
	return f.ParticipantID == "" || party(f.ParticipantID)
}

// isMessageRecord reports whether an entry of the message log is a message,
// not a lifecycle or delivery event.
func isMessageRecord(e Entry) bool {
	return e.Labels[logging.AttrLogKind] != logging.LogKindEvent &&
		(e.Labels[logging.AttrSender] != "" || e.Labels[logging.AttrRecipient] != "")
}

// check returns an error unless c speaks this contract version and supports
// every filter in names.
func (c Capabilities) check(names []string) error {
	if c.Version != Version {
		return fmt.Errorf("logqueryhttp: adapter speaks contract version %d, want %d", c.Version, Version)
	}
	for _, name := range names {
		if !slices.Contains(c.Filters, name) {
			return fmt.Errorf("%w: %s", ErrUnsupportedFilter, name)
		}
	}
	return nil
}

// ErrUnsupportedFilter reports a request with a filter the adapter does not
// support.
var ErrUnsupportedFilter = errors.New("logqueryhttp: the adapter does not support a filter")
