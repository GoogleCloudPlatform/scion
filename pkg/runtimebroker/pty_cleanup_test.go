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

package runtimebroker

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	"github.com/creack/pty"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

// TestGracefulShutdownExec_ClosePTYBeforeKill verifies that gracefulShutdownExec
// closes the PTY master before attempting to kill the process, giving the
// container runtime a chance to propagate the terminal hangup.
func TestGracefulShutdownExec_ClosePTYBeforeKill(t *testing.T) {
	useFastPTYTimings(t)
	// Start a long-running process with a PTY
	cmd := exec.Command("sleep", "60")
	ptmx, err := os.CreateTemp(t.TempDir(), "pty-stub-*")
	require.NoError(t, err)

	// Start the process separately since we're using a fake PTY fd
	require.NoError(t, cmd.Start())

	// gracefulShutdownExec should close ptmx and reap the process
	gracefulShutdownExec(cmd, ptmx, "test-graceful", "", "", "", "")

	// Verify: PTY fd is closed
	_, err = ptmx.Stat()
	require.Error(t, err, "PTY file descriptor must be closed")

	// Verify: process is reaped
	require.NotNil(t, cmd.ProcessState, "process must be reaped")
}

// TestGracefulShutdownExec_NilProcess verifies that gracefulShutdownExec
// handles nil cmd and process gracefully.
func TestGracefulShutdownExec_NilProcess(t *testing.T) {
	// Should not panic with nil cmd
	gracefulShutdownExec(nil, nil, "nil-test", "", "", "", "")

	// Should not panic with cmd but nil process
	cmd := &exec.Cmd{}
	gracefulShutdownExec(cmd, nil, "nil-process-test", "", "", "", "")
}

// TestGracefulShutdownExec_AlreadyExited verifies that gracefulShutdownExec
// handles an already-exited process.
func TestGracefulShutdownExec_AlreadyExited(t *testing.T) {
	cmd := exec.Command("true")
	require.NoError(t, cmd.Run()) // Run waits for exit

	// Process already exited and reaped — should not block or panic
	gracefulShutdownExec(cmd, nil, "already-exited", "", "", "", "")
	require.NotNil(t, cmd.ProcessState)
}

// TestGracefulShutdownExec_ProcessExitsOnPTYClose verifies that a process
// attached to a PTY exits when the PTY master is closed (terminal hangup).
func TestGracefulShutdownExec_ProcessExitsOnPTYClose(t *testing.T) {
	// Use 'cat' which reads from stdin (the PTY) — closing the PTY will
	// cause cat to get EOF/EIO and exit naturally.
	cmd := exec.Command("cat")

	// Create a real PTY pair
	// We use the pty package indirectly through the cmd.
	// Instead, start cat with a pipe and test the timeout escalation path.
	stdinR, stdinW, err := os.Pipe()
	require.NoError(t, err)
	cmd.Stdin = stdinR
	require.NoError(t, cmd.Start())
	_ = stdinR.Close() // Close read end in parent

	start := time.Now()
	gracefulShutdownExec(cmd, stdinW, "pty-close-test", "", "", "", "")
	elapsed := time.Since(start)

	require.NotNil(t, cmd.ProcessState, "process must be reaped")
	// Process should exit quickly from the pipe close (< grace period)
	require.Less(t, elapsed, processExitGracePeriod+time.Second,
		"process should exit from stdin close without needing SIGTERM")
}

// TestPTYCleanup_ExplicitCloseReleasesAttach tests acceptance criterion 2:
// explicit close releases the stream and attach process/PTY descriptors;
// the agent remains running and attachable.
func TestPTYCleanup_ExplicitCloseReleasesAttach(t *testing.T) {
	useFastPTYTimings(t)
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("requires tmux in PATH")
	}
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TMUX", "")
	dir := t.TempDir()
	socket := filepath.Join(dir, "tmux.sock")
	tmuxCommand := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, tmux, append([]string{"-S", socket}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	// Create a private tmux session (agent surrogate)
	_, err = tmuxCommand("-f", "/dev/null", "new-session", "-d", "-s", "scion", "-x", "80", "-y", "24", "exec cat")
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = tmuxCommand("kill-server") })

	// Capture baseline pane PID to verify agent survival
	panePID, err := tmuxCommand("display-message", "-p", "-t", "scion", "#{pane_pid}")
	require.NoError(t, err)
	require.NotEmpty(t, panePID)

	// Runtime adapter that wraps tmux commands through the fixture socket
	adapter := filepath.Join(dir, "runtime-exec")
	require.NoError(t, os.WriteFile(adapter, []byte(`#!/bin/sh
set -eu
[ "$1" = exec ]; shift
if [ "$1" = -it ]; then shift; fi
[ "$1" = --user ]; shift 2
[ "$1" = cleanup-fixture ]; shift
[ "$1" = tmux ]; shift
exec "$TW_CLEANUP_TMUX" -S "$TW_CLEANUP_SOCKET" "$@"
`), 0700))
	t.Setenv("TW_CLEANUP_TMUX", tmux)
	t.Setenv("TW_CLEANUP_SOCKET", socket)

	brokerConn, hubConn, cleanup := newWSPair(t)
	defer cleanup()
	client := &ControlChannelClient{conn: brokerConn, connected: true, streams: make(map[string]*StreamHandler)}

	closedStreams := make(chan string, 8)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			var message struct {
				Type     string `json:"type"`
				StreamID string `json:"streamId"`
			}
			if err := hubConn.ReadJSON(&message); err != nil {
				return
			}
			if message.Type == wsprotocol.TypeStreamClose {
				closedStreams <- message.StreamID
			}
		}
	}()
	defer func() { _ = hubConn.Close(); <-readerDone }()

	// Simulate explicit browser close via hub stream close (no tmux detach key)
	streamID := "explicit-close-1"
	handler := &StreamHandler{
		streamID: streamID, slug: "fixture",
		dataCh: make(chan []byte, 4), resizeCh: make(chan [2]int, 4),
		closeCh: make(chan struct{}),
	}
	client.streamMu.Lock()
	client.streams[streamID] = handler
	client.streamMu.Unlock()

	bridge := NewStreamPTYHandler(client, handler, "cleanup-fixture", adapter, "scion", "", 80, 24, nil, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = bridge.Run()
		_ = client.CloseStream(streamID, "session ended", 0)
	}()
	t.Cleanup(func() {
		bridge.cancel()
		payload, _ := json.Marshal(wsprotocol.NewStreamCloseMessage(streamID, "test cleanup", 0))
		_ = client.handleStreamClose(payload)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("PTY bridge did not exit")
		}
	})

	// Wait for the tmux client to appear
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_width}x#{client_height}")
		return err == nil && out == "80x24"
	}, 5*time.Second, 20*time.Millisecond, "tmux client should attach")

	// Close the stream (simulating hub sending close after browser WebSocket drops)
	payload, err := json.Marshal(wsprotocol.NewStreamCloseMessage(streamID, "browser closed", 0))
	require.NoError(t, err)
	require.NoError(t, client.handleStreamClose(payload))

	// Wait for bridge to exit
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("PTY bridge did not release on close")
	}

	// Verify: context canceled
	require.ErrorIs(t, bridge.ctx.Err(), context.Canceled)

	// Verify: process reaped
	require.NotNil(t, bridge.cmd.ProcessState, "runtime exec process must be reaped")

	// Verify: PTY closed
	_, err = bridge.ptyMaster.Stat()
	require.Error(t, err, "PTY file descriptor must be closed")

	// Verify: stream registry cleared
	client.streamMu.RLock()
	remaining := len(client.streams)
	client.streamMu.RUnlock()
	require.Zero(t, remaining, "broker stream registry must release attachment")

	// Verify: hub does not receive a redundant stream_close after its own
	// handleStreamClose already closed and unregistered the stream.
	select {
	case id := <-closedStreams:
		t.Fatalf("unexpected stream close for already-closed stream %q", id)
	case <-time.After(100 * time.Millisecond):
	}

	// Verify: tmux client detached (no residual attach process)
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
		return err == nil && out == ""
	}, 10*time.Second, 50*time.Millisecond,
		"tmux client must be cleaned up after close — graceful shutdown should terminate attach")

	// Verify: agent surrogate still alive
	out, err := tmuxCommand("display-message", "-p", "-t", "scion", "#{pane_pid}:#{pane_dead}")
	require.NoError(t, err)
	require.Equal(t, panePID+":0", out, "agent surrogate must remain alive after browser close")
}

// TestPTYCleanup_SocketLossReleasesResources tests acceptance criterion 3:
// socket loss reaches terminal disconnected state and cleans up orphaned
// stream resources.
func TestPTYCleanup_SocketLossReleasesResources(t *testing.T) {
	useFastPTYTimings(t)
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("requires tmux in PATH")
	}
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TMUX", "")
	dir := t.TempDir()
	socket := filepath.Join(dir, "tmux.sock")
	tmuxCommand := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, tmux, append([]string{"-S", socket}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	_, err = tmuxCommand("-f", "/dev/null", "new-session", "-d", "-s", "scion", "-x", "80", "-y", "24", "exec cat")
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = tmuxCommand("kill-server") })
	panePID, err := tmuxCommand("display-message", "-p", "-t", "scion", "#{pane_pid}")
	require.NoError(t, err)

	adapter := filepath.Join(dir, "runtime-exec")
	require.NoError(t, os.WriteFile(adapter, []byte(`#!/bin/sh
set -eu
[ "$1" = exec ]; shift
if [ "$1" = -it ]; then shift; fi
[ "$1" = --user ]; shift 2
[ "$1" = socketloss-fixture ]; shift
[ "$1" = tmux ]; shift
exec "$TW_CLEANUP_TMUX" -S "$TW_CLEANUP_SOCKET" "$@"
`), 0700))
	t.Setenv("TW_CLEANUP_TMUX", tmux)
	t.Setenv("TW_CLEANUP_SOCKET", socket)

	brokerConn, hubConn, cleanup := newWSPair(t)
	defer cleanup()
	client := &ControlChannelClient{conn: brokerConn, connected: true, streams: make(map[string]*StreamHandler)}

	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			var msg json.RawMessage
			if err := hubConn.ReadJSON(&msg); err != nil {
				return
			}
		}
	}()
	defer func() { _ = hubConn.Close(); <-readerDone }()

	streamID := "socketloss-1"
	handler := &StreamHandler{
		streamID: streamID, slug: "fixture",
		dataCh: make(chan []byte, 4), resizeCh: make(chan [2]int, 4),
		closeCh: make(chan struct{}),
	}
	client.streamMu.Lock()
	client.streams[streamID] = handler
	client.streamMu.Unlock()

	bridge := NewStreamPTYHandler(client, handler, "socketloss-fixture", adapter, "scion", "", 80, 24, nil, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = bridge.Run()
	}()

	// Wait for attach
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
		return err == nil && strings.TrimSpace(out) != ""
	}, 5*time.Second, 20*time.Millisecond)

	// Simulate socket loss by directly canceling the handler context
	// (broker's markDisconnected closes closeCh and cancels streams)
	bridge.cancel()
	handler.closeMu.Lock()
	if !handler.closed {
		handler.closed = true
		close(handler.closeCh)
	}
	handler.closeMu.Unlock()

	// Wait for bridge to exit
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("PTY bridge did not release on socket loss")
	}

	// Verify: process reaped
	require.NotNil(t, bridge.cmd.ProcessState, "exec process must be reaped after socket loss")

	// Verify: PTY closed
	_, err = bridge.ptyMaster.Stat()
	require.Error(t, err, "PTY fd must be closed after socket loss")

	// Verify: tmux client detached
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
		return err == nil && out == ""
	}, 10*time.Second, 50*time.Millisecond,
		"tmux client must be cleaned up after socket loss")

	// Verify: agent alive
	out, err := tmuxCommand("display-message", "-p", "-t", "scion", "#{pane_pid}:#{pane_dead}")
	require.NoError(t, err)
	require.Equal(t, panePID+":0", out, "agent must survive socket loss")
}

