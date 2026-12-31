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

// Package voiceha validates Voice Mode DB-backed continuity across real Hub OS
// processes sharing a database (ptone/scion#12550 Slice 3).
//
// The harness helpers in harness_test.go (ScionBinary, PostgresAdminURL,
// CreateTempPostgresDB, StartHub, CreateHumanUser, DialVoiceWS) are structured
// for reuse by sibling voice HA suites (e.g. ptone/scion#12551 P5).
package voiceha

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	hubvoice "github.com/GoogleCloudPlatform/scion/pkg/hub/voice"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

const testSessionSecret = "voiceha-deterministic-offline-test-session-secret-0123456789"

var (
	binOnce sync.Once
	binPath string
	binErr  error
	binDir  string
)

func TestMain(m *testing.M) {
	code := m.Run()
	if binDir != "" {
		_ = os.RemoveAll(binDir)
	}
	os.Exit(code)
}

// ScionBinary builds ./cmd/scion once per test process (or uses SCION_VOICE_HA_BIN).
func ScionBinary(t *testing.T) string {
	t.Helper()
	binOnce.Do(func() {
		if p := os.Getenv("SCION_VOICE_HA_BIN"); p != "" {
			binPath = p
			return
		}
		root, err := moduleRoot()
		if err != nil {
			binErr = err
			return
		}
		dir, err := os.MkdirTemp("", "scion-voiceha-bin-")
		if err != nil {
			binErr = err
			return
		}
		binDir = dir
		binPath = filepath.Join(dir, "scion")
		cmd := exec.Command("go", "build", "-buildvcs=false", "-o", binPath, "./cmd/scion")
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			binErr = fmt.Errorf("go build ./cmd/scion: %v\n%s", err, out)
		}
	})
	if binErr != nil {
		t.Fatalf("scion binary: %v", binErr)
	}
	return binPath
}

func moduleRoot() (string, error) {
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		return "", fmt.Errorf("go env GOMOD: %w", err)
	}
	gomod := strings.TrimSpace(string(out))
	if gomod == "" || gomod == os.DevNull {
		return "", fmt.Errorf("not inside a Go module")
	}
	return filepath.Dir(gomod), nil
}

// PostgresAdminURL returns the configured PostgreSQL admin DSN from
// SCION_TEST_POSTGRES_URL or SCION_TEST_POSTGRES_DSN, or "" if unset.
func PostgresAdminURL() string {
	if u := strings.TrimSpace(os.Getenv("SCION_TEST_POSTGRES_URL")); u != "" {
		return u
	}
	return strings.TrimSpace(os.Getenv("SCION_TEST_POSTGRES_DSN"))
}

// DBBackend describes the database shared by Hub OS processes in a test.
type DBBackend struct {
	Dialect string // "postgres" or "sqlite"
	PGURL   string
	DBPath  string
}

func (b DBBackend) IsPostgres() bool { return b.Dialect == "postgres" }

// Placeholder returns "$N" on PostgreSQL and "?" on SQLite.
func (b DBBackend) Placeholder(n int) string {
	if b.IsPostgres() {
		return fmt.Sprintf("$%d", n)
	}
	return "?"
}

