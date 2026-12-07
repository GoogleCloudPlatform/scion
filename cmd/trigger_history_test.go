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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseTriggerHistoryFlags(t *testing.T) {
	t.Run("empty returns nil", func(t *testing.T) {
		spec, err := parseTriggerHistoryFlags("", "")
		require.NoError(t, err)
		assert.Nil(t, spec)
	})

	t.Run("valid messages and since", func(t *testing.T) {
		spec, err := parseTriggerHistoryFlags("20", "2h")
		require.NoError(t, err)
		require.NotNil(t, spec)
		assert.Equal(t, 20, spec.Messages)
		assert.Equal(t, "2h", spec.Since)
	})

	t.Run("out of range messages rejected", func(t *testing.T) {
		for _, bad := range []string{"0", "-1", "51", "abc"} {
			_, err := parseTriggerHistoryFlags(bad, "")
			require.Error(t, err, "bad=%q", bad)
			assert.Contains(t, err.Error(), "--history")
		}
	})

	t.Run("out of range since rejected", func(t *testing.T) {
		for _, bad := range []string{"0s", "-5m", "25h", "bogus"} {
			_, err := parseTriggerHistoryFlags("", bad)
			require.Error(t, err, "bad=%q", bad)
			assert.Contains(t, err.Error(), "--history-since")
		}
	})
}

func TestBuildActionSpecFromGroup_HistoryFlags(t *testing.T) {
	t.Run("message action carries history spec", func(t *testing.T) {
		g := newTriggerActionGroup("message", true)
		g.agent = "reviewer"
		g.message = "check chat"
		g.history = "15"
		g.historySince = "1h"
		spec, _, err := buildActionSpecFromGroup(g, false)
		require.NoError(t, err)
		require.NotNil(t, spec.History)
		assert.Equal(t, 15, spec.History.Messages)
		assert.Equal(t, "1h", spec.History.Since)
	})

	t.Run("dispatch-agent rejects --history and --history-since", func(t *testing.T) {
		g := newTriggerActionGroup("dispatch-agent", true)
		g.dispatch.template = "default"
		g.dispatch.task = "run"
		g.history = "10"
		_, _, err := buildActionSpecFromGroup(g, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--history cannot be used with --action dispatch-agent")

		g.history = ""
		g.historySince = "1h"
		_, _, err = buildActionSpecFromGroup(g, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--history-since cannot be used with --action dispatch-agent")
	})
}
