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

package budget

import (
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// validBudget is a mixed-broker budget every table below starts from.
func validBudget() BrokerBudget {
	return BrokerBudget{
		AllocatableCPUMillis: 8000,
		AllocatableMemoryMiB: 16384,
		HeadroomCPUMillis:    1000,
		HeadroomMemoryMiB:    2048,
		AgentDefault:         Charge{CPUMillis: 500, MemoryMiB: 1024},
		Desktops:             ClassCeiling{MaxCount: 4},
	}
}

func TestBrokerBudget_ValidateAndDefaults(t *testing.T) {
	b := validBudget()
	require.NoError(t, b.Validate())
	assert.Equal(t, Charge{CPUMillis: 7000, MemoryMiB: 14336}, b.Usable())
	// The desktop default is the product default when unset.
	assert.Equal(t, DefaultDesktopCharge, b.Default(KindDesktop))
	assert.Equal(t, Charge{CPUMillis: 1000, MemoryMiB: 2048}, DefaultDesktopCharge)
	assert.Equal(t, Charge{CPUMillis: 500, MemoryMiB: 1024}, b.Default(KindAgent))
	// Zero partitions resolve to the usable budget; the count is kept.
	assert.Equal(t, ClassCeiling{MaxCount: 4, MaxCPUMillis: 7000, MaxMemoryMiB: 14336}, b.Ceiling(KindDesktop))
	assert.Equal(t, ClassCeiling{MaxCount: 0, MaxCPUMillis: 7000, MaxMemoryMiB: 14336}, b.Ceiling(KindAgent))

	b.DesktopDefault = Charge{CPUMillis: 2000, MemoryMiB: 4096}
	b.Desktops.MaxCPUMillis = 4000
	require.NoError(t, b.Validate())
	assert.Equal(t, Charge{CPUMillis: 2000, MemoryMiB: 4096}, b.Default(KindDesktop))
	assert.Equal(t, ClassCeiling{MaxCount: 4, MaxCPUMillis: 4000, MaxMemoryMiB: 14336}, b.Ceiling(KindDesktop))
}

func TestBrokerBudget_ValidateFailsClosed(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*BrokerBudget)
	}{
		{"zero allocatable cpu (unknown capacity)", func(b *BrokerBudget) { b.AllocatableCPUMillis = 0 }},
		{"zero allocatable memory (unknown capacity)", func(b *BrokerBudget) { b.AllocatableMemoryMiB = 0 }},
		{"negative allocatable", func(b *BrokerBudget) { b.AllocatableCPUMillis = -1 }},
		{"negative headroom", func(b *BrokerBudget) { b.HeadroomMemoryMiB = -1 }},
		{"headroom consumes all cpu", func(b *BrokerBudget) { b.HeadroomCPUMillis = 8000 }},
		{"headroom exceeds memory", func(b *BrokerBudget) { b.HeadroomMemoryMiB = 20000 }},
		{"missing agent default on a mixed broker", func(b *BrokerBudget) { b.AgentDefault = Charge{} }},
		{"agent default missing memory", func(b *BrokerBudget) { b.AgentDefault.MemoryMiB = 0 }},
		{"negative agent default", func(b *BrokerBudget) { b.AgentDefault.CPUMillis = -500 }},
		{"half-set desktop default", func(b *BrokerBudget) { b.DesktopDefault = Charge{CPUMillis: 1000} }},
		{"desktop default exceeds usable", func(b *BrokerBudget) { b.DesktopDefault = Charge{CPUMillis: 7001, MemoryMiB: 2048} }},
		{"agent default exceeds usable", func(b *BrokerBudget) { b.AgentDefault = Charge{CPUMillis: 500, MemoryMiB: 14337} }},
		{"zero desktop count ceiling", func(b *BrokerBudget) { b.Desktops.MaxCount = 0 }},
		{"negative agent count ceiling", func(b *BrokerBudget) { b.Agents.MaxCount = -1 }},
		{"desktop partition exceeds usable cpu", func(b *BrokerBudget) { b.Desktops.MaxCPUMillis = 7001 }},
		{"agent partition exceeds usable memory", func(b *BrokerBudget) { b.Agents.MaxMemoryMiB = 14337 }},
		{"negative partition", func(b *BrokerBudget) { b.Agents.MaxCPUMillis = -1 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := validBudget()
			tt.mutate(&b)
			err := b.Validate()
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrInvalidBudget), "want ErrInvalidBudget, got %v", err)
			// An invalid budget never yields a charge.
			_, err = b.ChargeFor(KindDesktop, Request{})
			assert.True(t, errors.Is(err, ErrInvalidBudget), "ChargeFor on invalid budget: %v", err)
		})
	}
}

