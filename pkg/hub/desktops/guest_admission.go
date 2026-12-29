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

package desktops

import (
	"errors"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Guest admission errors.
var (
	ErrBootstrapNotRedeemable = errors.New("no live pending launch matches this bootstrap")
	ErrBootstrapConsumed      = errors.New("the single-use bootstrap was already redeemed")
	ErrStaleEpoch             = errors.New("connection epoch is not the current one for this launch")
)

// LaunchIdentity is the identity a guest connection binds to. It is the same
// tuple the provider report and the durable launch use, so the provider and
// guest observations join on one record. Epoch names one connection.
type LaunchIdentity struct {
	ProjectID    string
	DesktopID    string
	AllocationID string
	Incarnation  int64
	OperationID  string
	Epoch        int64
}

type launchKey struct {
	project, desktop, allocation, operation string
	incarnation                             int64
}

func (i LaunchIdentity) key() launchKey {
	return launchKey{i.ProjectID, i.DesktopID, i.AllocationID, i.OperationID, i.Incarnation}
}

func (i LaunchIdentity) matches(d *store.Desktop) bool {
	return d.ProjectID == i.ProjectID && d.ID == i.DesktopID && d.AllocationID == i.AllocationID &&
		d.Incarnation == i.Incarnation && d.OperationID == i.OperationID
}

type guestBinding struct {
	epoch     int64
	connected bool
}

// GuestBindings holds the guest connection binding of each launch. It is the
// seam #13141 persists: only the connection binding changes here, never the
// launch row, so provider confirmation and guest redemption are independent
// observations of one durable launch. Transport loss (disconnect or expiry)
// touches only the binding, and only for the epoch that owns it: it never
// stops, replaces or releases anything.
type GuestBindings struct {
	mu       sync.Mutex
	bindings map[launchKey]*guestBinding
	redeemed map[launchKey]bool
}

// NewGuestBindings creates an empty binding table.
func NewGuestBindings() *GuestBindings {
	return &GuestBindings{bindings: map[launchKey]*guestBinding{}, redeemed: map[launchKey]bool{}}
}

// launchLive reports whether d is a live launch that can still be redeemed or
// bound: not deleting, deleted, stopped, lost or failed. Provider confirmation
// (running) deliberately leaves it redeemable.
func launchLive(d *store.Desktop) bool {
	if d.DeletedAt != nil {
		return false
	}
	switch d.Status {
	case store.DesktopStatusProvisioning, store.DesktopStatusRunning, store.DesktopStatusPaused:
		return true
	}
	return false
}

// Redeem consumes the single-use bootstrap for the launch and establishes the
// first connection at id.Epoch. It grants no media rights by itself.
func (g *GuestBindings) Redeem(d *store.Desktop, id LaunchIdentity) error {
	if !id.matches(d) || !launchLive(d) {
		return ErrBootstrapNotRedeemable
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.redeemed[id.key()] {
		return ErrBootstrapConsumed
	}
	g.redeemed[id.key()] = true
	g.bindings[id.key()] = &guestBinding{epoch: id.Epoch, connected: true}
	return nil
}

// Replace establishes a newer authorized connection (through the supported
// fresh authorization path, never a second bootstrap redemption). Only a
// strictly newer epoch takes ownership.
func (g *GuestBindings) Replace(d *store.Desktop, id LaunchIdentity) error {
	if !id.matches(d) || !launchLive(d) {
		return ErrBootstrapNotRedeemable
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	cur, ok := g.bindings[id.key()]
	if !ok || id.Epoch <= cur.epoch {
		return ErrStaleEpoch
	}
	cur.epoch, cur.connected = id.Epoch, true
	return nil
}

// Disconnect records transport loss for the connection at id.Epoch only.
func (g *GuestBindings) Disconnect(id LaunchIdentity) error { return g.drop(id) }

// Expire records the end of the connection's authorization at id.Epoch only.
func (g *GuestBindings) Expire(id LaunchIdentity) error { return g.drop(id) }

func (g *GuestBindings) drop(id LaunchIdentity) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	cur, ok := g.bindings[id.key()]
	if !ok || cur.epoch != id.Epoch {
		return ErrStaleEpoch
	}
	cur.connected = false
	return nil
}

// Renew extends the connection at id.Epoch. A superseded or disconnected
// connection cannot renew.
func (g *GuestBindings) Renew(d *store.Desktop, id LaunchIdentity) error {
	if !id.matches(d) || !launchLive(d) {
		return ErrBootstrapNotRedeemable
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	cur, ok := g.bindings[id.key()]
	if !ok || cur.epoch != id.Epoch || !cur.connected {
		return ErrStaleEpoch
	}
	return nil
}

// Eligible reports whether id's connection may be considered for media: the
// provider must have confirmed this exact workload (running, not quarantined,
// dispatch confirmed) AND this exact epoch must hold the current connected
// binding. Either observation alone is insufficient, in either arrival order.
// Participant and grant checks remain separate.
func (g *GuestBindings) Eligible(d *store.Desktop, id LaunchIdentity) bool {
	if !id.matches(d) || d.DeletedAt != nil || d.Status != store.DesktopStatusRunning ||
		d.Quarantined || d.DispatchState != store.DesktopDispatchConfirmed {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	cur, ok := g.bindings[id.key()]
	return ok && cur.connected && cur.epoch == id.Epoch
}
