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

package eventbus

import (
	"log/slog"
	"strings"
	"testing"
)

func TestFanOutEventBus_DeclaredSurface(t *testing.T) {
	inproc := NewInProcessEventBus(slog.Default())
	fan := NewFanOutEventBus([]NamedEventBus{
		{Name: InProcessBusName, Bus: inproc},
		{Name: "slack-eu", Surface: "slack", Bus: newStubEventBus()},
		{Name: "discord", Bus: newStubEventBus()},
	}, slog.Default())
	defer func() { _ = fan.Close() }()

	channels := fan.BusChannels()
	if len(channels) != 2 {
		t.Fatalf("expected 2 channels, got %d", len(channels))
	}
	byName := map[string]BusChannel{}
	for _, ch := range channels {
		byName[ch.Name] = ch
	}
	if byName["slack-eu"].Surface != "slack" {
		t.Errorf("slack-eu surface = %q, want %q", byName["slack-eu"].Surface, "slack")
	}
	if byName["discord"].Surface != "" {
		t.Errorf("discord surface = %q, want empty", byName["discord"].Surface)
	}
}

func TestFanOutEventBus_AddAndReplaceSpoke_ValidatesSurface(t *testing.T) {
	inproc := NewInProcessEventBus(slog.Default())
	fan := NewFanOutEventBus([]NamedEventBus{
		{Name: InProcessBusName, Bus: inproc},
	}, slog.Default())
	defer func() { _ = fan.Close() }()

	// Invalid surface rejected on AddSpoke.
	err := fan.AddSpoke(NamedEventBus{
		Name:    "bad-plugin",
		Surface: "carrier-pigeon",
		Bus:     newStubEventBus(),
	})
	if err == nil {
		t.Fatal("AddSpoke with invalid surface: expected error, got nil")
	}
	if !strings.Contains(err.Error(), "invalid surface") {
		t.Errorf("AddSpoke error = %q, want it to contain %q", err.Error(), "invalid surface")
	}
	if fan.HasSpoke("bad-plugin") {
		t.Error("rejected spoke must not be added to fan-out")
	}

	// Valid surface accepted on AddSpoke.
	if err := fan.AddSpoke(NamedEventBus{
		Name:    "slack-eu",
		Surface: "slack",
		Bus:     newStubEventBus(),
	}); err != nil {
		t.Fatalf("AddSpoke with valid surface failed: %v", err)
	}

	// Invalid surface rejected on ReplaceSpoke without removing existing spoke.
	err = fan.ReplaceSpoke("slack-eu", NamedEventBus{
		Name:    "slack-eu",
		Surface: "carrier-pigeon",
		Bus:     newStubEventBus(),
	})
	if err == nil {
		t.Fatal("ReplaceSpoke with invalid surface: expected error, got nil")
	}
	if !strings.Contains(err.Error(), "invalid surface") {
		t.Errorf("ReplaceSpoke error = %q, want it to contain %q", err.Error(), "invalid surface")
	}

	// Valid surface accepted on ReplaceSpoke.
	if err := fan.ReplaceSpoke("slack-eu", NamedEventBus{
		Name:    "slack-eu",
		Surface: "teams",
		Bus:     newStubEventBus(),
	}); err != nil {
		t.Fatalf("ReplaceSpoke with valid surface failed: %v", err)
	}
	for _, ch := range fan.BusChannels() {
		if ch.Name == "slack-eu" && ch.Surface != "teams" {
			t.Errorf("replaced spoke surface = %q, want %q", ch.Surface, "teams")
		}
	}
}
