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

//go:build !no_sqlite

package cmd

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	scionplugin "github.com/GoogleCloudPlatform/scion/pkg/plugin"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunServerStart_WorkstationRequestLogNotice(t *testing.T) {
	tests := []struct {
		name           string
		hostedFlag     bool
		settingsMode   string
		setReqLogPath  bool
		wantNoticeLine bool
	}{
		{
			name:           "workstation mode with request log off emits notice",
			hostedFlag:     false,
			setReqLogPath:  false,
			wantNoticeLine: true,
		},
		{
			name:           "workstation mode with request log path set emits no notice",
			hostedFlag:     false,
			setReqLogPath:  true,
			wantNoticeLine: false,
		},
		{
			name:           "hosted flag with request log off emits no notice",
			hostedFlag:     true,
			setReqLogPath:  false,
			wantNoticeLine: false,
		},
		{
			name:           "hosted mode from settings.yaml with request log off emits no notice",
			hostedFlag:     false,
			settingsMode:   "hosted",
			setReqLogPath:  false,
			wantNoticeLine: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearEnvWithPrefixForTest(t, "SCION_")
			clearEnvWithPrefixForTest(t, "K_SERVICE")
			isolateServerSecretEnv(t)
			isolateKeyring(t)

			home, _ := brokerTestHome(t)
			t.Chdir(home)

			if tc.settingsMode != "" {
				scionDir := filepath.Join(home, ".scion")
				require.NoError(t, os.MkdirAll(scionDir, 0o755))
				settingsYAML := "schema_version: \"1\"\nserver:\n  mode: " + tc.settingsMode + "\n"
				require.NoError(t, os.WriteFile(filepath.Join(scionDir, "settings.yaml"), []byte(settingsYAML), 0o600))
			}

			if tc.setReqLogPath {
				t.Setenv(logging.EnvRequestLogPath, filepath.Join(t.TempDir(), "requests.log"))
			}

			savedPin, savedLogging, savedHub := pinProcessUTC, initServerLoggingFn, initHubServerFn
			prevDefault := slog.Default()
			t.Cleanup(func() {
				pinProcessUTC, initServerLoggingFn, initHubServerFn = savedPin, savedLogging, savedHub
				slog.SetDefault(prevDefault)
			})
			pinProcessUTC = func() {}
			t.Cleanup(func() { signal.Reset(os.Interrupt, syscall.SIGTERM) })
			resetServerShutdownForTest(t)
			resetServerFlags()
			savedGlobal, savedDebugEndpoints := globalMode, enableDebugEndpoints
			t.Cleanup(func() {
				resetServerFlags()
				globalMode, enableDebugEndpoints = savedGlobal, savedDebugEndpoints
			})
			globalMode, enableDebugEndpoints = false, false
			serverStartForeground = true

			var logBuf bytes.Buffer
			initServerLoggingFn = func(c *cobra.Command) ([]func(), *slog.Logger, *slog.Logger, *slog.Logger, error) {
				cleanups, reqLog, msgLog, artLog, err := savedLogging(c)
				slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo})))
				return cleanups, reqLog, msgLog, artLog, err
			}

			errStop := errors.New("stop at hub constructor")
			initHubServerFn = func(context.Context, *config.GlobalConfig, store.Store, *ent.Client, hub.HubEndpoints, string, []string, bool, string, *slog.Logger, *slog.Logger, *slog.Logger, string, *scionplugin.Manager, secret.SecretBackend) (*hub.Server, error) {
				return nil, errStop
			}

			c := &cobra.Command{Use: "start"}
			fl := c.Flags()
			fl.BoolVar(&hostedMode, "hosted", false, "")
			fl.BoolVar(&enableHub, "enable-hub", false, "")
			fl.BoolVar(&enableRuntimeBroker, "enable-runtime-broker", false, "")
			fl.BoolVar(&enableWeb, "enable-web", false, "")
			fl.BoolVar(&enableDevAuth, "dev-auth", false, "")
			fl.BoolVar(&serverAutoProvide, "auto-provide", false, "")
			fl.StringVar(&hubHost, "host", "0.0.0.0", "")
			fl.IntVar(&hubPort, "port", 9810, "")
			fl.StringVar(&dbURL, "db", "", "")
			args := []string{
				"--enable-hub=true",
				"--enable-runtime-broker=false",
				"--enable-web=false",
				"--dev-auth=false",
				"--auto-provide=false",
				"--host=127.0.0.1",
				"--port=" + strconv.Itoa(unusedPort(t)),
				"--db=" + filepath.Join(home, "hub.db"),
			}
			if tc.hostedFlag {
				args = append(args, "--hosted=true")
			}
			require.NoError(t, c.ParseFlags(args))

			err := runServerStart(c, nil)
			require.ErrorIs(t, err, errStop)

			output := logBuf.String()
			count := strings.Count(output, "HTTP request logging is off")
			if tc.wantNoticeLine {
				assert.Equal(t, 1, count, "expected exactly one request-log notice in logs, got:\n%s", output)
				assert.Contains(t, output, logging.EnvRequestLogPath)
			} else {
				assert.Equal(t, 0, count, "expected no request-log notice in logs, got:\n%s", output)
			}
		})
	}
}
