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

package cmd

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

const maxBrokerDeleteAgentPages = 1000

// checkBrokerHasNoAgents refuses Runtime Broker deletion or deregistration
// while any agent (including terminal-phase agents such as stopped, error, or
// halted) still references brokerID. Deleting the broker row while agents
// still point to it strands them as runtime_broker_missing.
func checkBrokerHasNoAgents(ctx context.Context, client hubclient.Client, brokerID string) error {
	opts := &hubclient.ListAgentsOptions{RuntimeBrokerID: brokerID}
	seen := make(map[string]bool)
	var remaining []hubclient.Agent

	for page := 0; ; page++ {
		if page == maxBrokerDeleteAgentPages {
			return fmt.Errorf("failed to list agents for Runtime Broker %s: response exceeded %d pages", brokerID, maxBrokerDeleteAgentPages)
		}
		resp, err := client.Agents().List(ctx, opts)
		if err != nil {
			return fmt.Errorf("failed to list agents for Runtime Broker %s: %w", brokerID, err)
		}
		if resp == nil {
			return fmt.Errorf("failed to list agents for Runtime Broker %s: empty response from Hub", brokerID)
		}
		for _, a := range resp.Agents {
			if seen[a.ID] {
				continue
			}
			seen[a.ID] = true
			remaining = append(remaining, a)
		}
		if resp.Page.NextCursor == "" || resp.Page.NextCursor == opts.Page.Cursor {
			break
		}
		opts.Page.Cursor = resp.Page.NextCursor
	}

	if len(remaining) == 0 {
		return nil
	}

	sort.Slice(remaining, func(i, j int) bool {
		pi := valueOrDefault(remaining[i].Project, remaining[i].ProjectID)
		pj := valueOrDefault(remaining[j].Project, remaining[j].ProjectID)
		if pi != pj {
			return pi < pj
		}
		ni := valueOrDefault(remaining[i].Name, remaining[i].Slug)
		nj := valueOrDefault(remaining[j].Name, remaining[j].Slug)
		if ni != nj {
			return ni < nj
		}
		return remaining[i].ID < remaining[j].ID
	})

	var b strings.Builder
	fmt.Fprintf(&b, "refusing to delete Runtime Broker %s: %d agent(s) still reference it (deleting the broker row would strand them as runtime_broker_missing):\n", brokerID, len(remaining))
	for _, a := range remaining {
		name := valueOrDefault(a.Name, a.Slug)
		if name == "" {
			name = a.ID
		}
		proj := valueOrDefault(a.Project, a.ProjectID)
		if proj == "" {
			proj = "(unknown)"
		}
		phase := valueOrDefault(a.Phase, a.Status)
		if phase == "" {
			phase = "unknown"
		}
		fmt.Fprintf(&b, "  - %s (id: %s, project: %s, phase: %s)\n", name, a.ID, proj, phase)
	}
	b.WriteString("Delete these agents first with 'scion delete <agent>' (or move active agents with 'scion reincarnate <agent> --broker <target>'), then retry.")
	return errors.New(b.String())
}
