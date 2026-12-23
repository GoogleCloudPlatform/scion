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

package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/statusrelay"
)

func TestDeliverCommand_InterruptOnly(t *testing.T) {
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

	var calls [][]string
	prevRunner := deliverRunnerFn
	prevCap := deliverCapabilitiesFlag
	prevIntOnly := deliverInterruptOnly
	prevCancel := deliverCancelStatusRelay
	prevKeys := deliverInterruptKeys
	prevSock := deliverStatusRelaySockPath
	prevSpec := deliverSpecJSON

	deliverRunnerFn = func() tmuxdeliver.Runner {
		return tmuxdeliver.RunnerFunc(func(_ context.Context, argv []string, _ io.Reader) (string, error) {
			calls = append(calls, append([]string(nil), argv...))
			return "", nil
		})
	}
	deliverCapabilitiesFlag = false
	deliverInterruptOnly = true
	deliverCancelStatusRelay = true
	deliverInterruptKeys = []string{"Escape", "C-c"}
	deliverStatusRelaySockPath = sockPath
	deliverSpecJSON = ""

	t.Cleanup(func() {
		deliverRunnerFn = prevRunner
		deliverCapabilitiesFlag = prevCap
		deliverInterruptOnly = prevIntOnly
		deliverCancelStatusRelay = prevCancel
		deliverInterruptKeys = prevKeys
		deliverStatusRelaySockPath = prevSock
		deliverSpecJSON = prevSpec
	})

	var out bytes.Buffer
	deliverCmd.SetOut(&out)
	deliverCmd.SetIn(strings.NewReader(""))
	deliverCmd.SetContext(context.Background())
	t.Cleanup(func() {
		deliverCmd.SetOut(nil)
		deliverCmd.SetIn(nil)
	})

	if err := runDeliver(deliverCmd, nil); err != nil {
		t.Fatalf("runDeliver failed: %v", err)
	}

	var res tmuxdeliver.Result
	if err := json.Unmarshal([]byte(strings.TrimSpace(out.String())), &res); err != nil {
		t.Fatalf("decode result %q: %v", out.String(), err)
	}
	if res.Outcome != tmuxdeliver.OutcomeDelivered || res.Stage != "interrupt" {
		t.Fatalf("unexpected result: %+v", res)
	}

	wantCalls := [][]string{
		tmuxdeliver.ExitModeArgv(),
		tmuxdeliver.SendKeyArgv("Escape"),
		tmuxdeliver.SendKeyArgv("C-c"),
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("tmux calls mismatch:\ngot:  %#v\nwant: %#v", calls, wantCalls)
	}

	if conn != nil {
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		buf := make([]byte, 4096)
		n, err := conn.Read(buf)
		if err != nil {
			t.Fatalf("expected statusrelay cancel datagram: %v", err)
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
