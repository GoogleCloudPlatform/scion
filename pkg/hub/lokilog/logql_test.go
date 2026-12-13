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
	"strconv"
	"strings"
	"testing"
)

// The stream selectors: every Scion log, and the server's own logs.
const (
	selector       = `{service_namespace="scion"}`
	serverSelector = `{service_namespace="scion", service_name=~"scion-server|scion-hub|scion-broker"}`
)

func TestBuildQuery(t *testing.T) {
	const (
		agentAll   = `(log_name="scion-agents" and scion_agent_id="a") or (log_name!="scion-agents" and agent_id="a")`
		projectAll = `(log_name="scion-agents" and scion_project_id="p") or (log_name!="scion-agents" and project_id="p")`
		brokerAll  = `(log_name="scion-agents" and scion_broker_id="b") or (log_name!="scion-agents" and broker_id="b")`
	)
	for _, tc := range []struct {
		name   string
		opts   Options
		want   string
		wantOK bool
	}{
		{name: "all logs", opts: Options{}, want: selector, wantOK: true},
		{name: "server log", opts: Options{LogID: ServerLogName}, want: serverSelector + ` | log_name="scion-server"`, wantOK: true},
		{name: "unknown log", opts: Options{LogID: "scion-other"}, wantOK: false},
		{
			name:   "identity across all logs, in Cloud Logging order",
			opts:   Options{AgentID: "a", ParticipantID: "u", ProjectID: "p", BrokerID: "b", HubName: "h"},
			want:   selector + ` | ` + agentAll + ` | recipient_id="u" or sender_id="u" | ` + projectAll + ` | ` + brokerAll + ` | hub="h"`,
			wantOK: true,
		},
		{
			name:   "identity on the server log",
			opts:   Options{LogID: ServerLogName, AgentID: "a", ProjectID: "p", HubName: "h"},
			want:   serverSelector + ` | log_name="scion-server" | agent_id="a" | project_id="p" | hub="h"`,
			wantOK: true,
		},
		{
			name:   "identity on the agent log reads the stamped attributes",
			opts:   Options{LogID: AgentLogName, AgentID: "a", ProjectID: "p", BrokerID: "b"},
			want:   selector + ` | log_name="scion-agents" | scion_agent_id="a" | scion_project_id="p" | scion_broker_id="b"`,
			wantOK: true,
		},
		{
			name: "message log for an agent, scoped to a participant",
			opts: Options{LogID: MessageLogName, AgentID: "a", ParticipantID: "u", ProjectID: "p", HubName: "h"},
			want: serverSelector + ` | log_name="scion-messages" | log_kind!="event" | sender!="" or recipient!=""` +
				` | recipient_id="a" or sender_id="a" | recipient_id="u" or sender_id="u" | project_id="p" | hub="h"`,
			wantOK: true,
		},
		{
			name:   "artifact log",
			opts:   Options{LogID: ArtifactLogName, ProjectID: "p"},
			want:   serverSelector + ` | log_name="scion-artifacts" | project_id="p"`,
			wantOK: true,
		},
		{
			name:   "severity warning",
			opts:   Options{Severity: "WARNING"},
			want:   selector + ` | severity_number=~"13|14|15|16|17|18|19|20|21|22|23|24"`,
			wantOK: true,
		},
		{name: "severity default adds nothing", opts: Options{Severity: "DEFAULT"}, want: selector, wantOK: true},
		{
			name:   "hub source",
			opts:   Options{Sources: []string{"hub"}},
			want:   selector + ` | (log_name="scion-server" and subsystem=~"hub\\..*")`,
			wantOK: true,
		},
		{
			name: "every source",
			opts: Options{Sources: []string{"agent", "hub", "messages", "broker", "artifacts"}},
			want: selector + ` | log_name="scion-agents" or (log_name="scion-server" and subsystem=~"hub\\..*") or log_name="scion-messages"` +
				` or (log_name="scion-server" and subsystem=~"broker\\..*") or log_name="scion-artifacts"`,
			wantOK: true,
		},
		{name: "unknown sources are ignored", opts: Options{Sources: []string{"other"}}, want: selector, wantOK: true},
		{
			name:   "search is a case-insensitive literal",
			opts:   Options{Search: "a.b*(c)"},
			want:   selector + ` |~ "(?i)a\\.b\\*\\(c\\)"`,
			wantOK: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := BuildQuery(tc.opts)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (query %q)", ok, tc.wantOK, got)
			}
			if ok && got != tc.want {
				t.Fatalf("query =\n  %s\nwant\n  %s", got, tc.want)
			}
		})
	}
}

