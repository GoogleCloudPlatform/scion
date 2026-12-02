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

package tunnelclient

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

// TestTunnelClient_RenewalUpdatesStatusDeadline verifies that an inbound
// AuthRefresh{stream_id, deadline_notice} on the user conduit session updates
// the tunnel's authz_deadline in the local state store (read by scion tunnel
// status), while ignoring older, malformed, or unrelated-stream notices.
func TestTunnelClient_RenewalUpdatesStatusDeadline(t *testing.T) {
	initial := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
	renewed := initial.Add(time.Hour)

	type openInfo struct {
		ls       conduit.LocalSession
		streamID uint32
	}
	openedCh := make(chan openInfo, 1)
	releaseStream := make(chan struct{})

	fh := newFakeHub(t)
	fh.set(func() {
		fh.handle = func(c rpcCall) *conduitv1.RpcResponse {
			return openTunnelResp(c, func(st conduit.Stream) {
				openedCh <- openInfo{ls: c.ls, streamID: st.ID()}
				<-releaseStream
				_ = st.Close()
			})
		}
	})

	store := testStore(t)
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()

	cfg := testConfig(fh, newFakeREST(), credSeq(oauth("tok1")))
	cfg.State = store

	ctx, cancel := context.WithCancel(runCtx(t))
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, cfg, stdioReq(pr, &bytes.Buffer{}))
	}()

	var oi openInfo
	select {
	case oi = <-openedCh:
	case err := <-done:
		t.Fatalf("Run exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for tunnel open")
	}

	waitDeadline := func(want time.Time) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			recs, err := store.List()
			if err == nil && len(recs) == 1 && len(recs[0].Tunnels) == 1 && recs[0].Tunnels[0].AuthzDeadline != nil {
				if recs[0].Tunnels[0].AuthzDeadline.Equal(want) {
					return
				}
			}
			time.Sleep(15 * time.Millisecond)
		}
		recs, _ := store.List()
		t.Fatalf("status authz_deadline did not reach %v; records=%+v", want, recs)
	}

	// Initial deadline from POST /v1/tunnels response.
	waitDeadline(initial)

	// Malformed payload, older deadline, and wrong stream ID are ignored.
	if err := oi.ls.RefreshAuth([]byte("not-json"), oi.streamID); err != nil {
		t.Fatal(err)
	}
	if err := oi.ls.RefreshAuth(conduit.EncodeStreamDeadline(initial.Add(-time.Minute)), oi.streamID); err != nil {
		t.Fatal(err)
	}
	if err := oi.ls.RefreshAuth(conduit.EncodeStreamDeadline(renewed.Add(time.Hour)), oi.streamID+2); err != nil {
		t.Fatal(err)
	}

	// Valid renewal moves the reported deadline forward.
	if err := oi.ls.RefreshAuth(conduit.EncodeStreamDeadline(renewed), oi.streamID); err != nil {
		t.Fatal(err)
	}
	waitDeadline(renewed)

	close(releaseStream)
	_ = pw.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Run to finish")
	}
}
