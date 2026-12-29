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

package relay_test

import (
	"context"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay/relaytest"
)

func desktopPrincipal(incarnation string) relay.Principal {
	return relay.Principal{Kind: registry.PrincipalDesktop, ID: "alloc-1", ProjectID: project,
		ExecScope: "desk-1", Incarnation: incarnation}
}

func TestAdmitDesktopIncarnation(t *testing.T) {
	if _, err := relay.AdmitDesktopIncarnation("7", "7"); err != nil {
		t.Fatalf("matching incarnation: %v", err)
	}
	if _, err := relay.AdmitDesktopIncarnation("7", "6"); !relay.IsSupersededIncarnation(err) {
		t.Fatalf("stale incarnation err = %v, want 4409", err)
	}
	if _, err := relay.AdmitDesktopIncarnation("7", ""); err == nil {
		t.Fatal("a Hello without an incarnation must be refused, there is no fallback")
	}
	if _, err := relay.AdmitDesktopIncarnation("", "7"); err == nil {
		t.Fatal("a principal without an authoritative incarnation must be refused")
	}
}

// A desktop principal is admitted only at the exact incarnation the Hub
// supplies, is keyed by allocation, and a newer connection fences the older
// one by epoch.
func TestAdmitDesktopPrincipal(t *testing.T) {
	w := relaytest.NewWorld(t)
	n := w.StartNode("relay-a", nil)
	w.SetPrincipal("d", desktopPrincipal("7"))
	_, wel := n.MustDial("d", relaytest.DesktopHello("alloc-1", "7"), conduit.Config{})
	if wel.GetConnectionEpoch() != 1 || wel.GetEndpointIncarnation() != "7" {
		t.Fatalf("welcome = %v", wel)
	}
	rec := w.Sessions(registry.PrincipalDesktop, "alloc-1").Sessions[0].Session
	if rec.ExecScope != "desk-1" || rec.ProjectID != project || rec.EndpointIncarnation != "7" {
		t.Fatalf("row = %+v", rec)
	}
	_, wel = n.MustDial("d", relaytest.DesktopHello("alloc-1", "7"), conduit.Config{})
	if wel.GetConnectionEpoch() != 2 {
		t.Fatalf("replacement epoch = %d, want 2", wel.GetConnectionEpoch())
	}

	// Wrong incarnation: 4409 and no row or epoch consumed.
	_, _, err := n.Dial(context.Background(), "d", relaytest.DesktopHello("alloc-1", "6"), conduit.Config{})
	assertClose(t, err, relay.CloseSupersededIncarnation, relay.ReasonSupersededIncarnation)
	_, _, err = n.Dial(context.Background(), "d", relaytest.DesktopHello("alloc-1", ""), conduit.Config{})
	assertClose(t, err, conduit.CloseProtocolError, relay.ReasonBadHello)
	if ps := w.Sessions(registry.PrincipalDesktop, "alloc-1"); ps.CurrentEpoch != 2 {
		t.Fatalf("refusals consumed an epoch: %d", ps.CurrentEpoch)
	}
}

// NotifyGrantKeysChanged is an explicit non-goal for desktop guests in S2:
// they hold no grant, so there is nothing for a rotated key to invalidate
// until the capture slice issues one.
func TestNotifyGrantKeysChangedSkipsDesktopGuests(t *testing.T) {
	w := relaytest.NewWorld(t)
	n := w.StartNode("relay-a", nil)
	w.SetPrincipal("d", desktopPrincipal("7"))
	hello := relaytest.DesktopHello("alloc-1", "7")
	hello.Capabilities.Features = []string{conduit.FeatureStreamRenewal}
	n.MustDial("d", hello, conduit.Config{})
	if got := n.Relay.NotifyGrantKeysChanged(); got != 0 {
		t.Fatalf("NotifyGrantKeysChanged reached %d desktop sessions, want 0", got)
	}
}
