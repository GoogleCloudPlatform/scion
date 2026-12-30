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
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
)

type parsedBudgetBlocker struct {
	limit          string
	action         string
	unit           string
	scopeKind      string
	scopeID        string
	projectScopeID string
	consumed       *big.Int
	cap            *big.Int
	windowEnd      string
	overrideUntil  string
}

// renderBudgetRefusal formats Hub 429 budget_exhausted and 403 budget_unmeasured
// APIError responses with visible blocker details, a non-leaking hidden-blocker
// notice, and clear 403 vs 429 distinction.
func renderBudgetRefusal(err error) (string, bool) {
	var apiErr *apiclient.APIError
	if !errors.As(err, &apiErr) {
		return "", false
	}

	var summary string
	switch {
	case apiErr.StatusCode == http.StatusTooManyRequests && apiErr.Code == api.LaunchCodeBudgetExhausted:
		summary = formatBudgetExhaustedRefusal(apiErr)
	case apiErr.StatusCode == http.StatusForbidden && apiErr.Code == api.LaunchCodeBudgetUnmeasured:
		summary = formatBudgetUnmeasuredRefusal(apiErr)
	default:
		return "", false
	}
	if summary == "" {
		return "", false
	}

	full := err.Error()
	if raw := apiErr.Error(); strings.Contains(full, raw) {
		return strings.Replace(full, raw, summary, 1), true
	}
	return summary, true
}

func formatBudgetExhaustedRefusal(apiErr *apiclient.APIError) string {
	details := apiErr.Details
	blockers := parseBudgetBlockersFromDetails(details)
	hasHidden, _ := details["hasHiddenBlockers"].(bool)
	hiddenCount := parseDetailInt(details["hiddenBlockerCount"])
	if hasHidden && hiddenCount <= 0 {
		hiddenCount = 1
	}

	// Legacy Hub fallback when neither blockers[] nor hidden blockers are present.
	if len(blockers) == 0 && hiddenCount == 0 {
		primary := parsePrimaryBudgetBlocker(details)
		if primary == nil {
			return ""
		}
		blockers = []parsedBudgetBlocker{*primary}
	}

	var b strings.Builder
	headerMsg := strings.TrimSpace(apiErr.Message)
	if len(blockers) == 0 && hiddenCount > 0 {
		headerMsg = "an applicable quota or budget restriction has been exhausted"
	} else if headerMsg == "" {
		headerMsg = launchCodeLabel(api.LaunchCodeBudgetExhausted)
	}
	if apiErr.RequestID != "" {
		fmt.Fprintf(&b, "%s: %s (status: %d, request: %s)", apiErr.Code, headerMsg, apiErr.StatusCode, apiErr.RequestID)
	} else {
		fmt.Fprintf(&b, "%s: %s (status: %d)", apiErr.Code, headerMsg, apiErr.StatusCode)
	}

	for _, bl := range blockers {
		fmt.Fprintf(&b, "\n  - %s", formatParsedBudgetBlockerLine(bl))
	}

	if hiddenCount > 0 {
		noun := "restriction"
		if hiddenCount != 1 {
			noun = "restrictions"
		}
		if len(blockers) > 0 {
			fmt.Fprintf(&b, "\n  Plus %d additional applicable quota or budget %s not visible to this credential.", hiddenCount, noun)
		} else {
			fmt.Fprintf(&b, "\n  Blocked by %d applicable quota or budget %s not visible to this credential.", hiddenCount, noun)
		}
	}
	return b.String()
}

func formatBudgetUnmeasuredRefusal(apiErr *apiclient.APIError) string {
	headerMsg := strings.TrimSpace(apiErr.Message)
	if headerMsg == "" {
		headerMsg = launchCodeLabel(api.LaunchCodeBudgetUnmeasured)
	}

	var meta []string
	if v := budgetDetailString(apiErr.Details, "policy"); v != "" {
		meta = append(meta, "policy: "+v)
	}
	if v := budgetDetailString(apiErr.Details, "harnessConfig"); v != "" {
		meta = append(meta, "harness: "+v)
	}
	if v := budgetDetailString(apiErr.Details, "coverageStatus"); v != "" {
		meta = append(meta, "coverage: "+v)
	}
	if v := budgetDetailString(apiErr.Details, "limit"); v != "" {
		meta = append(meta, "limit: "+v)
	}

	metaStr := ""
	if len(meta) > 0 {
		metaStr = " [" + strings.Join(meta, ", ") + "]"
	}
	if apiErr.RequestID != "" {
		return fmt.Sprintf("%s: %s%s (status: %d, request: %s)", apiErr.Code, headerMsg, metaStr, apiErr.StatusCode, apiErr.RequestID)
	}
	return fmt.Sprintf("%s: %s%s (status: %d)", apiErr.Code, headerMsg, metaStr, apiErr.StatusCode)
}