// TestPTYCleanup_BrokerDisconnectCleansUpAllStreams tests that
// markDisconnected releases all active PTY streams when the broker
// loses its control channel connection to the hub.
func TestPTYCleanup_BrokerDisconnectCleansUpAllStreams(t *testing.T) {
	config := ControlChannelConfig{
		HubEndpoint: "https://hub.example.com",
		BrokerID:    "cleanup-test-broker",
	}
	client := NewControlChannelClient(config, nil, nil, "", slog.Default())
	client.mu.Lock()
	client.connected = true
	client.mu.Unlock()

	// Create multiple stream handlers
	streamIDs := []string{"stream-a", "stream-b", "stream-c"}
	for _, id := range streamIDs {
		client.streamMu.Lock()
		client.streams[id] = &StreamHandler{
			streamID: id, slug: "test",
			dataCh: make(chan []byte, 1), resizeCh: make(chan [2]int, 1),
			closeCh: make(chan struct{}),
		}
		client.streamMu.Unlock()
	}

	// Simulate broker disconnect
	client.markDisconnected()

	// Verify: all streams closed
	client.streamMu.RLock()
	remaining := len(client.streams)
	client.streamMu.RUnlock()
	require.Zero(t, remaining, "all streams must be released on disconnect")

	// Verify: disconnected
	require.False(t, client.IsConnected(), "must be disconnected")
}

// TestPTYCleanup_CLIClientsSurviveBrowserClose tests acceptance criterion 5:
// other CLI clients remain usable after browser session close.
func TestPTYCleanup_CLIClientsSurviveBrowserClose(t *testing.T) {
	useFastPTYTimings(t)
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("requires tmux in PATH")
	}
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TMUX", "")
	dir := t.TempDir()
	socket := filepath.Join(dir, "tmux.sock")
	tmuxCommand := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, tmux, append([]string{"-S", socket}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	_, err = tmuxCommand("-f", "/dev/null", "new-session", "-d", "-s", "scion", "-x", "80", "-y", "24", "exec cat")
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = tmuxCommand("kill-server") })

	// Start a CLI client (simulates sciontool init's baseline client).
	// tmux attach-session requires a real terminal, so use a PTY.
	cliCmd := exec.Command(tmux, "-S", socket, "attach-session", "-t", "scion")
	cliPtmx, err := pty.Start(cliCmd)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = cliPtmx.Close()
		_ = cliCmd.Process.Kill()
		_ = cliCmd.Wait()
	})

	// Verify CLI client is attached
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion")
		return err == nil && strings.Contains(out, "scion")
	}, 5*time.Second, 20*time.Millisecond)

	// Count initial clients
	initialClients, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
	require.NoError(t, err)
	initialCount := len(strings.Split(strings.TrimSpace(initialClients), "\n"))
	require.GreaterOrEqual(t, initialCount, 1, "should have at least CLI client")

	// Start browser PTY session through the bridge
	adapter := filepath.Join(dir, "runtime-exec")
	require.NoError(t, os.WriteFile(adapter, []byte(`#!/bin/sh
set -eu
[ "$1" = exec ]; shift
if [ "$1" = -it ]; then shift; fi
[ "$1" = --user ]; shift 2
[ "$1" = cli-fixture ]; shift
[ "$1" = tmux ]; shift
exec "$TW_CLEANUP_TMUX" -S "$TW_CLEANUP_SOCKET" "$@"
`), 0700))
	t.Setenv("TW_CLEANUP_TMUX", tmux)
	t.Setenv("TW_CLEANUP_SOCKET", socket)

	brokerConn, hubConn, cleanupWS := newWSPair(t)
	defer cleanupWS()
	client := &ControlChannelClient{conn: brokerConn, connected: true, streams: make(map[string]*StreamHandler)}

	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			var msg json.RawMessage
			if err := hubConn.ReadJSON(&msg); err != nil {
				return
			}
		}
	}()
	defer func() { _ = hubConn.Close(); <-readerDone }()

	streamID := "cli-coexist-1"
	handler := &StreamHandler{
		streamID: streamID, slug: "fixture",
		dataCh: make(chan []byte, 4), resizeCh: make(chan [2]int, 4),
		closeCh: make(chan struct{}),
	}
	client.streamMu.Lock()
	client.streams[streamID] = handler
	client.streamMu.Unlock()

	bridge := NewStreamPTYHandler(client, handler, "cli-fixture", adapter, "scion", "", 120, 40, nil, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = bridge.Run()
	}()

	// Wait for browser client to attach (should be one more than baseline)
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
		if err != nil {
			return false
		}
		count := len(strings.Split(strings.TrimSpace(out), "\n"))
		return count == initialCount+1
	}, 5*time.Second, 20*time.Millisecond, "browser should add one tmux client")

	// Close browser session
	payload, err := json.Marshal(wsprotocol.NewStreamCloseMessage(streamID, "browser closed", 0))
	require.NoError(t, err)
	require.NoError(t, client.handleStreamClose(payload))

	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("bridge did not exit")
	}

	// Verify: CLI client count returns to initial (browser client removed, CLI preserved)
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
		if err != nil {
			return false
		}
		lines := strings.TrimSpace(out)
		if lines == "" {
			return initialCount == 0
		}
		count := len(strings.Split(lines, "\n"))
		return count == initialCount
	}, 10*time.Second, 50*time.Millisecond,
		"CLI client count must return to baseline after browser close")

	// Verify: CLI client is still functional (can query through it)
	out, err := tmuxCommand("display-message", "-p", "-t", "scion", "#{session_name}")
	require.NoError(t, err)
	require.Equal(t, "scion", out, "CLI must remain functional")
}

// TestPTYCleanup_ConcurrentClientSurvivesCleanup verifies that a client opened
// concurrently with the browser session is not affected when the browser session
// closes. The graceful shutdown sequence targets only the specific exec process
// for the browser session — concurrent clients remain untouched.
//
// Test fixture: real local tmux via shell adapter (not Docker containers).
func TestPTYCleanup_ConcurrentClientSurvivesCleanup(t *testing.T) {
	useFastPTYTimings(t)
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("requires tmux in PATH")
	}
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TMUX", "")
	dir := t.TempDir()
	socket := filepath.Join(dir, "tmux.sock")
	tmuxCommand := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, tmux, append([]string{"-S", socket}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	_, err = tmuxCommand("-f", "/dev/null", "new-session", "-d", "-s", "scion", "-x", "80", "-y", "24", "exec cat")
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = tmuxCommand("kill-server") })

	// Runtime adapter
	adapter := filepath.Join(dir, "runtime-exec")
	require.NoError(t, os.WriteFile(adapter, []byte(`#!/bin/sh
set -eu
[ "$1" = exec ]; shift
if [ "$1" = -it ]; then shift; fi
[ "$1" = --user ]; shift 2
[ "$1" = concurrent-fixture ]; shift
[ "$1" = tmux ]; shift
exec "$TW_CLEANUP_TMUX" -S "$TW_CLEANUP_SOCKET" "$@"
`), 0700))
	t.Setenv("TW_CLEANUP_TMUX", tmux)
	t.Setenv("TW_CLEANUP_SOCKET", socket)

	// Start browser PTY session through the bridge
	brokerConn, hubConn, cleanupWS := newWSPair(t)
	defer cleanupWS()
	client := &ControlChannelClient{conn: brokerConn, connected: true, streams: make(map[string]*StreamHandler)}

	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			var msg json.RawMessage
			if err := hubConn.ReadJSON(&msg); err != nil {
				return
			}
		}
	}()
	defer func() { _ = hubConn.Close(); <-readerDone }()

	streamID := "concurrent-1"
	handler := &StreamHandler{
		streamID: streamID, slug: "fixture",
		dataCh: make(chan []byte, 4), resizeCh: make(chan [2]int, 4),
		closeCh: make(chan struct{}),
	}
	client.streamMu.Lock()
	client.streams[streamID] = handler
	client.streamMu.Unlock()

	bridge := NewStreamPTYHandler(client, handler, "concurrent-fixture", adapter, "scion", "", 80, 24, nil, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = bridge.Run()
	}()

	// Wait for browser client to attach
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
		return err == nil && strings.TrimSpace(out) != ""
	}, 5*time.Second, 20*time.Millisecond, "browser client should attach")

	// Open a concurrent client while the browser session is active. This
	// verifies that the graceful shutdown sequence for the browser session
	// does not affect the concurrent client.
	concurrentCmd := exec.Command(tmux, "-S", socket, "attach-session", "-t", "scion")
	concurrentPtmx, err := pty.Start(concurrentCmd)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = concurrentPtmx.Close()
		_ = concurrentCmd.Process.Kill()
		_ = concurrentCmd.Wait()
	})

	// Wait for concurrent client to attach (should be 2 total)
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
		if err != nil {
			return false
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		return len(lines) == 2
	}, 5*time.Second, 20*time.Millisecond, "should have 2 clients (browser + concurrent)")

	// Close browser session — this triggers cleanup
	payload, err := json.Marshal(wsprotocol.NewStreamCloseMessage(streamID, "browser closed", 0))
	require.NoError(t, err)
	require.NoError(t, client.handleStreamClose(payload))

	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("bridge did not exit")
	}

	// KEY ASSERTION: concurrent client must survive the browser cleanup.
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
		if err != nil {
			return false
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		return len(lines) == 1
	}, 10*time.Second, 50*time.Millisecond,
		"concurrent client must survive browser cleanup — expected exactly 1 client")

	// Verify the surviving client is the concurrent one, not the browser one
	require.True(t, concurrentCmd.ProcessState == nil,
		"concurrent client process must still be running")
}

