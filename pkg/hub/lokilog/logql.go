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

package lokilog

import (
	"regexp"
	"strconv"
	"strings"
)

// Label and structured-metadata names, as Loki stores the attributes the
// hub and broker OTel log bridge exports (pkg/util/logging): the resource's
// service.name becomes the index label service_name, and record attributes
// keep their names as structured metadata.
const (
	labelServiceName    = "service_name"
	labelSeverityNumber = "severity_number"
	labelSeverityText   = "severity_text"
	labelDetectedLevel  = "detected_level"

	labelAgentID     = "agent_id"
	labelProjectID   = "project_id"
	labelBrokerID    = "broker_id"
	labelHub         = "hub"
	labelSubsystem   = "subsystem"
	labelRecipientID = "recipient_id"
	labelSenderID    = "sender_id"
)

// serverServices are the service.name values of the Scion server log: the
// combined server, a hub-only server and a broker-only server
// (cmd/server_foreground.go). They are the Loki counterpart of the Cloud
// Logging log scion-server.
var serverServices = []string{"scion-server", "scion-hub", "scion-broker"}

// ServerLogName is the Cloud Logging log ID of the server log, which every
// entry this package returns is reported under.
const ServerLogName = "scion-server"

// Options selects log entries. It mirrors the hub's LogQueryOptions for the
// server log.
type Options struct {
	AgentID       string
	ProjectID     string
	BrokerID      string
	ParticipantID string // restricts to entries whose sender or recipient is this user
	HubName       string
	// Severity is a canonical Cloud Logging severity name (DEFAULT, DEBUG,
	// INFO, NOTICE, WARNING, ERROR, CRITICAL, ALERT or EMERGENCY): only
	// entries at that severity or above match. Empty means no filter. An
	// unknown name is refused by Query and Tail.
	Severity string
	// Sources restricts the entries to subsystems: "hub" and "broker" are
	// served from the server log. Other sources ("agent", "messages",
	// "artifacts") are not in Loki, so a list naming only those selects
	// nothing.
	Sources []string
	// Search is a case-insensitive substring of the log line (the message).
	Search string
	// Limit is the most entries to return: 0 means 200, and it is capped at
	// 1000, as for the Cloud Logging query.
	Limit int
}

// Limits on Options.Limit, matching the Cloud Logging query service.
const (
	defaultLimit = 200
	maxLimit     = 1000
)

// limit returns opts.Limit with its default and cap applied.
func (o Options) limit() int {
	switch {
	case o.Limit <= 0:
		return defaultLimit
	case o.Limit > maxLimit:
		return maxLimit
	default:
		return o.Limit
	}
}

// severityMin maps a Cloud Logging severity name to the lowest OTel severity
// number it covers (OpenTelemetry log data model: DEBUG 5-8, INFO 9-12,
// WARN 13-16, ERROR 17-20, FATAL 21-24). The bridge exports slog levels
// DEBUG, INFO, WARN and ERROR as 5, 9, 13 and 17. DEFAULT covers everything.
var severityMin = map[string]int{
	"DEFAULT":   0,
	"DEBUG":     5,
	"INFO":      9,
	"NOTICE":    10,
	"WARNING":   13,
	"ERROR":     17,
	"CRITICAL":  18,
	"ALERT":     19,
	"EMERGENCY": 21,
}

// maxSeverityNumber is the highest OTel severity number.
const maxSeverityNumber = 24

// validSeverity reports whether s is empty or a canonical severity name.
func validSeverity(s string) bool {
	if s == "" {
		return true
	}
	_, ok := severityMin[s]
	return ok
}

// severityClause returns the LogQL filter for "severity at or above sev", or
// "" when sev selects everything. It matches severity_number against the
// explicit list of numbers, a string match: a numeric comparison would let
// entries without a severity number through, marked with __error__.
func severityClause(sev string) string {
	lowest, ok := severityMin[sev]
	if !ok || lowest <= 0 {
		return ""
	}
	nums := make([]string, 0, maxSeverityNumber-lowest+1)
	for n := lowest; n <= maxSeverityNumber; n++ {
		nums = append(nums, strconv.Itoa(n))
	}
	return labelSeverityNumber + "=~" + strconv.Quote(strings.Join(nums, "|"))
}

