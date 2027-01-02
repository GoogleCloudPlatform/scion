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
	"cmp"
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/livediag"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/livediag/cloudsink"
)

// Early-tester Voice diagnostics (ptone/scion#13174). The variables
// are read once at startup; diagnostics are off unless the first is true, so
// disabling them, including in an incident, means restarting the Hub without it.
const (
	envLiveDiagnostics        = "SCION_LIVE_DIAGNOSTICS"
	envLiveDiagnosticsLogName = "SCION_LIVE_DIAGNOSTICS_LOG_NAME"
	// Defaults to SCION_GCP_PROJECT_ID, then GOOGLE_CLOUD_PROJECT.
	envLiveDiagnosticsProjectID = "SCION_LIVE_DIAGNOSTICS_PROJECT_ID"

	liveDiagnosticsCloseTimeout = 3 * time.Second
)

type liveDiagnosticsSinkFactory func(ctx context.Context, projectID, logName string) (livediag.Sink, error)

func newLiveDiagnosticsCloudSink(ctx context.Context, projectID, logName string) (livediag.Sink, error) {
	ctx, cancel := context.WithTimeout(ctx, logging.DefaultClientTimeout)
	defer cancel()
	sink, err := cloudsink.New(ctx, cloudsink.Config{ProjectID: projectID, LogName: logName})
	if err != nil {
		return nil, err
	}
	return sink, nil
}

// startLiveDiagnostics installs the emitter when enabled and returns its
// cleanup, or nil when diagnostics stay off.
func startLiveDiagnostics(ctx context.Context, newSink liveDiagnosticsSinkFactory) func() {
	if !parseBoolEnv(envLiveDiagnostics) {
		return nil
	}
	logName := os.Getenv(envLiveDiagnosticsLogName)
	if logName == "" {
		logName = livediag.LogName
	}
	if !cloudsink.ValidLogName(logName) {
		slog.Warn("Live diagnostics disabled: invalid log name", "variable", envLiveDiagnosticsLogName)
		return nil
	}
	projectID := cmp.Or(
		os.Getenv(envLiveDiagnosticsProjectID),
		os.Getenv(logging.EnvGCPProjectID),
		os.Getenv(logging.EnvGoogleCloudProject),
	)
	sink, err := newSink(ctx, projectID, logName)
	if err != nil {
		// The error text is withheld: it may name credential sources.
		slog.Warn("Live diagnostics disabled: could not create the dedicated sink")
		return nil
	}
	emitter := livediag.New(sink, livediag.Options{})
	restore := livediag.Install(emitter)
	slog.Info("Live diagnostics enabled", "logName", logName)
	return func() {
		restore()
		emitter.Close(liveDiagnosticsCloseTimeout)
	}
}