// TestPTYCleanup_SingleAttachOnReopen tests acceptance criterion 1:
// one browser session produces one broker attach; warm reopen/navigation
// produces no extra PTY upgrade.
func TestPTYCleanup_SingleAttachOnReopen(t *testing.T) {
	useFastPTYTimings(t)
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("requires tmux in PATH")
	}
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TMUX", "")
	dir := t.TempDir()
	socket := filepath.Join(dir, "tmux.sock")
	tmuxCommand := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, tmux, append([]string{"-S", socket}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	_, err = tmuxCommand("-f", "/dev/null", "new-session", "-d", "-s", "scion", "-x", "80", "-y", "24", "exec cat")
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = tmuxCommand("kill-server") })

	adapter := filepath.Join(dir, "runtime-exec")
	require.NoError(t, os.WriteFile(adapter, []byte(`#!/bin/sh
set -eu
[ "$1" = exec ]; shift
if [ "$1" = -it ]; then shift; fi
[ "$1" = --user ]; shift 2
[ "$1" = reopen-fixture ]; shift
[ "$1" = tmux ]; shift
exec "$TW_CLEANUP_TMUX" -S "$TW_CLEANUP_SOCKET" "$@"
`), 0700))
	t.Setenv("TW_CLEANUP_TMUX", tmux)
	t.Setenv("TW_CLEANUP_SOCKET", socket)

	brokerConn, hubConn, cleanup := newWSPair(t)
	defer cleanup()
	client := &ControlChannelClient{conn: brokerConn, connected: true, streams: make(map[string]*StreamHandler)}

	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			var msg json.RawMessage
			if err := hubConn.ReadJSON(&msg); err != nil {
				return
			}
		}
	}()
	defer func() { _ = hubConn.Close(); <-readerDone }()

	// Open first session
	streamID1 := "reopen-1"
	handler1 := &StreamHandler{
		streamID: streamID1, slug: "fixture",
		dataCh: make(chan []byte, 4), resizeCh: make(chan [2]int, 4),
		closeCh: make(chan struct{}),
	}
	client.streamMu.Lock()
	client.streams[streamID1] = handler1
	client.streamMu.Unlock()
	bridge1 := NewStreamPTYHandler(client, handler1, "reopen-fixture", adapter, "scion", "", 80, 24, nil, nil)
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		_ = bridge1.Run()
	}()

	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
		return err == nil && strings.TrimSpace(out) != ""
	}, 5*time.Second, 20*time.Millisecond)

	// Count clients with first session
	clients1, _ := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
	count1 := len(strings.Split(strings.TrimSpace(clients1), "\n"))
	require.Equal(t, 1, count1, "first session should produce exactly one client")

	// Close first session, then reopen (simulates browser navigation)
	payload, _ := json.Marshal(wsprotocol.NewStreamCloseMessage(streamID1, "navigation close", 0))
	_ = client.handleStreamClose(payload)
	select {
	case <-done1:
	case <-time.After(15 * time.Second):
		t.Fatal("first bridge did not exit")
	}

	// Wait for client to be cleaned up
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
		return err == nil && out == ""
	}, 10*time.Second, 50*time.Millisecond)

	// Open second session (warm reopen)
	streamID2 := "reopen-2"
	handler2 := &StreamHandler{
		streamID: streamID2, slug: "fixture",
		dataCh: make(chan []byte, 4), resizeCh: make(chan [2]int, 4),
		closeCh: make(chan struct{}),
	}
	client.streamMu.Lock()
	client.streams[streamID2] = handler2
	client.streamMu.Unlock()
	bridge2 := NewStreamPTYHandler(client, handler2, "reopen-fixture", adapter, "scion", "", 100, 30, nil, nil)
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		_ = bridge2.Run()
	}()

	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
		return err == nil && strings.TrimSpace(out) != ""
	}, 5*time.Second, 20*time.Millisecond)

	// Verify: still exactly one client (no accumulated leaks)
	clients2, _ := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
	count2 := len(strings.Split(strings.TrimSpace(clients2), "\n"))
	require.Equal(t, 1, count2, "reopen must produce exactly one client, not accumulate")

	// Clean up
	payload2, _ := json.Marshal(wsprotocol.NewStreamCloseMessage(streamID2, "test done", 0))
	_ = client.handleStreamClose(payload2)
	select {
	case <-done2:
	case <-time.After(15 * time.Second):
		t.Fatal("second bridge did not exit")
	}

	// Verify: cleaned up after second close too
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
		return err == nil && out == ""
	}, 10*time.Second, 50*time.Millisecond,
		"second session must clean up on close")
}

// TestPTYCleanup_CloseIdempotent verifies that calling Close() multiple times
// does not panic.
func TestPTYCleanup_CloseIdempotent(t *testing.T) {
	handler := &StreamHandler{
		streamID: "idem-1", slug: "test",
		dataCh: make(chan []byte, 1), resizeCh: make(chan [2]int, 1),
		closeCh: make(chan struct{}),
	}
	bridge := &StreamPTYHandler{
		slug: "test", handler: handler,
		runtimeCmd:  "false",
		containerID: "test",
		execUser:    "scion",
	}
	bridge.ctx, bridge.cancel = context.WithCancel(context.Background())

	// Multiple Close() calls must not panic
	bridge.Close()
	bridge.Close()
	bridge.Close()
}

// TestPTYCleanup_ResizePreservedDuringSession verifies that resize events
// are properly applied during an active PTY session and don't interfere
// with cleanup.
func TestPTYCleanup_ResizePreservedDuringSession(t *testing.T) {
	useFastPTYTimings(t)
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("requires tmux in PATH")
	}
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TMUX", "")
	dir := t.TempDir()
	socket := filepath.Join(dir, "tmux.sock")
	tmuxCommand := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, tmux, append([]string{"-S", socket}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	_, err = tmuxCommand("-f", "/dev/null", "new-session", "-d", "-s", "scion", "-x", "80", "-y", "24", "exec cat")
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = tmuxCommand("kill-server") })

	adapter := filepath.Join(dir, "runtime-exec")
	require.NoError(t, os.WriteFile(adapter, []byte(fmt.Sprintf(`#!/bin/sh
set -eu
[ "$1" = exec ]; shift
if [ "$1" = -it ]; then shift; fi
[ "$1" = --user ]; shift 2
[ "$1" = resize-fixture ]; shift
[ "$1" = tmux ]; shift
exec "%s" -S "%s" "$@"
`, tmux, socket)), 0700))

	brokerConn, hubConn, cleanup := newWSPair(t)
	defer cleanup()
	client := &ControlChannelClient{conn: brokerConn, connected: true, streams: make(map[string]*StreamHandler)}

	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			var msg json.RawMessage
			if err := hubConn.ReadJSON(&msg); err != nil {
				return
			}
		}
	}()
	defer func() { _ = hubConn.Close(); <-readerDone }()

	streamID := "resize-1"
	handler := &StreamHandler{
		streamID: streamID, slug: "fixture",
		dataCh: make(chan []byte, 4), resizeCh: make(chan [2]int, 4),
		closeCh: make(chan struct{}),
	}
	client.streamMu.Lock()
	client.streams[streamID] = handler
	client.streamMu.Unlock()
	bridge := NewStreamPTYHandler(client, handler, "resize-fixture", adapter, "scion", "", 80, 24, nil, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = bridge.Run()
	}()

	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_width}x#{client_height}")
		return err == nil && out == "80x24"
	}, 5*time.Second, 20*time.Millisecond)

	// Resize multiple times
	for _, size := range [][2]int{{100, 30}, {120, 40}, {80, 24}} {
		resize, err := json.Marshal(wsprotocol.NewStreamResizeMessage(streamID, size[0], size[1]))
		require.NoError(t, err)
		require.NoError(t, client.handleStreamResize(resize))

		expected := fmt.Sprintf("%dx%d", size[0], size[1])
		require.Eventually(t, func() bool {
			out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_width}x#{client_height}")
			return err == nil && out == expected
		}, 5*time.Second, 20*time.Millisecond, "resize to %s must reach tmux", expected)
	}

	// Close — should still clean up properly after resize
	payload, _ := json.Marshal(wsprotocol.NewStreamCloseMessage(streamID, "done", 0))
	_ = client.handleStreamClose(payload)
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("bridge did not exit after resize session")
	}

	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
		return err == nil && out == ""
	}, 10*time.Second, 50*time.Millisecond,
		"client must be cleaned up after resize session")
}

