// Copyright 2027 Google LLC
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

// Package livediagtest is the shared offline sink for livediag tests.
package livediagtest

import (
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/livediag"
)

// Sink records entries in memory. Err makes every Write fail; Block, when
// non-nil, makes Write wait until it is closed.
type Sink struct {
	Err   error
	Block chan struct{}

	mu      sync.Mutex
	entries []livediag.Entry
	closed  bool
}

// Write implements livediag.Sink.
func (s *Sink) Write(e livediag.Entry) error {
	if s.Block != nil {
		<-s.Block
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = append(s.entries, e)
	return s.Err
}

// Close implements livediag.Sink.
func (s *Sink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

// Closed reports whether Close was called.
func (s *Sink) Closed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// Entries returns a copy of what was written.
func (s *Sink) Entries() []livediag.Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]livediag.Entry(nil), s.entries...)
}

// Totals sums counts per "signal/reason".
func (s *Sink) Totals() map[string]int64 {
	out := map[string]int64{}
	for _, e := range s.Entries() {
		out[string(e.Signal)+"/"+e.Reason] += e.Count
	}
	return out
}

// Install makes a long-interval emitter over sink the process-wide one and
// returns a function that flushes and uninstalls it. Tests using it must not
// run in parallel.
func Install(t testing.TB, sink *Sink) (flush func()) {
	t.Helper()
	emitter := livediag.New(sink, livediag.Options{Interval: time.Hour})
	restore := livediag.Install(emitter)
	var once sync.Once
	flush = func() {
		once.Do(func() {
			restore()
			emitter.Close(5 * time.Second)
		})
	}
	t.Cleanup(flush)
	return flush
}

// AssertClean fails if any entry has a field outside the allow-list, a value
// outside the vocabulary, or contains one of the forbidden strings.
func AssertClean(t testing.TB, entries []livediag.Entry, forbidden ...string) {
	t.Helper()
	for _, e := range entries {
		raw, err := json.Marshal(e)
		if err != nil {
			t.Fatalf("marshal entry: %v", err)
		}
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatalf("unmarshal entry: %v", err)
		}
		var keys []string
		for k := range fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if got := strings.Join(keys, ","); got != "count,reason,schema,signal,stage" {
			t.Fatalf("payload fields = %s in %s", got, raw)
		}
		if e.Schema != "scion.voice.live_diagnostics.v1" || e.Count < 1 || e.Stage == "" || !livediag.Known(e.Signal, e.Reason) {
			t.Fatalf("entry outside the schema: %s", raw)
		}
		for _, f := range forbidden {
			if f != "" && strings.Contains(string(raw), f) {
				t.Fatalf("entry leaked %q: %s", f, raw)
			}
		}
	}
}

// AwaitEntries waits until at least n entries were written.
func (s *Sink) AwaitEntries(t testing.TB, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(s.Entries()) < n {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d entries, have %d", n, len(s.Entries()))
		}
		time.Sleep(time.Millisecond)
	}
}
