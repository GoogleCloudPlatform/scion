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
	"bytes"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLogWorkstationRequestLogNotice(t *testing.T) {
	t.Run("workstation mode with request logging off emits single notice", func(t *testing.T) {
		reqLogger, cleanup, err := logging.NewRequestLogger(logging.RequestLoggerConfig{
			Component:  "scion-server",
			Foreground: true,
			Level:      slog.LevelInfo,
		})
		require.NoError(t, err)
		if cleanup != nil {
			defer cleanup()
		}

		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))

		logWorkstationRequestLogNotice(logger, false, reqLogger)

		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		require.Len(t, lines, 1, "expected exactly one startup notice line")

		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(lines[0]), &entry))
		assert.Equal(t, "INFO", entry["level"])
		assert.Equal(t, logging.EnvRequestLogPath, entry["env_var"])
		msg, _ := entry["msg"].(string)
		assert.Contains(t, msg, "HTTP request logging is off")
		assert.Contains(t, msg, logging.EnvRequestLogPath)
	})

	t.Run("workstation mode with request logging on emits no notice", func(t *testing.T) {
		logFile := filepath.Join(t.TempDir(), "requests.log")
		reqLogger, cleanup, err := logging.NewRequestLogger(logging.RequestLoggerConfig{
			FilePath:   logFile,
			Component:  "scion-server",
			Foreground: true,
			Level:      slog.LevelInfo,
		})
		require.NoError(t, err)
		defer cleanup()

		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))

		logWorkstationRequestLogNotice(logger, false, reqLogger)

		assert.Empty(t, buf.String())
	})

	t.Run("hosted mode with request logging off emits no notice", func(t *testing.T) {
		reqLogger, cleanup, err := logging.NewRequestLogger(logging.RequestLoggerConfig{
			Component:  "scion-server",
			Foreground: true,
			Level:      slog.LevelInfo,
		})
		require.NoError(t, err)
		if cleanup != nil {
			defer cleanup()
		}

		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))

		logWorkstationRequestLogNotice(logger, true, reqLogger)

		assert.Empty(t, buf.String())
	})

	t.Run("nil logger does not panic", func(t *testing.T) {
		logWorkstationRequestLogNotice(nil, false, slog.New(slog.DiscardHandler))
	})
}