// TestPTYCleanup_IdleSessionContextCancel verifies that cancelling the context
// unblocks StreamPTYHandler.Run() even when no I/O is in flight.
//
// Note: StreamPTYHandler.readFromStream is select-driven with ctx.Done(), so
// it unblocks immediately on context cancellation. The watcher's PTY close is
// still needed to unblock readFromPTY (blocking ptySlave.Read). See
// TestPTYCleanup_IdleLocalSessionContextCancel for the more critical
// LocalPTYSession path where readFromWebSocket also blocks.
//
// Test fixture: real local tmux via shell adapter (not Docker containers).
func TestPTYCleanup_IdleSessionContextCancel(t *testing.T) {
	useFastPTYTimings(t)
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("requires tmux in PATH")
	}
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TMUX", "")
	dir := t.TempDir()
	socket := filepath.Join(dir, "tmux.sock")
	tmuxCommand := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, tmux, append([]string{"-S", socket}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	// Create a private tmux session (agent surrogate)
	_, err = tmuxCommand("-f", "/dev/null", "new-session", "-d", "-s", "scion", "-x", "80", "-y", "24", "exec cat")
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = tmuxCommand("kill-server") })

	// Capture baseline pane PID to verify agent survival
	panePID, err := tmuxCommand("display-message", "-p", "-t", "scion", "#{pane_pid}")
	require.NoError(t, err)
	require.NotEmpty(t, panePID)

	// Runtime adapter that wraps tmux commands through the fixture socket
	adapter := filepath.Join(dir, "runtime-exec")
	require.NoError(t, os.WriteFile(adapter, []byte(`#!/bin/sh
set -eu
[ "$1" = exec ]; shift
if [ "$1" = -it ]; then shift; fi
[ "$1" = --user ]; shift 2
[ "$1" = cleanup-fixture ]; shift
[ "$1" = tmux ]; shift
exec "$TW_CLEANUP_TMUX" -S "$TW_CLEANUP_SOCKET" "$@"
`), 0700))
	t.Setenv("TW_CLEANUP_TMUX", tmux)
	t.Setenv("TW_CLEANUP_SOCKET", socket)

	brokerConn, hubConn, cleanup := newWSPair(t)
	defer cleanup()
	client := &ControlChannelClient{conn: brokerConn, connected: true, streams: make(map[string]*StreamHandler)}

	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			var message struct {
				Type     string `json:"type"`
				StreamID string `json:"streamId"`
			}
			if err := hubConn.ReadJSON(&message); err != nil {
				return
			}
		}
	}()
	defer func() { _ = hubConn.Close(); <-readerDone }()

	streamID := "idle-cancel-1"
	handler := &StreamHandler{
		streamID: streamID, slug: "fixture",
		dataCh: make(chan []byte, 4), resizeCh: make(chan [2]int, 4),
		closeCh: make(chan struct{}),
	}
	client.streamMu.Lock()
	client.streams[streamID] = handler
	client.streamMu.Unlock()

	bridge := NewStreamPTYHandler(client, handler, "cleanup-fixture", adapter, "scion", "", 80, 24, nil, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = bridge.Run()
	}()

	// Wait for the tmux client to appear (attach complete)
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_width}x#{client_height}")
		return err == nil && out == "80x24"
	}, 5*time.Second, 20*time.Millisecond, "tmux client should attach")

	// Do NOT send any I/O — session is idle.

	// Cancel the context directly (simulating parent context cancellation).
	// This is the code path that previously caused Run() to hang because
	// readFromPTY blocked on ptySlave.Read without anything closing the PTY.
	bridge.cancel()

	// Assert: Run() must return within a bounded time
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run() did not return after context cancellation — idle session hang")
	}

	// Assert: attach process is reaped (tmux client gone)
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
		return err == nil && out == ""
	}, 10*time.Second, 50*time.Millisecond,
		"tmux client must be cleaned up after context cancellation")

	// Assert: agent surrogate still alive
	out, err := tmuxCommand("display-message", "-p", "-t", "scion", "#{pane_pid}:#{pane_dead}")
	require.NoError(t, err)
	require.Equal(t, panePID+":0", out,
		"agent pane must survive context cancellation")
}

// TestPTYCleanup_IdleLocalSessionContextCancel is a regression test for the
// idle-session context cancellation hang in LocalPTYSession.
//
// LocalPTYSession.readFromWebSocket (line ~810) blocks on conn.ReadMessage() —
// a raw blocking read with NO select-driven ctx.Done() check. Unlike
// StreamPTYHandler.readFromStream which uses select{case <-h.ctx.Done()},
// this path has NO context awareness during the blocking read.
//
// Without the context cancellation watcher (line ~548), cancelling the parent
// context would leave both readFromPTY (ptySlave.Read) and readFromWebSocket
// (conn.ReadMessage) permanently blocked. Run() waits on errCh which would
// never receive, causing an indefinite hang.
//
// The watcher closes the PTY master on ctx.Done(), which:
//   - Unblocks readFromPTY via read error (EIO) → sends to errCh → Run() returns
//   - readFromWebSocket remains blocked until the caller closes the WebSocket
//     (bounded lifecycle — caller's defer runs after Run() returns)
//
// This test exercises LocalPTYSession specifically (not StreamPTYHandler) and
// does NOT close the WebSocket — only the parent context is cancelled.
//
// Test fixture: real local tmux via shell adapter (not Docker containers).
func TestPTYCleanup_IdleLocalSessionContextCancel(t *testing.T) {
	useFastPTYTimings(t)
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("requires tmux in PATH")
	}
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TMUX", "")
	dir := t.TempDir()
	socket := filepath.Join(dir, "tmux.sock")
	tmuxCommand := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, tmux, append([]string{"-S", socket}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	// Create a private tmux session (agent surrogate)
	_, err = tmuxCommand("-f", "/dev/null", "new-session", "-d", "-s", "scion", "-x", "80", "-y", "24", "exec cat")
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = tmuxCommand("kill-server") })

	// Capture baseline pane PID to verify agent survival
	panePID, err := tmuxCommand("display-message", "-p", "-t", "scion", "#{pane_pid}")
	require.NoError(t, err)
	require.NotEmpty(t, panePID)

	// Runtime adapter that wraps tmux commands through the fixture socket.
	// Handles both docker-exec arg formats:
	//   exec --user <user> <container> tmux has-session -t scion  (waitForTmuxSession)
	//   exec -it -e TERM=... --user <user> <container> tmux attach-session -t scion  (startDockerExec)
	adapter := filepath.Join(dir, "runtime-exec")
	require.NoError(t, os.WriteFile(adapter, []byte(`#!/bin/sh
set -eu
shift  # Remove "exec"
while [ $# -gt 0 ]; do
    case "$1" in
        -it|-i|-t) shift ;;
        -e) shift 2 ;;
        --user) shift 2 ;;
        *) break ;;
    esac
done
shift  # Remove containerID
shift  # Remove "tmux"
exec "$TW_CLEANUP_TMUX" -S "$TW_CLEANUP_SOCKET" "$@"
`), 0700))
	t.Setenv("TW_CLEANUP_TMUX", tmux)
	t.Setenv("TW_CLEANUP_SOCKET", socket)

	// Create a raw WebSocket pair for LocalPTYSession (needs *websocket.Conn).
	accepted := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err == nil {
			accepted <- conn
		}
	}))
	t.Cleanup(server.Close)
	browserConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	// Do NOT defer browserConn.Close() here — the test must NOT close the
	// WebSocket to prove the watcher is the unblock mechanism.
	serverConn := <-accepted

	// Create LocalPTYSession with a cancellable parent context.
	parentCtx, parentCancel := context.WithCancel(context.Background())
	defer parentCancel()
	session := newLocalPTYSession(parentCtx, "idle-local-test", "cleanup-fixture", adapter, "scion", "", serverConn, 80, 24, nil, nil)

	done := make(chan error, 1)
	go func() {
		done <- session.Run()
	}()

	// Wait for the tmux client to appear (attach complete)
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_width}x#{client_height}")
		return err == nil && out == "80x24"
	}, 5*time.Second, 20*time.Millisecond, "tmux client should attach")

	// Do NOT send any I/O — session is idle.
	// Do NOT close the WebSocket — only cancel the parent context.
	// This is the critical regression path: without the watcher,
	// readFromWebSocket stays blocked on conn.ReadMessage() forever.
	parentCancel()

	// Assert: Run() must return within a bounded time.
	// Without the watcher, this would hang indefinitely.
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("LocalPTYSession.Run() did not return after context cancellation — " +
			"readFromWebSocket likely blocked on conn.ReadMessage() (idle session hang)")
	}

	// Assert: attach process is reaped (tmux client gone)
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
		return err == nil && out == ""
	}, 10*time.Second, 50*time.Millisecond,
		"tmux client must be cleaned up after context cancellation")

	// Assert: agent surrogate still alive
	out, err := tmuxCommand("display-message", "-p", "-t", "scion", "#{pane_pid}:#{pane_dead}")
	require.NoError(t, err)
	require.Equal(t, panePID+":0", out,
		"agent pane must survive context cancellation")

	// Clean up WebSocket — deferred to test end, after Run() has returned.
	_ = browserConn.Close()
	_ = serverConn.Close()
}

// TestPTYCleanup_LocalSessionCancelDuringResize verifies that cancelling the
// context while resize events are flowing does not cause a data race between
// PTY close and resizeSandboxTerminal→pty.Setsize in readFromWebSocket.
//
// LocalPTYSession.Run() joins readFromWebSocket (via <-wsDone) before closing
// the PTY, ensuring no in-flight Setsize can race with Close/destroy. This
// mirrors StreamPTYHandler's resizeDone join pattern.
//
// Test fixture: real local tmux via shell adapter (not Docker containers).
func TestPTYCleanup_LocalSessionCancelDuringResize(t *testing.T) {
	useFastPTYTimings(t)
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("requires tmux in PATH")
	}
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TMUX", "")
	dir := t.TempDir()
	socket := filepath.Join(dir, "tmux.sock")
	tmuxCommand := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, tmux, append([]string{"-S", socket}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	// Create a private tmux session (agent surrogate)
	_, err = tmuxCommand("-f", "/dev/null", "new-session", "-d", "-s", "scion", "-x", "80", "-y", "24", "exec cat")
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = tmuxCommand("kill-server") })

	// Runtime adapter
	adapter := filepath.Join(dir, "runtime-exec")
	require.NoError(t, os.WriteFile(adapter, []byte(`#!/bin/sh
set -eu
shift  # Remove "exec"
while [ $# -gt 0 ]; do
    case "$1" in
        -it|-i|-t) shift ;;
        -e) shift 2 ;;
        --user) shift 2 ;;
        *) break ;;
    esac
done
shift  # Remove containerID
shift  # Remove "tmux"
exec "$TW_CLEANUP_TMUX" -S "$TW_CLEANUP_SOCKET" "$@"
`), 0700))
	t.Setenv("TW_CLEANUP_TMUX", tmux)
	t.Setenv("TW_CLEANUP_SOCKET", socket)

	// Create raw WebSocket pair
	accepted := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err == nil {
			accepted <- conn
		}
	}))
	t.Cleanup(server.Close)
	browserConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	serverConn := <-accepted

	parentCtx, parentCancel := context.WithCancel(context.Background())
	defer parentCancel()
	session := newLocalPTYSession(parentCtx, "resize-race-test", "cleanup-fixture", adapter, "scion", "", serverConn, 80, 24, nil, nil)

	done := make(chan error, 1)
	go func() {
		done <- session.Run()
	}()

	// Wait for the tmux client to appear (attach complete)
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_width}x#{client_height}")
		return err == nil && out == "80x24"
	}, 5*time.Second, 20*time.Millisecond, "tmux client should attach")

	// Send rapid resize events to create a window where Setsize and Close
	// can overlap. The -race flag detects the race if ptyMu is missing.
	resizeSent := make(chan struct{})
	go func() {
		defer close(resizeSent)
		for i := 0; i < 50; i++ {
			msg := wsprotocol.PTYResizeMessage{
				Type: wsprotocol.TypeResize,
				Cols: 80 + (i % 10),
				Rows: 24 + (i % 5),
			}
			if err := browserConn.WriteJSON(msg); err != nil {
				return // WebSocket closed by watcher — expected
			}
			time.Sleep(time.Millisecond)
		}
	}()

	// Brief delay to let some resize events flow, then cancel.
	time.Sleep(20 * time.Millisecond)
	parentCancel()

	// Assert: Run() returns within bounded time (no hang, no crash)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("LocalPTYSession.Run() did not return after cancel during resize")
	}

	// Wait for resize sender to finish (it should error on closed conn)
	<-resizeSent

	_ = browserConn.Close()
	_ = serverConn.Close()
}

