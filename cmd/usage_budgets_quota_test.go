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
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestFormatBudgetWindow_MondayUTCWeek(t *testing.T) {
	// Monday 2026-12-28 00:00 UTC -> Monday 2027-01-04 00:00 UTC
	mon := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	nextMon := time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC)
	got := formatBudgetWindow(mon, nextMon)
	assert.Contains(t, got, "week (ends ")

	// Non-Monday 7-day range must not be mislabeled as week.
	tue := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	gotTue := formatBudgetWindow(tue, tue.AddDate(0, 0, 7))
	assert.NotContains(t, gotTue, "week (ends ")
}

func TestFormatBudgetConsumedCap_QuotaMillis(t *testing.T) {
	cap1000 := int64(1_000_000) // 1,000 units
	assert.Equal(t, "340 / 1,000 units", formatBudgetConsumedCap(340_000, &cap1000, "quota_millis", "complete"))
	assert.Equal(t, "340.5* / 1,000 units", formatBudgetConsumedCap(340_500, &cap1000, "quota_millis", "partial"))
	assert.Equal(t, "0.05 units / unlimited", formatBudgetConsumedCap(50, nil, "quota_millis", "complete"))
	assert.Equal(t, "-9,223,372,036,854,775.808", formatQuotaUnits(math.MinInt64))
}
