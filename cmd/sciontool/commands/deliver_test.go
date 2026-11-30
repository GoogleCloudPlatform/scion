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

package commands

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
)

func TestDeliverCapabilities(t *testing.T) {
	prev := deliverCapabilitiesFlag
	deliverCapabilitiesFlag = true
	t.Cleanup(func() { deliverCapabilitiesFlag = prev })

	var out bytes.Buffer
	deliverCmd.SetOut(&out)
	t.Cleanup(func() { deliverCmd.SetOut(nil) })

	if err := runDeliver(deliverCmd, nil); err != nil {
		t.Fatalf("runDeliver --capabilities: %v", err)
	}
	var caps deliverCapabilities
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &caps); err != nil {
		t.Fatalf("unmarshal capabilities %q: %v", out.String(), err)
	}
	if caps.V != 1 {
		t.Fatalf("caps.V = %d, want 1", caps.V)
	}
	if len(caps.Verify) != 2 || caps.Verify[0] != "none" || caps.Verify[1] != "hook" {
		t.Fatalf("caps.Verify = %v, want [none hook]", caps.Verify)
	}
}

func TestRecordPromptEventAndMsReadyMarker(t *testing.T) {
	dir := t.TempDir()
	origInit := initRunFilePath
	origReady := harnessReadyFilePath
	origEvents := promptEventsFilePath
	origNow := readyNowFn
	t.Cleanup(func() {
		initRunFilePath = origInit
		harnessReadyFilePath = origReady
		promptEventsFilePath = origEvents
		readyNowFn = origNow
	})

	initRunFilePath = filepath.Join(dir, "init-run")
	harnessReadyFilePath = filepath.Join(dir, "ready")
	promptEventsFilePath = filepath.Join(dir, "prompt-events")

	fixed := time.Unix(1700000100, 900*int64(time.Millisecond))
	readyNowFn = func() time.Time { return fixed }

	nonce, err := writeInitRunFile(api.ReadySpec{
		Strategy: state.ReadyStrategyHook,
		Settle:   1500 * time.Millisecond,
		Timeout:  90 * time.Second,
	})
	if err != nil {
		t.Fatalf("writeInitRunFile: %v", err)
	}

	// markHarnessReady writes unix ms into the marker.
	markHarnessReady(&hooks.Event{Name: hooks.EventSessionStart})
	gotAt, ok := harnessReadyMarkerTime(nonce)
	if !ok {
		t.Fatal("harnessReadyMarkerTime returned ok=false")
	}
	if gotAt.UnixMilli() != fixed.UnixMilli() {
		t.Fatalf("marker time = %d, want %d", gotAt.UnixMilli(), fixed.UnixMilli())
	}

	// recordPromptEvent ignores non-prompt/model-start events.
	recordPromptEvent(&hooks.Event{Name: hooks.EventSessionStart})
	if _, err := os.Stat(promptEventsFilePath); !os.IsNotExist(err) {
		t.Fatalf("expected no prompt-events file for session-start, err=%v", err)
	}

	// prompt-submit increments seq to 1.
	recordPromptEvent(&hooks.Event{Name: hooks.EventPromptSubmit})
	raw, err := os.ReadFile(promptEventsFilePath)
	if err != nil {
		t.Fatalf("read prompt-events: %v", err)
	}
	var pe state.PromptEvents
	if err := json.Unmarshal(raw, &pe); err != nil {
		t.Fatalf("unmarshal prompt-events: %v", err)
	}
	if pe.Nonce != nonce || pe.Seq != 1 || pe.AtMS != fixed.UnixMilli() || pe.Event != hooks.EventPromptSubmit || pe.EventSeq[hooks.EventPromptSubmit] != 1 {
		t.Fatalf("unexpected prompt-events after prompt-submit: %+v", pe)
	}

	// model-start increments seq to 2 and tracks per-event counts.
	fixed = fixed.Add(250 * time.Millisecond)
	recordPromptEvent(&hooks.Event{Name: hooks.EventModelStart})
	raw, err = os.ReadFile(promptEventsFilePath)
	if err != nil {
		t.Fatalf("read prompt-events: %v", err)
	}
	if err := json.Unmarshal(raw, &pe); err != nil {
		t.Fatalf("unmarshal prompt-events: %v", err)
	}
	if pe.Seq != 2 || pe.AtMS != fixed.UnixMilli() || pe.EventSeq[hooks.EventModelStart] != 1 || pe.EventSeq[hooks.EventPromptSubmit] != 1 {
		t.Fatalf("unexpected prompt-events after model-start: %+v", pe)
	}

	// model-start with invocationNum >= 1 (post-tool continuation) must NOT advance seq.
	recordPromptEvent(&hooks.Event{
		Name: hooks.EventModelStart,
		Data: hooks.EventData{Raw: map[string]any{"invocationNum": float64(1)}},
	})
	raw, err = os.ReadFile(promptEventsFilePath)
	if err != nil {
		t.Fatalf("read prompt-events after continuation: %v", err)
	}
	if err := json.Unmarshal(raw, &pe); err != nil {
		t.Fatalf("unmarshal prompt-events: %v", err)
	}
	if pe.Seq != 2 {
		t.Fatalf("continuation model-start (invocationNum=1) must not advance seq; got %d, want 2", pe.Seq)
	}

	// SessionStart with source=compact must not write or reset readiness marker.
	_ = os.Remove(harnessReadyFilePath)
	markHarnessReady(&hooks.Event{
		Name: hooks.EventSessionStart,
		Data: hooks.EventData{Source: "compact"},
	})
	if _, err := os.Stat(harnessReadyFilePath); !os.IsNotExist(err) {
		t.Fatalf("SessionStart source=compact must not write ready marker, err=%v", err)
	}

	// New init run removes stale prompt-events file.
	if _, err := writeInitRunFile(api.ReadySpec{Strategy: state.ReadyStrategyDelay, Settle: time.Second}); err != nil {
		t.Fatalf("second writeInitRunFile: %v", err)
	}
	if _, err := os.Stat(promptEventsFilePath); !os.IsNotExist(err) {
		t.Fatalf("expected stale prompt-events file to be removed on new init run, err=%v", err)
	}
}