func parseBudgetBlockersFromDetails(details map[string]any) []parsedBudgetBlocker {
	if len(details) == 0 {
		return nil
	}
	rawList, ok := details["blockers"].([]any)
	if !ok || len(rawList) == 0 {
		return nil
	}
	out := make([]parsedBudgetBlocker, 0, len(rawList))
	for _, item := range rawList {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		limit := budgetDetailString(m, "limit")
		if limit == "" || limit == "hidden" {
			continue
		}
		unit := budgetDetailString(m, "unit")
		if unit == "" {
			unit = "tokens"
		}
		out = append(out, parsedBudgetBlocker{
			limit:          limit,
			action:         budgetDetailString(m, "action"),
			unit:           unit,
			scopeKind:      budgetDetailString(m, "scopeKind"),
			scopeID:        budgetDetailString(m, "scopeId"),
			projectScopeID: budgetDetailString(m, "projectScopeId"),
			consumed:       parseDetailBigInt(m, "consumed_exact", "consumed"),
			cap:            parseDetailBigInt(m, "cap_exact", "max"),
			windowEnd:      budgetDetailString(m, "windowEnd"),
			overrideUntil:  budgetDetailString(m, "overrideUntil"),
		})
	}
	return out
}

func parsePrimaryBudgetBlocker(details map[string]any) *parsedBudgetBlocker {
	if len(details) == 0 {
		return nil
	}
	limit := budgetDetailString(details, "limit")
	if limit == "" || limit == "hidden" {
		return nil
	}
	unit := budgetDetailString(details, "unit")
	if unit == "" {
		unit = "tokens"
	}
	return &parsedBudgetBlocker{
		limit:          limit,
		action:         budgetDetailString(details, "action"),
		unit:           unit,
		scopeKind:      budgetDetailString(details, "scopeKind"),
		scopeID:        budgetDetailString(details, "scopeId"),
		projectScopeID: budgetDetailString(details, "projectScopeId"),
		consumed:       parseDetailBigInt(details, "consumed_exact", "consumed"),
		cap:            parseDetailBigInt(details, "cap_exact", "max"),
		windowEnd:      budgetDetailString(details, "windowEnd"),
		overrideUntil:  budgetDetailString(details, "overrideUntil"),
	}
}

func formatParsedBudgetBlockerLine(bl parsedBudgetBlocker) string {
	scope := formatBudgetScope(bl.scopeKind, bl.scopeID, bl.projectScopeID)
	head := bl.limit
	if scope != "" && scope != usageUnknownCell {
		head = fmt.Sprintf("%s (%s)", bl.limit, scope)
	}

	var amount string
	switch bl.unit {
	case "quota_millis":
		amount = fmt.Sprintf("%s / %s units", formatQuotaUnitsExact(bl.consumed), formatQuotaUnitsExact(bl.cap))
	case "usd_micros":
		amount = fmt.Sprintf("%s / %s est.", formatBudgetAmount(bl.consumed, bl.unit), formatBudgetAmount(bl.cap, bl.unit))
	default:
		amount = fmt.Sprintf("%s / %s tokens", formatCommaBigInt(bl.consumed), formatCommaBigInt(bl.cap))
	}

	var meta []string
	if bl.action != "" {
		meta = append(meta, "action: "+formatRefusalAction(bl.action))
	}
	if bl.windowEnd != "" {
		meta = append(meta, "resets "+formatRefusalTimestamp(bl.windowEnd))
	}
	if bl.overrideUntil != "" {
		meta = append(meta, "override until "+formatRefusalTimestamp(bl.overrideUntil))
	}
	if len(meta) == 0 {
		return fmt.Sprintf("%s: %s", head, amount)
	}
	return fmt.Sprintf("%s: %s (%s)", head, amount, strings.Join(meta, ", "))
}

func formatRefusalAction(action string) string {
	if strings.TrimSpace(action) == "stop_and_pause" {
		return "stop_and_pause (graceful stop; loses in-memory state)"
	}
	return action
}

func formatRefusalTimestamp(raw string) string {
	ts, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return raw
	}
	local := clitime.Format(ts, clitime.Minute)
	if clitime.Zone() != time.UTC && !strings.HasSuffix(local, " UTC") {
		return fmt.Sprintf("%s [%s]", local, ts.UTC().Format(time.RFC3339))
	}
	return local
}

func budgetDetailString(m map[string]any, key string) string {
	if len(m) == 0 {
		return ""
	}
	s, _ := m[key].(string)
	return strings.TrimSpace(s)
}

func parseDetailInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i)
		}
	case string:
		if i, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
			return i
		}
	}
	return 0
}

func parseDetailBigInt(m map[string]any, exactKey, numKey string) *big.Int {
	if len(m) == 0 {
		return big.NewInt(0)
	}
	if s, ok := m[exactKey].(string); ok {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			if v, ok := new(big.Int).SetString(trimmed, 10); ok {
				return v
			}
		}
	}
	switch n := m[numKey].(type) {
	case int64:
		return big.NewInt(n)
	case int:
		return big.NewInt(int64(n))
	case float64:
		return big.NewInt(int64(n))
	case json.Number:
		if v, ok := new(big.Int).SetString(n.String(), 10); ok {
			return v
		}
	case string:
		if v, ok := new(big.Int).SetString(strings.TrimSpace(n), 10); ok {
			return v
		}
	}
	return big.NewInt(0)
}