// TestBuildQuery_InputStaysInsideLiterals checks that request input is
// written only as a quoted string literal that decodes back to the input,
// so it cannot close the literal and add pipeline stages.
func TestBuildQuery_InputStaysInsideLiterals(t *testing.T) {
	for _, v := range []string{
		`x"} | line_format "{{.}}`,
		`a" or agent_id=~".*`,
		"line\nbreak\x00nul",
		`back\slash\"`,
		"`backtick`",
		"ünïcødé  ",
	} {
		for _, tc := range []struct {
			opts   Options
			prefix string
		}{
			{Options{LogID: ServerLogName, AgentID: v, HubName: "h"}, serverSelector + ` | log_name="scion-server" | agent_id=`},
			{Options{LogID: AgentLogName, AgentID: v, HubName: "h"}, selector + ` | log_name="scion-agents" | scion_agent_id=`},
		} {
			got, ok := BuildQuery(tc.opts)
			if !ok {
				t.Fatalf("BuildQuery(%q) selected nothing", v)
			}
			suffix := ` | hub="h"`
			if !strings.HasPrefix(got, tc.prefix) || !strings.HasSuffix(got, suffix) {
				t.Fatalf("BuildQuery(%q) = %q: structure changed", v, got)
			}
			literal := strings.TrimSuffix(strings.TrimPrefix(got, tc.prefix), suffix)
			decoded, err := strconv.Unquote(literal)
			if err != nil || decoded != v {
				t.Fatalf("literal %s decodes to %q (err %v), want %q", literal, decoded, err, v)
			}
			if strings.ContainsAny(literal[1:len(literal)-1], "\n\x00") {
				t.Fatalf("literal %q carries a raw control character", literal)
			}
		}
	}
}

func TestSeverityName(t *testing.T) {
	for _, tc := range []struct {
		labels map[string]string
		want   string
	}{
		{map[string]string{"severity_number": "5"}, "DEBUG"},
		{map[string]string{"severity_number": "1"}, "DEBUG"},
		{map[string]string{"severity_number": "9"}, "INFO"},
		{map[string]string{"severity_number": "11"}, "NOTICE"},
		{map[string]string{"severity_number": "13"}, "WARNING"},
		{map[string]string{"severity_number": "17"}, "ERROR"},
		{map[string]string{"severity_number": "18"}, "CRITICAL"},
		{map[string]string{"severity_number": "20"}, "ALERT"},
		{map[string]string{"severity_number": "21"}, "EMERGENCY"},
		{map[string]string{"severity_text": "WARN"}, "WARNING"},
		{map[string]string{"severity_text": "error"}, "ERROR"},
		{map[string]string{"detected_level": "debug"}, "DEBUG"},
		{map[string]string{"severity_number": "x", "severity_text": "FATAL"}, "EMERGENCY"},
		{map[string]string{}, "DEFAULT"},
	} {
		if got := SeverityName(tc.labels); got != tc.want {
			t.Errorf("SeverityName(%v) = %q, want %q", tc.labels, got, tc.want)
		}
	}
	// Each severity's lowest number maps back to that severity, so a
	// "severity >= X" query and the displayed severity agree.
	for name, n := range severityMin {
		if n == 0 {
			continue
		}
		if got := SeverityName(map[string]string{"severity_number": strconv.Itoa(n)}); got != name {
			t.Errorf("severity number %d displays as %q, want %q", n, got, name)
		}
	}
}

func TestValidSeverity(t *testing.T) {
	for _, s := range []string{"", "DEFAULT", "INFO", "EMERGENCY"} {
		if !validSeverity(s) {
			t.Errorf("validSeverity(%q) = false", s)
		}
	}
	for _, s := range []string{"info", "WARN", "FATAL", "INFO|ERROR"} {
		if validSeverity(s) {
			t.Errorf("validSeverity(%q) = true", s)
		}
	}
}
