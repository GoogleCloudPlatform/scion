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

package analyticsexport

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type syncLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type stubMessageCursorProvider struct {
	cur *store.MessageExportCursor
	err error
}

func (s stubMessageCursorProvider) MessageExportCursor(context.Context) (*store.MessageExportCursor, error) {
	return s.cur, s.err
}

func TestResolveMessageRetentionCutoff(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2027, 1, 10, 12, 0, 0, 0, time.UTC)
	reqCutoff := now.Add(-48 * time.Hour)

	t.Run("disabled passes requestedCutoff through", func(t *testing.T) {
		eff, held, skip := ResolveMessageRetentionCutoff(
			ctx,
			stubMessageCursorProvider{err: errors.New("boom")},
			func() bool { return false },
			reqCutoff, now, DefaultMessageExportMaxHold, "chat-retention", nil,
		)
		if skip || held || !eff.Equal(reqCutoff) {
			t.Fatalf("got (%v, held=%v, skip=%v), want (%v, false, false)", eff, held, skip, reqCutoff)
		}
	})

	t.Run("nil cursor fails closed", func(t *testing.T) {
		var buf syncLogBuf
		logger := slog.New(slog.NewJSONHandler(&buf, nil))
		_, held, skip := ResolveMessageRetentionCutoff(
			ctx,
			stubMessageCursorProvider{cur: nil},
			func() bool { return true },
			reqCutoff, now, DefaultMessageExportMaxHold, "failed-message-retention", logger,
		)
		if !skip || !held {
			t.Fatalf("got (held=%v, skip=%v), want (true, true)", held, skip)
		}
		if !strings.Contains(buf.String(), "cursor unavailable") {
			t.Errorf("expected WARN log, got %q", buf.String())
		}
	})

	t.Run("cursor behind cutoff within 7d cap clamps cutoff", func(t *testing.T) {
		var buf syncLogBuf
		logger := slog.New(slog.NewJSONHandler(&buf, nil))
		curTS := now.Add(-72 * time.Hour)
		eff, held, skip := ResolveMessageRetentionCutoff(
			ctx,
			stubMessageCursorProvider{cur: &store.MessageExportCursor{CreatedAt: curTS}},
			func() bool { return true },
			reqCutoff, now, DefaultMessageExportMaxHold, "chat-retention", logger,
		)
		if skip || !held || !eff.Equal(curTS) {
			t.Fatalf("got (%v, held=%v, skip=%v), want (%v, true, false)", eff, held, skip, curTS)
		}
		if !strings.Contains(buf.String(), "clamped to message_events export cursor") {
			t.Errorf("expected clamp WARN log, got %q", buf.String())
		}
	})

	t.Run("cursor stalled beyond 7d max-hold cap proceeds with forced purge", func(t *testing.T) {
		var buf syncLogBuf
		logger := slog.New(slog.NewJSONHandler(&buf, nil))
		curTS := now.Add(-8 * 24 * time.Hour)
		eff, held, skip := ResolveMessageRetentionCutoff(
			ctx,
			stubMessageCursorProvider{cur: &store.MessageExportCursor{CreatedAt: curTS}},
			func() bool { return true },
			reqCutoff, now, DefaultMessageExportMaxHold, "failed-message-retention", logger,
		)
		if skip || held || !eff.Equal(reqCutoff) {
			t.Fatalf("got (%v, held=%v, skip=%v), want (%v, false, false)", eff, held, skip, reqCutoff)
		}
		if !strings.Contains(buf.String(), `"forced_purge_unexported":true`) {
			t.Errorf("expected forced_purge_unexported WARN log, got %q", buf.String())
		}
	})

	t.Run("cursor ahead of cutoff passes through", func(t *testing.T) {
		curTS := now.Add(-1 * time.Hour)
		eff, held, skip := ResolveMessageRetentionCutoff(
			ctx,
			stubMessageCursorProvider{cur: &store.MessageExportCursor{CreatedAt: curTS}},
			func() bool { return true },
			reqCutoff, now, DefaultMessageExportMaxHold, "chat-retention", nil,
		)
		if skip || held || !eff.Equal(reqCutoff) {
			t.Fatalf("got (%v, held=%v, skip=%v), want (%v, false, false)", eff, held, skip, reqCutoff)
		}
	})
}
