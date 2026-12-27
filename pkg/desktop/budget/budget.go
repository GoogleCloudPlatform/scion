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

// Package budget is the pure admission-accounting model for a Runtime
// Broker that hosts desktops next to agents (ptone/scion#12807): the
// configured allocatable CPU and memory after host headroom, the per-class
// ceilings, the nominal charge of each workload class and the arithmetic
// that turns a request into the charge the ledger records. It performs no
// I/O; pkg/hub/brokerbudget persists the decisions.
//
// Every number is an integer in a fixed unit: CPU in millicores, memory in
// MiB. The model fails closed: a budget whose usable capacity is not positive
// in both dimensions, or whose workload defaults are not explicit, is invalid
// and admits nothing.
package budget

import (
	"errors"
	"fmt"
	"math"
	"strings"
)

// WorkloadKind names a class of workload that is charged against a broker
// budget. The kind is part of a reservation's resource key so a desktop and
// an agent can never alias each other's ledger rows.
type WorkloadKind string

const (
	// KindDesktop is a desktop allocation (one Linux desktop session).
	KindDesktop WorkloadKind = "desktop"
	// KindAgent is an agent container launched on the broker.
	KindAgent WorkloadKind = "agent"
)

// Valid reports whether k is a known workload kind.
func (k WorkloadKind) Valid() bool {
	return k == KindDesktop || k == KindAgent
}

// resourceKeySep separates the workload kind from the launch identity in a
// ledger resource key.
const resourceKeySep = ":"

// ErrInvalidResourceKey is returned for a resource key that does not have
// the form <kind>:<id> with a known kind and a non-empty id.
var ErrInvalidResourceKey = errors.New("budget: invalid resource key")

// ResourceKey returns the ledger resource key of a workload: the kind and
// its immutable launch identity (desktop ID or agent ID), joined so a retry
// finds the same row and a different kind never does.
func ResourceKey(kind WorkloadKind, id string) (string, error) {
	if !kind.Valid() {
		return "", fmt.Errorf("%w: unknown workload kind %q", ErrInvalidResourceKey, kind)
	}
	if id == "" || strings.TrimSpace(id) != id {
		return "", fmt.Errorf("%w: launch identity %q must be non-empty without surrounding whitespace", ErrInvalidResourceKey, id)
	}
	if strings.Contains(id, resourceKeySep) {
		return "", fmt.Errorf("%w: launch identity %q must not contain %q", ErrInvalidResourceKey, id, resourceKeySep)
	}
	return string(kind) + resourceKeySep + id, nil
}

// ResourceKeyPrefix returns the prefix every resource key of kind shares,
// for class-wide ledger aggregates.
func ResourceKeyPrefix(kind WorkloadKind) string {
	return string(kind) + resourceKeySep
}

// ParseResourceKey splits a ledger resource key into its kind and launch
// identity. ok is false for any key ResourceKey would not have produced.
func ParseResourceKey(key string) (kind WorkloadKind, id string, ok bool) {
	k, rest, found := strings.Cut(key, resourceKeySep)
	if !found {
		return "", "", false
	}
	kind = WorkloadKind(k)
	if !kind.Valid() || rest == "" || strings.Contains(rest, resourceKeySep) || strings.TrimSpace(rest) != rest {
		return "", "", false
	}
	return kind, rest, true
}

// Charge is an admitted or requested amount in both budget dimensions.
type Charge struct {
	CPUMillis int64
	MemoryMiB int64
}

// DefaultDesktopCharge is the initial Linux desktop reservation for
// admission accounting: 1 vCPU and 2 GiB (design "#12807 · admission and
// drain"). It is a starting point without a measured throughput guarantee,
// and a BrokerBudget may configure another positive value.
var DefaultDesktopCharge = Charge{CPUMillis: 1000, MemoryMiB: 2048}

// IsZero reports whether both dimensions are zero (unset).
func (c Charge) IsZero() bool { return c.CPUMillis == 0 && c.MemoryMiB == 0 }

// Validate requires both dimensions to be positive.
func (c Charge) Validate() error {
	if c.CPUMillis <= 0 {
		return fmt.Errorf("%w: cpu_millis %d must be positive", ErrInvalidBudget, c.CPUMillis)
	}
	if c.MemoryMiB <= 0 {
		return fmt.Errorf("%w: memory_mib %d must be positive", ErrInvalidBudget, c.MemoryMiB)
	}
	return nil
}

