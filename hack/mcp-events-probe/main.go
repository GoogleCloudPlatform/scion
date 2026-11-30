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

// Command mcp-events-probe runs design §9 B scenarios B2 (active -> event ->
// heartbeat), B3 (resume after kill), and B7 (revocation -> terminated) against
// a live Scion MCP endpoint using the go-sdk MCP client and Streamable HTTP
// events/stream.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
)

func main() {
	cfg := ConfigFromEnv()

	scenario := flag.String("scenario", "b2", "Scenario to run: b2, b3, b7, or all")
	flag.StringVar(&cfg.MCPURL, "url", cfg.MCPURL, "MCP endpoint URL (env: SCION_MCP_URL)")
	flag.StringVar(&cfg.Project, "project", cfg.Project, "Project UUID or slug (env: SCION_MCP_PROJECT)")
	flag.StringVar(&cfg.Agent, "agent", cfg.Agent, "Responder agent slug or ID (env: SCION_MCP_AGENT)")
	flag.StringVar(&cfg.ConversationID, "conversation", cfg.ConversationID, "Existing conversation ID (env: SCION_MCP_CONVERSATION)")
	flag.StringVar(&cfg.Cursor, "cursor", cfg.Cursor, "Optional starting cursor (env: SCION_MCP_CURSOR)")
	flag.StringVar(&cfg.Filter, "filter", cfg.Filter, "Watch filter: others|addressed|all (env: SCION_MCP_FILTER)")
	flag.BoolVar(&cfg.SendTriggers, "send-triggers", false, "Send ping trigger messages via send_message even when -conversation is set")
	flag.BoolVar(&cfg.AllowInsecureHTTP, "allow-insecure-http", false, "Allow sending credentials to a non-loopback http:// URL")
	flag.DurationVar(&cfg.EventTimeout, "event-timeout", cfg.EventTimeout, "Timeout waiting for active/event frames")
	flag.DurationVar(&cfg.HeartbeatTimeout, "heartbeat-timeout", cfg.HeartbeatTimeout, "Timeout waiting for heartbeat frame in B2")
	flag.DurationVar(&cfg.TerminateTimeout, "terminate-timeout", cfg.TerminateTimeout, "Timeout waiting for terminated frame in B7")
	flag.IntVar(&cfg.ResumeTotal, "resume-total", cfg.ResumeTotal, "Total expected unique events in passive B3 mode")
	flag.IntVar(&cfg.ResumeKillAfter, "resume-kill-after", cfg.ResumeKillAfter, "Kill stream 1 after N unique events in B3")
	flag.StringVar(&cfg.ExpectReason, "expect-reason", "", "Optional expected terminated reason in B7 (unauthorized|forbidden)")
	flag.StringVar(&cfg.ExpectSubstring, "expect-substring", "", "Optional expected substring in B2 reply text (defaults to generated nonce when sending triggers)")
	timeout := flag.Duration("timeout", 0, "Overall probe timeout (default: derived from selected scenarios' timeout budgets)")
	flag.Parse()

	cfg.Logf = func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "[mcp-events-probe] "+format+"\n", args...)
	}

	probe, err := NewProbe(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		os.Exit(2)
	}

	var scenarios []string
	switch strings.ToLower(strings.TrimSpace(*scenario)) {
	case "b2":
		scenarios = []string{"b2"}
	case "b3":
		scenarios = []string{"b3"}
	case "b7":
		scenarios = []string{"b7"}
	case "all":
		scenarios = []string{"b2", "b3", "b7"}
	default:
		fmt.Fprintf(os.Stderr, "unknown -scenario %q (expected b2, b3, b7, or all)\n", *scenario)
		os.Exit(2)
	}

	overallTimeout := *timeout
	if overallTimeout <= 0 {
		overallTimeout = cfg.BudgetForScenarios(scenarios)
	}
	ctx, cancel := context.WithTimeout(context.Background(), overallTimeout)
	defer cancel()

	for _, sc := range scenarios {
		switch sc {
		case "b2":
			res, err := probe.RunB2(ctx)
			if err != nil {
				fmt.Fprintf(os.Stderr, "FAIL B2: %v\n", err)
				os.Exit(1)
			}
			fmt.Printf("PASS B2: conversation=%s event_id=%s latency=%s heartbeat_cursor=%s\n",
				res.ConversationID, res.EventID, res.EventLatency.Round(time.Millisecond), res.HeartbeatCursor)
		case "b3":
			res, err := probe.RunB3(ctx)
			if err != nil {
				fmt.Fprintf(os.Stderr, "FAIL B3: %v\n", err)
				os.Exit(1)
			}
			fmt.Printf("PASS B3: conversation=%s before_kill=%d after_resume=%d total_unique=%d\n",
				res.ConversationID, len(res.BeforeKillIDs), len(res.AfterResumeIDs), res.TotalUniqueCount)
		case "b7":
			res, err := probe.RunB7(ctx)
			if err != nil {
				fmt.Fprintf(os.Stderr, "FAIL B7: %v\n", err)
				os.Exit(1)
			}
			fmt.Printf("PASS B7: conversation=%s terminated_reason=%s\n", res.ConversationID, res.Reason)
		}
	}
}
