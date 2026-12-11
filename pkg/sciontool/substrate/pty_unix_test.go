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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
)

// writeFakeTmuxScript creates an executable shell script standing in for tmux.
// It prints its args, TERM, PATH, and whether SCION_SECRET is present, then
// reads lines from stdin:
//   - "SIZE" prints the current stty size ("SIZE=<rows> <cols>")
//   - "DETACH" exits 0
//   - "FAIL" exits 1
//   - any other line is echoed as "ECHO:<line>"
func writeFakeTmuxScript(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "fake-tmux")
	script := `#!/bin/sh
printf 'ARGS:%s\n' "$*"
printf 'TERM:%s\n' "$TERM"
printf 'PATH:%s\n' "$PATH"
printf 'SECRET:%s\n' "${SCION_SECRET:-absent}"
while IFS= read -r line; do
  line=$(printf '%s' "$line" | tr -d '\r')
  case "$line" in
    SIZE)
      printf 'SIZE:%s\n' "$(stty size 2>/dev/null)"
      ;;
    DETACH)
      printf 'BYE\n'
      exit 0
      ;;
    FAIL)
      printf 'ERR\n'
      exit 1
      ;;
    *)
      printf 'ECHO:%s\n' "$line"
      ;;
  esac
done
exit 0
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake tmux: %v", err)
	}
	return path
}

func dialTestPTY(t *testing.T, ts *httptest.Server, token, query string) *websocket.Conn {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/scion/v1/pty" + query
	hdr := http.Header{"Authorization": []string{"Bearer " + token}}
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, hdr)
	if err != nil {
		code := 0
		if resp != nil {
			code = resp.StatusCode
		}
		t.Fatalf("dial %s failed (status=%d): %v", wsURL, code, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func readPTYUntil(t *testing.T, conn *websocket.Conn, substr string, timeout time.Duration) string {
	t.Helper()
	var buf strings.Builder
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		_, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read waiting for %q failed (got %q): %v", substr, buf.String(), err)
		}
		env, err := wsprotocol.ParseEnvelope(raw)
		if err != nil || env.Type != wsprotocol.TypeData {
			continue
		}
		var msg wsprotocol.PTYDataMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		buf.Write(msg.Data)
		if strings.Contains(buf.String(), substr) {
			return buf.String()
		}
	}
	t.Fatalf("timed out waiting for %q; got %q", substr, buf.String())
	return ""
}

func TestHandlePTY_InteractiveRoundTripResizeAndCleanClose(t *testing.T) {
	withExecUserAsCurrent(t)
	fakeTmux := writeFakeTmuxScript(t)
	restoreResolve := SetExecResolveForTest(func(name string) (string, error) {
		if name == "tmux" {
			return fakeTmux, nil
		}
		return exec.LookPath(name)
	})
	t.Cleanup(restoreResolve)

	// Put a secret and a custom PATH in candidate env to verify scrubbing.
	origCand := execCandidateEnv
	execCandidateEnv = func() []string {
		return []string{"SCION_SECRET=super-secret-value", "PATH=/tmp/attacker:/usr/bin", "LANG=C.UTF-8"}
	}
	t.Cleanup(func() { execCandidateEnv = origCand })

	srv := NewServer(WithNonceVerifier(FirstBootstrapWinsVerifier{}), WithInitRunner(func([]string, bool) int { return 0 }))
	bootstrapForPTYTest(t, srv, "pty-secret-token")

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	conn := dialTestPTY(t, ts, "pty-secret-token", "?cols=100&rows=30&session=scion&user=scion")

	out := readPTYUntil(t, conn, "SECRET:absent", 5*time.Second)
	if !strings.Contains(out, "ARGS:attach-session -t scion") {
		t.Errorf("unexpected tmux args output: %q", out)
	}
	if !strings.Contains(out, "TERM:xterm-256color") {
		t.Errorf("expected TERM=xterm-256color in output: %q", out)
	}
	if strings.Contains(out, "/tmp/attacker") {
		t.Errorf("attacker PATH leaked into PTY child env: %q", out)
	}
	if strings.Contains(out, "super-secret-value") {
		t.Errorf("secret env leaked into PTY child env: %q", out)
	}

	// Verify application-level ping/pong.
	if err := conn.WriteJSON(wsprotocol.NewPingMessage()); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	gotPong := false
	for !gotPong {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read waiting for pong: %v", err)
		}
		env, err := wsprotocol.ParseEnvelope(raw)
		if err == nil && env.Type == wsprotocol.TypePong {
			gotPong = true
		}
	}

	// Verify input/output data round-trip.
	if err := conn.WriteJSON(wsprotocol.NewPTYDataMessage([]byte("hello-substrate\n"))); err != nil {
		t.Fatalf("write data: %v", err)
	}
	readPTYUntil(t, conn, "ECHO:hello-substrate", 5*time.Second)

	// Verify resize propagation via TIOCSWINSZ.
	if err := conn.WriteJSON(wsprotocol.NewPTYResizeMessage(132, 43)); err != nil {
		t.Fatalf("write resize: %v", err)
	}
	// Small pause so resize ioctl executes before asking stty size.
	time.Sleep(50 * time.Millisecond)
	if err := conn.WriteJSON(wsprotocol.NewPTYDataMessage([]byte("SIZE\n"))); err != nil {
		t.Fatalf("write SIZE: %v", err)
	}
	readPTYUntil(t, conn, "SIZE:43 132", 5*time.Second)

	// Trigger clean exit 0 and verify close code 1000.
	if err := conn.WriteJSON(wsprotocol.NewPTYDataMessage([]byte("DETACH\n"))); err != nil {
		t.Fatalf("write DETACH: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		_ = conn.SetReadDeadline(deadline)
		_, _, err := conn.ReadMessage()
		if err != nil {
			if !websocket.IsCloseError(err, wsprotocol.ClosePTYNormal) {
				t.Fatalf("close err = %v, want close code %d", err, wsprotocol.ClosePTYNormal)
			}
			break
		}
	}
}

func TestHandlePTY_NonZeroExitReportsSessionGone(t *testing.T) {
	withExecUserAsCurrent(t)
	fakeTmux := writeFakeTmuxScript(t)
	restoreResolve := SetExecResolveForTest(func(name string) (string, error) {
		if name == "tmux" {
			return fakeTmux, nil
		}
		return exec.LookPath(name)
	})
	t.Cleanup(restoreResolve)

	srv := NewServer(WithNonceVerifier(FirstBootstrapWinsVerifier{}), WithInitRunner(func([]string, bool) int { return 0 }))
	bootstrapForPTYTest(t, srv, "pty-secret-token")

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	conn := dialTestPTY(t, ts, "pty-secret-token", "")
	readPTYUntil(t, conn, "SECRET:", 5*time.Second)

	if err := conn.WriteJSON(wsprotocol.NewPTYDataMessage([]byte("FAIL\n"))); err != nil {
		t.Fatalf("write FAIL: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		_ = conn.SetReadDeadline(deadline)
		_, _, err := conn.ReadMessage()
		if err != nil {
			if !websocket.IsCloseError(err, wsprotocol.ClosePTYSessionGone) {
				t.Fatalf("close err = %v, want close code %d", err, wsprotocol.ClosePTYSessionGone)
			}
			break
		}
	}
}

func TestHandlePTY_AbruptDisconnectReapsChild(t *testing.T) {
	withExecUserAsCurrent(t)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	scriptPath := filepath.Join(dir, "fake-tmux-sleep")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%d\\n' \"$$\" > %q\nprintf 'READY\\n'\nsleep 30\n", pidFile)
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}

	restoreResolve := SetExecResolveForTest(func(name string) (string, error) {
		if name == "tmux" {
			return scriptPath, nil
		}
		return exec.LookPath(name)
	})
	t.Cleanup(restoreResolve)

	srv := NewServer(WithNonceVerifier(FirstBootstrapWinsVerifier{}), WithInitRunner(func([]string, bool) int { return 0 }))
	bootstrapForPTYTest(t, srv, "pty-reap-token")

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	conn := dialTestPTY(t, ts, "pty-reap-token", "")
	readPTYUntil(t, conn, "READY", 5*time.Second)

	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid pid %q: %v", string(rawPID), err)
	}

	// Abruptly close the underlying TCP connection without a WebSocket close frame.
	_ = conn.UnderlyingConn().Close()

	// Child must be hung up / killed and reaped promptly (within ptyHangupGrace + buffer).
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("child pid %d still alive after abrupt WebSocket disconnect", pid)
}

func TestHandlePTY_ConcurrentInputResizeAndTrailingWriteRace(t *testing.T) {
	withExecUserAsCurrent(t)
	fakeTmux := writeFakeTmuxScript(t)
	restoreResolve := SetExecResolveForTest(func(name string) (string, error) {
		if name == "tmux" {
			return fakeTmux, nil
		}
		return exec.LookPath(name)
	})
	t.Cleanup(restoreResolve)

	srv := NewServer(WithNonceVerifier(FirstBootstrapWinsVerifier{}), WithInitRunner(func([]string, bool) int { return 0 }))
	bootstrapForPTYTest(t, srv, "pty-race-token")

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	conn := dialTestPTY(t, ts, "pty-race-token", "")
	readPTYUntil(t, conn, "SECRET:", 5*time.Second)

	// Send interleaved resize and data frames from serialized writers, then
	// immediately follow DETACH with extra trailing data frames to exercise
	// proc.Write EIO racing clean PTY EOF drain.
	var mu sync.Mutex
	writeFrame := func(v any) {
		mu.Lock()
		defer mu.Unlock()
		_ = conn.WriteJSON(v)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			writeFrame(wsprotocol.NewPTYResizeMessage(80+i, 24+i))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			writeFrame(wsprotocol.NewPTYDataMessage([]byte(fmt.Sprintf("msg-%d\n", i))))
		}
	}()
	wg.Wait()

	// Send DETACH followed immediately by extra data frames that may hit EIO.
	writeFrame(wsprotocol.NewPTYDataMessage([]byte("DETACH\n")))
	for i := 0; i < 5; i++ {
		writeFrame(wsprotocol.NewPTYDataMessage([]byte("trailing-after-detach\n")))
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		_ = conn.SetReadDeadline(deadline)
		_, _, err := conn.ReadMessage()
		if err != nil {
			if !websocket.IsCloseError(err, wsprotocol.ClosePTYNormal) {
				t.Fatalf("close err = %v, want clean close code %d even when trailing input races DETACH", err, wsprotocol.ClosePTYNormal)
			}
			break
		}
	}
}