// Max returns the dimension-wise maximum of c and o.
func (c Charge) Max(o Charge) Charge {
	return Charge{CPUMillis: max(c.CPUMillis, o.CPUMillis), MemoryMiB: max(c.MemoryMiB, o.MemoryMiB)}
}

// Request is an explicit per-launch resource request. Zero in a dimension
// means unspecified (the class default applies); a negative value is
// invalid. ParseRequest builds one from the free-form quantity strings of an
// agent ResourceSpec.
type Request struct {
	CPUMillis int64
	MemoryMiB int64
}

// ErrInvalidRequest is returned for a request with a negative dimension.
var ErrInvalidRequest = errors.New("budget: invalid resource request")

// Validate rejects negative dimensions.
func (r Request) Validate() error {
	if r.CPUMillis < 0 {
		return fmt.Errorf("%w: cpu_millis %d is negative", ErrInvalidRequest, r.CPUMillis)
	}
	if r.MemoryMiB < 0 {
		return fmt.Errorf("%w: memory_mib %d is negative", ErrInvalidRequest, r.MemoryMiB)
	}
	return nil
}

// ClassCeiling bounds one workload class within the shared budget: a count
// ceiling and an explicit sibling partition of each dimension. A zero
// partition means the class may use the whole usable budget; it is bounded
// by the shared pool, never unlimited. A positive partition must fit the
// usable budget.
type ClassCeiling struct {
	// MaxCount caps concurrently charged workloads of the class. It must be
	// positive for desktops. For agents zero means the class count is
	// governed only by the legacy max_agents_per_broker limit.
	MaxCount int64
	// MaxCPUMillis is the class's share of usable CPU (0 = whole budget).
	MaxCPUMillis int64
	// MaxMemoryMiB is the class's share of usable memory (0 = whole budget).
	MaxMemoryMiB int64
}

// ErrInvalidBudget is returned by BrokerBudget.Validate for any budget that
// must not admit work.
var ErrInvalidBudget = errors.New("budget: invalid broker budget")

// BrokerBudget is the configured shared CPU and memory budget of one Runtime
// Broker that hosts desktops (a mixed broker). A broker without one keeps
// legacy agent-only behavior: count-only quota, and no desktop placement.
type BrokerBudget struct {
	// AllocatableCPUMillis and AllocatableMemoryMiB are the host capacity
	// made available to Scion workloads, before headroom.
	AllocatableCPUMillis int64
	AllocatableMemoryMiB int64
	// HeadroomCPUMillis and HeadroomMemoryMiB are withheld from the
	// allocatable capacity for the host itself. They may be zero.
	HeadroomCPUMillis int64
	HeadroomMemoryMiB int64
	// DesktopDefault is the charge of a desktop whose request does not
	// exceed it. Zero in both dimensions means DefaultDesktopCharge; it
	// must otherwise be positive in both.
	DesktopDefault Charge
	// AgentDefault is the charge of an agent whose request does not exceed
	// it. A mixed broker must set it positive in both dimensions: an agent
	// with no known charge would be unaccounted, which blocks shared
	// placement.
	AgentDefault Charge
	// Desktops and Agents are the per-class ceilings.
	Desktops ClassCeiling
	Agents   ClassCeiling
}

// Usable returns the capacity after headroom in each dimension. It may be
// non-positive for an invalid budget.
func (b BrokerBudget) Usable() Charge {
	return Charge{
		CPUMillis: b.AllocatableCPUMillis - b.HeadroomCPUMillis,
		MemoryMiB: b.AllocatableMemoryMiB - b.HeadroomMemoryMiB,
	}
}