// SeverityName returns the Cloud Logging severity name for an entry's
// labels: from severity_number when present, else from severity_text or
// detected_level, else DEFAULT.
func SeverityName(labels map[string]string) string {
	if n, err := strconv.Atoi(labels[labelSeverityNumber]); err == nil && n > 0 {
		switch {
		case n <= 8:
			return "DEBUG"
		case n == 9:
			return "INFO"
		case n <= 12:
			return "NOTICE"
		case n <= 16:
			return "WARNING"
		case n == 17:
			return "ERROR"
		case n == 18:
			return "CRITICAL"
		case n <= 20:
			return "ALERT"
		default:
			return "EMERGENCY"
		}
	}
	for _, key := range []string{labelSeverityText, labelDetectedLevel} {
		switch strings.ToUpper(strings.TrimSpace(labels[key])) {
		case "TRACE", "DEBUG":
			return "DEBUG"
		case "INFO":
			return "INFO"
		case "NOTICE":
			return "NOTICE"
		case "WARN", "WARNING":
			return "WARNING"
		case "ERROR":
			return "ERROR"
		case "CRITICAL":
			return "CRITICAL"
		case "FATAL", "EMERGENCY":
			return "EMERGENCY"
		}
	}
	return "DEFAULT"
}

// BuildQuery returns the LogQL query for opts, and false when opts selects
// no stream Loki holds (only sources that are not in Loki). Every value is
// written as a quoted LogQL string literal, so request input cannot change
// the query's structure.
//
// The clauses follow the Cloud Logging filter (BuildLogFilter in pkg/hub)
// in order: agent, participant, project, broker, severity, hub, sources,
// search.
func BuildQuery(opts Options) (string, bool) {
	var b strings.Builder
	b.WriteString("{")
	b.WriteString(labelServiceName)
	b.WriteString("=~")
	b.WriteString(strconv.Quote(strings.Join(serverServices, "|")))
	b.WriteString("}")

	equal := func(label, value string) {
		b.WriteString(" | ")
		b.WriteString(label)
		b.WriteString("=")
		b.WriteString(strconv.Quote(value))
	}

	if opts.AgentID != "" {
		equal(labelAgentID, opts.AgentID)
	}
	// Access-control constraint: applies whenever it is set, as in the
	// Cloud Logging filter.
	if opts.ParticipantID != "" {
		q := strconv.Quote(opts.ParticipantID)
		b.WriteString(" | " + labelRecipientID + "=" + q + " or " + labelSenderID + "=" + q)
	}
	if opts.ProjectID != "" {
		equal(labelProjectID, opts.ProjectID)
	}
	if opts.BrokerID != "" {
		equal(labelBrokerID, opts.BrokerID)
	}
	if clause := severityClause(opts.Severity); clause != "" {
		b.WriteString(" | ")
		b.WriteString(clause)
	}
	if opts.HubName != "" {
		equal(labelHub, opts.HubName)
	}

	if len(opts.Sources) > 0 {
		var prefixes []string
		for _, src := range opts.Sources {
			switch src {
			case "hub", "broker":
				prefixes = append(prefixes, src)
			}
		}
		if len(prefixes) == 0 {
			return "", false
		}
		// Label regexes are fully anchored: "(hub|broker)\..*" matches a
		// subsystem that starts with "hub." or "broker.".
		b.WriteString(" | ")
		b.WriteString(labelSubsystem)
		b.WriteString("=~")
		b.WriteString(strconv.Quote("(" + strings.Join(prefixes, "|") + `)\..*`))
	}

	if opts.Search != "" {
		b.WriteString(" |~ ")
		b.WriteString(strconv.Quote("(?i)" + regexp.QuoteMeta(opts.Search)))
	}
	return b.String(), true
}
