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

package tmuxdeliver_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
)

func TestOpInterruptOnly_StepsAndDeliver(t *testing.T) {
	t.Run("emits exit mode and interrupt keys with zero submit keys", func(t *testing.T) {
		req := tmuxdeliver.Request{
			Op:            tmuxdeliver.OpInterruptOnly,
			InterruptKeys: []string{"Escape", "C-c"},
		}
		steps, err := tmuxdeliver.Steps(req)
		if err != nil {
			t.Fatalf("Steps failed: %v", err)
		}
		want := []tmuxdeliver.Step{
			{Kind: tmuxdeliver.StepExitMode, Argv: tmuxdeliver.ExitModeArgv()},
			{Kind: tmuxdeliver.StepSendKeys, Argv: tmuxdeliver.SendKeyArgv("Escape")},
			{Kind: tmuxdeliver.StepSendKeys, Argv: tmuxdeliver.SendKeyArgv("C-c")},
		}
		if !reflect.DeepEqual(steps, want) {
			t.Fatalf("Steps mismatch:\ngot:  %#v\nwant: %#v", steps, want)
		}

		fr := &fakeRunner{}
		if err := tmuxdeliver.Deliver(context.Background(), fr, req); err != nil {
			t.Fatalf("Deliver failed: %v", err)
		}
		if len(fr.calls) != 3 {
			t.Fatalf("expected 3 runner calls, got %d: %#v", len(fr.calls), fr.calls)
		}
		for i, wantStep := range want {
			if !reflect.DeepEqual(fr.calls[i].argv, wantStep.Argv) {
				t.Errorf("call[%d] argv = %v, want %v", i, fr.calls[i].argv, wantStep.Argv)
			}
			if fr.calls[i].hasStdin {
				t.Errorf("call[%d] unexpectedly provided stdin", i)
			}
		}
	})

	t.Run("rejects submit keys", func(t *testing.T) {
		_, err := tmuxdeliver.Steps(tmuxdeliver.Request{
			Op:            tmuxdeliver.OpInterruptOnly,
			InterruptKeys: []string{"C-c"},
			SubmitKeys:    []string{"Enter"},
		})
		if !errors.Is(err, tmuxdeliver.ErrStraySubmitKeys) {
			t.Fatalf("got err %v, want ErrStraySubmitKeys", err)
		}
	})

	t.Run("rejects missing interrupt keys", func(t *testing.T) {
		_, err := tmuxdeliver.Steps(tmuxdeliver.Request{
			Op: tmuxdeliver.OpInterruptOnly,
		})
		if !errors.Is(err, tmuxdeliver.ErrNoInterrupt) {
			t.Fatalf("got err %v, want ErrNoInterrupt", err)
		}
	})

	t.Run("rejects text", func(t *testing.T) {
		_, err := tmuxdeliver.Steps(tmuxdeliver.Request{
			Op:            tmuxdeliver.OpInterruptOnly,
			InterruptKeys: []string{"C-c"},
			Text:          "hello",
		})
		if !errors.Is(err, tmuxdeliver.ErrTextForbidden) {
			t.Fatalf("got err %v, want ErrTextForbidden", err)
		}
	})
}
