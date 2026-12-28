// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package target

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit/grant"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

const desktopAlloc = "alloc-1"

func desktopClaims() grant.Claims {
	c := agentClaims(5)
	c.Target = grant.Target{Kind: grant.TargetKindDesktop, ID: desktopAlloc, EndpointIncarnation: "dinc-1", SessionID: "sess-d", ConnectionEpoch: 5}
	return c
}

// TestVerifyStreamOpenDesktopFailsClosed: until a pinned desktop stream
// kind exists, a desktop target accepts no stream, whatever the grant says,
// and no grant crosses between desktop and agent/broker targets, even when
// the ids collide.
func TestVerifyStreamOpenDesktopFailsClosed(t *testing.T) {
	tcp := map[string]string{grant.ParamHost: "127.0.0.1", grant.ParamPort: "8080"}
	desktopIdent := Identity{Kind: grant.TargetKindDesktop, ID: desktopAlloc, ProjectID: project, Incarnation: "dinc-1"}
	// Collisions: an agent and a broker whose id equals the allocation id.
	collidingAgent := agentClaims(5)
	collidingAgent.Target.ID = desktopAlloc
	collidingBroker := brokerClaims(agentID)
	collidingBroker.Target.ID = desktopAlloc
	for _, tc := range []struct {
		name   string
		ident  Identity
		claims grant.Claims
		params map[string]string
		kind   conduitv1.StreamKind
		bind   Binding
		acting Acting
		want   error
	}{
		{name: "valid desktop tcp grant on a desktop target", ident: desktopIdent, claims: desktopClaims(), params: tcp,
			kind: conduitv1.StreamKind_STREAM_KIND_TCP, bind: Binding{"sess-d", 5}, want: ErrDesktopStreamsDisabled},
		{name: "agent grant with a colliding id on a desktop target", ident: desktopIdent, claims: collidingAgent, params: tcp,
			kind: conduitv1.StreamKind_STREAM_KIND_TCP, bind: Binding{"sess-a", 5}, want: ErrDesktopStreamsDisabled},
		{name: "desktop grant on an agent target with the same id",
			ident:  Identity{Kind: grant.TargetKindAgent, ID: desktopAlloc, ProjectID: project, Incarnation: "dinc-1"},
			claims: desktopClaims(), params: tcp, kind: conduitv1.StreamKind_STREAM_KIND_TCP, bind: Binding{"sess-d", 5}, want: grant.ErrTarget},
		{name: "desktop grant on a broker target with the same id",
			ident:  Identity{Kind: grant.TargetKindBroker, ID: desktopAlloc, Incarnation: "dinc-1"},
			claims: desktopClaims(), params: map[string]string{grant.ParamAgentID: agentID}, kind: conduitv1.StreamKind_STREAM_KIND_PTY,
			bind: Binding{"sess-d", 5}, acting: Acting{agentID, project}, want: grant.ErrTarget},
		{name: "broker grant with a colliding id on a desktop target", ident: desktopIdent, claims: collidingBroker,
			params: map[string]string{grant.ParamAgentID: agentID}, kind: conduitv1.StreamKind_STREAM_KIND_PTY,
			bind: Binding{"sess-b", 3}, want: ErrDesktopStreamsDisabled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			replay := grant.NewMemoryReplayCache(func() time.Time { return t0 }, 0)
			v := &Verifier{Identity: tc.ident, Keys: f.keys, Replay: replay, Issuer: "scion-hub", Now: func() time.Time { return t0 }}
			open := f.open(t, tc.claims, tc.kind, tc.params)
			_, err := v.VerifyStreamOpen(context.Background(), tc.bind, open, tc.acting)
			if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("VerifyStreamOpen = %v, want %v", err, tc.want)
			}
			if replay.Len() != 0 {
				t.Fatalf("a refused grant consumed its jti (replay cache len %d)", replay.Len())
			}
		})
	}
}
