// Copyright 2026 The Scion Authors.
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

package agent

import (
	"bytes"
	"context"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

// authLogCapture records both structured slog records and rendered text output
// at INFO level behind a mutex, and restores both slog.Default and log.Default
// on cleanup.
type authLogCapture struct {
	mu      sync.Mutex
	records []slog.Record
	buf     bytes.Buffer
	text    slog.Handler
}

func newAuthLogCapture(t *testing.T) *authLogCapture {
	t.Helper()
	c := &authLogCapture{}
	c.text = slog.NewTextHandler(&c.buf, &slog.HandlerOptions{Level: slog.LevelInfo})

	origSlog := slog.Default()
	origLogWriter := log.Writer()
	origLogFlags := log.Flags()

	slog.SetDefault(slog.New(c))
	t.Cleanup(func() {
		slog.SetDefault(origSlog)
		log.SetOutput(origLogWriter)
		log.SetFlags(origLogFlags)
	})
	return c
}

func (c *authLogCapture) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= slog.LevelInfo
}

func (c *authLogCapture) Handle(ctx context.Context, r slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.records = append(c.records, r.Clone())
	return c.text.Handle(ctx, r)
}

func (c *authLogCapture) WithAttrs(attrs []slog.Attr) slog.Handler {
	return c
}

func (c *authLogCapture) WithGroup(name string) slog.Handler {
	return c
}

func (c *authLogCapture) matchingRecords(msg string) []slog.Record {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []slog.Record
	for _, r := range c.records {
		if r.Message == msg {
			out = append(out, r)
		}
	}
	return out
}

func (c *authLogCapture) rendered() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func recordAttrs(r slog.Record) map[string]slog.Value {
	attrs := make(map[string]slog.Value)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value
		return true
	})
	return attrs
}

const authLogTestHC = `harness: claude
image: scion-base:test
user: scion
provisioner:
  type: container-script
  interface_version: 1
  command: ["python3", "/home/scion/.scion/harness/provision.py"]
  timeout: 30s
  lifecycle_events:
    - pre-start
config_dir: .claude
command:
  base: ["claude"]
auth:
  default_type: oauth-token
  types:
    oauth-token:
      required_env:
        - any_of: ["ANTHROPIC_API_KEY"]
      required_files:
        - name: oauth-token-file
          type: file
          field: ClaudeAuthFile
          target_suffix: "/.claude/.credentials.json"
    vertex-ai:
      required_env:
        - any_of: ["GOOGLE_CLOUD_PROJECT"]
`

