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

// Label and structured-metadata names, as Loki stores the attributes Scion
// exports to its native OTLP endpoint: the resource's service.name and
// service.namespace become the index labels service_name and
// service_namespace, and other resource and record attributes become
// structured metadata, with dots replaced by underscores (the agents'
// scion.agent.id is scion_agent_id).
const (
	labelServiceName      = "service_name"
	labelServiceNamespace = "service_namespace"
	labelSeverityNumber   = "severity_number"
	labelSeverityText     = "severity_text"
	labelDetectedLevel    = "detected_level"
	labelLogName          = "log_name"

	labelAgentID     = "agent_id"
	labelProjectID   = "project_id"
	labelBrokerID    = "broker_id"
	labelHub         = "hub"
	labelSubsystem   = "subsystem"
	labelRecipientID = "recipient_id"
	labelSenderID    = "sender_id"
	labelSender      = "sender"
	labelRecipient   = "recipient"
	labelLogKind     = "log_kind"

	// The identity the agents' telemetry pipeline stamps on every resource
	// it forwards (pkg/sciontool/telemetry), which a producer cannot set.
	labelScionAgentID   = "scion_agent_id"
	labelScionProjectID = "scion_project_id"
	labelScionBrokerID  = "scion_broker_id"
)

// serviceNamespace is the service.namespace of every resource Scion exports
// logs under (logging.OTelServiceNamespace).
const serviceNamespace = "scion"

// serverServices are the service.name values of the Scion server: the
// combined server, a hub-only server and a broker-only server
// (cmd/server_foreground.go). The server log, the message log and the
// artifact log are exported under them.
var serverServices = []string{"scion-server", "scion-hub", "scion-broker"}

// Log names: the Cloud Logging log IDs, which the exporters write to the
// log_name attribute of every record (logging.AttrLogName).
const (
	ServerLogName   = "scion-server"
	MessageLogName  = "scion-messages"
	ArtifactLogName = "scion-artifacts"
	AgentLogName    = "scion-agents"
)

// logKindEvent marks a message log entry that is not a message record
// (logging.LogKindEvent).
const logKindEvent = "event"

// Options selects log entries. It mirrors the hub's LogQueryOptions.
type Options struct {
	// LogID restricts the entries to one log: ServerLogName, MessageLogName,
	// ArtifactLogName or AgentLogName. Empty means all of them, as Cloud
	// Logging reads all four Scion logs; another name selects nothing.
	LogID         string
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
	// Sources restricts the entries to their origin: "hub" and "broker"
	// select the server log by subsystem, "agent", "messages" and
	// "artifacts" select the agent, message and artifact logs. Unknown
	// names are ignored, as by the Cloud Logging filter.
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
// no log Loki holds (an unknown LogID). Every value is written as a quoted
// LogQL string literal, so request input cannot change the query's
// structure.
//
// The clauses follow the Cloud Logging filter (BuildLogFilter in pkg/hub)
// in order: log, agent, participant, project, broker, severity, hub,
// sources, search. An identity filter (agent, project, broker) reads the
// server's attribute on the server, message and artifact logs and the
// identity the agents' pipeline stamps on the agent log.
func BuildQuery(opts Options) (string, bool) {
	switch opts.LogID {
	case "", ServerLogName, MessageLogName, ArtifactLogName, AgentLogName:
	default:
		return "", false
	}

	var b strings.Builder
	b.WriteString("{")
	b.WriteString(labelServiceNamespace + "=" + strconv.Quote(serviceNamespace))
	if opts.LogID != "" && opts.LogID != AgentLogName {
		// The server's own logs: an agent cannot export under these
		// service names through its pipeline, which stamps the agent log.
		b.WriteString(", " + labelServiceName + "=~" + strconv.Quote(strings.Join(serverServices, "|")))
	}
	b.WriteString("}")

	stage := func(expr string) {
		b.WriteString(" | ")
		b.WriteString(expr)
	}

	if opts.LogID != "" {
		stage(eq(labelLogName, opts.LogID))
	}
	if opts.LogID == MessageLogName {
		// Message records only, as the Cloud Logging message filter.
		stage(labelLogKind + "!=" + strconv.Quote(logKindEvent))
		stage(labelSender + `!="" or ` + labelRecipient + `!=""`)
	}

	if opts.AgentID != "" {
		if opts.LogID == MessageLogName {
			// The agent is the sender or the recipient, by unique ID.
			stage(eitherOf(labelRecipientID, labelSenderID, opts.AgentID))
		} else {
			stage(identityClause(opts.LogID, labelAgentID, labelScionAgentID, opts.AgentID))
		}
	}
	// Access-control constraint: applies whenever it is set, as in the
	// Cloud Logging filter.
	if opts.ParticipantID != "" {
		stage(eitherOf(labelRecipientID, labelSenderID, opts.ParticipantID))
	}
	if opts.ProjectID != "" {
		stage(identityClause(opts.LogID, labelProjectID, labelScionProjectID, opts.ProjectID))
	}
	if opts.BrokerID != "" {
		stage(identityClause(opts.LogID, labelBrokerID, labelScionBrokerID, opts.BrokerID))
	}
	if clause := severityClause(opts.Severity); clause != "" {
		stage(clause)
	}
	if opts.HubName != "" {
		stage(eq(labelHub, opts.HubName))
	}

	if len(opts.Sources) > 0 {
		var parts []string
		for _, src := range opts.Sources {
			switch src {
			case "hub", "broker":
				// Label regexes are fully anchored: "hub\..*" matches a
				// subsystem that starts with "hub.".
				parts = append(parts, "("+eq(labelLogName, ServerLogName)+" and "+
					labelSubsystem+"=~"+strconv.Quote(src+`\..*`)+")")
			case "agent":
				parts = append(parts, eq(labelLogName, AgentLogName))
			case "messages":
				parts = append(parts, eq(labelLogName, MessageLogName))
			case "artifacts":
				parts = append(parts, eq(labelLogName, ArtifactLogName))
			}
		}
		if len(parts) > 0 {
			stage(strings.Join(parts, " or "))
		}
	}

	if opts.Search != "" {
		b.WriteString(" |~ ")
		b.WriteString(strconv.Quote("(?i)" + regexp.QuoteMeta(opts.Search)))
	}
	return b.String(), true
}

// eq returns the label filter label="value".
func eq(label, value string) string {
	return label + "=" + strconv.Quote(value)
}

// eitherOf returns the label filter "a or b equals value".
func eitherOf(a, b, value string) string {
	return eq(a, value) + " or " + eq(b, value)
}

// identityClause returns the filter for an identity value on logID: the
// server's attribute on the server, message and artifact logs, the stamped
// scion attribute on the agent log, and, across all logs, each on its own
// log.
func identityClause(logID, serverLabel, agentLabel, value string) string {
	switch logID {
	case AgentLogName:
		return eq(agentLabel, value)
	case "":
		return "(" + eq(labelLogName, AgentLogName) + " and " + eq(agentLabel, value) + ") or (" +
			labelLogName + "!=" + strconv.Quote(AgentLogName) + " and " + eq(serverLabel, value) + ")"
	default:
		return eq(serverLabel, value)
	}
}