// --- Nonce-based container-side cleanup tests ---

// clearSCIONEnv removes all inherited SCION_* environment variables to prevent
// interference with nonce-based PID identification tests, restoring each on
// test cleanup. Must not be called from a parallel test or subtest: t.Setenv
// panics if t.Parallel has been called.
func clearSCIONEnv(t *testing.T) {
	t.Helper()
	for _, env := range os.Environ() {
		if key, _, ok := strings.Cut(env, "="); ok && strings.HasPrefix(key, "SCION_") {
			t.Setenv(key, "")
			_ = os.Unsetenv(key)
		}
	}
}

// filterSCIONEnv returns env with all SCION_* entries removed.
func filterSCIONEnv(env []string) []string {
	var filtered []string
	for _, e := range env {
		if key, _, ok := strings.Cut(e, "="); ok && strings.HasPrefix(key, "SCION_") {
			continue
		}
		filtered = append(filtered, e)
	}
	return filtered
}

// nonceTestAdapter creates a shell adapter script that simulates docker exec
// for testing. The adapter:
//   - Exports -e KEY=VALUE args into the process environment (Docker -e behavior)
//   - For tmux commands: redirects through the fixture tmux socket
//   - For sh commands: runs locally (used by cleanup PID lookup)
func nonceTestAdapter(t *testing.T, dir string) string {
	t.Helper()
	adapter := filepath.Join(dir, "runtime-exec")
	require.NoError(t, os.WriteFile(adapter, []byte(`#!/bin/sh
set -eu
shift  # exec
while [ $# -gt 0 ]; do
    case "$1" in
        -it|-i|-t) shift ;;
        -e) export "$2"; shift 2 ;;
        --user) shift 2 ;;
        --detach-keys=*) shift ;;  # runtime.ExecDetachKeysArgs (docker/podman)
        *) break ;;
    esac
done
shift  # containerID
case "$1" in
    tmux) shift; exec "$TW_CLEANUP_TMUX" -S "$TW_CLEANUP_SOCKET" "$@" ;;
    *) exec "$@" ;;
esac
`), 0700))
	return adapter
}

// TestPTYCleanup_IsDockerCompatibleRuntime tests the runtime guard function.
func TestPTYCleanup_IsDockerCompatibleRuntime(t *testing.T) {
	require.True(t, isDockerCompatibleRuntime("docker"))
	require.False(t, isDockerCompatibleRuntime("container"), "Apple container excluded — /proc/kill untested")
	require.False(t, isDockerCompatibleRuntime(""), "empty string excluded — no runtime identified")
	require.False(t, isDockerCompatibleRuntime("kubernetes"))
	require.False(t, isDockerCompatibleRuntime("k8s"))
	require.False(t, isDockerCompatibleRuntime("cloudrun-sandbox"))
}

// TestPTYCleanup_GenerateAttachNonce tests nonce generation.
func TestPTYCleanup_GenerateAttachNonce(t *testing.T) {
	clearSCIONEnv(t)

	n1, err := generateAttachNonce()
	require.NoError(t, err)
	require.Len(t, n1, 32, "nonce must be 32 hex chars (16 bytes)")

	_, err = hex.DecodeString(n1)
	require.NoError(t, err, "nonce must be valid hex")

	n2, err := generateAttachNonce()
	require.NoError(t, err)
	require.NotEqual(t, n1, n2, "consecutive nonces must differ")
}

// TestPTYCleanup_NonceInjectionDockerExec verifies that startDockerExec injects
// the nonce env var into docker exec args for Docker-compatible runtimes,
// covering both LocalPTYSession and StreamPTYHandler.
func TestPTYCleanup_NonceInjectionDockerExec(t *testing.T) {
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("requires tmux in PATH")
	}
	clearSCIONEnv(t)
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TMUX", "")
	dir := t.TempDir()
	socket := filepath.Join(dir, "tmux.sock")

	out, err := exec.Command(tmux, "-S", socket, "-f", "/dev/null",
		"new-session", "-d", "-s", "scion", "-x", "80", "-y", "24", "exec cat").CombinedOutput()
	require.NoError(t, err, string(out))
	t.Cleanup(func() { _ = exec.Command(tmux, "-S", socket, "kill-server").Run() })

	adapter := nonceTestAdapter(t, dir)
	dockerBin := filepath.Join(dir, "docker")
	require.NoError(t, os.Symlink(adapter, dockerBin))
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("TW_CLEANUP_TMUX", tmux)
	t.Setenv("TW_CLEANUP_SOCKET", socket)

	t.Run("LocalPTYSession", func(t *testing.T) {
		accepted := make(chan *websocket.Conn, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u := websocket.Upgrader{}
			conn, err := u.Upgrade(w, r, nil)
			if err == nil {
				accepted <- conn
			}
		}))
		t.Cleanup(srv.Close)
		browserConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		require.NoError(t, err)
		serverConn := <-accepted
		t.Cleanup(func() { _ = browserConn.Close(); _ = serverConn.Close() })

		session := newLocalPTYSession(context.Background(), "nonce-test", "test-container", "docker", "scion", "", serverConn, 80, 24, nil, nil)
		err = session.startDockerExec()
		require.NoError(t, err)
		t.Cleanup(func() {
			if session.cmd != nil && session.cmd.Process != nil {
				_ = session.cmd.Process.Kill()
				_ = session.cmd.Wait()
			}
			if session.ptyMaster != nil {
				_ = session.ptyMaster.Close()
			}
		})

		require.NotEmpty(t, session.attachNonce)
		require.Len(t, session.attachNonce, 32)
		argsStr := strings.Join(session.cmd.Args, " ")
		require.Contains(t, argsStr, "-e SCION_ATTACH_NONCE="+session.attachNonce)
	})

	t.Run("StreamPTYHandler", func(t *testing.T) {
		brokerConn, hubConn, cleanup := newWSPair(t)
		defer cleanup()
		client := &ControlChannelClient{conn: brokerConn, connected: true, streams: make(map[string]*StreamHandler)}
		readerDone := make(chan struct{})
		go func() {
			defer close(readerDone)
			for {
				var msg json.RawMessage
				if err := hubConn.ReadJSON(&msg); err != nil {
					return
				}
			}
		}()
		defer func() { _ = hubConn.Close(); <-readerDone }()

		handler := &StreamHandler{
			streamID: "nonce-inject-1", slug: "fixture",
			dataCh: make(chan []byte, 4), resizeCh: make(chan [2]int, 4),
			closeCh: make(chan struct{}),
		}
		client.streamMu.Lock()
		client.streams["nonce-inject-1"] = handler
		client.streamMu.Unlock()

		h := NewStreamPTYHandler(client, handler, "test-container", "docker", "scion", "", 80, 24, nil, nil)
		err := h.startDockerExec()
		require.NoError(t, err)
		t.Cleanup(func() {
			h.cancel()
			if h.cmd != nil && h.cmd.Process != nil {
				_ = h.cmd.Process.Kill()
				_ = h.cmd.Wait()
			}
			if h.ptyMaster != nil {
				_ = h.ptyMaster.Close()
			}
		})

		require.NotEmpty(t, h.attachNonce)
		require.Len(t, h.attachNonce, 32)
		argsStr := strings.Join(h.cmd.Args, " ")
		require.Contains(t, argsStr, "-e SCION_ATTACH_NONCE="+h.attachNonce)
	})
}

// TestPTYCleanup_NonceNotInjectedNonDocker verifies that non-Docker runtimes
// do not generate a nonce.
func TestPTYCleanup_NonceNotInjectedNonDocker(t *testing.T) {
	require.False(t, isDockerCompatibleRuntime("kubernetes"))
	require.False(t, isDockerCompatibleRuntime("k8s"))
	require.False(t, isDockerCompatibleRuntime("cloudrun-sandbox"))

	brokerConn, hubConn, cleanup := newWSPair(t)
	defer cleanup()
	client := &ControlChannelClient{conn: brokerConn, connected: true, streams: make(map[string]*StreamHandler)}
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			var msg json.RawMessage
			if err := hubConn.ReadJSON(&msg); err != nil {
				return
			}
		}
	}()
	defer func() { _ = hubConn.Close(); <-readerDone }()

	handler := &StreamHandler{
		streamID: "k8s-no-nonce", slug: "test",
		dataCh: make(chan []byte, 1), resizeCh: make(chan [2]int, 1),
		closeCh: make(chan struct{}),
	}

	h := NewStreamPTYHandler(client, handler, "k8s-container", "kubernetes", "scion", "", 80, 24, nil, nil)
	require.Empty(t, h.attachNonce, "non-Docker runtime must not have nonce")
	h.cancel()
}