func TestStart_LogsResolvedAuthAtInfo(t *testing.T) {
	// Synthetic placeholder values — never real credentials.
	const (
		fakeEnvSecret  = "sk-ant-synthetic-placeholder-secret-value-000000"
		fakeFileSecret = `{"access_token":"synthetic-placeholder-file-contents-999999"}`
	)

	t.Run("resolved_with_env_and_file", func(t *testing.T) {
		e := newPolicyTestEnv(t)
		e.projectHC(t, "hc-auth-log", authLogTestHC)
		if err := os.WriteFile(filepath.Join(e.scion, "harness-configs", "hc-auth-log", "provision.py"), []byte("# stub\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		const agentName = "auth-log-agent"
		e.provisionExisting(t, agentName, "hc-auth-log")

		capture := newAuthLogCapture(t)
		var env map[string]string
		mgr := containerEnvManager(&env, nil)

		_, err := mgr.Start(context.Background(), api.StartOptions{
			Name:          agentName,
			ProjectPath:   e.scion,
			HarnessConfig: "hc-auth-log",
			HarnessAuth:   "oauth-token",
			Env: map[string]string{
				"ANTHROPIC_API_KEY": fakeEnvSecret,
			},
			ResolvedSecrets: []api.ResolvedSecret{
				{
					Name:   "oauth-token-file",
					Type:   "file",
					Target: "~/.claude/.credentials.json",
					Value:  fakeFileSecret,
				},
			},
		})
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		recs := capture.matchingRecords("agent start: auth resolved")
		if len(recs) != 1 {
			t.Fatalf("got %d 'agent start: auth resolved' INFO records, want 1\nlogs:\n%s", len(recs), capture.rendered())
		}
		if recs[0].Level != slog.LevelInfo {
			t.Errorf("record level = %v, want INFO", recs[0].Level)
		}

		attrs := recordAttrs(recs[0])
		if got := attrs["agent"].String(); got != agentName {
			t.Errorf("agent = %q, want %q", got, agentName)
		}
		if got := attrs["method"].String(); got != "oauth-token" {
			t.Errorf("method = %q, want %q", got, "oauth-token")
		}
		if got := attrs["no_auth_fallback"].Bool(); got {
			t.Errorf("no_auth_fallback = %t, want false", got)
		}

		envKeys, ok := attrs["env_keys"].Any().([]string)
		if !ok {
			t.Fatalf("env_keys type = %T, want []string", attrs["env_keys"].Any())
		}
		if !strings.Contains(strings.Join(envKeys, ","), "ANTHROPIC_API_KEY") {
			t.Errorf("env_keys = %v, want to contain ANTHROPIC_API_KEY", envKeys)
		}

		files, ok := attrs["files"].Any().([]string)
		if !ok {
			t.Fatalf("files type = %T, want []string", attrs["files"].Any())
		}
		if len(files) != 1 || files[0] != "~/.claude/.credentials.json" {
			t.Errorf("files = %v, want [~/.claude/.credentials.json]", files)
		}

		rendered := capture.rendered()
		for _, forbidden := range []string{fakeEnvSecret, fakeFileSecret, "synthetic-placeholder-file-contents-999999", e.scion} {
			if strings.Contains(rendered, forbidden) {
				t.Errorf("INFO log output leaked forbidden value %q:\n%s", forbidden, rendered)
			}
		}
	})

	t.Run("explicit_no_auth", func(t *testing.T) {
		e := newPolicyTestEnv(t)
		e.projectHC(t, "hc-auth-log", authLogTestHC)
		if err := os.WriteFile(filepath.Join(e.scion, "harness-configs", "hc-auth-log", "provision.py"), []byte("# stub\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		const agentName = "auth-log-noauth"
		e.provisionExisting(t, agentName, "hc-auth-log")

		capture := newAuthLogCapture(t)
		var env map[string]string
		mgr := containerEnvManager(&env, nil)

		_, err := mgr.Start(context.Background(), api.StartOptions{
			Name:          agentName,
			ProjectPath:   e.scion,
			HarnessConfig: "hc-auth-log",
			NoAuth:        true,
		})
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		recs := capture.matchingRecords("agent start: auth resolved")
		if len(recs) != 1 {
			t.Fatalf("got %d 'agent start: auth resolved' INFO records, want 1\nlogs:\n%s", len(recs), capture.rendered())
		}
		attrs := recordAttrs(recs[0])
		if got := attrs["method"].String(); got != "none" {
			t.Errorf("method = %q, want %q", got, "none")
		}
		if got := attrs["no_auth_fallback"].Bool(); got {
			t.Errorf("no_auth_fallback = %t, want false", got)
		}
		if envKeys, ok := attrs["env_keys"].Any().([]string); !ok || len(envKeys) != 0 {
			t.Errorf("env_keys = %v (%T), want empty []string", attrs["env_keys"].Any(), attrs["env_keys"].Any())
		}
		if files, ok := attrs["files"].Any().([]string); !ok || len(files) != 0 {
			t.Errorf("files = %v (%T), want empty []string", attrs["files"].Any(), attrs["files"].Any())
		}
	})

	t.Run("generic_passthrough_no_values", func(t *testing.T) {
		e := newPolicyTestEnv(t)
		e.projectHC(t, "hc-bare", containerHarnessHCBare)

		const agentName = "auth-log-generic"
		e.provisionExisting(t, agentName, "hc-bare")

		capture := newAuthLogCapture(t)
		var env map[string]string
		mgr := containerEnvManager(&env, nil)

		_, err := mgr.Start(context.Background(), api.StartOptions{
			Name:          agentName,
			ProjectPath:   e.scion,
			HarnessConfig: "hc-bare",
			Env: map[string]string{
				"ANTHROPIC_API_KEY": fakeEnvSecret,
			},
		})
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		recs := capture.matchingRecords("agent start: auth resolved")
		if len(recs) != 1 {
			t.Fatalf("got %d 'agent start: auth resolved' INFO records, want 1\nlogs:\n%s", len(recs), capture.rendered())
		}
		attrs := recordAttrs(recs[0])
		if got := attrs["method"].String(); got != "passthrough" {
			t.Errorf("method = %q, want %q", got, "passthrough")
		}
		if got := attrs["no_auth_fallback"].Bool(); got {
			t.Errorf("no_auth_fallback = %t, want false", got)
		}
		if strings.Contains(capture.rendered(), fakeEnvSecret) {
			t.Errorf("INFO log output leaked synthetic env secret value:\n%s", capture.rendered())
		}
	})
}

func TestLogResolvedAuth_NoAuthFallbackAndNoValues(t *testing.T) {
	t.Run("no_auth_fallback_true", func(t *testing.T) {
		capture := newAuthLogCapture(t)
		logResolvedAuth("fallback-agent", nil, true)

		recs := capture.matchingRecords("agent start: auth resolved")
		if len(recs) != 1 {
			t.Fatalf("got %d records, want 1", len(recs))
		}
		if recs[0].Level != slog.LevelInfo {
			t.Errorf("level = %v, want INFO", recs[0].Level)
		}
		attrs := recordAttrs(recs[0])
		if got := attrs["agent"].String(); got != "fallback-agent" {
			t.Errorf("agent = %q, want %q", got, "fallback-agent")
		}
		if got := attrs["method"].String(); got != "none" {
			t.Errorf("method = %q, want %q", got, "none")
		}
		if got := attrs["no_auth_fallback"].Bool(); !got {
			t.Errorf("no_auth_fallback = %t, want true", got)
		}
		if envKeys, ok := attrs["env_keys"].Any().([]string); !ok || len(envKeys) != 0 {
			t.Errorf("env_keys = %v (%T), want empty []string", attrs["env_keys"].Any(), attrs["env_keys"].Any())
		}
		if files, ok := attrs["files"].Any().([]string); !ok || len(files) != 0 {
			t.Errorf("files = %v (%T), want empty []string", attrs["files"].Any(), attrs["files"].Any())
		}
	})

	t.Run("never_logs_values_or_host_paths", func(t *testing.T) {
		const (
			fakeToken    = "synthetic-bearer-token-do-not-log-123456"
			fakeProject  = "synthetic-project-num-654321"
			fakeHostPath = "/synthetic/host/private/credentials-do-not-log.json"
		)
		capture := newAuthLogCapture(t)
		logResolvedAuth("vertex-agent", &api.ResolvedAuth{
			Method: "container-script",
			EnvVars: map[string]string{
				"SCION_HARNESS_SELECTED_AUTH": "vertex-ai",
				"GOOGLE_CLOUD_PROJECT":        fakeProject,
				"AGY_TOKEN":                   fakeToken,
			},
			Files: []api.FileMapping{
				{
					SourcePath:    fakeHostPath,
					ContainerPath: "~/.config/gcloud/application_default_credentials.json",
				},
			},
		}, false)

		recs := capture.matchingRecords("agent start: auth resolved")
		if len(recs) != 1 {
			t.Fatalf("got %d records, want 1", len(recs))
		}
		attrs := recordAttrs(recs[0])
		if got := attrs["method"].String(); got != "vertex-ai" {
			t.Errorf("method = %q, want %q", got, "vertex-ai")
		}
		if got := attrs["no_auth_fallback"].Bool(); got {
			t.Errorf("no_auth_fallback = %t, want false", got)
		}
		envKeys, ok := attrs["env_keys"].Any().([]string)
		if !ok {
			t.Fatalf("env_keys type = %T, want []string", attrs["env_keys"].Any())
		}
		wantKeys := []string{"AGY_TOKEN", "GOOGLE_CLOUD_PROJECT", "SCION_HARNESS_SELECTED_AUTH"}
		if strings.Join(envKeys, ",") != strings.Join(wantKeys, ",") {
			t.Errorf("env_keys = %v, want %v", envKeys, wantKeys)
		}
		files, ok := attrs["files"].Any().([]string)
		if !ok || len(files) != 1 || files[0] != "~/.config/gcloud/application_default_credentials.json" {
			t.Errorf("files = %v, want [~/.config/gcloud/application_default_credentials.json]", files)
		}

		rendered := capture.rendered()
		for _, forbidden := range []string{fakeToken, fakeProject, fakeHostPath} {
			if strings.Contains(rendered, forbidden) {
				t.Errorf("INFO log output leaked forbidden string %q:\n%s", forbidden, rendered)
			}
		}
	})
}
