// Copyright 2027 Google LLC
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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/livediag"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/livediag/livediagtest"
)

func TestStartLiveDiagnostics(t *testing.T) {
	const longProject = "synthetic-project-for-tests"
	type call struct{ project, logName string }
	run := func(t *testing.T, env map[string]string, factoryErr error) ([]call, *livediagtest.Sink, func()) {
		for _, k := range []string{envLiveDiagnostics, envLiveDiagnosticsLogName, envLiveDiagnosticsProjectID, "SCION_GCP_PROJECT_ID", "GOOGLE_CLOUD_PROJECT"} {
			t.Setenv(k, env[k])
		}
		var calls []call
		sink := &livediagtest.Sink{}
		cleanup := startLiveDiagnostics(context.Background(), func(_ context.Context, project, logName string) (livediag.Sink, error) {
			calls = append(calls, call{project, logName})
			return sink, factoryErr
		})
		return calls, sink, cleanup
	}

	t.Run("off by default: no sink is created", func(t *testing.T) {
		for _, value := range []string{"", "false", "0", "nonsense"} {
			calls, _, cleanup := run(t, map[string]string{envLiveDiagnostics: value, "SCION_GCP_PROJECT_ID": longProject}, nil)
			assert.Empty(t, calls, value)
			assert.Nil(t, cleanup, value)
		}
	})

	t.Run("enabled: default log name, unredacted project, flush on cleanup", func(t *testing.T) {
		calls, sink, cleanup := run(t, map[string]string{envLiveDiagnostics: "true", "SCION_GCP_PROJECT_ID": longProject}, nil)
		require.NotNil(t, cleanup)
		assert.Equal(t, []call{{longProject, "scion-live-diagnostics"}}, calls)
		livediag.Record(livediag.SignalGate, "away")
		livediag.Record(livediag.SignalGate, "away")
		cleanup()
		assert.Equal(t, map[string]int64{"gate/away": 2}, sink.Totals())
		assert.True(t, sink.Closed())
		livediag.Record(livediag.SignalGate, "away")
		assert.Equal(t, map[string]int64{"gate/away": 2}, sink.Totals(), "nothing is written after cleanup")
	})

	t.Run("project precedence", func(t *testing.T) {
		env := map[string]string{envLiveDiagnostics: "true", envLiveDiagnosticsProjectID: "dedicated", "SCION_GCP_PROJECT_ID": "scion", "GOOGLE_CLOUD_PROJECT": "google"}
		for _, want := range []string{"dedicated", "scion", "google"} {
			calls, _, cleanup := run(t, env, nil)
			require.NotNil(t, cleanup)
			cleanup()
			assert.Equal(t, want, calls[0].project)
			if want == "dedicated" {
				delete(env, envLiveDiagnosticsProjectID)
			} else {
				delete(env, "SCION_GCP_PROJECT_ID")
			}
		}
	})

	t.Run("invalid log name or sink failure leaves diagnostics off", func(t *testing.T) {
		calls, _, cleanup := run(t, map[string]string{envLiveDiagnostics: "true", envLiveDiagnosticsLogName: "scion-server"}, nil)
		assert.Empty(t, calls)
		assert.Nil(t, cleanup)
		_, sink, cleanup := run(t, map[string]string{envLiveDiagnostics: "true"}, errors.New("no credentials"))
		assert.Nil(t, cleanup)
		livediag.Record(livediag.SignalGate, "away")
		assert.Empty(t, sink.Entries())
	})
}
