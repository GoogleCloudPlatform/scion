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

package telemetry

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
)

// EvaluateClaudeResourceLogs runs raw OTLP ResourceLogs through Track 1's
// production Claude usage rule, logRecordIdentity (rid1:), and UsageAnalytics
// outbox builder, returning the staged Track 1 UsageEvents. Used by Track 2
// converter parity tests to prove Track 1 / Track 2 equivalence without
// duplicating Track 1 logic.
func EvaluateClaudeResourceLogs(ctx context.Context, outboxDir string, resourceLogs []*logspb.ResourceLogs) ([]telemetrycontract.UsageEvent, error) {
	outbox, err := OpenAnalyticsOutbox(outboxDir)
	if err != nil {
		return nil, fmt.Errorf("open analytics outbox: %w", err)
	}

	d := &UsageDeriver{
		rules:     []usageRule{claudeUsageRule{}},
		seen:      newBoundedLRU(usageDedupeCapacity, usageDedupeTTL),
		analytics: NewUsageAnalytics(outbox, telemetrycontract.UsageSourceNative),
	}
	for _, rl := range resourceLogs {
		for _, sl := range rl.GetScopeLogs() {
			for _, rec := range sl.GetLogRecords() {
				d.observeRecord(ctx, sl.GetScope().GetName(), rl.GetResource().GetAttributes(), rec)
			}
		}
	}

	entries, err := os.ReadDir(outboxDir)
	if err != nil {
		return nil, fmt.Errorf("read outbox dir: %w", err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && filepath.Ext(e.Name()) == ".jsonl" {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	var events []telemetrycontract.UsageEvent
	for _, name := range names {
		f, err := os.Open(filepath.Join(outboxDir, name))
		if err != nil {
			return nil, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var ev telemetrycontract.UsageEvent
			if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
				_ = f.Close()
				return nil, fmt.Errorf("decode staged Track 1 event: %w", err)
			}
			events = append(events, ev)
		}
		if err := sc.Err(); err != nil {
			_ = f.Close()
			return nil, err
		}
		_ = f.Close()
	}
	return events, nil
}
