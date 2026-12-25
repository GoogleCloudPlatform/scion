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
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/keyring"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func resetWorkstationSessionTestState(t *testing.T) {
	t.Helper()
	oldHosted := hostedMode
	oldWebSecret := webSessionSecret
	oldCaptured := capturedSessionSecret
	oldKeyring := serverKeyring
	oldWebHost := hubHost
	oldWebPort := webPort
	oldEnableWeb := enableWeb
	oldEnableHub := enableHub
	oldEnableBroker := enableRuntimeBroker
	oldEnableDevAuth := enableDevAuth
	oldAutoProvide := serverAutoProvide

	hostedMode = false
	webSessionSecret = ""
	capturedSessionSecret = ""
	serverKeyring = nil
	t.Setenv(sessionSecretEnv, "")
	t.Setenv(legacySessionSecretEnv, "")

	t.Cleanup(func() {
		hostedMode = oldHosted
		webSessionSecret = oldWebSecret
		capturedSessionSecret = oldCaptured
		serverKeyring = oldKeyring
		hubHost = oldWebHost
		webPort = oldWebPort
		enableWeb = oldEnableWeb
		enableHub = oldEnableHub
		enableRuntimeBroker = oldEnableBroker
		enableDevAuth = oldEnableDevAuth
		serverAutoProvide = oldAutoProvide
	})
}

func TestEnsureWorkstationSessionSecret_GeneratedOnceAndReused(t *testing.T) {
	dir := t.TempDir()

	first, err := ensureWorkstationSessionSecret(dir)
	require.NoError(t, err)
	decoded, err := hex.DecodeString(first)
	require.NoError(t, err, "generated secret should be valid hex")
	assert.Len(t, decoded, workstationSessionSecretBytes, "generated secret should be 32 random bytes")

	secretPath := filepath.Join(dir, workstationSessionSecretFileName)
	f, err := os.Open(secretPath)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	assert.NoError(t, privatefs.CheckPrivate(f), "session-secret file must have private permissions")

	second, err := ensureWorkstationSessionSecret(dir)
	require.NoError(t, err)
	assert.Equal(t, first, second, "subsequent starts must reuse the persisted secret")
}

func TestEnsureWorkstationSessionSecret_ConcurrentStartsAgree(t *testing.T) {
	dir := t.TempDir()
	const workers = 12

	var (
		wg      sync.WaitGroup
		start   = make(chan struct{})
		secrets = make([]string, workers)
		errs    = make([]error, workers)
	)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			secrets[idx], errs[idx] = ensureWorkstationSessionSecret(dir)
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		require.NoError(t, err, "worker %d failed", i)
	}
	require.NotEmpty(t, secrets[0])
	for i := 1; i < workers; i++ {
		assert.Equal(t, secrets[0], secrets[i], "worker %d observed a different secret", i)
	}
}

func TestEnsureWorkstationSessionSecret_CorruptFileFailsClosedWithoutOverwriteOrLeak(t *testing.T) {
	cases := []struct {
		name    string
		content string
		needle  string // synthetic payload that must never appear in errors
	}{
		{name: "empty file", content: ""},
		{name: "whitespace only", content: "   \n\t\n"},
		{name: "non-hex content", content: "synthetic-corrupt-payload-must-not-leak\n", needle: "synthetic-corrupt-payload-must-not-leak"},
		{name: "too short hex", content: "deadbeef0123456789abcdef\n", needle: "deadbeef0123456789abcdef"},
		{name: "oversized file", content: strings.Repeat("ab", workstationSessionSecretMaxBytes) + "\n", needle: "abababababab"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tree, err := privatefs.OpenTree(dir, privatefs.TreeOptions{CreateAnchor: true})
			require.NoError(t, err)
			require.NoError(t, tree.WriteFile(workstationSessionSecretFileName, []byte(tc.content), privatefs.Private))
			require.NoError(t, tree.Close())

			got, err := ensureWorkstationSessionSecret(dir)
			require.Error(t, err)
			assert.Empty(t, got)
			assert.Contains(t, err.Error(), workstationSessionSecretFileName)
			if tc.needle != "" {
				assert.NotContains(t, err.Error(), tc.needle, "error must not leak file contents")
			}

			// File must remain untouched (fail closed, no silent overwrite).
			raw, readErr := os.ReadFile(filepath.Join(dir, workstationSessionSecretFileName))
			require.NoError(t, readErr)
			assert.Equal(t, tc.content, string(raw))
		})
	}
}