// TestPTYCleanup_NoncePIDLookup tests finding a tmux attach process by nonce.
func TestPTYCleanup_NoncePIDLookup(t *testing.T) {
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("requires tmux in PATH")
	}
	clearSCIONEnv(t)
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TMUX", "")
	dir := t.TempDir()
	socket := filepath.Join(dir, "tmux.sock")

	out, err := exec.Command(tmux, "-S", socket, "-f", "/dev/null",
		"new-session", "-d", "-s", "scion", "-x", "80", "-y", "24", "exec cat").CombinedOutput()
	require.NoError(t, err, string(out))
	t.Cleanup(func() { _ = exec.Command(tmux, "-S", socket, "kill-server").Run() })

	adapter := nonceTestAdapter(t, dir)
	t.Setenv("TW_CLEANUP_TMUX", tmux)
	t.Setenv("TW_CLEANUP_SOCKET", socket)

	nonce, err := generateAttachNonce()
	require.NoError(t, err)

	// Start a tmux attach with the nonce in its environment
	attachCmd := exec.Command(tmux, "-S", socket, "attach-session", "-t", "scion")
	attachCmd.Env = append(filterSCIONEnv(os.Environ()),
		"TERM=xterm-256color",
		"SCION_ATTACH_NONCE="+nonce,
	)
	ptmx, err := pty.Start(attachCmd)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = ptmx.Close()
		if attachCmd.ProcessState == nil {
			_ = attachCmd.Process.Kill()
		}
		_ = attachCmd.Wait()
	})

	expectedPID := strconv.Itoa(attachCmd.Process.Pid)

	// Wait for the attach to be visible
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		o, e := exec.CommandContext(ctx, tmux, "-S", socket, "list-clients", "-t", "scion").CombinedOutput()
		return e == nil && strings.TrimSpace(string(o)) != ""
	}, 5*time.Second, 50*time.Millisecond)

	t.Run("ExactMatch", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		pid, startTime, err := findContainerPIDByNonce(ctx, adapter, "test-container", "scion", nonce)
		require.NoError(t, err)
		require.Equal(t, expectedPID, pid, "must find exact tmux attach PID")
		require.NotEmpty(t, startTime, "start_time must be returned with PID")
		_, parseErr := strconv.ParseUint(startTime, 10, 64)
		require.NoError(t, parseErr, "start_time must be a valid unsigned integer")
	})

	t.Run("NoMatchWrongNonce", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		pid, startTime, err := findContainerPIDByNonce(ctx, adapter, "test-container", "scion", "nonexistent0000nonce1234")
		require.NoError(t, err)
		require.Empty(t, pid, "wrong nonce must not match")
		require.Empty(t, startTime, "wrong nonce must not return start_time")
	})

	t.Run("EmptyOnMultipleMatches", func(t *testing.T) {
		// Start a second attach with the SAME nonce
		attachCmd2 := exec.Command(tmux, "-S", socket, "attach-session", "-t", "scion")
		attachCmd2.Env = append(filterSCIONEnv(os.Environ()),
			"TERM=xterm-256color",
			"SCION_ATTACH_NONCE="+nonce,
		)
		ptmx2, err := pty.Start(attachCmd2)
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = ptmx2.Close()
			if attachCmd2.ProcessState == nil {
				_ = attachCmd2.Process.Kill()
			}
			_ = attachCmd2.Wait()
		})

		// Wait for second client
		require.Eventually(t, func() bool {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			o, e := exec.CommandContext(ctx, tmux, "-S", socket,
				"list-clients", "-t", "scion", "-F", "#{client_pid}").CombinedOutput()
			if e != nil {
				return false
			}
			lines := strings.Split(strings.TrimSpace(string(o)), "\n")
			return len(lines) >= 2
		}, 5*time.Second, 50*time.Millisecond)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		pid, startTime, err := findContainerPIDByNonce(ctx, adapter, "test-container", "scion", nonce)
		require.NoError(t, err)
		require.Empty(t, pid, "multiple matches must return empty (no-signal-on-ambiguity)")
		require.Empty(t, startTime, "multiple matches must not return start_time")
	})
}

// TestPTYCleanup_NonceStartTimeParsing tests /proc/stat start-time parsing
// within findContainerPIDByNonce, including comm fields with spaces
// (e.g., "tmux: client").
func TestPTYCleanup_NonceStartTimeParsing(t *testing.T) {
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("requires tmux in PATH")
	}
	clearSCIONEnv(t)
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TMUX", "")
	dir := t.TempDir()
	socket := filepath.Join(dir, "tmux.sock")

	out, err := exec.Command(tmux, "-S", socket, "-f", "/dev/null",
		"new-session", "-d", "-s", "scion", "-x", "80", "-y", "24", "exec cat").CombinedOutput()
	require.NoError(t, err, string(out))
	t.Cleanup(func() { _ = exec.Command(tmux, "-S", socket, "kill-server").Run() })

	adapter := nonceTestAdapter(t, dir)
	t.Setenv("TW_CLEANUP_TMUX", tmux)
	t.Setenv("TW_CLEANUP_SOCKET", socket)

	nonce, err := generateAttachNonce()
	require.NoError(t, err)

	// Start tmux attach with a nonce — its comm field may contain spaces
	// ("tmux: client")
	attachCmd := exec.Command(tmux, "-S", socket, "attach-session", "-t", "scion")
	attachCmd.Env = append(filterSCIONEnv(os.Environ()),
		"TERM=xterm-256color",
		"SCION_ATTACH_NONCE="+nonce,
	)
	ptmx, err := pty.Start(attachCmd)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = ptmx.Close()
		if attachCmd.ProcessState == nil {
			_ = attachCmd.Process.Kill()
		}
		_ = attachCmd.Wait()
	})

	expectedPID := strconv.Itoa(attachCmd.Process.Pid)

	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		o, e := exec.CommandContext(ctx, tmux, "-S", socket, "list-clients", "-t", "scion").CombinedOutput()
		return e == nil && strings.TrimSpace(string(o)) != ""
	}, 5*time.Second, 50*time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pid, startTime, err := findContainerPIDByNonce(ctx, adapter, "test-container", "scion", nonce)
	require.NoError(t, err)
	require.Equal(t, expectedPID, pid, "must find the tmux attach PID")
	require.NotEmpty(t, startTime, "start time must be non-empty")

	// Verify it's a valid number (start time is a monotonic tick count)
	_, err = strconv.ParseUint(startTime, 10, 64)
	require.NoError(t, err, "start time must be a valid unsigned integer")

	// Log the /proc/pid/stat so we can see the comm field format
	statData, readErr := os.ReadFile(fmt.Sprintf("/proc/%s/stat", expectedPID))
	if readErr == nil {
		t.Logf("PID %s stat: %s", expectedPID, strings.TrimSpace(string(statData)))
	}
}

// TestPTYCleanup_NonceVerifyAndKill tests the verify-and-kill flow.
// killContainerPID now revalidates nonce + cmdline + start_time before signaling.
func TestPTYCleanup_NonceVerifyAndKill(t *testing.T) {
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("requires tmux in PATH")
	}
	clearSCIONEnv(t)
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TMUX", "")
	dir := t.TempDir()
	socket := filepath.Join(dir, "tmux.sock")

	out, err := exec.Command(tmux, "-S", socket, "-f", "/dev/null",
		"new-session", "-d", "-s", "scion", "-x", "80", "-y", "24", "exec cat").CombinedOutput()
	require.NoError(t, err, string(out))
	t.Cleanup(func() { _ = exec.Command(tmux, "-S", socket, "kill-server").Run() })

	adapter := nonceTestAdapter(t, dir)
	t.Setenv("TW_CLEANUP_TMUX", tmux)
	t.Setenv("TW_CLEANUP_SOCKET", socket)

	t.Run("AllIdentityMatch", func(t *testing.T) {
		nonce, err := generateAttachNonce()
		require.NoError(t, err)

		attachCmd := exec.Command(tmux, "-S", socket, "attach-session", "-t", "scion")
		attachCmd.Env = append(filterSCIONEnv(os.Environ()),
			"TERM=xterm-256color",
			"SCION_ATTACH_NONCE="+nonce,
			"TW_CLEANUP_TMUX="+tmux,
			"TW_CLEANUP_SOCKET="+socket,
		)
		ptmx, err := pty.Start(attachCmd)
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = ptmx.Close()
			if attachCmd.ProcessState == nil {
				_ = attachCmd.Process.Kill()
			}
			_ = attachCmd.Wait()
		})

		pid := strconv.Itoa(attachCmd.Process.Pid)

		require.Eventually(t, func() bool {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			o, e := exec.CommandContext(ctx, tmux, "-S", socket, "list-clients", "-t", "scion").CombinedOutput()
			return e == nil && strings.TrimSpace(string(o)) != ""
		}, 5*time.Second, 50*time.Millisecond)

		// Get the start_time via findContainerPIDByNonce
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		foundPID, startTime, err := findContainerPIDByNonce(ctx, adapter, "test-container", "scion", nonce)
		require.NoError(t, err)
		require.Equal(t, pid, foundPID)
		require.NotEmpty(t, startTime)

		// Kill with matching identity — process should be killed
		ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel2()
		killContainerPID(ctx2, adapter, "test-container", "scion", pid, startTime, nonce)

		// Process should be dead (SIGTERM)
		err = attachCmd.Wait()
		require.Error(t, err, "process should have been killed by SIGTERM")
	})

	t.Run("MismatchedStartTime", func(t *testing.T) {
		nonce, err := generateAttachNonce()
		require.NoError(t, err)

		attachCmd := exec.Command(tmux, "-S", socket, "attach-session", "-t", "scion")
		attachCmd.Env = append(filterSCIONEnv(os.Environ()),
			"TERM=xterm-256color",
			"SCION_ATTACH_NONCE="+nonce,
			"TW_CLEANUP_TMUX="+tmux,
			"TW_CLEANUP_SOCKET="+socket,
		)
		ptmx, err := pty.Start(attachCmd)
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = ptmx.Close()
			if attachCmd.ProcessState == nil {
				_ = attachCmd.Process.Kill()
			}
			_ = attachCmd.Wait()
		})

		pid := strconv.Itoa(attachCmd.Process.Pid)

		require.Eventually(t, func() bool {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			o, e := exec.CommandContext(ctx, tmux, "-S", socket, "list-clients", "-t", "scion").CombinedOutput()
			return e == nil && strings.TrimSpace(string(o)) != ""
		}, 5*time.Second, 50*time.Millisecond)

		// Kill with wrong start_time — process must survive
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		killContainerPID(ctx, adapter, "test-container", "scion", pid, "999999999999", nonce)

		// Process should still be alive
		err = attachCmd.Process.Signal(syscall.Signal(0))
		require.NoError(t, err, "process must survive when start time doesn't match")
	})

	t.Run("WrongNonce", func(t *testing.T) {
		nonce, err := generateAttachNonce()
		require.NoError(t, err)

		attachCmd := exec.Command(tmux, "-S", socket, "attach-session", "-t", "scion")
		attachCmd.Env = append(filterSCIONEnv(os.Environ()),
			"TERM=xterm-256color",
			"SCION_ATTACH_NONCE="+nonce,
			"TW_CLEANUP_TMUX="+tmux,
			"TW_CLEANUP_SOCKET="+socket,
		)
		ptmx, err := pty.Start(attachCmd)
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = ptmx.Close()
			if attachCmd.ProcessState == nil {
				_ = attachCmd.Process.Kill()
			}
			_ = attachCmd.Wait()
		})

		pid := strconv.Itoa(attachCmd.Process.Pid)

		require.Eventually(t, func() bool {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			o, e := exec.CommandContext(ctx, tmux, "-S", socket, "list-clients", "-t", "scion").CombinedOutput()
			return e == nil && strings.TrimSpace(string(o)) != ""
		}, 5*time.Second, 50*time.Millisecond)

		// Get the real start_time
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, startTime, err := findContainerPIDByNonce(ctx, adapter, "test-container", "scion", nonce)
		require.NoError(t, err)
		require.NotEmpty(t, startTime)

		// Kill with correct start_time but WRONG nonce — process must survive
		ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel2()
		killContainerPID(ctx2, adapter, "test-container", "scion", pid, startTime, "wrongnonce0000000000000000000000")

		// Process should still be alive
		err = attachCmd.Process.Signal(syscall.Signal(0))
		require.NoError(t, err, "process must survive when nonce doesn't match")
	})

	t.Run("NoNonceInEnviron_PIDRecycleSimulation", func(t *testing.T) {
		// Simulate PID recycling scenario: call killContainerPID on a process
		// that does NOT have the nonce in its environment. This is equivalent
		// to a recycled PID — the new process won't have the nonce.
		cmd := exec.Command("sleep", "300")
		require.NoError(t, cmd.Start())
		pid := strconv.Itoa(cmd.Process.Pid)
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})

		// Kill with a nonce that this process doesn't have — must not signal
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		killContainerPID(ctx, adapter, "test-container", "scion", pid, "12345", "somenonce0000000000000000000000ab")

		// Process should still be alive (nonce check fails first)
		err := cmd.Process.Signal(syscall.Signal(0))
		require.NoError(t, err, "process without nonce must not be signaled (PID recycling protection)")
	})
}

