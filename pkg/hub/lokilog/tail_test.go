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

package lokilog

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// receive reads one entry from ch, or fails after timeout.
func receive(t *testing.T, ch <-chan Entry, timeout time.Duration) Entry {
	t.Helper()
	select {
	case e, ok := <-ch:
		if !ok {
			t.Fatal("tail channel closed")
		}
		return e
	case <-time.After(timeout):
		t.Fatal("no entry from tail")
	}
	return Entry{}
}

// expectQuiet fails if ch delivers an entry within d.
func expectQuiet(t *testing.T, ch <-chan Entry, d time.Duration) {
	t.Helper()
	select {
	case e, ok := <-ch:
		if ok {
			t.Fatalf("unexpected entry %q", e.Message)
		}
	case <-time.After(d):
	}
}

// expectClosed fails unless ch closes within timeout.
func expectClosed(t *testing.T, ch <-chan Entry, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-deadline:
			t.Fatal("tail channel not closed after cancel")
		}
	}
}

func TestTail(t *testing.T) {
	fake, c := startFakeLoki(t, Config{TailInterval: 10 * time.Millisecond, TailWindow: 5 * time.Second})
	before := time.Now().Add(-time.Second)
	fake.add(before, "before the tail", hubLine(nil))

	ch, cancel, err := c.Tail(context.Background(), Options{HubName: "hub-a"})
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	defer cancel()

	firstTS := time.Now()
	fake.add(firstTS, "first", hubLine(nil))
	if e := receive(t, ch, 3*time.Second); e.Message != "first" {
		t.Fatalf("got %q, want first", e.Message)
	}
	time.Sleep(20 * time.Millisecond)
	fake.add(time.Now(), "second", hubLine(nil))
	if e := receive(t, ch, 3*time.Second); e.Message != "second" {
		t.Fatalf("got %q, want second", e.Message)
	}

	// A line that reaches Loki late, with an earlier timestamp than one
	// already sent, is still delivered, once.
	fake.add(firstTS.Add(time.Millisecond), "late", hubLine(map[string]string{"agent_id": "x"}))
	if e := receive(t, ch, 3*time.Second); e.Message != "late" {
		t.Fatalf("got %q, want late", e.Message)
	}
	expectQuiet(t, ch, 100*time.Millisecond)

	reqs := fake.snapshot()
	if len(reqs) < 3 {
		t.Fatalf("requests = %d, want polling", len(reqs))
	}
	for _, r := range reqs {
		if r.params.Get("direction") != "forward" {
			t.Fatalf("tail direction = %q, want forward", r.params.Get("direction"))
		}
	}
	wantQuery, _ := BuildQuery(Options{HubName: "hub-a"})
	if reqs[0].params.Get("query") != wantQuery {
		t.Errorf("tail query = %q, want %q", reqs[0].params.Get("query"), wantQuery)
	}

	cancel()
	expectClosed(t, ch, 2*time.Second)
}

func TestTail_FullPagesAreReadOn(t *testing.T) {
	fake, c := startFakeLoki(t, Config{TailInterval: 10 * time.Millisecond, TailWindow: 10 * time.Second})
	ch, cancel, err := c.Tail(context.Background(), Options{})
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	defer cancel()

	// More than one page in the window, some sharing a timestamp.
	base := time.Now()
	const n = tailPageLimit + 500
	for i := 0; i < n; i++ {
		fake.add(base.Add(time.Duration(i/3)*time.Microsecond), fmt.Sprintf("line-%d", i), hubLine(nil))
	}
	seen := map[string]bool{}
	for len(seen) < n {
		e := receive(t, ch, 5*time.Second)
		if seen[e.Message] {
			t.Fatalf("%q delivered twice", e.Message)
		}
		seen[e.Message] = true
	}
	expectQuiet(t, ch, 100*time.Millisecond)
}

func TestTail_FirstPollError(t *testing.T) {
	fake, c := startFakeLoki(t, Config{TailInterval: 10 * time.Millisecond})
	fake.fail(http.StatusUnauthorized, "no org id")
	ch, cancel, err := c.Tail(context.Background(), Options{})
	if err == nil {
		cancel()
		t.Fatal("Tail succeeded against a refusing Loki")
	}
	if ch != nil || cancel != nil {
		t.Fatal("Tail returned a channel or cancel function with an error")
	}
}

func TestTail_RecoversFromFailedPolls(t *testing.T) {
	fake, c := startFakeLoki(t, Config{TailInterval: 10 * time.Millisecond, TailWindow: 10 * time.Second})
	ch, cancel, err := c.Tail(context.Background(), Options{})
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	defer cancel()
	fake.fail(http.StatusServiceUnavailable, "ingester down")
	time.Sleep(50 * time.Millisecond)
	fake.add(time.Now(), "after outage", hubLine(nil))
	fake.fail(0, "")
	if e := receive(t, ch, 5*time.Second); e.Message != "after outage" {
		t.Fatalf("got %q", e.Message)
	}
}

func TestTail_NoStream(t *testing.T) {
	fake, c := startFakeLoki(t, Config{TailInterval: 10 * time.Millisecond})
	ch, cancel, err := c.Tail(context.Background(), Options{Sources: []string{"agent"}})
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	expectQuiet(t, ch, 50*time.Millisecond)
	cancel()
	expectClosed(t, ch, time.Second)
	if n := len(fake.snapshot()); n != 0 {
		t.Fatalf("requests = %d, want none", n)
	}
}

func TestTail_ContextEnds(t *testing.T) {
	_, c := startFakeLoki(t, Config{TailInterval: 10 * time.Millisecond})
	ctx, stop := context.WithCancel(context.Background())
	ch, cancel, err := c.Tail(ctx, Options{})
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	defer cancel()
	stop()
	expectClosed(t, ch, time.Second)
}
