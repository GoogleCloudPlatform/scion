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

//go:build unix

package hub

import (
	"context"
	"errors"
	"fmt"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agentkeys"
)

// startFullBacklogListener opens a TCP listener on loopback with backlog=1,
// never calls Accept, and fills the kernel accept queue so any subsequent TCP
// dial hangs until its own dial timeout expires.
func startFullBacklogListener(t *testing.T) string {
	t.Helper()

	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("syscall.Socket: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Close(fd) })

	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}, Port: 0}); err != nil {
		t.Fatalf("syscall.Bind: %v", err)
	}
	if err := syscall.Listen(fd, 1); err != nil {
		t.Fatalf("syscall.Listen: %v", err)
	}
	lsa, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatalf("syscall.Getsockname: %v", err)
	}
	addr := fmt.Sprintf("127.0.0.1:%d", lsa.(*syscall.SockaddrInet4).Port)

	var fillers []net.Conn
	t.Cleanup(func() {
		for _, c := range fillers {
			_ = c.Close()
		}
	})

	const maxFill = 64
	stalled := false
	for i := 0; i < maxFill; i++ {
		c, dialErr := (&net.Dialer{Timeout: 200 * time.Millisecond}).DialContext(context.Background(), "tcp", addr)
		if dialErr != nil {
			var ne net.Error
			if !errors.As(dialErr, &ne) || !ne.Timeout() {
				t.Skipf("kernel aborted overflowed accept queue instead of stalling (%v); cannot exercise TCP dial timeout", dialErr)
			}
			stalled = true
			break
		}
		fillers = append(fillers, c)
	}
	if !stalled {
		t.Fatalf("accept queue on %s did not stall dials after %d connections", addr, maxFill)
	}
	return addr
}

// TestHTTPRuntimeBrokerClient_ExecuteKeys_DialTimeoutFailsFast pins
// ptone/scion#3051: when a broker's HTTP endpoint never accepts connections,
// ExecuteKeys must fail fast via keysClient's dedicated 5s dial timeout and
// classify as agentkeys.ErrNotDispatched / OutcomeKeysUnavailable rather than
// waiting out the 30s default dial timeout or the caller's longer context.
func TestHTTPRuntimeBrokerClient_ExecuteKeys_DialTimeoutFailsFast(t *testing.T) {
	addr := startFullBacklogListener(t)

	// Bound the caller context well above the 5s keys dial timeout and well
	// below http.DefaultTransport's 30s dial timeout: without the fix, ctx
	// expires at 15s and the assertion below fails.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	client := NewHTTPRuntimeBrokerClient()
	start := time.Now()
	_, err := client.ExecuteKeys(ctx, tid("broker-1"), "http://"+addr, "test-agent", agentkeys.BrokerRequest{
		OperationID:   "op-1",
		ExecuteBefore: time.Now().Add(time.Minute),
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected ExecuteKeys to fail when broker endpoint never accepts connections")
	}
	if ctx.Err() != nil {
		t.Fatalf("ExecuteKeys waited until caller context expired (%v) instead of failing fast on keysClient dial timeout: %v", elapsed, err)
	}
	if elapsed >= 12*time.Second {
		t.Fatalf("ExecuteKeys took %v, want dial timeout well under 12s", elapsed)
	}
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("expected a net.Error timeout from keysClient dialer, got %v", err)
	}
	if !errors.Is(err, agentkeys.ErrNotDispatched) {
		t.Fatalf("expected agentkeys.ErrNotDispatched, got %v", err)
	}
	if got := agentkeys.ClassifyDispatchError(err); got != agentkeys.OutcomeKeysUnavailable {
		t.Fatalf("ClassifyDispatchError = %q, want %q", got, agentkeys.OutcomeKeysUnavailable)
	}
}