func signInDevSessionCookie(t *testing.T, h http.Handler, devToken string) *http.Cookie {
	t.Helper()
	launchReq := httptest.NewRequest(http.MethodPost, "/auth/dev-launch", nil)
	launchReq.Header.Set("Authorization", "Bearer "+devToken)
	launchRec := httptest.NewRecorder()
	h.ServeHTTP(launchRec, launchReq)
	require.Equal(t, http.StatusOK, launchRec.Code)

	var launchResp struct {
		Code string `json:"code"`
	}
	require.NoError(t, json.Unmarshal(launchRec.Body.Bytes(), &launchResp))
	require.NotEmpty(t, launchResp.Code)

	form := url.Values{"code": {launchResp.Code}}
	signInReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/auth/dev-signin", strings.NewReader(form.Encode()))
	signInReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	signInReq.Header.Set("Origin", "http://127.0.0.1:8080")
	signInRec := httptest.NewRecorder()
	h.ServeHTTP(signInRec, signInReq)
	require.Equal(t, http.StatusSeeOther, signInRec.Code)

	for _, c := range signInRec.Result().Cookies() {
		if c.Name == "scion_sess" && c.Value != "" {
			return c
		}
	}
	t.Fatal("dev sign-in did not set scion_sess cookie")
	return nil
}

func TestWorkstationWebSession_SurvivesRestartAndDaemonHasNoArgvOrEnvExposure(t *testing.T) {
	resetWorkstationSessionTestState(t)

	dir := t.TempDir()
	const syntheticDevToken = "scion_dev_0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	cfg := &config.GlobalConfig{}
	cfg.Hub.Host = "127.0.0.1"
	base := resolvedWebBaseURL{URL: "http://127.0.0.1:8080", Source: "default"}

	// First start (e.g., daemonized --foreground child): creates session-secret.
	webSrv1, err := initWebServer(context.Background(), cfg, nil, syntheticDevToken, base, false, "", nil, nil, dir)
	require.NoError(t, err)
	defer func() { _ = webSrv1.Shutdown(context.Background()) }()

	secretPath := filepath.Join(dir, workstationSessionSecretFileName)
	rawSecret, err := os.ReadFile(secretPath)
	require.NoError(t, err, "workstation start should persist session-secret")
	persistedSecret := strings.TrimSpace(string(rawSecret))
	require.NotEmpty(t, persistedSecret)

	// Verify daemon launch argv never carries --session-secret or the secret value,
	// and never injects SCION_SERVER_SESSION_SECRET / SESSION_SECRET into env.
	daemonCmd := &cobra.Command{Use: "start"}
	f := daemonCmd.Flags()
	f.BoolVar(&hostedMode, "hosted", false, "")
	f.BoolVar(&enableHub, "enable-hub", false, "")
	f.BoolVar(&enableRuntimeBroker, "enable-runtime-broker", false, "")
	f.BoolVar(&enableWeb, "enable-web", false, "")
	f.BoolVar(&enableDevAuth, "dev-auth", false, "")
	f.BoolVar(&serverAutoProvide, "auto-provide", false, "")
	f.StringVar(&hubHost, "host", "0.0.0.0", "")
	f.StringVar(&webSessionSecret, "session-secret", "", "")
	applyWorkstationDefaults(daemonCmd)
	daemonArgs := buildDaemonStartArgs(daemonCmd)
	for _, a := range daemonArgs {
		assert.False(t, strings.HasPrefix(a, "--session-secret"), "daemon argv must never contain --session-secret: %q", a)
		assert.NotContains(t, a, persistedSecret, "daemon argv must never contain the persisted session secret")
	}
	assert.Empty(t, os.Getenv(sessionSecretEnv), "session secret env var must not be populated")
	assert.Empty(t, os.Getenv(legacySessionSecretEnv), "legacy session secret env var must not be populated")

	// Sign in on server 1 and verify /auth/me succeeds.
	cookie := signInDevSessionCookie(t, webSrv1.Handler(), syntheticDevToken)
	me1 := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
	me1.AddCookie(cookie)
	rec1 := httptest.NewRecorder()
	webSrv1.Handler().ServeHTTP(rec1, me1)
	require.Equal(t, http.StatusOK, rec1.Code)

	// Simulate restart: new WebServer initialized from the same globalDir.
	webSrv2, err := initWebServer(context.Background(), cfg, nil, syntheticDevToken, base, false, "", nil, nil, dir)
	require.NoError(t, err)
	defer func() { _ = webSrv2.Shutdown(context.Background()) }()

	me2 := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
	me2.AddCookie(cookie)
	rec2 := httptest.NewRecorder()
	webSrv2.Handler().ServeHTTP(rec2, me2)
	assert.Equal(t, http.StatusOK, rec2.Code, "browser session cookie must remain valid after workstation restart")
}

