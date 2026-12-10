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
	"log/slog"
	"time"
)

// Tail tuning.
const (
	// tailPageLimit is the most entries one tail request returns.
	tailPageLimit = 1000
	// tailMaxPages bounds the requests of one poll when pages come back
	// full, so a burst cannot turn a poll into an unbounded loop.
	tailMaxPages = 10
	// tailMaxBackoff caps the wait after consecutive failed polls.
	tailMaxBackoff = 30 * time.Second
	// tailBuffer is the channel's buffer size.
	tailBuffer = 64
)

// Tail streams the entries opts selects that are newer than the call,
// oldest first. It polls query_range every TailInterval over the last
// TailWindow, so an entry that reaches Loki late is still delivered, and
// drops the entries it already sent by ID. The first poll runs before Tail
// returns, so an unreachable Loki or a refused query is an error here.
// Later failed polls are retried with backoff.
//
// The channel is closed after ctx is done or the returned cancel function
// is called. When opts selects no stream Loki holds, the channel delivers
// nothing until then.
//
// Polling rather than Loki's WebSocket /loki/api/v1/tail keeps the client
// to plain HTTP requests, which pass through proxies and gateways that do
// not carry WebSockets.
func (c *Client) Tail(ctx context.Context, opts Options) (<-chan Entry, func(), error) {
	if !validSeverity(opts.Severity) {
		return nil, nil, ErrInvalidSeverity
	}
	query, ok := BuildQuery(opts)
	ctx, cancel := context.WithCancel(ctx)
	ch := make(chan Entry, tailBuffer)
	if !ok {
		go func() {
			<-ctx.Done()
			close(ch)
		}()
		return ch, cancel, nil
	}

	t := &tailer{client: c, query: query, start: c.now(), seen: map[string]time.Time{}}
	first, err := t.poll(ctx)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	go t.run(ctx, ch, first)
	return ch, cancel, nil
}

// tailer is the state of one Tail.
type tailer struct {
	client *Client
	query  string
	// start is when the tail began: no older entry is sent.
	start time.Time
	// seen maps the IDs of sent entries to their timestamps, for the
	// entries still inside the poll window.
	seen map[string]time.Time
}

// run sends first, then polls until ctx is done, and closes ch.
func (t *tailer) run(ctx context.Context, ch chan<- Entry, first []Entry) {
	defer close(ch)
	if !send(ctx, ch, first) {
		return
	}
	wait := t.client.tailInterval
	for {
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		entries, err := t.poll(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			wait *= 2
			if wait > tailMaxBackoff {
				wait = tailMaxBackoff
			}
			slog.Debug("loki tail poll failed; retrying", "error", err, "retry_in", wait)
			continue
		}
		wait = t.client.tailInterval
		if !send(ctx, ch, entries) {
			return
		}
	}
}

// send delivers entries in order, and reports false when ctx ended first.
func send(ctx context.Context, ch chan<- Entry, entries []Entry) bool {
	for _, e := range entries {
		select {
		case ch <- e:
		case <-ctx.Done():
			return false
		}
	}
	return true
}

// poll returns the entries in the poll window that were not sent yet,
// oldest first, and records them as seen.
func (t *tailer) poll(ctx context.Context) ([]Entry, error) {
	end := t.client.now()
	from := end.Add(-t.client.tailWindow)
	if from.Before(t.start) {
		from = t.start
	}
	// Forget entries that fell out of the window: they cannot come back.
	for id, ts := range t.seen {
		if ts.Before(from) {
			delete(t.seen, id)
		}
	}

	var fresh []Entry
	pageStart := from
	for page := 0; page < tailMaxPages; page++ {
		entries, err := t.client.queryRange(ctx, t.query, pageStart, end, "forward", tailPageLimit)
		if err != nil {
			return nil, err
		}
		sortOldestFirst(entries)
		for _, e := range entries {
			if e.Timestamp.Before(t.start) {
				continue
			}
			if _, dup := t.seen[e.ID]; dup {
				continue
			}
			t.seen[e.ID] = e.Timestamp
			fresh = append(fresh, e)
		}
		if len(entries) < tailPageLimit {
			break
		}
		// A full page: read on from its newest entry. Entries at that
		// timestamp come back again and are dropped as seen; if the whole
		// page shares one timestamp, step past it.
		next := entries[len(entries)-1].Timestamp
		if !next.After(pageStart) {
			next = pageStart.Add(time.Nanosecond)
		}
		pageStart = next
	}
	return fresh, nil
}