// Validate reports why the budget must not admit any work, or nil. It
// requires positive allocatable capacity and usable capacity after a
// non-negative headroom in both dimensions, explicit positive workload
// defaults that fit the usable capacity, a positive desktop count ceiling
// and class partitions that fit the usable capacity.
func (b BrokerBudget) Validate() error {
	if b.AllocatableCPUMillis <= 0 || b.AllocatableMemoryMiB <= 0 {
		return fmt.Errorf("%w: allocatable capacity must be positive in both dimensions (cpu_millis=%d, memory_mib=%d)",
			ErrInvalidBudget, b.AllocatableCPUMillis, b.AllocatableMemoryMiB)
	}
	if b.HeadroomCPUMillis < 0 || b.HeadroomMemoryMiB < 0 {
		return fmt.Errorf("%w: headroom must not be negative (cpu_millis=%d, memory_mib=%d)",
			ErrInvalidBudget, b.HeadroomCPUMillis, b.HeadroomMemoryMiB)
	}
	usable := b.Usable()
	if usable.CPUMillis <= 0 || usable.MemoryMiB <= 0 {
		return fmt.Errorf("%w: no usable capacity after headroom (cpu_millis=%d, memory_mib=%d)",
			ErrInvalidBudget, usable.CPUMillis, usable.MemoryMiB)
	}
	for _, class := range []struct {
		kind    WorkloadKind
		def     Charge
		ceiling ClassCeiling
	}{
		{KindDesktop, b.Default(KindDesktop), b.Desktops},
		{KindAgent, b.Default(KindAgent), b.Agents},
	} {
		if err := class.def.Validate(); err != nil {
			return fmt.Errorf("%s default: %w", class.kind, err)
		}
		if class.def.CPUMillis > usable.CPUMillis || class.def.MemoryMiB > usable.MemoryMiB {
			return fmt.Errorf("%w: %s default %+v exceeds usable capacity %+v", ErrInvalidBudget, class.kind, class.def, usable)
		}
		if class.ceiling.MaxCount < 0 || class.ceiling.MaxCPUMillis < 0 || class.ceiling.MaxMemoryMiB < 0 {
			return fmt.Errorf("%w: %s ceiling must not be negative (%+v)", ErrInvalidBudget, class.kind, class.ceiling)
		}
		if class.ceiling.MaxCPUMillis > usable.CPUMillis || class.ceiling.MaxMemoryMiB > usable.MemoryMiB {
			return fmt.Errorf("%w: %s partition %+v exceeds usable capacity %+v", ErrInvalidBudget, class.kind, class.ceiling, usable)
		}
	}
	if b.Desktops.MaxCount <= 0 {
		return fmt.Errorf("%w: desktops.max_count must be positive", ErrInvalidBudget)
	}
	return nil
}

// Default returns the class default charge: DesktopDefault (or
// DefaultDesktopCharge when unset) for desktops, AgentDefault for agents.
func (b BrokerBudget) Default(kind WorkloadKind) Charge {
	switch kind {
	case KindDesktop:
		if b.DesktopDefault.IsZero() {
			return DefaultDesktopCharge
		}
		return b.DesktopDefault
	case KindAgent:
		return b.AgentDefault
	default:
		return Charge{}
	}
}

// Ceiling returns the class ceiling with zero partitions resolved to the
// usable budget, so callers compare against concrete bounds.
func (b BrokerBudget) Ceiling(kind WorkloadKind) ClassCeiling {
	var c ClassCeiling
	switch kind {
	case KindDesktop:
		c = b.Desktops
	case KindAgent:
		c = b.Agents
	}
	usable := b.Usable()
	if c.MaxCPUMillis == 0 {
		c.MaxCPUMillis = usable.CPUMillis
	}
	if c.MaxMemoryMiB == 0 {
		c.MaxMemoryMiB = usable.MemoryMiB
	}
	return c
}

// ChargeFor returns the charge recorded for a workload of kind with the
// given request: in each dimension the larger of the class default and the
// valid requested amount. There is no overcommit and no discount below the
// default. An invalid kind, an invalid budget or a negative request is an
// error; the request is not checked against capacity here.
func (b BrokerBudget) ChargeFor(kind WorkloadKind, req Request) (Charge, error) {
	if !kind.Valid() {
		return Charge{}, fmt.Errorf("%w: unknown workload kind %q", ErrInvalidRequest, kind)
	}
	if err := b.Validate(); err != nil {
		return Charge{}, err
	}
	if err := req.Validate(); err != nil {
		return Charge{}, err
	}
	return b.Default(kind).Max(Charge{CPUMillis: req.CPUMillis, MemoryMiB: req.MemoryMiB}), nil
}

// AddCharge returns a+b, or false when the sum overflows int64. Ledger
// capacity checks use it so a corrupt or hostile amount can never wrap
// around into apparent headroom.
func AddCharge(a, b int64) (int64, bool) {
	if b > 0 && a > math.MaxInt64-b {
		return 0, false
	}
	if b < 0 && a < math.MinInt64-b {
		return 0, false
	}
	return a + b, true
}