func TestWorkstationWebSession_PrecedenceAndHostedMode(t *testing.T) {
	const syntheticDevToken = "scion_dev_fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	cfg := &config.GlobalConfig{}
	cfg.Hub.Host = "127.0.0.1"
	base := resolvedWebBaseURL{URL: "http://127.0.0.1:8080", Source: "default"}

	t.Run("explicit --session-secret takes precedence without creating file", func(t *testing.T) {
		resetWorkstationSessionTestState(t)
		dir := t.TempDir()
		webSessionSecret = "test-only-explicit-flag-session-secret-0123456789abcdef"

		ws, err := initWebServer(context.Background(), cfg, nil, syntheticDevToken, base, false, "", nil, nil, dir)
		require.NoError(t, err)
		defer func() { _ = ws.Shutdown(context.Background()) }()

		_, statErr := os.Stat(filepath.Join(dir, workstationSessionSecretFileName))
		assert.True(t, os.IsNotExist(statErr), "explicit session secret must not create workstation session-secret file")

		// Verify the server used the explicit secret by checking cookie compatibility
		// with a WebServer constructed directly with that secret.
		cookie := signInDevSessionCookie(t, ws.Handler(), syntheticDevToken)
		direct := hub.NewWebServer(hub.WebServerConfig{
			Host:          "127.0.0.1",
			Port:          8080,
			BaseURL:       base.URL,
			DevAuthToken:  syntheticDevToken,
			SessionSecret: webSessionSecret,
		})
		defer func() { _ = direct.Shutdown(context.Background()) }()
		req := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		direct.Handler().ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("keyring file takes precedence without creating file", func(t *testing.T) {
		resetWorkstationSessionTestState(t)
		dir := t.TempDir()

		krPath := writeCmdKeyring(t, nil)
		k, err := keyring.LoadFileWith(krPath, keyring.LoadOptions{})
		require.NoError(t, err)
		serverKeyring = k

		ws, err := initWebServer(context.Background(), cfg, nil, syntheticDevToken, base, false, "", nil, nil, dir)
		require.NoError(t, err)
		defer func() { _ = ws.Shutdown(context.Background()) }()

		_, statErr := os.Stat(filepath.Join(dir, workstationSessionSecretFileName))
		assert.True(t, os.IsNotExist(statErr), "keyring file must not create workstation session-secret file")
	})

	t.Run("hosted mode does not create or read workstation session-secret file", func(t *testing.T) {
		resetWorkstationSessionTestState(t)
		hostedMode = true
		dir := t.TempDir()

		ws, err := initWebServer(context.Background(), cfg, nil, "", base, false, "", nil, nil, dir)
		require.NoError(t, err)
		defer func() { _ = ws.Shutdown(context.Background()) }()

		_, statErr := os.Stat(filepath.Join(dir, workstationSessionSecretFileName))
		assert.True(t, os.IsNotExist(statErr), "hosted mode must not create workstation session-secret file")
	})
}
