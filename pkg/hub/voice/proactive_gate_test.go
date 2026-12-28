// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package voice

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProactiveGateReason_ClosedContentFreeCodes(t *testing.T) {
	re := regexp.MustCompile(`^[a-z]+(_[a-z]+)*$`)
	seen := map[string]bool{}
	for r := GateReasonNone; r < gateReasonCount; r++ {
		name := r.String()
		require.NotEqual(t, "", name, "reason %d must have a code", r)
		require.NotEqual(t, "unknown", name)
		require.Regexp(t, re, name)
		require.False(t, seen[name], "duplicate code %q", name)
		seen[name] = true
	}
	require.Equal(t, "unknown", gateReasonCount.String())
	require.Equal(t, "unknown", ProactiveGateReason(250).String())
}

func TestProactiveScheduler_GateReasonCountsBounded(t *testing.T) {
	var nilSched *ProactiveScheduler
	require.Empty(t, nilSched.GateReasonCounts())

	s := &ProactiveScheduler{}
	s.recordGate(GateReasonQuietHours)
	s.recordGate(GateReasonQuietHours)
	s.recordGate(ProactiveGateReason(250)) // out of range is dropped
	require.Equal(t, map[string]int64{"quiet_hours": 2}, s.GateReasonCounts())
}