// CreateTempPostgresDB creates an isolated temporary PostgreSQL database and
// registers a t.Cleanup handler to drop it with FORCE.
func CreateTempPostgresDB(t *testing.T, adminURL string) (DBBackend, *sql.DB) {
	t.Helper()
	admin, err := sql.Open("pgx", adminURL)
	if err != nil {
		t.Fatalf("open admin postgres: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })

	dbName := fmt.Sprintf("voiceha_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + dbName); err != nil {
		t.Fatalf("create database %s: %v", dbName, err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE IF EXISTS " + dbName + " WITH (FORCE)"); err != nil {
			t.Logf("drop database %s: %v", dbName, err)
		}
	})

	u, err := url.Parse(adminURL)
	if err != nil {
		t.Fatalf("parse postgres URL: %v", err)
	}
	u.Path = "/" + dbName
	pgURL := u.String()

	db, err := sql.Open("pgx", pgURL)
	if err != nil {
		t.Fatalf("open temp postgres %s: %v", dbName, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return DBBackend{Dialect: "postgres", PGURL: pgURL}, db
}

// OpenCompositeStore opens a read/write Ent CompositeStore against b.
// Call after the first Hub process has started and run AutoMigrate.
func (b DBBackend) OpenCompositeStore(t *testing.T) (*entadapter.CompositeStore, *ent.Client) {
	t.Helper()
	var (
		client *ent.Client
		err    error
	)
	if b.IsPostgres() {
		client, err = entc.OpenPostgres(b.PGURL, entc.PoolConfig{})
	} else {
		client, err = entc.OpenSQLite(b.DBPath+"?_pragma=busy_timeout(15000)&_pragma=journal_mode(WAL)", entc.PoolConfig{MaxOpenConns: 1})
	}
	if err != nil {
		t.Fatalf("open ent client (%s): %v", b.Dialect, err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return entadapter.NewCompositeStore(client), client
}

// HubProc manages one running `scion server start --foreground` OS process.
type HubProc struct {
	t        *testing.T
	Name     string
	cmd      *exec.Cmd
	Port     int
	BaseURL  string
	DevToken string
	logMu    sync.Mutex
	logs     bytes.Buffer
	done     chan struct{}
}

// StartHubConfig configures a spawned Hub OS process.
type StartHubConfig struct {
	Name          string
	Backend       DBBackend
	Home          string
	SessionSecret string
	ExtraEnv      []string
}

const startHubMaxAttempts = 5

// StartHub launches a real `scion server start --foreground` OS process with
// offline simulator voice mode and waits until /healthz returns 200 OK.
//
// Because the child process takes --web-port by number rather than an inherited
// listener FD, freePort has a probe-then-close TOCTOU window under concurrent
// load. StartHub retries with a fresh ephemeral port if the child exits during
// startup due to a port-in-use conflict.
func StartHub(t *testing.T, cfg StartHubConfig) *HubProc {
	t.Helper()
	bin := ScionBinary(t)
	h, err := startHubWithRetry(t, cfg, startHubMaxAttempts, func() int {
		return freePort(t)
	}, func(port int) (*HubProc, bool, error) {
		return startHubAttempt(t, bin, cfg, port)
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		h.Stop()
		if t.Failed() {
			t.Logf("%s (pid=%d port=%d) log tail:\n%s", h.Name, h.PID(), h.Port, h.TailLogs(80))
		}
	})
	t.Logf("started %s: pid=%d port=%d base=%s dialect=%s", h.Name, h.PID(), h.Port, h.BaseURL, cfg.Backend.Dialect)
	return h
}

func startHubWithRetry(
	t *testing.T,
	cfg StartHubConfig,
	maxAttempts int,
	nextPort func() int,
	attemptFn func(port int) (h *HubProc, retryable bool, err error),
) (*HubProc, error) {
	t.Helper()
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		port := nextPort()
		h, retryable, err := attemptFn(port)
		if err == nil {
			return h, nil
		}
		lastErr = err
		if !retryable || attempt == maxAttempts {
			return nil, fmt.Errorf("%s failed to start (attempt %d/%d): %w", cfg.Name, attempt, maxAttempts, err)
		}
		t.Logf("start %s: port %d already in use (attempt %d/%d), retrying with a fresh port", cfg.Name, port, attempt, maxAttempts)
	}
	return nil, lastErr
}

func startHubAttempt(t *testing.T, bin string, cfg StartHubConfig, port int) (*HubProc, bool, error) {
	t.Helper()
	if cfg.SessionSecret == "" {
		cfg.SessionSecret = testSessionSecret
	}
	args := []string{
		"server", "start", "--foreground",
		"--enable-hub", "--enable-runtime-broker=false",
		"--dev-auth",
		"--host", "127.0.0.1",
		"--web-port", fmt.Sprint(port),
	}
	// Minimal explicit env so container SCION_* variables never leak in.
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + cfg.Home,
		"TZ=UTC",
		"SCION_SERVER_SESSION_SECRET=" + cfg.SessionSecret,
		"SCION_HUB_VOICE_PROVIDER=simulator",
	}
	if cfg.Backend.IsPostgres() {
		env = append(env,
			"SCION_SERVER_DATABASE_DRIVER=postgres",
			"SCION_SERVER_DATABASE_URL="+cfg.Backend.PGURL,
		)
	} else {
		args = append(args, "--db", cfg.Backend.DBPath)
	}
	env = append(env, cfg.ExtraEnv...)

	h := &HubProc{
		t:       t,
		Name:    cfg.Name,
		Port:    port,
		BaseURL: fmt.Sprintf("http://127.0.0.1:%d", port),
		done:    make(chan struct{}),
	}
	h.cmd = exec.Command(bin, args...)
	h.cmd.Env = env
	h.cmd.Dir = cfg.Home
	h.cmd.Stdout = h.logWriter()
	h.cmd.Stderr = h.logWriter()
	if err := h.cmd.Start(); err != nil {
		return nil, false, fmt.Errorf("start %s: %w", cfg.Name, err)
	}
	go func() {
		_ = h.cmd.Wait()
		close(h.done)
	}()

	fail := func(retryable bool, err error) (*HubProc, bool, error) {
		h.Stop()
		return nil, retryable, err
	}

	deadline := time.Now().Add(90 * time.Second)
	client := &http.Client{Timeout: 5 * time.Second}
	for {
		select {
		case <-h.done:
			all := h.allLogs()
			return fail(isAddrInUseLog(all), fmt.Errorf("%s exited during startup (port=%d):\n%s", cfg.Name, port, h.TailLogs(80)))
		default:
		}
		resp, err := client.Get(h.BaseURL + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			return fail(false, fmt.Errorf("%s not healthy after 90s (port=%d):\n%s", cfg.Name, port, h.TailLogs(80)))
		}
		time.Sleep(150 * time.Millisecond)
	}

	// Wait until the Hub finishes all async startup initializers (webchat,
	// artifacts, attachments) before tests open the DB directly (critical on
	// SQLite where concurrent DDL holds the single-writer lock). Waiting here
	// before reading dev-token also catches the case where another Scion server
	// answered /healthz on a stolen port while our child exited on EADDRINUSE.
	for {
		select {
		case <-h.done:
			all := h.allLogs()
			return fail(isAddrInUseLog(all), fmt.Errorf("%s exited during DB init (port=%d):\n%s", cfg.Name, port, h.TailLogs(80)))
		default:
		}
		if strings.Contains(h.TailLogs(200), "Scion server ready") {
			break
		}
		if time.Now().After(deadline) {
			return fail(false, fmt.Errorf("%s did not log 'Scion server ready' within 90s (port=%d):\n%s", cfg.Name, port, h.TailLogs(80)))
		}
		time.Sleep(100 * time.Millisecond)
	}

	tok, err := os.ReadFile(filepath.Join(cfg.Home, ".scion", "dev-token"))
	if err != nil {
		return fail(false, fmt.Errorf("read dev-token for %s: %w", cfg.Name, err))
	}
	h.DevToken = strings.TrimSpace(string(tok))
	return h, false, nil
}

func (h *HubProc) PID() int {
	if h == nil || h.cmd == nil || h.cmd.Process == nil {
		return 0
	}
	return h.cmd.Process.Pid
}

type lockedWriter struct{ h *HubProc }

func (w lockedWriter) Write(p []byte) (int, error) {
	w.h.logMu.Lock()
	defer w.h.logMu.Unlock()
	return w.h.logs.Write(p)
}

func (h *HubProc) logWriter() io.Writer { return lockedWriter{h} }

func (h *HubProc) allLogs() string {
	h.logMu.Lock()
	defer h.logMu.Unlock()
	return h.logs.String()
}

// isAddrInUseLog reports whether Hub startup logs indicate a TCP port bind
// conflict (either pre-flight checkPort or net.Listen EADDRINUSE / WSAEADDRINUSE).
func isAddrInUseLog(logs string) bool {
	lower := strings.ToLower(logs)
	return strings.Contains(lower, "address already in use") ||
		strings.Contains(lower, "only one usage of each socket address") ||
		strings.Contains(lower, "is already in use by another process") ||
		strings.Contains(lower, "a scion server is already running on port")
}

func (h *HubProc) TailLogs(n int) string {
	h.logMu.Lock()
	text := h.logs.String()
	h.logMu.Unlock()
	lines := strings.Split(text, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// KillSIGKILL terminates the Hub OS process abruptly with SIGKILL and waits for exit.
func (h *HubProc) KillSIGKILL() {
	if h == nil || h.cmd == nil || h.cmd.Process == nil {
		return
	}
	select {
	case <-h.done:
		return
	default:
	}
	_ = h.cmd.Process.Signal(syscall.SIGKILL)
	<-h.done
}

// Stop gracefully stops the Hub OS process with SIGTERM, falling back to SIGKILL.
func (h *HubProc) Stop() {
	if h == nil || h.cmd == nil || h.cmd.Process == nil {
		return
	}
	select {
	case <-h.done:
		return
	default:
	}
	_ = h.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-h.done:
	case <-time.After(15 * time.Second):
		_ = h.cmd.Process.Kill()
		<-h.done
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("free port: %v", err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func TestIsAddrInUseLog(t *testing.T) {
	cases := []struct {
		name string
		logs string
		want bool
	}{
		{"unix_eaddrinuse", "web server error: listen tcp 127.0.0.1:44341: bind: address already in use", true},
		{"windows_wsaeaddrinuse", "listen tcp 127.0.0.1:44341: bind: Only one usage of each socket address (protocol/network address/port) is normally permitted.", true},
		{"preflight_other_process", "Error: web frontend port 44341 is already in use by another process", true},
		{"preflight_scion_server", "Error: a scion server is already running on port 44341", true},
		{"unrelated_error", "Error: open /tmp/hub.db: permission denied", false},
		{"empty", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isAddrInUseLog(tc.logs); got != tc.want {
				t.Fatalf("isAddrInUseLog(%q) = %v, want %v", tc.logs, got, tc.want)
			}
		})
	}
}

func TestStartHubWithRetry(t *testing.T) {
	cfg := StartHubConfig{Name: "hub-retry-test"}

	t.Run("retries_on_retryable_then_succeeds", func(t *testing.T) {
		ports := []int{40001, 40002, 40003}
		var tried []int
		want := &HubProc{Name: cfg.Name, Port: 40002}
		h, err := startHubWithRetry(t, cfg, 5, func() int {
			p := ports[len(tried)]
			return p
		}, func(port int) (*HubProc, bool, error) {
			tried = append(tried, port)
			if len(tried) == 1 {
				return nil, true, fmt.Errorf("bind: address already in use")
			}
			return want, false, nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if h != want {
			t.Fatalf("got %v, want %v", h, want)
		}
		if len(tried) != 2 || tried[0] != 40001 || tried[1] != 40002 {
			t.Fatalf("tried ports = %v, want [40001 40002]", tried)
		}
	})

	t.Run("fails_immediately_on_non_retryable_error", func(t *testing.T) {
		attempts := 0
		_, err := startHubWithRetry(t, cfg, 5, func() int { return 40010 + attempts }, func(int) (*HubProc, bool, error) {
			attempts++
			return nil, false, fmt.Errorf("database corrupt")
		})
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if attempts != 1 {
			t.Fatalf("attempts = %d, want 1", attempts)
		}
	})

	t.Run("exhausts_max_attempts_on_persistent_conflict", func(t *testing.T) {
		attempts := 0
		_, err := startHubWithRetry(t, cfg, 3, func() int { return 40020 + attempts }, func(int) (*HubProc, bool, error) {
			attempts++
			return nil, true, fmt.Errorf("bind: address already in use")
		})
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if attempts != 3 {
			t.Fatalf("attempts = %d, want 3", attempts)
		}
	})
}

var httpClient = &http.Client{Timeout: 30 * time.Second}

// DoJSON issues an authenticated HTTP JSON request against this Hub process.
func (h *HubProc) DoJSON(method, reqPath, bearerToken string, headers map[string]string, body any) (int, []byte) {
	h.t.Helper()
	var rdr io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal %s %s: %v", method, reqPath, err)
		}
		rdr = bytes.NewReader(buf)
	}
	req, err := http.NewRequest(method, h.BaseURL+reqPath, rdr)
	if err != nil {
		h.t.Fatalf("new request %s %s: %v", method, reqPath, err)
	}
	if bearerToken == "" {
		bearerToken = h.DevToken
	}
	req.Header.Set("Authorization", "Bearer "+bearerToken)
	req.Header.Set("Origin", h.BaseURL)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s (%s): %v", method, reqPath, h.Name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

// EnableVoiceMode enables hub.voice_mode via Hub's Admin Experiments API.
func (h *HubProc) EnableVoiceMode() {
	h.t.Helper()
	status, raw := h.DoJSON(http.MethodGet, "/api/v1/admin/experiments", h.DevToken, nil, nil)
	if status != http.StatusOK {
		h.t.Fatalf("GET /api/v1/admin/experiments on %s: status=%d body=%s", h.Name, status, string(raw))
	}
	var expState map[string]any
	if err := json.Unmarshal(raw, &expState); err != nil {
		h.t.Fatalf("decode experiments state: %v", err)
	}
	status, raw = h.DoJSON(http.MethodPut, "/api/v1/admin/experiments", h.DevToken, nil, map[string]any{
		"expected_revision": expState["revision"],
		"overrides":         map[string]any{"hub.voice_mode": true},
	})
	if status != http.StatusOK {
		h.t.Fatalf("PUT /api/v1/admin/experiments on %s: status=%d body=%s", h.Name, status, string(raw))
	}
}

// WaitForVoiceModeEnabled polls GET /api/v1/admin/experiments until this Hub
// observes hub.voice_mode=true. It deliberately avoids calling
// GET /api/v1/voice/continuity so it never reconciles user intents early.
func (h *HubProc) WaitForVoiceModeEnabled(_ string) {
	h.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		status, body := h.DoJSON(http.MethodGet, "/api/v1/admin/experiments", h.DevToken, nil, nil)
		if status == http.StatusOK {
			var state struct {
				Experiments []struct {
					Name    string `json:"name"`
					Enabled bool   `json:"enabled"`
				} `json:"experiments"`
			}
			if err := json.Unmarshal(body, &state); err == nil {
				for _, exp := range state.Experiments {
					if exp.Name == "hub.voice_mode" && exp.Enabled {
						return
					}
				}
			}
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("%s did not observe hub.voice_mode=true within 30s (last status=%d body=%s)", h.Name, status, string(body))
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// GetContinuityHTTP calls GET /api/v1/voice/continuity on this Hub process.
func (h *HubProc) GetContinuityHTTP(userToken, continuationToken, deviceID string) (int, hubvoice.ContinuityStatusResponse, []byte) {
	h.t.Helper()
	hdrs := map[string]string{}
	if continuationToken != "" {
		hdrs[hubvoice.HeaderVoiceContinuation] = continuationToken
	}
	if deviceID != "" {
		hdrs[hubvoice.HeaderVoiceDeviceID] = deviceID
	}
	status, raw := h.DoJSON(http.MethodGet, "/api/v1/voice/continuity", userToken, hdrs, nil)
	var resp hubvoice.ContinuityStatusResponse
	if status == http.StatusOK {
		if err := json.Unmarshal(raw, &resp); err != nil {
			h.t.Fatalf("decode continuity HTTP response on %s: %v (body=%s)", h.Name, err, string(raw))
		}
	}
	return status, resp, raw
}

// HumanUser represents a real human user row in the shared DB with a signed JWT
// accepted by every Hub replica sharing SessionSecret.
type HumanUser struct {
	ID          string
	Email       string
	DisplayName string
	Role        string
	Token       string
}

func deriveUserSigningKey(sessionSecret string) []byte {
	sum := sha256.Sum256([]byte("scion-hub-signing-key:" + hub.SecretKeyUserSigningKey + ":" + sessionSecret))
	return sum[:]
}

// CreateHumanUser inserts an active human user into the shared store and mints
// a real Hub access JWT signed with the shared session secret.
func CreateHumanUser(t *testing.T, cs *entadapter.CompositeStore, sessionSecret, email, displayName, role string) HumanUser {
	t.Helper()
	if sessionSecret == "" {
		sessionSecret = testSessionSecret
	}
	if role == "" {
		role = store.UserRoleMember
	}
	ctx := context.Background()
	userID := uuid.NewString()
	u := &store.User{
		ID:          userID,
		Email:       email,
		DisplayName: displayName,
		Role:        role,
		Status:      "active",
		Kind:        store.UserKindHuman,
	}
	if err := cs.CreateUser(ctx, u); err != nil {
		t.Fatalf("create human user %s: %v", email, err)
	}
	persisted, err := cs.GetUser(ctx, userID)
	if err != nil {
		t.Fatalf("get created human user %s: %v", email, err)
	}
	tokSvc, err := hub.NewUserTokenService(hub.UserTokenConfig{
		SigningKey: deriveUserSigningKey(sessionSecret),
	})
	if err != nil {
		t.Fatalf("new user token service: %v", err)
	}
	jwtTok, _, err := tokSvc.MintAccessToken(hub.UserTokenSubject{
		UserID:            userID,
		Email:             email,
		DisplayName:       displayName,
		Role:              role,
		SessionGeneration: persisted.SessionGeneration,
		ClientType:        hub.ClientTypeWeb,
	})
	if err != nil {
		t.Fatalf("mint access token for %s: %v", email, err)
	}
	return HumanUser{
		ID:          userID,
		Email:       email,
		DisplayName: displayName,
		Role:        role,
		Token:       jwtTok,
	}
}

type wsFrame struct {
	msg       voiceproto.Message
	isBinary  bool
	binaryLen int
	err       error
}

// VoiceWSClient wraps a Voice Mode WebSocket connection to a real Hub OS process.
// A background reader goroutine feeds frames so timed waits (such as asserting
// zero unsolicited audio frames) never trigger gorilla/websocket's permanent
// read-timeout latch.
type VoiceWSClient struct {
	t      *testing.T
	Conn   *websocket.Conn
	frames chan wsFrame
}

// DialVoiceWS dials GET /api/v1/voice/ws on h with scion.voice.v1.ext.
func DialVoiceWS(t *testing.T, h *HubProc, userToken string) *VoiceWSClient {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(h.BaseURL, "http") + "/api/v1/voice/ws"
	dialer := websocket.Dialer{
		Subprotocols: []string{
			hubvoice.SubprotocolV1Ext,
			hubvoice.SubprotocolV1FeedTimeZone,
			hubvoice.SubprotocolV1Feed,
			hubvoice.SubprotocolV1,
		},
		HandshakeTimeout: 10 * time.Second,
	}
	hdr := http.Header{
		"Origin":        {h.BaseURL},
		"Authorization": {"Bearer " + userToken},
	}
	conn, resp, err := dialer.Dial(wsURL, hdr)
	if err != nil {
		var body []byte
		if resp != nil && resp.Body != nil {
			body, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}
		t.Fatalf("dial %s on %s: %v (resp=%v body=%s)", wsURL, h.Name, err, resp, string(body))
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if conn.Subprotocol() != hubvoice.SubprotocolV1Ext {
		t.Fatalf("expected negotiated subprotocol %q, got %q", hubvoice.SubprotocolV1Ext, conn.Subprotocol())
	}
	c := &VoiceWSClient{
		t:      t,
		Conn:   conn,
		frames: make(chan wsFrame, 128),
	}
	go func() {
		defer close(c.frames)
		for {
			mt, data, readErr := conn.ReadMessage()
			if readErr != nil {
				c.frames <- wsFrame{err: readErr}
				return
			}
			if mt == websocket.BinaryMessage {
				c.frames <- wsFrame{isBinary: true, binaryLen: len(data)}
				continue
			}
			if mt == websocket.TextMessage {
				msg, uErr := voiceproto.UnmarshalMessage(data)
				if uErr != nil {
					c.frames <- wsFrame{err: fmt.Errorf("unmarshal WS message: %w (raw=%s)", uErr, string(data))}
					return
				}
				c.frames <- wsFrame{msg: msg}
			}
		}
	}()
	t.Cleanup(func() { _ = conn.Close() })
	return c
}

// SendControl writes a JSON Voice Mode control message to the WebSocket.
func (c *VoiceWSClient) SendControl(msg voiceproto.Message) {
	c.t.Helper()
	raw, err := voiceproto.MarshalMessage(msg)
	if err != nil {
		c.t.Fatalf("marshal %s: %v", msg.MessageType(), err)
	}
	if err := c.Conn.WriteMessage(websocket.TextMessage, raw); err != nil {
		c.t.Fatalf("write %s: %v", msg.MessageType(), err)
	}
}

// Hello sends session.hello with capability "continuity" and returns session.ready.
func (c *VoiceWSClient) Hello(continuationID, deviceID string, claimPlayback, visible, audioReady bool) voiceproto.SessionReadyMessage {
	c.t.Helper()
	return c.HelloWithCapabilities(continuationID, deviceID, claimPlayback, visible, audioReady, []string{voiceproto.CapabilityContinuity})
}

// HelloWithInstallation sends session.hello with capability "continuity" and an
// explicit installation_id for device-scoped playback eligibility checks.
func (c *VoiceWSClient) HelloWithInstallation(continuationID, deviceID, installationID string, claimPlayback, visible, audioReady bool) voiceproto.SessionReadyMessage {
	c.t.Helper()
	c.SendControl(voiceproto.SessionHelloMessage{
		V:              voiceproto.ProtocolVersion,
		Type:           voiceproto.TypeSessionHello,
		ClientKind:     voiceproto.ClientKindWeb,
		Audio:          voiceproto.DefaultAudioFormat(),
		Capabilities:   []string{voiceproto.CapabilityContinuity},
		ContinuationID: continuationID,
		DeviceID:       deviceID,
		InstallationID: installationID,
		ClaimPlayback:  claimPlayback,
		Visible:        visible,
		AudioReady:     audioReady,
	})
	return ReadUntilType[voiceproto.SessionReadyMessage](c.t, c, voiceproto.TypeSessionReady, 10*time.Second)
}

// HelloWithCapabilities sends session.hello with caller-specified capabilities
// and returns session.ready.
func (c *VoiceWSClient) HelloWithCapabilities(continuationID, deviceID string, claimPlayback, visible, audioReady bool, capabilities []string) voiceproto.SessionReadyMessage {
	c.t.Helper()
	c.SendControl(voiceproto.SessionHelloMessage{
		V:              voiceproto.ProtocolVersion,
		Type:           voiceproto.TypeSessionHello,
		ClientKind:     voiceproto.ClientKindWeb,
		Audio:          voiceproto.DefaultAudioFormat(),
		Capabilities:   capabilities,
		ContinuationID: continuationID,
		DeviceID:       deviceID,
		ClaimPlayback:  claimPlayback,
		Visible:        visible,
		AudioReady:     audioReady,
	})
	return ReadUntilType[voiceproto.SessionReadyMessage](c.t, c, voiceproto.TypeSessionReady, 10*time.Second)
}

// ReadUntilType reads WebSocket frames until a control message of wantType arrives.
func ReadUntilType[T voiceproto.Message](t *testing.T, c *VoiceWSClient, wantType voiceproto.MessageType, timeout time.Duration) T {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case f, ok := <-c.frames:
			if !ok {
				t.Fatalf("websocket closed while waiting for message type %s", wantType)
			}
			if f.err != nil {
				t.Fatalf("waiting for message type %s: %v", wantType, f.err)
			}
			if f.isBinary || f.msg == nil {
				continue
			}
			if f.msg.MessageType() == wantType {
				return f.msg.(T)
			}
		case <-timer.C:
			var zero T
			t.Fatalf("timed out waiting for message type %s", wantType)
			return zero
		}
	}
}

// ReadUntilBinary reads WebSocket frames until a binary audio frame arrives,
// returning all control messages seen along the way.
func ReadUntilBinary(t *testing.T, c *VoiceWSClient, timeout time.Duration) []voiceproto.Message {
	t.Helper()
	var seen []voiceproto.Message
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case f, ok := <-c.frames:
			if !ok {
				t.Fatalf("websocket closed while waiting for binary audio frame (seen=%d control msgs)", len(seen))
			}
			if f.err != nil {
				t.Fatalf("waiting for binary audio frame: %v (seen=%d control msgs)", f.err, len(seen))
			}
			if f.isBinary {
				return seen
			}
			if f.msg != nil {
				seen = append(seen, f.msg)
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for binary audio frame (seen=%d control msgs)", len(seen))
			return seen
		}
	}
}

// AssertNoBinaryFor reads frames for dur and fails if any binary audio frame arrives.
func AssertNoBinaryFor(t *testing.T, c *VoiceWSClient, dur time.Duration) []voiceproto.Message {
	t.Helper()
	var seen []voiceproto.Message
	timer := time.NewTimer(dur)
	defer timer.Stop()
	for {
		select {
		case f, ok := <-c.frames:
			if !ok || f.err != nil {
				return seen
			}
			if f.isBinary {
				t.Fatalf("unexpected binary audio frame (%d bytes) when automatic playback must be suppressed", f.binaryLen)
			}
			if f.msg != nil {
				seen = append(seen, f.msg)
			}
		case <-timer.C:
			return seen
		}
	}
}
