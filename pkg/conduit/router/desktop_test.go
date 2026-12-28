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
//go:build !no_sqlite

package router_test

import (
	"context"
	"errors"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay/relaytest"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/router"
)

const (
	allocA = "alloc-a"
	allocB = "alloc-b"
	deskD  = "desktop-d"
	incA   = "inc-a"
)

// desktopWorld is a registry with one (never dialed) owner relay and a
// router with no local relay: desktop sessions are admitted by no
// production path yet, so rows are written through the registry directly.
type desktopWorld struct {
	w   *relaytest.World
	rt  *router.Router
	rel registry.RelayInstance
}

func newDesktopWorld(t *testing.T) *desktopWorld {
	t.Helper()
	w := relaytest.NewWorld(t)
	ri := registry.RelayInstance{InstanceID: "relay-d", InternalEndpoint: "http://127.0.0.1:1"}
	gen, err := w.Registry.RegisterRelay(context.Background(), ri)
	if err != nil {
		t.Fatal(err)
	}
	ri.Generation = gen
	n := w.StartNode("relay-a", nil)
	rt, err := router.New(router.Config{Registry: w.Registry, Store: w.Store, Peers: n.Peers, Now: w.Now})
	if err != nil {
		t.Fatal(err)
	}
	return &desktopWorld{w: w, rt: rt, rel: ri}
}

// insert writes rec and returns the connection epoch it was assigned.
func (d *desktopWorld) insert(t *testing.T, rec registry.SessionRecord) int64 {
	t.Helper()
	rec.RelayInstanceID, rec.RelayGeneration = d.rel.InstanceID, d.rel.Generation
	rec.Transport, rec.ConnectedAt, rec.LastSeen = registry.TransportWS, d.w.Now(), d.w.Now()
	epoch, err := d.w.Registry.InsertSessionWithNextEpoch(context.Background(), rec)
	if err != nil {
		t.Fatalf("insert %s %s: %v", rec.PrincipalKind, rec.PrincipalID, err)
	}
	return epoch
}

func desktopRow(session, alloc, desktop, inc string) registry.SessionRecord {
	return registry.SessionRecord{SessionID: session, PrincipalKind: registry.PrincipalDesktop, PrincipalID: alloc,
		ProjectID: project, ExecScope: desktop, EndpointIncarnation: inc}
}

func desktopReq(alloc, desktop, inc string) router.Request {
	return router.Request{Op: router.OpStream, Kind: registry.PrincipalDesktop, ID: alloc,
		Want: registry.Want{ProjectID: project, ExecScope: desktop}, DesktopIncarnation: inc}
}

func (d *desktopWorld) resolve(req router.Request) (router.Resolved, error) {
	return d.rt.Resolve(context.Background(), req, nil)
}