func TestBrokerBudget_ChargeFor(t *testing.T) {
	b := validBudget()
	tests := []struct {
		name string
		kind WorkloadKind
		req  Request
		want Charge
	}{
		{"desktop default", KindDesktop, Request{}, Charge{1000, 2048}},
		{"desktop request below default keeps default", KindDesktop, Request{CPUMillis: 250, MemoryMiB: 512}, Charge{1000, 2048}},
		{"desktop request raises one dimension", KindDesktop, Request{MemoryMiB: 4096}, Charge{1000, 4096}},
		{"desktop request raises both", KindDesktop, Request{CPUMillis: 3000, MemoryMiB: 8192}, Charge{3000, 8192}},
		{"agent default", KindAgent, Request{}, Charge{500, 1024}},
		{"agent request raises cpu only", KindAgent, Request{CPUMillis: 2000, MemoryMiB: 100}, Charge{2000, 1024}},
		{"agent request above usable is still computed", KindAgent, Request{CPUMillis: 9000}, Charge{9000, 1024}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := b.ChargeFor(tt.kind, tt.req)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	_, err := b.ChargeFor(KindAgent, Request{CPUMillis: -1})
	assert.True(t, errors.Is(err, ErrInvalidRequest), "negative cpu: %v", err)
	_, err = b.ChargeFor(KindDesktop, Request{MemoryMiB: -1})
	assert.True(t, errors.Is(err, ErrInvalidRequest), "negative memory: %v", err)
	_, err = b.ChargeFor(WorkloadKind("vm"), Request{})
	assert.True(t, errors.Is(err, ErrInvalidRequest), "unknown kind: %v", err)
}

func TestResourceKey(t *testing.T) {
	key, err := ResourceKey(KindDesktop, "d1")
	require.NoError(t, err)
	assert.Equal(t, "desktop:d1", key)
	key, err = ResourceKey(KindAgent, "d1")
	require.NoError(t, err)
	assert.Equal(t, "agent:d1", key, "the same ID under another kind is a different launch identity")
	assert.Equal(t, "desktop:", ResourceKeyPrefix(KindDesktop))
	assert.Equal(t, "agent:", ResourceKeyPrefix(KindAgent))

	for _, bad := range []struct {
		kind WorkloadKind
		id   string
	}{
		{KindDesktop, ""},
		{KindDesktop, " d1"},
		{KindDesktop, "d:1"},
		{WorkloadKind("vm"), "d1"},
		{WorkloadKind(""), "d1"},
	} {
		_, err := ResourceKey(bad.kind, bad.id)
		assert.True(t, errors.Is(err, ErrInvalidResourceKey), "%q/%q: %v", bad.kind, bad.id, err)
	}

	kind, id, ok := ParseResourceKey("desktop:abc")
	assert.True(t, ok)
	assert.Equal(t, KindDesktop, kind)
	assert.Equal(t, "abc", id)
	for _, bad := range []string{"", "desktop", "desktop:", "vm:abc", "agent:a:b", ":abc", "agent: x"} {
		_, _, ok := ParseResourceKey(bad)
		assert.False(t, ok, "%q should not parse", bad)
	}
}

func TestAddCharge(t *testing.T) {
	sum, ok := AddCharge(1, 2)
	assert.True(t, ok)
	assert.Equal(t, int64(3), sum)
	_, ok = AddCharge(math.MaxInt64, 1)
	assert.False(t, ok)
	_, ok = AddCharge(math.MinInt64, -1)
	assert.False(t, ok)
	sum, ok = AddCharge(math.MaxInt64-1, 1)
	assert.True(t, ok)
	assert.Equal(t, int64(math.MaxInt64), sum)
}

func TestParseCPUMillis(t *testing.T) {
	tests := []struct {
		in   string
		want int64
	}{
		{"", 0}, {"500m", 500}, {"1", 1000}, {"2", 2000}, {"1.5", 1500}, {"0.25", 250},
		{"0.0001", 1}, {"1m", 1}, {"0.5m", 1}, {"  2  ", 2000}, {"1000000m", 1000000},
	}
	for _, tt := range tests {
		got, err := ParseCPUMillis(tt.in)
		require.NoError(t, err, tt.in)
		assert.Equal(t, tt.want, got, tt.in)
	}
	for _, bad := range []string{"-1", "-500m", "abc", "1e3", "m", "1.5.2", "+1", "0x10", "1 cpu", "9999999999999999999"} {
		_, err := ParseCPUMillis(bad)
		assert.True(t, errors.Is(err, ErrInvalidRequest), "%q: %v", bad, err)
	}
}

func TestParseMemoryMiB(t *testing.T) {
	tests := []struct {
		in   string
		want int64
	}{
		{"", 0}, {"2Gi", 2048}, {"1.5Gi", 1536}, {"512Mi", 512}, {"1024Ki", 1}, {"1025Ki", 2},
		{"1Ti", 1 << 20}, {"1Ei", 1 << 40}, {".5Gi", 512}, {"2.Gi", 2048}, {"100M", 96}, {"1G", 954}, {"1k", 1}, {"1K", 1}, {"1", 1}, {"1048576", 1},
		{"1048577", 2}, {"0", 0}, {"2048Mi", 2048}, {"1.5G", 1431},
	}
	for _, tt := range tests {
		got, err := ParseMemoryMiB(tt.in)
		require.NoError(t, err, tt.in)
		assert.Equal(t, tt.want, got, tt.in)
	}
	for _, bad := range []string{"-1Gi", "abc", "Gi", "1e3", "1_000", "1 Gi", "99999999999999999999Gi", "9999999Ei", "1.2.3Gi", "1/2Gi"} {
		_, err := ParseMemoryMiB(bad)
		assert.True(t, errors.Is(err, ErrInvalidRequest), "%q: %v", bad, err)
	}
}

func TestParseQuantity_LengthCap(t *testing.T) {
	long := strings.Repeat("1", MaxQuantityLen+1)
	for _, parse := range []func(string) (int64, error){ParseCPUMillis, ParseMemoryMiB} {
		_, err := parse(long)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrInvalidRequest))
		assert.NotContains(t, err.Error(), long[:10], "over-long input is not echoed")
		// Exactly the cap is still parsed.
		_, err = parse(strings.Repeat("0", MaxQuantityLen-1) + "1")
		require.NoError(t, err)
	}
	// Whitespace counts toward the cap: it is checked before trimming.
	_, err := ParseCPUMillis(strings.Repeat(" ", MaxQuantityLen) + "1")
	assert.True(t, errors.Is(err, ErrInvalidRequest))
}

func TestParseRequest(t *testing.T) {
	req, err := ParseRequest("1.5", "2Gi")
	require.NoError(t, err)
	assert.Equal(t, Request{CPUMillis: 1500, MemoryMiB: 2048}, req)
	req, err = ParseRequest("", "")
	require.NoError(t, err)
	assert.Equal(t, Request{}, req)
	_, err = ParseRequest("x", "1Gi")
	assert.True(t, errors.Is(err, ErrInvalidRequest))
	_, err = ParseRequest("1", "x")
	assert.True(t, errors.Is(err, ErrInvalidRequest))
}
