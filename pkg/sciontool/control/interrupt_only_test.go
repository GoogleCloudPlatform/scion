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

package control

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/statusrelay"
)

func TestDeliverRoute_InterruptOnlyAndCancelStatusRelay(t *testing.T) {
	var (
		sockPath string
		conn     *net.UnixConn
	)
	if runtime.GOOS != "windows" {
		sockPath = filepath.Join(t.TempDir(), "status-relay.sock")
		var err error
		conn, err = net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sockPath, Net: "unixgram"})
		if err != nil {
			t.Fatalf("ListenUnixgram: %v", err)
		}
		defer func() { _ = conn.Close() }()
	}

	ft := &fakeTmux{}
	now := time.Unix(1700000000, 0)
	h := New(Options{
		KickTokenRefresh: func() {},
		Deliver: &DeliverOptions{
			Runner:                ft,
			Now:                   func() time.Time { return now },
			StatusRelaySocketPath: sockPath,
		},
	})

	reqBody := agentcontrol.DeliverRequest{
		V:                 agentcontrol.DeliverVersion,
		DeliveryID:        "int-only-1",
		BrokerID:          "broker-1",
		Op:                agentcontrol.OpInterruptOnly,
		InterruptKeys:     []string{"Escape", "C-c"},
		DeadlineMS:        5000,
		NotAfterUnixMS:    now.Add(10 * time.Second).UnixMilli(),
		CancelStatusRelay: true,
	}
	raw, err := json.Marshal(reqBody)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	httpReq := httptest.NewRequest(http.MethodPost, Prefix+RouteDeliverMessage, bytes.NewReader(raw))
	httpReq.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httpReq)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	var resp agentcontrol.DeliverResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Outcome != agentcontrol.OutcomeDelivered || resp.Stage != agentcontrol.StageInterrupt {
		t.Fatalf("unexpected response: %+v", resp)
	}

	wantCalls := [][]string{
		targetCheckArgv,
		tmuxdeliver.ExitModeArgv(),
		tmuxdeliver.SendKeyArgv("Escape"),
		tmuxdeliver.SendKeyArgv("C-c"),
	}
	ft.mu.Lock()
	gotCalls := ft.calls
	ft.mu.Unlock()
	if !reflect.DeepEqual(gotCalls, wantCalls) {
		t.Fatalf("tmux calls mismatch:\ngot:  %#v\nwant: %#v", gotCalls, wantCalls)
	}

	// Verify statusrelay received KindCancel with ActivityIdle (Unix datagram
	// sockets are not supported on Windows).
	if conn != nil {
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		buf := make([]byte, 4096)
		n, err := conn.Read(buf)
		if err != nil {
			t.Fatalf("expected statusrelay cancel datagram, got err: %v", err)
		}
		var msg statusrelay.Message
		if err := json.Unmarshal(buf[:n], &msg); err != nil {
			t.Fatalf("unmarshal statusrelay message: %v", err)
		}
		if msg.Kind != statusrelay.KindCancel || msg.Activity != state.ActivityIdle {
			t.Fatalf("statusrelay message = %+v, want KindCancel/idle", msg)
		}
	}
}