// TestDesktopRoute_RegisterLookupSupersedeRemove: a desktop allocation's
// session is found by (allocation, desktop, project, incarnation), a
// reconnect supersedes the older connection, and removal ends routing.
func TestDesktopRoute_RegisterLookupSupersedeRemove(t *testing.T) {
	d := newDesktopWorld(t)
	first := d.insert(t, desktopRow("s1", allocA, deskD, incA))
	res, err := d.resolve(desktopReq(allocA, deskD, incA))
	if err != nil || res.Record.SessionID != "s1" || res.Record.PrincipalKind != registry.PrincipalDesktop || res.Local {
		t.Fatalf("resolve = %+v, %v; want the desktop session s1, remote", res.Record, err)
	}
	if res.Want.Incarnation != incA || res.Want.ExecScope != deskD || res.Want.ProjectID != project {
		t.Fatalf("resolved want = %+v", res.Want)
	}

	// Reconnect: the newest connection fences the older one.
	second := d.insert(t, desktopRow("s2", allocA, deskD, incA))
	if second <= first {
		t.Fatalf("epochs %d then %d; want strictly increasing", first, second)
	}
	if res, err = d.resolve(desktopReq(allocA, deskD, incA)); err != nil || res.Record.SessionID != "s2" {
		t.Fatalf("after reconnect resolve = %+v, %v; want s2", res.Record, err)
	}
	if res, err = d.rt.Resolve(context.Background(), desktopReq(allocA, deskD, incA), map[string]bool{"s2": true}); !errors.Is(err, router.ErrNoSession) {
		t.Fatalf("excluding the newest session resolved %+v, %v; the superseded s1 must stay fenced", res.Record, err)
	}

	// Removal ends routing; the epoch row forgotten on delete does not
	// resurrect the superseded session.
	for _, id := range []string{"s1", "s2"} {
		if _, err := d.w.Registry.DeleteSessionCAS(context.Background(), id, d.rel.InstanceID, d.rel.Generation); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.resolve(desktopReq(allocA, deskD, incA)); !errors.Is(err, router.ErrNoSession) {
		t.Fatalf("after removal resolve err = %v, want ErrNoSession", err)
	}
	if err := d.w.Registry.ForgetPrincipalEpoch(context.Background(), registry.PrincipalDesktop, allocA); err != nil {
		t.Fatal(err)
	}
}

// TestDesktopRoute_IdentityMustMatch: project, desktop id, allocation id and
// the authoritative incarnation must all match; a transport session id or
// epoch cannot replace the incarnation.
func TestDesktopRoute_IdentityMustMatch(t *testing.T) {
	d := newDesktopWorld(t)
	d.insert(t, desktopRow("s1", allocA, deskD, incA))
	for name, req := range map[string]router.Request{
		"wrong project":                          func() router.Request { r := desktopReq(allocA, deskD, incA); r.Want.ProjectID = "proj-2"; return r }(),
		"wrong desktop":                          desktopReq(allocA, "desktop-x", incA),
		"stale incarnation (replacement launch)": desktopReq(allocA, deskD, "inc-old"),
		"other allocation":                       desktopReq(allocB, deskD, incA),
		"session id as incarnation":              desktopReq(allocA, deskD, "s1"),
	} {
		t.Run(name, func(t *testing.T) {
			if res, err := d.resolve(req); !errors.Is(err, router.ErrNoSession) {
				t.Fatalf("resolved %+v, %v; want ErrNoSession", res.Record, err)
			}
		})
	}
	for name, req := range map[string]router.Request{
		"no incarnation": desktopReq(allocA, deskD, ""),
		"no project":     func() router.Request { r := desktopReq(allocA, deskD, incA); r.Want.ProjectID = ""; return r }(),
		"no desktop id":  desktopReq(allocA, "", incA),
		"any exec scope": func() router.Request {
			r := desktopReq(allocA, "", incA)
			r.Op, r.Want.AnyExecScope = router.OpStatelessRPC, true
			return r
		}(),
		"incarnation in Want": func() router.Request { r := desktopReq(allocA, deskD, incA); r.Want.Incarnation = incA; return r }(),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := d.resolve(req); !errors.Is(err, router.ErrInvalidRequest) {
				t.Fatalf("err = %v, want ErrInvalidRequest", err)
			}
		})
	}
}

// TestDesktopRoute_StaleReplacementAndDelayedForget: a new allocation of the
// same desktop is a different principal, so a superseded allocation can
// neither be reached by the new one's request nor beat it, and a delayed
// forget of the old allocation leaves the new one routable.
func TestDesktopRoute_StaleReplacementAndDelayedForget(t *testing.T) {
	d := newDesktopWorld(t)
	d.insert(t, desktopRow("sa", allocA, deskD, incA))
	d.insert(t, desktopRow("sb", allocB, deskD, "inc-b"))
	if res, err := d.resolve(desktopReq(allocB, deskD, "inc-b")); err != nil || res.Record.SessionID != "sb" {
		t.Fatalf("new allocation = %+v, %v", res.Record, err)
	}
	// The old allocation's late reconnect cannot take over the new one.
	d.insert(t, desktopRow("sa2", allocA, deskD, incA))
	if res, err := d.resolve(desktopReq(allocB, deskD, "inc-b")); err != nil || res.Record.SessionID != "sb" {
		t.Fatalf("after the old allocation reconnected, new allocation = %+v, %v", res.Record, err)
	}
	if res, err := d.resolve(desktopReq(allocB, deskD, incA)); !errors.Is(err, router.ErrNoSession) {
		t.Fatalf("new allocation with the old incarnation resolved %+v, %v", res.Record, err)
	}
	// Delayed forget of the old allocation touches only its own epoch row.
	if err := d.w.Registry.ForgetPrincipalEpoch(context.Background(), registry.PrincipalDesktop, allocA); err != nil {
		t.Fatal(err)
	}
	if res, err := d.resolve(desktopReq(allocB, deskD, "inc-b")); err != nil || res.Record.SessionID != "sb" {
		t.Fatalf("after the old allocation's forget, new allocation = %+v, %v", res.Record, err)
	}
	if _, err := d.resolve(desktopReq(allocA, deskD, incA)); !errors.Is(err, router.ErrNoSession) {
		t.Fatalf("forgotten allocation still resolves: %v", err)
	}
}

