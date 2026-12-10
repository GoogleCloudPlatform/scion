//go:build unix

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

package substrate

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func newBootstrappedLogServer(t *testing.T, token string, opts ...Option) *Server {
	t.Helper()
	initDone := make(chan struct{})
	allOpts := append([]Option{
		WithNonceVerifier(FirstBootstrapWinsVerifier{}),
		WithChownOwner(-1, -1),
		WithInitRunner(func([]string, bool) int {
			defer close(initDone)
			return 0
		}),
	}, opts...)
	srv := NewServer(allOpts...)
	rec := doJSON(t, srv.Handler(), http.MethodPost, "/scion/v1/bootstrap", "boot-nonce", BootstrapRequest{
		ControlToken: token,
		StartCmd:     "true",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("bootstrap status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	select {
	case <-initDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for bootstrap init goroutine")
	}
	return srv
}

func TestLogs_AuthBoundaries(t *testing.T) {
	home := realTempDir(t)
	withAgentHomeFixture(t, home)
	if err := os.WriteFile(filepath.Join(home, "agent.log"), []byte("line1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("before bootstrap returns 401", func(t *testing.T) {
		srv := NewServer(WithChownOwner(-1, -1))
		rec := doJSON(t, srv.Handler(), http.MethodGet, "/scion/v1/logs", "any-token", nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	})

	t.Run("after failed bootstrap returns 401", func(t *testing.T) {
		srv := NewServer(
			WithNonceVerifier(FirstBootstrapWinsVerifier{}),
			WithChownOwner(-1, -1),
			WithPrivilegeDropChecker(func() error { return errors.New("cap missing") }),
		)
		boot := doJSON(t, srv.Handler(), http.MethodPost, "/scion/v1/bootstrap", "boot-nonce", BootstrapRequest{
			ControlToken: "should-not-activate",
			StartCmd:     "true",
		})
		if boot.Code != http.StatusInternalServerError {
			t.Fatalf("bootstrap status = %d, want 500", boot.Code)
		}
		rec := doJSON(t, srv.Handler(), http.MethodGet, "/scion/v1/logs", "should-not-activate", nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	})

	t.Run("missing malformed and wrong bearer return 401", func(t *testing.T) {
		srv := newBootstrappedLogServer(t, "good-token")
		for _, tc := range []struct {
			name   string
			header string
		}{
			{"missing", ""},
			{"empty bearer", "Bearer "},
			{"basic auth", "Basic dXNlcjpwYXNz"},
			{"wrong token", "Bearer wrong-token"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/scion/v1/logs", nil)
				if tc.header != "" {
					req.Header.Set("Authorization", tc.header)
				}
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, req)
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("status = %d, want 401", rec.Code)
				}
			})
		}
	})

	t.Run("remains readable after init-failed", func(t *testing.T) {
		done := make(chan struct{})
		srv := NewServer(
			WithNonceVerifier(FirstBootstrapWinsVerifier{}),
			WithChownOwner(-1, -1),
			WithInitRunner(func([]string, bool) int {
				defer close(done)
				return 1
			}),
		)
		boot := doJSON(t, srv.Handler(), http.MethodPost, "/scion/v1/bootstrap", "boot-nonce", BootstrapRequest{
			ControlToken: "diag-token",
			StartCmd:     "false",
		})
		if boot.Code != http.StatusOK {
			t.Fatalf("bootstrap status = %d, want 200", boot.Code)
		}
		<-done
		// Wait briefly for initFailed flip after runInit returns.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			hz := decodeJSON[HealthzResponse](t, doJSON(t, srv.Handler(), http.MethodGet, "/scion/v1/healthz", "", nil))
			if hz.State == StateInitFailed {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}

		rec := doJSON(t, srv.Handler(), http.MethodGet, "/scion/v1/logs", "diag-token", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		got := decodeJSON[LogsResponse](t, rec)
		if got.Logs != "line1\n" {
			t.Errorf("logs = %q, want %q", got.Logs, "line1\n")
		}
	})
}

func TestLogs_ReadAndLineTail(t *testing.T) {
	home := realTempDir(t)
	withAgentHomeFixture(t, home)
	srv := newBootstrappedLogServer(t, "tok-logs")

	t.Run("missing agent.log returns empty 200", func(t *testing.T) {
		rec := doJSON(t, srv.Handler(), http.MethodGet, "/scion/v1/logs", "tok-logs", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		resp := decodeJSON[LogsResponse](t, rec)
		if resp.Logs != "" || resp.Truncated {
			t.Errorf("got %+v, want empty untruncated", resp)
		}
	})

	content := "2026-12-10T00:00:01Z [sciontool] [INFO] starting init\n" +
		"2026-12-10T00:00:02Z [sciontool] [INFO] git clone succeeded\n" +
		"2026-12-10T00:00:03Z [sciontool] [INFO] launching harness\n"
	if err := os.WriteFile(filepath.Join(home, "agent.log"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("full file read", func(t *testing.T) {
		rec := doJSON(t, srv.Handler(), http.MethodGet, "/scion/v1/logs", "tok-logs", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		resp := decodeJSON[LogsResponse](t, rec)
		if resp.Logs != content || resp.Truncated {
			t.Errorf("got %+v, want %q truncated=false", resp, content)
		}
	})

	t.Run("lines query returns tail", func(t *testing.T) {
		rec := doJSON(t, srv.Handler(), http.MethodGet, "/scion/v1/logs?lines=2", "tok-logs", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		want := "2026-12-10T00:00:02Z [sciontool] [INFO] git clone succeeded\n" +
			"2026-12-10T00:00:03Z [sciontool] [INFO] launching harness\n"
		resp := decodeJSON[LogsResponse](t, rec)
		if resp.Logs != want || resp.Truncated {
			t.Errorf("got %+v, want %q truncated=false", resp, want)
		}
	})

	t.Run("invalid lines query returns 400", func(t *testing.T) {
		for _, q := range []string{"?lines=-1", "?lines=abc", fmt.Sprintf("?lines=%d", MaxLogsLines+1), "?lines=1&lines=2"} {
			rec := doJSON(t, srv.Handler(), http.MethodGet, "/scion/v1/logs"+q, "tok-logs", nil)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("%s: status = %d, want 400", q, rec.Code)
			}
		}
	})

	t.Run("extra path query parameter is ignored", func(t *testing.T) {
		rec := doJSON(t, srv.Handler(), http.MethodGet, "/scion/v1/logs?path=/etc/passwd&lines=1", "tok-logs", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		resp := decodeJSON[LogsResponse](t, rec)
		want := "2026-12-10T00:00:03Z [sciontool] [INFO] launching harness\n"
		if resp.Logs != want {
			t.Errorf("logs = %q, want %q", resp.Logs, want)
		}
	})
}

func TestLogs_ByteCapAndSparseFile(t *testing.T) {
	home := realTempDir(t)
	logFile := filepath.Join(home, "agent.log")

	srv := newBootstrappedLogServer(t, "tok-cap", WithLogPath(logFile))
	srv.maxLogsBytes = 32

	// 6 lines of 10 bytes each = 60 bytes (> 32 byte cap).
	full := "000000001\n000000002\n000000003\n000000004\n000000005\n000000006\n"
	if err := os.WriteFile(logFile, []byte(full), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("over byte cap without lines truncates cleanly at line boundary", func(t *testing.T) {
		rec := doJSON(t, srv.Handler(), http.MethodGet, "/scion/v1/logs", "tok-cap", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		resp := decodeJSON[LogsResponse](t, rec)
		want := "000000004\n000000005\n000000006\n"
		if resp.Logs != want {
			t.Errorf("logs = %q, want %q", resp.Logs, want)
		}
		if !resp.Truncated {
			t.Error("truncated = false, want true")
		}
	})

	t.Run("over byte cap with lines satisfied clears truncated", func(t *testing.T) {
		rec := doJSON(t, srv.Handler(), http.MethodGet, "/scion/v1/logs?lines=2", "tok-cap", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		resp := decodeJSON[LogsResponse](t, rec)
		want := "000000005\n000000006\n"
		if resp.Logs != want {
			t.Errorf("logs = %q, want %q", resp.Logs, want)
		}
		if resp.Truncated {
			t.Error("truncated = true, want false when requested lines fit cleanly")
		}
	})

	t.Run("over byte cap with lines exceeding window stays truncated", func(t *testing.T) {
		rec := doJSON(t, srv.Handler(), http.MethodGet, "/scion/v1/logs?lines=10", "tok-cap", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		resp := decodeJSON[LogsResponse](t, rec)
		want := "000000004\n000000005\n000000006\n"
		if resp.Logs != want {
			t.Errorf("logs = %q, want %q", resp.Logs, want)
		}
		if !resp.Truncated {
			t.Error("truncated = false, want true when fewer lines than requested fit in byte cap")
		}
	})

	t.Run("huge sparse file seeks in O(1) without OOM", func(t *testing.T) {
		sparsePath := filepath.Join(home, "sparse-agent.log")
		f, err := os.Create(sparsePath)
		if err != nil {
			t.Fatal(err)
		}
		const sparseSize = 64 * 1024 * 1024 // 64 MiB sparse hole
		if err := f.Truncate(sparseSize); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		tailMarker := "\ntail-line-a\ntail-line-b\n"
		if _, err := f.WriteAt([]byte(tailMarker), sparseSize-int64(len(tailMarker))); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}

		sparseSrv := newBootstrappedLogServer(t, "tok-sparse", WithLogPath(sparsePath))
		rec := doJSON(t, sparseSrv.Handler(), http.MethodGet, "/scion/v1/logs?lines=2", "tok-sparse", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		resp := decodeJSON[LogsResponse](t, rec)
		want := "tail-line-a\ntail-line-b\n"
		if resp.Logs != want {
			t.Errorf("logs = %q, want %q", resp.Logs, want)
		}
		if resp.Truncated {
			t.Error("truncated = true, want false")
		}
	})

	t.Run("zero byte file returns empty non-truncated response", func(t *testing.T) {
		emptyPath := filepath.Join(home, "empty.log")
		if err := os.WriteFile(emptyPath, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		emptySrv := newBootstrappedLogServer(t, "tok-empty", WithLogPath(emptyPath))
		emptySrv.maxLogsBytes = 32
		rec := doJSON(t, emptySrv.Handler(), http.MethodGet, "/scion/v1/logs", "tok-empty", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		resp := decodeJSON[LogsResponse](t, rec)
		if resp.Logs != "" || resp.Truncated {
			t.Errorf("got (%q, %v), want (\"\", false)", resp.Logs, resp.Truncated)
		}
	})

	t.Run("exact byte cap boundary is not truncated", func(t *testing.T) {
		exactPath := filepath.Join(home, "exact.log")
		exactData := "1234567\n1234567\n1234567\n1234567\n" // 32 bytes == maxLogsBytes
		if err := os.WriteFile(exactPath, []byte(exactData), 0o644); err != nil {
			t.Fatal(err)
		}
		exactSrv := newBootstrappedLogServer(t, "tok-exact", WithLogPath(exactPath))
		exactSrv.maxLogsBytes = 32
		rec := doJSON(t, exactSrv.Handler(), http.MethodGet, "/scion/v1/logs", "tok-exact", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		resp := decodeJSON[LogsResponse](t, rec)
		if resp.Logs != exactData || resp.Truncated {
			t.Errorf("got (%q, %v), want (%q, false)", resp.Logs, resp.Truncated, exactData)
		}
	})

	t.Run("byte cap plus one triggers seek at offset zero", func(t *testing.T) {
		plusOnePath := filepath.Join(home, "plusone.log")
		// 33 bytes = maxLogsBytes + 1, starting with '\n' so offset-1 == 0
		// lands on a newline boundary.
		data := "\n" + "1234567\n1234567\n1234567\n1234567\n"
		if err := os.WriteFile(plusOnePath, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
		plusOneSrv := newBootstrappedLogServer(t, "tok-plus1", WithLogPath(plusOnePath))
		plusOneSrv.maxLogsBytes = 32
		rec := doJSON(t, plusOneSrv.Handler(), http.MethodGet, "/scion/v1/logs", "tok-plus1", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		resp := decodeJSON[LogsResponse](t, rec)
		want := "1234567\n1234567\n1234567\n1234567\n"
		if resp.Logs != want || !resp.Truncated {
			t.Errorf("got (%q, %v), want (%q, true)", resp.Logs, resp.Truncated, want)
		}
	})

	t.Run("malformed query string returns 400", func(t *testing.T) {
		for _, rawTarget := range []string{"/scion/v1/logs?lines=%ZZ", "/scion/v1/logs?lines=1;foo=2"} {
			req := httptest.NewRequest(http.MethodGet, rawTarget, nil)
			req.Header.Set("Authorization", "Bearer tok-cap")
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("%s status = %d, want 400; body = %s", rawTarget, rec.Code, rec.Body.String())
			}
		}
	})
}

func TestLogs_ConfinementRefusals(t *testing.T) {
	t.Run("symlink at agent.log refused", func(t *testing.T) {
		home := realTempDir(t)
		outside := filepath.Join(realTempDir(t), "secret.txt")
		const marker = "TOP_SECRET_OUTSIDE_CONTENT"
		if err := os.WriteFile(outside, []byte(marker), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(home, "agent.log")); err != nil {
			t.Fatal(err)
		}
		withAgentHomeFixture(t, home)
		srv := newBootstrappedLogServer(t, "tok-sym")
		rec := doJSON(t, srv.Handler(), http.MethodGet, "/scion/v1/logs", "tok-sym", nil)
		assertLogRefused(t, rec, marker, home)
	})

	t.Run("dangling symlink at agent.log refused", func(t *testing.T) {
		home := realTempDir(t)
		missing := filepath.Join(realTempDir(t), "does-not-exist.txt")
		if err := os.Symlink(missing, filepath.Join(home, "agent.log")); err != nil {
			t.Fatal(err)
		}
		withAgentHomeFixture(t, home)
		srv := newBootstrappedLogServer(t, "tok-dangle")
		rec := doJSON(t, srv.Handler(), http.MethodGet, "/scion/v1/logs", "tok-dangle", nil)
		assertLogRefused(t, rec, "", home)
	})

	t.Run("symlink at parent directory refused", func(t *testing.T) {
		base := realTempDir(t)
		realTarget := filepath.Join(base, "real-home")
		if err := os.MkdirAll(realTarget, 0o755); err != nil {
			t.Fatal(err)
		}
		const marker = "SYMLINK_PARENT_SECRET"
		if err := os.WriteFile(filepath.Join(realTarget, "agent.log"), []byte(marker), 0o644); err != nil {
			t.Fatal(err)
		}
		linkHome := filepath.Join(base, "link-home")
		if err := os.Symlink(realTarget, linkHome); err != nil {
			t.Fatal(err)
		}
		withAgentHomeFixture(t, linkHome)
		srv := newBootstrappedLogServer(t, "tok-parent")
		rec := doJSON(t, srv.Handler(), http.MethodGet, "/scion/v1/logs", "tok-parent", nil)
		assertLogRefused(t, rec, marker, linkHome)
	})

	t.Run("hardlink at agent.log refused", func(t *testing.T) {
		base := realTempDir(t)
		home := filepath.Join(base, "home")
		if err := os.MkdirAll(home, 0o755); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(base, "outside-secret.txt")
		const marker = "HARDLINK_SECRET_CONTENT"
		if err := os.WriteFile(outside, []byte(marker), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(outside, filepath.Join(home, "agent.log")); err != nil {
			t.Fatal(err)
		}
		withAgentHomeFixture(t, home)
		srv := newBootstrappedLogServer(t, "tok-hard")
		rec := doJSON(t, srv.Handler(), http.MethodGet, "/scion/v1/logs", "tok-hard", nil)
		assertLogRefused(t, rec, marker, home)
	})

	t.Run("fifo at agent.log refused without blocking", func(t *testing.T) {
		home := realTempDir(t)
		if err := syscall.Mkfifo(filepath.Join(home, "agent.log"), 0o644); err != nil {
			t.Fatal(err)
		}
		withAgentHomeFixture(t, home)
		srv := newBootstrappedLogServer(t, "tok-fifo")

		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			done <- doJSON(t, srv.Handler(), http.MethodGet, "/scion/v1/logs", "tok-fifo", nil)
		}()

		select {
		case rec := <-done:
			assertLogRefused(t, rec, "", home)
		case <-time.After(5 * time.Second):
			t.Fatal("FIFO at agent.log blocked GET /scion/v1/logs")
		}
	})

	t.Run("directory at agent.log refused", func(t *testing.T) {
		home := realTempDir(t)
		if err := os.Mkdir(filepath.Join(home, "agent.log"), 0o755); err != nil {
			t.Fatal(err)
		}
		withAgentHomeFixture(t, home)
		srv := newBootstrappedLogServer(t, "tok-dir")
		rec := doJSON(t, srv.Handler(), http.MethodGet, "/scion/v1/logs", "tok-dir", nil)
		assertLogRefused(t, rec, "", home)
	})

	t.Run("relative log path refused", func(t *testing.T) {
		srv := newBootstrappedLogServer(t, "tok-rel", WithLogPath("relative/agent.log"))
		rec := doJSON(t, srv.Handler(), http.MethodGet, "/scion/v1/logs", "tok-rel", nil)
		assertLogRefused(t, rec, "", "relative/agent.log")
	})

	t.Run("root path refused with 422", func(t *testing.T) {
		srv := newBootstrappedLogServer(t, "tok-root", WithLogPath("/"))
		rec := doJSON(t, srv.Handler(), http.MethodGet, "/scion/v1/logs", "tok-root", nil)
		assertLogRefused(t, rec, "", "")
	})

	t.Run("non-directory parent component refused with 422", func(t *testing.T) {
		base := realTempDir(t)
		fileParent := filepath.Join(base, "not-a-dir")
		if err := os.WriteFile(fileParent, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		srv := newBootstrappedLogServer(t, "tok-notdir", WithLogPath(filepath.Join(fileParent, "agent.log")))
		rec := doJSON(t, srv.Handler(), http.MethodGet, "/scion/v1/logs", "tok-notdir", nil)
		assertLogRefused(t, rec, "", fileParent)
	})

	t.Run("unix domain socket at agent.log refused with 422", func(t *testing.T) {
		// Use a short directory under os.TempDir() to stay below sun_path's 104-byte cap.
		sockDir, err := os.MkdirTemp("", "slg-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		realSockDir, err := filepath.EvalSymlinks(sockDir)
		if err != nil {
			t.Fatal(err)
		}
		sockPath := filepath.Join(realSockDir, "agent.log")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("net.Listen unix: %v", err)
		}
		defer func() { _ = ln.Close() }()

		srv := newBootstrappedLogServer(t, "tok-sock", WithLogPath(sockPath))
		rec := doJSON(t, srv.Handler(), http.MethodGet, "/scion/v1/logs", "tok-sock", nil)
		assertLogRefused(t, rec, "", sockPath)
	})
}

func TestLogs_ConcurrentReads(t *testing.T) {
	home := realTempDir(t)
	logFile := filepath.Join(home, "agent.log")
	if err := os.WriteFile(logFile, []byte("a\nb\nc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := newBootstrappedLogServer(t, "tok-conc", WithLogPath(logFile))
	h := srv.Handler()

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/scion/v1/logs?lines=2", nil)
			req.Header.Set("Authorization", "Bearer tok-conc")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("concurrent status = %d, want 200", rec.Code)
			}
		}()
	}
	wg.Wait()
}

func assertLogRefused(t *testing.T, rec *httptest.ResponseRecorder, forbiddenContent, forbiddenPath string) {
	t.Helper()
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body = %q", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.TrimSpace(body) != logFileRefusedMsg {
		t.Errorf("body = %q, want fixed message %q", strings.TrimSpace(body), logFileRefusedMsg)
	}
	if forbiddenContent != "" && strings.Contains(body, forbiddenContent) {
		t.Errorf("body leaked forbidden content %q", forbiddenContent)
	}
	if forbiddenPath != "" && strings.Contains(body, forbiddenPath) {
		t.Errorf("body leaked path %q", forbiddenPath)
	}
}