// TestPTYCleanup_NonceThreeClientTopology tests that nonce-based cleanup kills
// only the targeted client. Three tmux clients are started: broker attach A
// (with nonce A), broker attach B (with nonce B), and a CLI client (no nonce).
// Cleanup for nonce A must kill only A; B and CLI must survive.
func TestPTYCleanup_NonceThreeClientTopology(t *testing.T) {
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("requires tmux in PATH")
	}
	clearSCIONEnv(t)
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TMUX", "")
	dir := t.TempDir()
	socket := filepath.Join(dir, "tmux.sock")
	tmuxCommand := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, tmux, append([]string{"-S", socket}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	_, err = tmuxCommand("-f", "/dev/null", "new-session", "-d", "-s", "scion", "-x", "80", "-y", "24", "exec cat")
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = tmuxCommand("kill-server") })

	adapter := nonceTestAdapter(t, dir)
	dockerBin := filepath.Join(dir, "docker")
	require.NoError(t, os.Symlink(adapter, dockerBin))
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("TW_CLEANUP_TMUX", tmux)
	t.Setenv("TW_CLEANUP_SOCKET", socket)

	nonceA, err := generateAttachNonce()
	require.NoError(t, err)
	nonceB, err := generateAttachNonce()
	require.NoError(t, err)

	// Client A (broker attach A, with nonce A)
	cmdA := exec.Command(tmux, "-S", socket, "attach-session", "-t", "scion")
	cmdA.Env = append(filterSCIONEnv(os.Environ()),
		"TERM=xterm-256color",
		"SCION_ATTACH_NONCE="+nonceA,
		"TW_CLEANUP_TMUX="+tmux,
		"TW_CLEANUP_SOCKET="+socket,
		"PATH="+dir+":"+os.Getenv("PATH"),
	)
	ptmxA, err := pty.Start(cmdA)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = ptmxA.Close()
		if cmdA.ProcessState == nil {
			_ = cmdA.Process.Kill()
		}
		_ = cmdA.Wait()
	})

	// Client B (broker attach B, with nonce B)
	cmdB := exec.Command(tmux, "-S", socket, "attach-session", "-t", "scion")
	cmdB.Env = append(filterSCIONEnv(os.Environ()),
		"TERM=xterm-256color",
		"SCION_ATTACH_NONCE="+nonceB,
		"TW_CLEANUP_TMUX="+tmux,
		"TW_CLEANUP_SOCKET="+socket,
		"PATH="+dir+":"+os.Getenv("PATH"),
	)
	ptmxB, err := pty.Start(cmdB)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = ptmxB.Close()
		if cmdB.ProcessState == nil {
			_ = cmdB.Process.Kill()
		}
		_ = cmdB.Wait()
	})

	// Client C (CLI client, no nonce)
	cmdC := exec.Command(tmux, "-S", socket, "attach-session", "-t", "scion")
	cmdC.Env = append(filterSCIONEnv(os.Environ()), "TERM=xterm-256color")
	ptmxC, err := pty.Start(cmdC)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = ptmxC.Close()
		if cmdC.ProcessState == nil {
			_ = cmdC.Process.Kill()
		}
		_ = cmdC.Wait()
	})

	// Wait for all three clients
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
		if err != nil {
			return false
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		return len(lines) == 3
	}, 5*time.Second, 50*time.Millisecond, "all three clients must be attached")

	pidA := strconv.Itoa(cmdA.Process.Pid)
	pidB := strconv.Itoa(cmdB.Process.Pid)
	pidC := strconv.Itoa(cmdC.Process.Pid)

	// Run cleanup for A's nonce — should kill only A
	cleanupContainerAttach("docker", "test-container", "scion", nonceA)

	// Verify: A is killed (no longer a tmux client)
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
		if err != nil {
			return false
		}
		return !strings.Contains(out, pidA)
	}, 5*time.Second, 50*time.Millisecond, "client A must be killed")

	// Verify: B and C survive (still in client list)
	out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
	require.NoError(t, err)
	require.Contains(t, out, pidB, "client B must survive")
	require.Contains(t, out, pidC, "client C must survive")

	// Verify: exactly 2 clients remain
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Equal(t, 2, len(lines), "exactly 2 clients must remain")
}

// TestPTYCleanup_NonceFailurePaths tests that all failure modes fall back
// gracefully to host-side cleanup.
func TestPTYCleanup_NonceFailurePaths(t *testing.T) {
	clearSCIONEnv(t)

	t.Run("EmptyNonce", func(t *testing.T) {
		cleanupContainerAttach("docker", "any-container", "scion", "")
	})

	t.Run("NonDockerRuntime", func(t *testing.T) {
		cleanupContainerAttach("kubernetes", "any-container", "scion", "some-nonce")
		cleanupContainerAttach("k8s", "any-container", "scion", "some-nonce")
		cleanupContainerAttach("cloudrun-sandbox", "any-container", "scion", "some-nonce")
	})

	t.Run("PIDLookupFails", func(t *testing.T) {
		dir := t.TempDir()
		failAdapter := filepath.Join(dir, "docker")
		require.NoError(t, os.WriteFile(failAdapter, []byte("#!/bin/sh\nexit 1\n"), 0700))
		t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
		cleanupContainerAttach("docker", "any", "scion", "test-nonce-5678")
	})
}

// TestPTYCleanup_NonceFullLifecycle tests the complete attach → cancel →
// cleanupContainerAttach → gracefulShutdownExec flow for StreamPTYHandler.
func TestPTYCleanup_NonceFullLifecycle(t *testing.T) {
	useFastPTYTimings(t)
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("requires tmux in PATH")
	}
	clearSCIONEnv(t)
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TMUX", "")
	dir := t.TempDir()
	socket := filepath.Join(dir, "tmux.sock")
	tmuxCommand := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, tmux, append([]string{"-S", socket}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	_, err = tmuxCommand("-f", "/dev/null", "new-session", "-d", "-s", "scion", "-x", "80", "-y", "24", "exec cat")
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = tmuxCommand("kill-server") })

	panePID, err := tmuxCommand("display-message", "-p", "-t", "scion", "#{pane_pid}")
	require.NoError(t, err)

	adapter := nonceTestAdapter(t, dir)
	dockerBin := filepath.Join(dir, "docker")
	require.NoError(t, os.Symlink(adapter, dockerBin))
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("TW_CLEANUP_TMUX", tmux)
	t.Setenv("TW_CLEANUP_SOCKET", socket)

	brokerConn, hubConn, wscleanup := newWSPair(t)
	defer wscleanup()
	client := &ControlChannelClient{conn: brokerConn, connected: true, streams: make(map[string]*StreamHandler)}

	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			var msg json.RawMessage
			if err := hubConn.ReadJSON(&msg); err != nil {
				return
			}
		}
	}()
	defer func() { _ = hubConn.Close(); <-readerDone }()

	streamID := "nonce-lifecycle-1"
	handler := &StreamHandler{
		streamID: streamID, slug: "fixture",
		dataCh: make(chan []byte, 4), resizeCh: make(chan [2]int, 4),
		closeCh: make(chan struct{}),
	}
	client.streamMu.Lock()
	client.streams[streamID] = handler
	client.streamMu.Unlock()

	bridge := NewStreamPTYHandler(client, handler, "test-container", "docker", "scion", "", 80, 24, nil, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = bridge.Run()
	}()

	// Wait for attach
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_width}x#{client_height}")
		return err == nil && out == "80x24"
	}, 5*time.Second, 20*time.Millisecond)

	// Verify nonce was generated
	require.NotEmpty(t, bridge.attachNonce, "nonce must be generated for docker runtime")

	// Close the stream → triggers cleanup
	payload, err := json.Marshal(wsprotocol.NewStreamCloseMessage(streamID, "browser closed", 0))
	require.NoError(t, err)
	require.NoError(t, client.handleStreamClose(payload))

	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("bridge did not exit")
	}

	// Verify: process reaped
	require.NotNil(t, bridge.cmd.ProcessState, "exec process must be reaped")

	// Verify: tmux client cleaned up (nonce-based cleanup + graceful shutdown)
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
		return err == nil && out == ""
	}, 10*time.Second, 50*time.Millisecond,
		"tmux client must be cleaned up after close")

	// Verify: agent surrogate still alive
	out, err := tmuxCommand("display-message", "-p", "-t", "scion", "#{pane_pid}:#{pane_dead}")
	require.NoError(t, err)
	require.Equal(t, panePID+":0", out, "agent must survive cleanup")
}