// TestCrossKindRouting_NoCrossing: with the same id string in every kind, a
// request resolves only a session of its own kind. A desktop principal
// cannot reach agent/broker/user rows and none of those can reach a desktop
// row.
func TestCrossKindRouting_NoCrossing(t *testing.T) {
	const shared = "same-id"
	d := newDesktopWorld(t)
	d.insert(t, registry.SessionRecord{SessionID: "agent-s", PrincipalKind: registry.PrincipalAgent, PrincipalID: shared,
		ProjectID: project, EndpointIncarnation: "L1", Capabilities: registry.Capabilities{RPC: []string{"exec"}}})
	d.insert(t, registry.SessionRecord{SessionID: "broker-s", PrincipalKind: registry.PrincipalBroker, PrincipalID: shared,
		EndpointIncarnation: "binc"})
	d.insert(t, registry.SessionRecord{SessionID: "user-s", PrincipalKind: registry.PrincipalUser, PrincipalID: shared})
	agent := router.Request{Op: router.OpStream, Kind: registry.PrincipalAgent, ID: shared, Want: registry.Want{ProjectID: project}, Agent: facts}
	broker := router.Request{Op: router.OpStatefulRPC, Kind: registry.PrincipalBroker, ID: shared, BrokerIncarnation: "binc",
		Want: registry.Want{Capability: "exec"}}
	desktop := desktopReq(shared, deskD, incA)

	// Before any desktop session exists, every desktop-shaped request
	// finds nothing even though agent, broker and user rows have its id.
	if res, err := d.resolve(desktop); !errors.Is(err, router.ErrNoSession) {
		t.Fatalf("desktop principal reached %+v, %v through another kind's row", res.Record, err)
	}
	// Desktop row appears under the same id; each request keeps its kind.
	d.insert(t, desktopRow("desk-s", shared, deskD, incA))
	if res, err := d.resolve(desktop); err != nil || res.Record.SessionID != "desk-s" {
		t.Fatalf("desktop = %+v, %v", res.Record, err)
	}
	if res, err := d.resolve(agent); err != nil || res.Record.SessionID != "agent-s" {
		t.Fatalf("agent = %+v, %v; a desktop row must not displace or join the agent's", res.Record, err)
	}
	// Agent facts naming the desktop's incarnation still never reach it.
	agent.Agent.LaunchID = incA
	if res, err := d.resolve(agent); !errors.Is(err, router.ErrNoSession) {
		t.Fatalf("agent request with the desktop incarnation resolved %+v, %v", res.Record, err)
	}
	// A broker request cannot name a desktop row (kind is part of the key).
	if res, err := d.resolve(broker); err == nil && res.Record.PrincipalKind != registry.PrincipalBroker {
		t.Fatalf("broker request resolved a %s row", res.Record.PrincipalKind)
	}
	// Users are never resolved by principal, desktop included.
	user := router.Request{Op: router.OpStream, Kind: registry.PrincipalUser, ID: shared}
	if _, err := d.resolve(user); !errors.Is(err, router.ErrInvalidRequest) {
		t.Fatalf("user request err = %v, want ErrInvalidRequest", err)
	}
	// The registry itself refuses to widen a desktop Want into other kinds.
	if _, err := d.w.Registry.Eligible(context.Background(), registry.PrincipalUser, shared, registry.Want{}, d.w.Now()); !errors.Is(err, registry.ErrNotRoutable) {
		t.Fatalf("Eligible(user) err = %v, want ErrNotRoutable", err)
	}
}
