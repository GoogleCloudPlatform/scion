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

// Package livediag is a default-off emitter of content-free Voice Mode
// diagnostics for the Live experiment (ptone/scion#13174). It stays for the
// duration of that experiment: retirement is first reviewed when hub.voice_mode
// graduates, and nothing tears it down automatically.
//
// Every entry is built from the closed vocabulary in vocabulary.go: callers
// cannot put identifiers, text or error strings into one. Record never blocks
// on the sink, and sink failures are counted in memory only, never logged.
package livediag

import (
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// LogName is the dedicated Cloud Logging logName for these entries.
	LogName = "scion-live-diagnostics"
	// DefaultInterval is the minimum spacing between two entries for the same
	// signal and reason.
	DefaultInterval = time.Minute
	// Schema marks every payload; a change of shape changes the marker.
	Schema = "scion.voice.live_diagnostics.v1"
)

// Entry is the complete payload of one diagnostics log entry. Count is the
// number of occurrences since the previous entry for the same signal and reason.
type Entry struct {
	Schema string `json:"schema"`
	Signal Signal `json:"signal"`
	Stage  string `json:"stage"`
	Reason string `json:"reason"`
	Count  int64  `json:"count"`
}

// Sink is the dedicated destination. Write and Close are only called from the
// emitter's own goroutine, so they may block without affecting callers.
type Sink interface {
	Write(Entry) error
	Close() error
}

// Options tunes an Emitter. Zero values select the defaults.
type Options struct {
	Interval time.Duration
	Now      func() time.Time
}

type key struct {
	signal Signal
	reason string
}

// Emitter aggregates occurrences and writes them to a Sink. The first
// occurrence of a (signal, reason) is written at once; later ones are summed
// and written at most once per interval. Pending state is bounded by the size
// of the vocabulary. A nil *Emitter is disabled.
type Emitter struct {
	sink     Sink
	interval time.Duration
	now      func() time.Time

	mu      sync.Mutex
	pending map[key]int64
	last    map[key]time.Time
	closed  bool

	wake chan struct{}
	stop chan struct{}
	done chan struct{}

	failures atomic.Int64
}

// New starts an emitter writing to sink.
func New(sink Sink, opts Options) *Emitter {
	e := newEmitter(sink, opts)
	go e.run()
	return e
}

func newEmitter(sink Sink, opts Options) *Emitter {
	if opts.Interval <= 0 {
		opts.Interval = DefaultInterval
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Emitter{
		sink:     sink,
		interval: opts.Interval,
		now:      opts.Now,
		pending:  make(map[key]int64),
		last:     make(map[key]time.Time),
		wake:     make(chan struct{}, 1),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
}

// Record counts one occurrence. Values outside the vocabulary are ignored.
func (e *Emitter) Record(signal Signal, reason string) {
	if e == nil || !Known(signal, reason) {
		return
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	e.pending[key{signal, reason}]++
	e.mu.Unlock()
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// Failures returns how many sink writes returned an error or panicked.
func (e *Emitter) Failures() int64 {
	if e == nil {
		return 0
	}
	return e.failures.Load()
}

// Close writes what is pending and closes the sink, waiting at most timeout.
func (e *Emitter) Close(timeout time.Duration) {
	if e == nil {
		return
	}
	e.mu.Lock()
	if !e.closed {
		e.closed = true
		close(e.stop)
	}
	e.mu.Unlock()
	select {
	case <-e.done:
	case <-time.After(timeout):
	}
}

func (e *Emitter) run() {
	defer close(e.done)
	timer := time.NewTimer(e.interval)
	defer timer.Stop()
	for {
		batch, wait := e.take(false)
		e.write(batch)
		var due <-chan time.Time
		if wait > 0 {
			timer.Reset(wait)
			due = timer.C
		}
		select {
		case <-e.wake:
		case <-due:
		case <-e.stop:
			batch, _ = e.take(true)
			e.write(batch)
			e.guard(e.sink.Close)
			return
		}
	}
}

// take removes the entries that are due (all pending ones when force is set)
// and returns how long until the next one is due, or 0 if none is pending.
func (e *Emitter) take(force bool) ([]Entry, time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	var batch []Entry
	var wait time.Duration
	for k, n := range e.pending {
		if last, seen := e.last[k]; seen && !force {
			if left := e.interval - now.Sub(last); left > 0 {
				if wait == 0 || left < wait {
					wait = left
				}
				continue
			}
		}
		batch = append(batch, Entry{
			Schema: Schema,
			Signal: k.signal,
			Stage:  vocabulary[k.signal][k.reason],
			Reason: k.reason,
			Count:  n,
		})
		e.last[k] = now
		delete(e.pending, k)
	}
	sort.Slice(batch, func(i, j int) bool {
		if batch[i].Signal != batch[j].Signal {
			return batch[i].Signal < batch[j].Signal
		}
		return batch[i].Reason < batch[j].Reason
	})
	return batch, wait
}

// write drops an entry the sink rejects: there is no retry and no fallback.
func (e *Emitter) write(batch []Entry) {
	for _, entry := range batch {
		e.guard(func() error { return e.sink.Write(entry) })
	}
}

// guard keeps a failing sink from reaching the process or its ordinary logs.
func (e *Emitter) guard(call func() error) {
	defer func() {
		if recover() != nil {
			e.failures.Add(1)
		}
	}()
	if err := call(); err != nil {
		e.failures.Add(1)
	}
}

var active atomic.Pointer[Emitter]

// Install makes e the process-wide emitter used by Record and returns a
// function restoring the previous one. Installing nil disables diagnostics.
func Install(e *Emitter) (restore func()) {
	previous := active.Swap(e)
	return func() { active.Store(previous) }
}

// Record counts one occurrence on the installed emitter. It is a no-op while
// diagnostics are disabled, which is the default.
func Record(signal Signal, reason string) {
	active.Load().Record(signal, reason)
}
