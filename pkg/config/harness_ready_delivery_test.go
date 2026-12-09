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

package config

import (
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
)

func TestHarnessReadyConfig_Validate(t *testing.T) {
	var nilCfg *HarnessReadyConfig
	if err := nilCfg.Validate(); err != nil {
		t.Fatalf("nil config should validate: %v", err)
	}

	valid := map[string]HarnessReadyConfig{
		"empty":                {},
		"delay":                {Strategy: "delay", Settle: "8s"},
		"hook full":            {Strategy: "hook", Settle: "1.5s", Timeout: "90s"},
		"hook zero settle":     {Strategy: "hook", Settle: "0s"},
		"settle at max":        {Settle: "60s"},
		"timeout at min":       {Strategy: "hook", Timeout: "10s"},
		"timeout at max":       {Strategy: "hook", Timeout: "10m"},
		"hook default timeout": {Strategy: "hook"},
	}
	for name, cfg := range valid {
		t.Run("valid/"+name, func(t *testing.T) {
			if err := cfg.Validate(); err != nil {
				t.Fatalf("Validate() = %v, want nil", err)
			}
		})
	}

	invalid := map[string]struct {
		cfg     HarnessReadyConfig
		wantErr string
	}{
		"delay with timeout":         {HarnessReadyConfig{Strategy: "delay", Timeout: "30s"}, "ready.timeout is not allowed"},
		"default strategy + timeout": {HarnessReadyConfig{Timeout: "30s"}, "ready.timeout is not allowed"},
		"settle 61s":                 {HarnessReadyConfig{Settle: "61s"}, "ready.settle must be between"},
		"negative settle":            {HarnessReadyConfig{Settle: "-1s"}, "ready.settle must be between"},
		"unparseable settle":         {HarnessReadyConfig{Settle: "soon"}, "ready.settle: invalid duration"},
		"unknown strategy":           {HarnessReadyConfig{Strategy: "pane"}, "ready.strategy must be"},
		"timeout below min":          {HarnessReadyConfig{Strategy: "hook", Timeout: "9s"}, "ready.timeout must be between"},
		"timeout above max":          {HarnessReadyConfig{Strategy: "hook", Timeout: "11m"}, "ready.timeout must be between"},
	}
	for name, tc := range invalid {
		t.Run("invalid/"+name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate() = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestHarnessDeliveryConfig_Validate(t *testing.T) {
	var nilCfg *HarnessDeliveryConfig
	if err := nilCfg.Validate(); err != nil {
		t.Fatalf("nil config should validate: %v", err)
	}

	valid := map[string]HarnessDeliveryConfig{
		"empty":               {},
		"zero submits":        {ExtraSubmits: intPtr(0)},
		"five submits":        {ExtraSubmits: intPtr(5)},
		"four keys":           {SubmitKeys: []string{"Escape", "Enter", "C-m", "C-j"}},
		"inner dash key":      {SubmitKeys: []string{"M-Enter"}},
		"inner semicolon key": {SubmitKeys: []string{"a;b"}},
		"one-byte key":        {SubmitKeys: []string{"q"}},
		"zero delay":          {ExtraSubmitDelay: "0s"},
		"max delay":           {ExtraSubmitDelay: "5s"},
		"32-byte key":         {SubmitKeys: []string{strings.Repeat("k", 32)}},
		"defaults spelt":      {SubmitKeys: []string{"Enter"}, ExtraSubmits: intPtr(2), ExtraSubmitDelay: "300ms"},
	}
	for name, cfg := range valid {
		t.Run("valid/"+name, func(t *testing.T) {
			if err := cfg.Validate(); err != nil {
				t.Fatalf("Validate() = %v, want nil", err)
			}
		})
	}

	invalid := map[string]struct {
		cfg     HarnessDeliveryConfig
		wantErr string
	}{
		"six submits":            {HarnessDeliveryConfig{ExtraSubmits: intPtr(6)}, "delivery.extra_submits must be between 0 and 5"},
		"negative submits":       {HarnessDeliveryConfig{ExtraSubmits: intPtr(-1)}, "delivery.extra_submits must be between 0 and 5"},
		"five keys":              {HarnessDeliveryConfig{SubmitKeys: []string{"a", "b", "c", "d", "e"}}, "delivery.submit_keys must have 1 to 4 entries"},
		"key with a space":       {HarnessDeliveryConfig{SubmitKeys: []string{"C-m Enter"}}, "must not contain whitespace"},
		"key with a tab":         {HarnessDeliveryConfig{SubmitKeys: []string{"C-m\tx"}}, "must not contain whitespace"},
		"key with control":       {HarnessDeliveryConfig{SubmitKeys: []string{"C-m\x1b"}}, "control characters"},
		"empty key":              {HarnessDeliveryConfig{SubmitKeys: []string{"Enter", ""}}, "delivery.submit_keys[1]"},
		"33-byte key":            {HarnessDeliveryConfig{SubmitKeys: []string{strings.Repeat("k", 33)}}, "1 to 32 bytes"},
		"leading dash key":       {HarnessDeliveryConfig{SubmitKeys: []string{"Enter", "-R"}}, `must not start with "-"`},
		"trailing semicolon key": {HarnessDeliveryConfig{SubmitKeys: []string{"Enter;"}}, `must not end with ";"`},
		"lone semicolon key":     {HarnessDeliveryConfig{SubmitKeys: []string{"Enter", ";"}}, `delivery.submit_keys[1]: key ";" must not end with ";"`},
		"6s delay":               {HarnessDeliveryConfig{ExtraSubmitDelay: "6s"}, "delivery.extra_submit_delay must be between"},
		"negative delay":         {HarnessDeliveryConfig{ExtraSubmitDelay: "-1ms"}, "delivery.extra_submit_delay must be between"},
		"unparseable delay":      {HarnessDeliveryConfig{ExtraSubmitDelay: "fast"}, "invalid duration"},
	}
	for name, tc := range invalid {
		t.Run("invalid/"+name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate() = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestResolvedDelivery_Defaults(t *testing.T) {
	want := DeliverySpec{SubmitKeys: []string{"Enter"}, ExtraSubmits: 2, ExtraSubmitDelay: 300 * time.Millisecond}

	var nilEntry *HarnessConfigEntry
	for name, e := range map[string]*HarnessConfigEntry{
		"nil entry":   nilEntry,
		"nil block":   {Harness: "x"},
		"empty block": {Harness: "x", Delivery: &HarnessDeliveryConfig{}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := e.ResolvedDelivery(); !reflect.DeepEqual(got, want) {
				t.Fatalf("ResolvedDelivery() = %+v, want %+v", got, want)
			}
		})
	}
	if got := DefaultDeliverySpec(); !reflect.DeepEqual(got, want) {
		t.Fatalf("DefaultDeliverySpec() = %+v, want %+v", got, want)
	}
}

func TestResolvedDelivery_ExplicitValues(t *testing.T) {
	e := &HarnessConfigEntry{Harness: "x", Delivery: &HarnessDeliveryConfig{
		SubmitKeys:       []string{"C-m"},
		ExtraSubmits:     intPtr(0),
		ExtraSubmitDelay: "0s",
	}}
	want := DeliverySpec{SubmitKeys: []string{"C-m"}, ExtraSubmits: 0, ExtraSubmitDelay: 0}
	got := e.ResolvedDelivery()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ResolvedDelivery() = %+v, want %+v", got, want)
	}
	// The resolved keys must not alias the config's slice.
	got.SubmitKeys[0] = "mutated"
	if e.Delivery.SubmitKeys[0] != "C-m" {
		t.Fatalf("ResolvedDelivery returned a slice aliasing the config")
	}
}

func TestResolvedDelivery_InvalidFieldFallsBack(t *testing.T) {
	cases := map[string]struct {
		cfg  HarnessDeliveryConfig
		want DeliverySpec
	}{
		"bad keys, good rest": {
			HarnessDeliveryConfig{SubmitKeys: []string{"a b"}, ExtraSubmits: intPtr(1), ExtraSubmitDelay: "1s"},
			DeliverySpec{SubmitKeys: []string{"Enter"}, ExtraSubmits: 1, ExtraSubmitDelay: time.Second},
		},
		"too many keys": {
			HarnessDeliveryConfig{SubmitKeys: []string{"a", "b", "c", "d", "e"}},
			DeliverySpec{SubmitKeys: []string{"Enter"}, ExtraSubmits: 2, ExtraSubmitDelay: 300 * time.Millisecond},
		},
		"bad submits, good rest": {
			HarnessDeliveryConfig{SubmitKeys: []string{"C-m"}, ExtraSubmits: intPtr(9), ExtraSubmitDelay: "0s"},
			DeliverySpec{SubmitKeys: []string{"C-m"}, ExtraSubmits: 2, ExtraSubmitDelay: 0},
		},
		"bad delay, good rest": {
			HarnessDeliveryConfig{SubmitKeys: []string{"C-m"}, ExtraSubmits: intPtr(0), ExtraSubmitDelay: "6s"},
			DeliverySpec{SubmitKeys: []string{"C-m"}, ExtraSubmits: 0, ExtraSubmitDelay: 300 * time.Millisecond},
		},
		"unparseable delay": {
			HarnessDeliveryConfig{ExtraSubmitDelay: "later"},
			DeliverySpec{SubmitKeys: []string{"Enter"}, ExtraSubmits: 2, ExtraSubmitDelay: 300 * time.Millisecond},
		},
		"escape json slash commands enabled": {
			HarnessDeliveryConfig{EscapeJSONSlashCommands: boolPtr(true)},
			DeliverySpec{SubmitKeys: []string{"Enter"}, ExtraSubmits: 2, ExtraSubmitDelay: 300 * time.Millisecond, EscapeJSONSlashCommands: true},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := tc.cfg
			e := &HarnessConfigEntry{Harness: "x", Delivery: &cfg}
			if got := e.ResolvedDelivery(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ResolvedDelivery() = %+v, want %+v", got, tc.want)
			}
		})
	}
	t.Run("antigravity defaults escape json slash commands and hook verify", func(t *testing.T) {
		want := DeliverySpec{
			SubmitKeys:              []string{"Enter"},
			ExtraSubmits:            2,
			ExtraSubmitDelay:        300 * time.Millisecond,
			EscapeJSONSlashCommands: true,
			Verify:                  state.DeliveryVerifyHook,
			VerifyEvents:            []string{state.DeliveryVerifyEventModelStart},
			VerifyTimeout:           state.DefaultDeliveryVerifyTimeout,
			Retries:                 state.DefaultDeliveryRetries,
		}
		for _, e := range []*HarnessConfigEntry{
			{Harness: "antigravity"},
			{Harness: "antigravity", Delivery: &HarnessDeliveryConfig{}},
		} {
			if got := e.ResolvedDelivery(); !reflect.DeepEqual(got, want) {
				t.Fatalf("ResolvedDelivery() = %+v, want %+v", got, want)
			}
		}
		// Explicit false overrides the antigravity default.
		e := &HarnessConfigEntry{Harness: "antigravity", Delivery: &HarnessDeliveryConfig{EscapeJSONSlashCommands: boolPtr(false)}}
		if got := e.ResolvedDelivery(); got.EscapeJSONSlashCommands {
			t.Fatalf("explicit false override failed: got %+v", got)
		}
		// Explicit verify: none disables hook verification.
		eNone := &HarnessConfigEntry{Harness: "antigravity", Delivery: &HarnessDeliveryConfig{Verify: state.DeliveryVerifyNone}}
		if got := eNone.ResolvedDelivery(); got.Verify != "" {
			t.Fatalf("explicit verify=none override failed: got %+v", got)
		}
	})
	t.Run("defaults table resolves claude and antigravity", func(t *testing.T) {
		claude := (&HarnessConfigEntry{Harness: "claude"}).ResolvedDelivery()
		if claude.Verify != state.DeliveryVerifyHook || !reflect.DeepEqual(claude.VerifyEvents, []string{state.DeliveryVerifyEventPromptSubmit}) ||
			claude.EscapeJSONSlashCommands || claude.VerifyTimeout != state.DefaultDeliveryVerifyTimeout || claude.Retries != state.DefaultDeliveryRetries {
			t.Fatalf("claude ResolvedDelivery() = %+v", claude)
		}
		claudeReady := (&HarnessConfigEntry{Harness: "claude"}).ResolvedReady()
		if claudeReady.PanePattern != "" {
			t.Fatalf("claude ResolvedReady().PanePattern = %q, want empty", claudeReady.PanePattern)
		}

		agy := (&HarnessConfigEntry{Harness: "antigravity"}).ResolvedDelivery()
		if agy.Verify != state.DeliveryVerifyHook || !reflect.DeepEqual(agy.VerifyEvents, []string{state.DeliveryVerifyEventModelStart}) ||
			!agy.EscapeJSONSlashCommands || agy.VerifyTimeout != state.DefaultDeliveryVerifyTimeout || agy.Retries != state.DefaultDeliveryRetries {
			t.Fatalf("antigravity ResolvedDelivery() = %+v", agy)
		}
		agyReady := (&HarnessConfigEntry{Harness: "antigravity"}).ResolvedReady()
		if agyReady.PanePattern != AntigravityReadyPanePattern {
			t.Fatalf("antigravity ResolvedReady().PanePattern = %q, want %q", agyReady.PanePattern, AntigravityReadyPanePattern)
		}
		wantAgyDiags := []PaneDiagnostic{
			{
				Code:    AntigravityComposerExtraLinesCode,
				Pattern: AntigravityComposerExtraLinesPattern,
				Clear:   true,
			},
		}
		if !reflect.DeepEqual(agyReady.PaneDiagnostics, wantAgyDiags) {
			t.Fatalf("antigravity ResolvedReady().PaneDiagnostics = %+v, want %+v", agyReady.PaneDiagnostics, wantAgyDiags)
		}
		// Custom pane_pattern overrides default; invalid pane_pattern falls back.
		custom := (&HarnessConfigEntry{Harness: "antigravity", Ready: &HarnessReadyConfig{PanePattern: `^prompt>`}}).ResolvedReady()
		if custom.PanePattern != `^prompt>` {
			t.Fatalf("custom PanePattern = %q, want %q", custom.PanePattern, `^prompt>`)
		}
		if !reflect.DeepEqual(custom.PaneDiagnostics, wantAgyDiags) {
			t.Fatalf("custom PanePattern should preserve default PaneDiagnostics, got %+v", custom.PaneDiagnostics)
		}
		invalid := (&HarnessConfigEntry{Harness: "antigravity", Ready: &HarnessReadyConfig{PanePattern: `[invalid`}}).ResolvedReady()
		if invalid.PanePattern != AntigravityReadyPanePattern {
			t.Fatalf("invalid PanePattern fallback = %q, want %q", invalid.PanePattern, AntigravityReadyPanePattern)
		}
		// Explicit empty pane_diagnostics disables default; invalid falls back.
		disabledDiags := (&HarnessConfigEntry{Harness: "antigravity", Ready: &HarnessReadyConfig{PaneDiagnostics: []PaneDiagnostic{}}}).ResolvedReady()
		if len(disabledDiags.PaneDiagnostics) != 0 {
			t.Fatalf("explicit empty PaneDiagnostics = %+v, want empty", disabledDiags.PaneDiagnostics)
		}
		invalidDiags := (&HarnessConfigEntry{Harness: "antigravity", Ready: &HarnessReadyConfig{PaneDiagnostics: []PaneDiagnostic{{Code: "BAD", Pattern: "x"}}}}).ResolvedReady()
		if !reflect.DeepEqual(invalidDiags.PaneDiagnostics, wantAgyDiags) {
			t.Fatalf("invalid PaneDiagnostics fallback = %+v, want %+v", invalidDiags.PaneDiagnostics, wantAgyDiags)
		}
	})
}

// TestResolvedReady_StrategyFallbackWarnsOnce checks that an invalid strategy
// produces only the strategy warning, not a second warning about a timeout
// under the fallback strategy the author never wrote.
func TestResolvedReady_StrategyFallbackWarnsOnce(t *testing.T) {
	const harness = "warn-once-strategy-fallback"
	entry := &HarnessConfigEntry{Harness: harness, Ready: &HarnessReadyConfig{Strategy: "pane", Timeout: "30s"}}
	entry.ResolvedReady()

	var warnings []string
	resolveWarned.Range(func(k, _ any) bool {
		if rest, ok := strings.CutPrefix(k.(string), harness+"\x00"); ok {
			warnings = append(warnings, rest)
		}
		return true
	})
	if len(warnings) != 1 || !strings.Contains(warnings[0], "ready.strategy must be") {
		t.Fatalf("warnings for %s = %q, want only the ready.strategy warning", harness, warnings)
	}
}

func TestResolvedReady_DefaultsPerStrategy(t *testing.T) {
	delayDefault := ReadySpec{Strategy: "delay", Settle: 8 * time.Second}
	hookDefault := ReadySpec{Strategy: "hook", Settle: 1500 * time.Millisecond, Timeout: 90 * time.Second}

	var nilEntry *HarnessConfigEntry
	cases := map[string]struct {
		entry *HarnessConfigEntry
		want  ReadySpec
	}{
		"nil entry":                  {nilEntry, delayDefault},
		"nil block":                  {&HarnessConfigEntry{Harness: "x"}, delayDefault},
		"empty block":                {&HarnessConfigEntry{Ready: &HarnessReadyConfig{}}, delayDefault},
		"delay":                      {&HarnessConfigEntry{Ready: &HarnessReadyConfig{Strategy: "delay"}}, delayDefault},
		"hook":                       {&HarnessConfigEntry{Ready: &HarnessReadyConfig{Strategy: "hook"}}, hookDefault},
		"hook explicit":              {&HarnessConfigEntry{Ready: &HarnessReadyConfig{Strategy: "hook", Settle: "2s", Timeout: "30s"}}, ReadySpec{Strategy: "hook", Settle: 2 * time.Second, Timeout: 30 * time.Second}},
		"delay explicit":             {&HarnessConfigEntry{Ready: &HarnessReadyConfig{Strategy: "delay", Settle: "3s"}}, ReadySpec{Strategy: "delay", Settle: 3 * time.Second}},
		"unknown strategy":           {&HarnessConfigEntry{Ready: &HarnessReadyConfig{Strategy: "pane", Settle: "500ms"}}, ReadySpec{Strategy: "delay", Settle: 500 * time.Millisecond}},
		"bad settle hook":            {&HarnessConfigEntry{Ready: &HarnessReadyConfig{Strategy: "hook", Settle: "2m"}}, hookDefault},
		"bad timeout hook":           {&HarnessConfigEntry{Ready: &HarnessReadyConfig{Strategy: "hook", Timeout: "1s"}}, hookDefault},
		"delay + timeout":            {&HarnessConfigEntry{Ready: &HarnessReadyConfig{Strategy: "delay", Timeout: "30s"}}, delayDefault},
		"unknown strategy + timeout": {&HarnessConfigEntry{Ready: &HarnessReadyConfig{Strategy: "pane", Timeout: "30s"}}, delayDefault},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := tc.entry.ResolvedReady(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ResolvedReady() = %+v, want %+v", got, tc.want)
			}
		})
	}

	if got := DefaultReadySpec("hook"); !reflect.DeepEqual(got, hookDefault) {
		t.Fatalf("DefaultReadySpec(hook) = %+v, want %+v", got, hookDefault)
	}
	for _, s := range []string{"delay", "", "unknown"} {
		if got := DefaultReadySpec(s); !reflect.DeepEqual(got, delayDefault) {
			t.Fatalf("DefaultReadySpec(%q) = %+v, want %+v", s, got, delayDefault)
		}
	}
}

func TestValidateHarnessConfig_ReadyDeliveryBlocks(t *testing.T) {
	accepted := map[string]string{
		"both blocks": "harness: x\nready:\n  strategy: hook\n  settle: 1.5s\n  timeout: 90s\n" +
			"delivery:\n  submit_keys: [Enter]\n  extra_submits: 2\n  extra_submit_delay: 300ms\n",
		"empty blocks":        "harness: x\nready: {}\ndelivery: {}\n",
		"delay only":          "harness: x\nready:\n  strategy: delay\n  settle: 8s\n",
		"zero extra":          "harness: x\ndelivery:\n  submit_keys: [C-m]\n  extra_submits: 0\n",
		"compound duration":   "harness: x\nready:\n  strategy: hook\n  timeout: 1m30s\n",
		"one-char key":        "harness: x\ndelivery:\n  submit_keys: [q]\n",
		"inner semicolon key": "harness: x\ndelivery:\n  submit_keys: ['a;b']\n",
		"inner dash key":      "harness: x\ndelivery:\n  submit_keys: [M-Enter]\n",
		"escape json slashes": "harness: x\ndelivery:\n  escape_json_slash_commands: true\n",
	}
	for name, doc := range accepted {
		t.Run("accepted/"+name, func(t *testing.T) {
			errs, err := ValidateHarnessConfig([]byte(doc))
			if err != nil {
				t.Fatalf("ValidateHarnessConfig: %v", err)
			}
			if len(errs) != 0 {
				t.Fatalf("expected valid, got %v", errs)
			}
		})
	}

	rejected := map[string]string{
		"ready.bogus":                   "harness: x\nready:\n  bogus: 1\n",
		"delivery.bogus":                "harness: x\ndelivery:\n  bogus: 1\n",
		"pane strategy (P5)":            "harness: x\nready:\n  strategy: pane\n",
		"pane_regex (P5)":               "harness: x\nready:\n  pane_regex: '>'\n",
		"hook_events (unbuilt)":         "harness: x\nready:\n  hook_events: [SessionStart]\n",
		"verify (deferred)":             "harness: x\ndelivery:\n  verify: true\n",
		"settle not duration":           "harness: x\nready:\n  settle: soon\n",
		"settle negative":               "harness: x\nready:\n  settle: -1s\n",
		"settle integer":                "harness: x\nready:\n  settle: 8\n",
		"extra_submits 6":               "harness: x\ndelivery:\n  extra_submits: 6\n",
		"extra_submits string":          "harness: x\ndelivery:\n  extra_submits: two\n",
		"submit_keys empty list":        "harness: x\ndelivery:\n  submit_keys: []\n",
		"submit_keys five":              "harness: x\ndelivery:\n  submit_keys: [a, b, c, d, e]\n",
		"submit key with space":         "harness: x\ndelivery:\n  submit_keys: ['C-m Enter']\n",
		"submit key too long":           "harness: x\ndelivery:\n  submit_keys: [" + strings.Repeat("k", 33) + "]\n",
		"submit key leading dash":       "harness: x\ndelivery:\n  submit_keys: ['-X']\n",
		"submit key trailing semicolon": "harness: x\ndelivery:\n  submit_keys: ['Enter;']\n",
		"submit key lone semicolon":     "harness: x\ndelivery:\n  submit_keys: [';']\n",
		"ready not object":              "harness: x\nready: hook\n",
	}
	for name, doc := range rejected {
		t.Run("rejected/"+name, func(t *testing.T) {
			errs, err := ValidateHarnessConfig([]byte(doc))
			if err != nil {
				t.Fatalf("ValidateHarnessConfig: %v", err)
			}
			if len(errs) == 0 {
				t.Fatalf("expected schema to reject %s", name)
			}
		})
	}
}

func TestLoadHarnessConfigDir_ReadyDeliveryBlocks(t *testing.T) {
	yaml := `harness: codex
ready:
  strategy: hook
  settle: 2s
delivery:
  submit_keys: [C-m]
  extra_submits: 0
`
	hc, err := LoadHarnessConfigDir(writeHarnessConfigDir(t, yaml))
	if err != nil {
		t.Fatalf("LoadHarnessConfigDir: %v", err)
	}
	if hc.Config.Ready == nil || hc.Config.Ready.Strategy != "hook" || hc.Config.Ready.Settle != "2s" {
		t.Fatalf("Ready = %#v", hc.Config.Ready)
	}
	d := hc.Config.Delivery
	if d == nil || !reflect.DeepEqual(d.SubmitKeys, []string{"C-m"}) || d.ExtraSubmits == nil || *d.ExtraSubmits != 0 {
		t.Fatalf("Delivery = %#v", d)
	}
}

// Rules the schema cannot express (ranges, cross-field) must still fail at
// load, through the Go Validate calls in LoadHarnessConfigDir.
func TestLoadHarnessConfigDir_ReadyDeliverySemanticErrorsRejected(t *testing.T) {
	cases := map[string]struct {
		yaml    string
		wantErr string
	}{
		"delay with timeout": {"harness: codex\nready:\n  strategy: delay\n  timeout: 30s\n", "ready.timeout is not allowed"},
		"settle 61s":         {"harness: codex\nready:\n  settle: 61s\n", "ready.settle must be between"},
		"timeout 11m":        {"harness: codex\nready:\n  strategy: hook\n  timeout: 11m\n", "ready.timeout must be between"},
		"delay 6s":           {"harness: codex\ndelivery:\n  extra_submit_delay: 6s\n", "delivery.extra_submit_delay must be between"},
		"invalid pane regex": {"harness: codex\nready:\n  pane_pattern: \"[unclosed\"\n", "ready.pane_pattern is not a valid regex"},
		"invalid diag regex": {"harness: codex\nready:\n  pane_diagnostics:\n    - code: bad_re\n      pattern: \"[unclosed\"\n", "is not a valid regex"},
		"clear without grp":  {"harness: codex\nready:\n  pane_diagnostics:\n    - code: bad_clear\n      pattern: \"foo\"\n      clear: true\n", "clear=true requires"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := LoadHarnessConfigDir(writeHarnessConfigDir(t, tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("LoadHarnessConfigDir() error = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestAntigravityComposerExtraLinesDiagnostic(t *testing.T) {
	spec := (&HarnessConfigEntry{Harness: "antigravity"}).ResolvedReady()
	if err := state.CheckReadySpec(spec); err != nil {
		t.Fatalf("antigravity ResolvedReady failed CheckReadySpec: %v", err)
	}
	if len(spec.PaneDiagnostics) != 1 {
		t.Fatalf("expected 1 antigravity diagnostic, got %d: %+v", len(spec.PaneDiagnostics), spec.PaneDiagnostics)
	}
	diag := spec.PaneDiagnostics[0]
	if diag.Code != AntigravityComposerExtraLinesCode || !diag.Clear {
		t.Fatalf("unexpected antigravity diagnostic: %+v", diag)
	}

	readyRE := regexp.MustCompile(spec.PanePattern)
	diagRE := regexp.MustCompile(diag.Pattern)
	clearIdx := diagRE.SubexpIndex("clear")
	if clearIdx < 0 {
		t.Fatalf("pattern %q missing (?P<clear>...) named group", diag.Pattern)
	}

	rule := strings.Repeat("─", 80)

	shouldMatch := map[string]string{
		"1_blank_line":              rule + "\n>\n\n" + rule + "\n? for shortcuts\n",
		"2_blank_lines":             "previous output\n" + rule + "\n> \n\n\n" + rule + "\n? for shortcuts\n",
		"3_blank_lines_spaces_tabs": rule + "\n>   \n\t \n  \n\t\n" + rule + "\n",
		"crlf_blank_lines":          rule + "\r\n> \r\n \r\n\r\n" + rule + "\r\n",
		"short_10_char_rules":       "──────────\n>\n\n──────────\n",
	}
	for name, pane := range shouldMatch {
		t.Run("matches/"+name, func(t *testing.T) {
			if readyRE.MatchString(pane) {
				t.Fatalf("ready pane_pattern unexpectedly matched blank-lines fixture %q", name)
			}
			m := diagRE.FindStringSubmatch(pane)
			if m == nil {
				t.Fatalf("composer_extra_lines did not match fixture %q:\n%s", name, pane)
			}
			clearText := m[clearIdx]
			if strings.TrimSpace(clearText) != "" || !strings.Contains(clearText, "\n") {
				t.Fatalf("clear group = %q, want whitespace with at least one newline", clearText)
			}
		})
	}

	shouldNotMatch := map[string]string{
		"idle_single_line_empty":      rule + "\n>\n" + rule + "\n? for shortcuts\n",
		"idle_single_line_spaces":     rule + "\n>   \t \n" + rule + "\n? for shortcuts\n",
		"idle_single_line_with_text":  rule + "\n> hello\n" + rule + "\n",
		"text_on_prompt_line_plus_nl": rule + "\n> hello\n\n" + rule + "\n",
		"text_on_second_line":         rule + "\n>\nhello\n" + rule + "\n",
		"text_with_surrounding_ws":    rule + "\n>  \n  draft message  \n\n" + rule + "\n",
		"text_on_third_line":          rule + "\n>\n\n  x\n" + rule + "\n",
		"signing_in_splash":           "Signing in to Antigravity...\n",
		"survey_placeholder":          "How was your session?\n0: Skip  1: Good\n",
	}
	for name, pane := range shouldNotMatch {
		t.Run("no_match/"+name, func(t *testing.T) {
			if diagRE.MatchString(pane) {
				t.Fatalf("composer_extra_lines unexpectedly matched %q:\n%s", name, pane)
			}
		})
	}
}
