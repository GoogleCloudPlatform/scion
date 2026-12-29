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

var desktopIdent = Identity{Kind: grant.TargetKindDesktop, ID: desktopAlloc, ProjectID: project, Incarnation: "dinc-1"}

func watchParams() map[string]string {
	return map[string]string{grant.ParamSource: grant.DesktopWatchSource}
}

func desktopClaims() grant.Claims {
	return grant.Claims{
		Issuer: "scion-hub", Subject: "user:user-1", ProjectID: project,
		Target:    grant.Target{Kind: grant.TargetKindDesktop, ID: desktopAlloc, EndpointIncarnation: "dinc-1", SessionID: "sess-d", ConnectionEpoch: 5},
		Stream:    grant.StreamHeader{Kind: grant.StreamKindDesktopWatch, Params: watchParams()},
		NotBefore: t0, Expiry: t0.Add(30 * time.Second),
		AuthzUntil: t0.Add(time.Minute), AuthzInterval: time.Minute, Via: grant.ViaWatch,
	}
}

// A desktop target accepts exactly one stream: the watch-only view of its
// pinned capture source, on the bound session and epoch, once.
func TestVerifyStreamOpenDesktopWatch(t *testing.T) {
	f := newFixture(t)
	replay := grant.NewMemoryReplayCache(func() time.Time { return t0 }, 0)
	v := &Verifier{Identity: desktopIdent, Keys: f.keys, Replay: replay, Issuer: "scion-hub", Now: func() time.Time { return t0 }}
	open := f.open(t, desktopClaims(), conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH, watchParams())
	c, err := v.VerifyStreamOpen(context.Background(), Binding{"sess-d", 5}, open, Acting{})
	if err != nil {
		t.Fatalf("VerifyStreamOpen = %v", err)
	}
	if c.Stream.Kind != grant.StreamKindDesktopWatch || c.AuthzUntil.IsZero() || c.Via != grant.ViaWatch {
		t.Fatalf("claims = %+v", c)
	}
	// The same grant again, even on the same session: replay.
	if _, err := v.VerifyStreamOpen(context.Background(), Binding{"sess-d", 5}, open, Acting{}); !errors.Is(err, grant.ErrReplay) {
		t.Fatalf("replayed grant = %v, want ErrReplay", err)
	}
}

// TestVerifyStreamOpenDesktopFailsClosed: a desktop target refuses every
// other stream, a structurally complete grant for another session, epoch or
// incarnation, and no grant crosses between desktop and agent/broker
// targets, even when the ids collide. None of these refusals consumes a jti.
func TestVerifyStreamOpenDesktopFailsClosed(t *testing.T) {
	tcp := map[string]string{grant.ParamHost: "127.0.0.1", grant.ParamPort: "8080"}
	// Collisions: an agent and a broker whose id equals the allocation id.
	collidingAgent := agentClaims(5)
	collidingAgent.Target.ID = desktopAlloc
	collidingBroker := brokerClaims(agentID)
	collidingBroker.Target.ID = desktopAlloc
	otherInc := desktopClaims()
	otherInc.Target.EndpointIncarnation = "dinc-0"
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
		{name: "agent tcp grant with a colliding id on a desktop target", ident: desktopIdent, claims: collidingAgent, params: tcp,
			kind: conduitv1.StreamKind_STREAM_KIND_TCP, bind: Binding{"sess-a", 5}, want: ErrDesktopWatchOnly},
		{name: "broker grant with a colliding id on a desktop target", ident: desktopIdent, claims: collidingBroker,
			params: map[string]string{grant.ParamAgentID: agentID}, kind: conduitv1.StreamKind_STREAM_KIND_PTY,
			bind: Binding{"sess-b", 3}, want: ErrDesktopWatchOnly},
		{name: "watch open naming a port", ident: desktopIdent, claims: desktopClaims(),
			params: map[string]string{grant.ParamSource: grant.DesktopWatchSource, grant.ParamPort: "5900"},
			kind:   conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH, bind: Binding{"sess-d", 5}, want: ErrDesktopWatchOnly},
		{name: "watch open naming another source", ident: desktopIdent, claims: desktopClaims(),
			params: map[string]string{grant.ParamSource: "/tmp/other.sock"},
			kind:   conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH, bind: Binding{"sess-d", 5}, want: ErrDesktopWatchOnly},
		{name: "watch grant opened as tcp", ident: desktopIdent, claims: desktopClaims(), params: watchParams(),
			kind: conduitv1.StreamKind_STREAM_KIND_TCP, bind: Binding{"sess-d", 5}, want: ErrDesktopWatchOnly},
		{name: "watch grant replayed on a replacement session", ident: desktopIdent, claims: desktopClaims(), params: watchParams(),
			kind: conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH, bind: Binding{"sess-e", 6}, want: grant.ErrTarget},
		{name: "watch grant for an older epoch", ident: desktopIdent, claims: desktopClaims(), params: watchParams(),
			kind: conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH, bind: Binding{"sess-d", 6}, want: grant.ErrTarget},
		{name: "watch grant for a superseded incarnation", ident: desktopIdent, claims: otherInc, params: watchParams(),
			kind: conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH, bind: Binding{"sess-d", 5}, want: grant.ErrTarget},
		{name: "desktop grant on an agent target with the same id",
			ident:  Identity{Kind: grant.TargetKindAgent, ID: desktopAlloc, ProjectID: project, Incarnation: "dinc-1"},
			claims: desktopClaims(), params: watchParams(), kind: conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH,
			bind: Binding{"sess-d", 5}, want: ErrDesktopWatchOnly},
		{name: "desktop grant on a broker target with the same id",
			ident:  Identity{Kind: grant.TargetKindBroker, ID: desktopAlloc, Incarnation: "dinc-1"},
			claims: desktopClaims(), params: watchParams(), kind: conduitv1.StreamKind_STREAM_KIND_DESKTOP_WATCH,
			bind: Binding{"sess-d", 5}, acting: Acting{agentID, project}, want: ErrDesktopWatchOnly},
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

// The hub cannot sign a grant outside the desktop pairing: a desktop target
// with any other stream, a desktop-watch stream for another target kind,
// other params, another origin or no deadline.
func TestMintRefusesDesktopPairingViolations(t *testing.T) {
	f := newFixture(t)
	tcp := desktopClaims()
	tcp.Stream = grant.StreamHeader{Kind: grant.StreamKindTCP, Params: map[string]string{grant.ParamHost: "127.0.0.1", grant.ParamPort: "5900"}}
	tcp.Via = ""
	agentWatch := agentClaims(5)
	agentWatch.Stream = grant.StreamHeader{Kind: grant.StreamKindDesktopWatch, Params: watchParams()}
	agentWatch.AuthzUntil, agentWatch.AuthzInterval, agentWatch.Via = t0.Add(time.Minute), time.Minute, grant.ViaWatch
	extra := desktopClaims()
	extra.Stream.Params = map[string]string{grant.ParamSource: grant.DesktopWatchSource, grant.ParamHost: "127.0.0.1"}
	tunnel := desktopClaims()
	tunnel.Via = grant.ViaTunnel
	noDeadline := desktopClaims()
	noDeadline.AuthzUntil, noDeadline.AuthzInterval = time.Time{}, 0
	for name, c := range map[string]grant.Claims{
		"desktop tcp": tcp, "agent watch": agentWatch, "extra params": extra, "tunnel origin": tunnel, "no deadline": noDeadline,
	} {
		if _, err := grant.Mint(f.signer, c); err == nil {
			t.Errorf("%s: Mint succeeded", name)
		}
	}
}