// TestPTYCleanup_EmptyRuntimeNonceCleanup is a regression test for the
// empty-runtime cleanup path bug. StreamPTYHandler.Run() previously resolved
// empty runtimeCmd → "docker" in a local variable but passed h.runtimeCmd
// (still empty) to the deferred gracefulShutdownExec. With
// isDockerCompatibleRuntime("") returning false, nonce cleanup was skipped
// entirely for the default Docker case.
//
// This test exercises the most common production path: empty runtimeCmd
// (defaulting to Docker) via StreamPTYHandler. It verifies:
//  1. The nonce IS injected into docker exec args (startDockerExec resolves)
//  2. Cleanup IS called with effective "docker" runtime (not empty string)
//  3. The nonce-owned client IS signaled on cleanup
//  4. A protected peer client survives
func TestPTYCleanup_EmptyRuntimeNonceCleanup(t *testing.T) {
	useFastPTYTimings(t)
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("requires tmux in PATH")
	}
	clearSCIONEnv(t)
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TMUX", "")
	dir := t.TempDir()
	socket := filepath.Join(dir, "tmux.sock")
	tmuxCommand := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, tmux, append([]string{"-S", socket}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	_, err = tmuxCommand("-f", "/dev/null", "new-session", "-d", "-s", "scion", "-x", "80", "-y", "24", "exec cat")
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = tmuxCommand("kill-server") })

	panePID, err := tmuxCommand("display-message", "-p", "-t", "scion", "#{pane_pid}")
	require.NoError(t, err)

	adapter := nonceTestAdapter(t, dir)
	dockerBin := filepath.Join(dir, "docker")
	require.NoError(t, os.Symlink(adapter, dockerBin))
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("TW_CLEANUP_TMUX", tmux)
	t.Setenv("TW_CLEANUP_SOCKET", socket)

	// Start a peer CLI client (no nonce) — must survive browser cleanup
	peerCmd := exec.Command(tmux, "-S", socket, "attach-session", "-t", "scion")
	peerCmd.Env = append(filterSCIONEnv(os.Environ()), "TERM=xterm-256color")
	peerPtmx, err := pty.Start(peerCmd)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = peerPtmx.Close()
		if peerCmd.ProcessState == nil {
			_ = peerCmd.Process.Kill()
		}
		_ = peerCmd.Wait()
	})

	// Wait for peer client to attach
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
		return err == nil && strings.TrimSpace(out) != ""
	}, 5*time.Second, 20*time.Millisecond, "peer client should attach")

	peerPID := strconv.Itoa(peerCmd.Process.Pid)

	brokerConn, hubConn, wscleanup := newWSPair(t)
	defer wscleanup()
	client := &ControlChannelClient{conn: brokerConn, connected: true, streams: make(map[string]*StreamHandler)}

	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			var msg json.RawMessage
			if err := hubConn.ReadJSON(&msg); err != nil {
				return
			}
		}
	}()
	defer func() { _ = hubConn.Close(); <-readerDone }()

	streamID := "empty-runtime-1"
	handler := &StreamHandler{
		streamID: streamID, slug: "fixture",
		dataCh: make(chan []byte, 4), resizeCh: make(chan [2]int, 4),
		closeCh: make(chan struct{}),
	}
	client.streamMu.Lock()
	client.streams[streamID] = handler
	client.streamMu.Unlock()

	// KEY: pass runtimeCmd = "" — the production default path
	bridge := NewStreamPTYHandler(client, handler, "test-container", "", "scion", "", 80, 24, nil, nil)

	// Verify: constructor resolved empty → "docker"
	require.Equal(t, "docker", bridge.runtimeCmd,
		"empty runtimeCmd must be resolved to 'docker' at construction time")

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = bridge.Run()
	}()

	// Wait for browser client to attach (should be 2 clients total: peer + browser)
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
		if err != nil {
			return false
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		return len(lines) == 2
	}, 5*time.Second, 20*time.Millisecond, "browser client should attach (2 total)")

	// Verify: nonce was generated (isDockerCompatibleRuntime("docker") == true)
	require.NotEmpty(t, bridge.attachNonce,
		"nonce must be generated for resolved docker runtime")
	require.Len(t, bridge.attachNonce, 32,
		"nonce must be 32 hex chars")

	// Verify: nonce was injected into exec args
	argsStr := strings.Join(bridge.cmd.Args, " ")
	require.Contains(t, argsStr, "-e SCION_ATTACH_NONCE="+bridge.attachNonce,
		"nonce must be in docker exec args")

	// Close the stream → triggers gracefulShutdownExec → cleanupContainerAttach
	// If the fix is missing, cleanupContainerAttach receives runtimeCmd="" and
	// isDockerCompatibleRuntime("") returns false → cleanup skipped → the browser
	// client survives when it should be killed.
	payload, err := json.Marshal(wsprotocol.NewStreamCloseMessage(streamID, "browser closed", 0))
	require.NoError(t, err)
	require.NoError(t, client.handleStreamClose(payload))

	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("bridge did not exit")
	}

	// Verify: exec process reaped
	require.NotNil(t, bridge.cmd.ProcessState, "exec process must be reaped")

	// Verify: nonce-owned browser client is cleaned up
	// This is the critical assertion — without the fix, the browser client
	// would remain because cleanupContainerAttach bailed on empty runtimeCmd.
	require.Eventually(t, func() bool {
		out, err := tmuxCommand("list-clients", "-t", "scion", "-F", "#{client_pid}")
		if err != nil {
			return false
		}
		lines := strings.TrimSpace(out)
		if lines == "" {
			return false // peer should still be there
		}
		pids := strings.Split(lines, "\n")
		return len(pids) == 1 && pids[0] == peerPID
	}, 10*time.Second, 50*time.Millisecond,
		"nonce-owned browser client must be cleaned up; peer must survive")

	// Verify: peer client survived (process still running)
	err = peerCmd.Process.Signal(syscall.Signal(0))
	require.NoError(t, err, "peer client process must still be running")

	// Verify: agent surrogate still alive
	out, err := tmuxCommand("display-message", "-p", "-t", "scion", "#{pane_pid}:#{pane_dead}")
	require.NoError(t, err)
	require.Equal(t, panePID+":0", out, "agent must survive cleanup")
}

// TestPTYCleanup_NumericValidation tests the validateCleanupIdentifiers function
// that provides defense-in-depth numeric validation for PID and startTime before
// they are interpolated into shell commands. While values are kernel-provided,
// explicit validation closes any theoretical parser edge case at the trust boundary.
func TestPTYCleanup_NumericValidation(t *testing.T) {
	t.Run("ValidInputs", func(t *testing.T) {
		tests := []struct {
			name      string
			pid       string
			startTime string
			wantPID   string
			wantSTime string
		}{
			{"simple", "1234", "567890", "1234", "567890"},
			{"pid_1", "1", "100", "1", "100"},
			{"large_pid", "4194304", "99999999", "4194304", "99999999"},
			{"max_uint64_starttime", "42", "18446744073709551615", "42", "18446744073709551615"},
			{"leading_zeros_normalized", "0042", "00100", "42", "100"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				gotPID, gotSTime, err := validateCleanupIdentifiers(tt.pid, tt.startTime)
				require.NoError(t, err)
				require.Equal(t, tt.wantPID, gotPID, "PID must match canonical form")
				require.Equal(t, tt.wantSTime, gotSTime, "startTime must match canonical form")
			})
		}
	})

	t.Run("InvalidPID", func(t *testing.T) {
		tests := []struct {
			name string
			pid  string
		}{
			// Shell metacharacters
			{"command_substitution_dollar", "$(whoami)"},
			{"command_substitution_backtick", "`id`"},
			{"semicolon_injection", "1; rm -rf /"},
			{"pipe_injection", "1|cat /etc/passwd"},
			{"ampersand_injection", "1&echo pwned"},
			{"newline_injection", "1\necho pwned"},
			{"dollar_brace_expansion", "${IFS}"},
			{"subshell", "(1)"},
			{"redirect", "1>/tmp/x"},

			// Whitespace and signs
			{"leading_space", " 123"},
			{"trailing_space", "123 "},
			{"internal_space", "12 34"},
			{"plus_sign", "+456"},
			{"minus_sign", "-1"},
			{"negative_number", "-100"},

			// Zero PID — kill -TERM 0 sends to entire process group
			{"zero_pid", "0"},
			{"zero_padded", "000"},

			// Non-numeric
			{"alphabetic", "abc"},
			{"hex_prefix", "0x1234"},
			{"octal_prefix", "0o777"},
			{"float", "3.14"},
			{"empty", ""},

			// Overflow
			{"overflow_uint64", "18446744073709551616"}, // max uint64 + 1

			// Quoted strings
			{"double_quoted", `"123"`},
			{"single_quoted", `'123'`},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				_, _, err := validateCleanupIdentifiers(tt.pid, "12345")
				require.Error(t, err, "PID %q must be rejected", tt.pid)
			})
		}
	})

	t.Run("InvalidStartTime", func(t *testing.T) {
		tests := []struct {
			name      string
			startTime string
		}{
			// Shell metacharacters
			{"command_substitution", "$(cmd)"},
			{"semicolon_injection", "1234; evil"},
			{"backtick", "`uname`"},
			{"pipe", "1|2"},

			// Whitespace and signs
			{"leading_space", " 9999"},
			{"trailing_space", "9999 "},
			{"plus_sign", "+9999"},
			{"minus_sign", "-9999"},

			// Non-numeric
			{"alphabetic", "abc"},
			{"empty", ""},
			{"float", "99.99"},
			{"hex", "0xDEAD"},

			// Overflow
			{"overflow_uint64", "18446744073709551616"},

			// Quoted
			{"double_quoted", `"9999"`},
			{"single_quoted", `'9999'`},

			// Adversarial comm field content — if the shell parser
			// (##*) ) in findContainerPIDByNonce extracted the wrong
			// field, startTime could contain ") fake_fields" material.
			// These values must be rejected by the Go-side validation.
			{"comm_injection_paren", ") S 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 12345"},
			{"comm_close_paren_space", "fake) 12345"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				_, _, err := validateCleanupIdentifiers("42", tt.startTime)
				require.Error(t, err, "startTime %q must be rejected", tt.startTime)
			})
		}
	})

	t.Run("ZeroPIDSpecifically", func(t *testing.T) {
		// Zero PID is especially dangerous: kill -TERM 0 sends SIGTERM to
		// every process in the calling process group.
		_, _, err := validateCleanupIdentifiers("0", "12345")
		require.Error(t, err, "PID 0 must be rejected (kill -TERM 0 semantics)")
	})

	t.Run("CanonicalOutputUsed", func(t *testing.T) {
		// Verify that output is FormatUint canonical form, not the raw input.
		// Leading zeros in the raw string must be stripped.
		pid, stime, err := validateCleanupIdentifiers("0042", "00100")
		require.NoError(t, err)
		require.Equal(t, "42", pid, "must use canonical FormatUint, not raw input")
		require.Equal(t, "100", stime, "must use canonical FormatUint, not raw input")
	})
}
