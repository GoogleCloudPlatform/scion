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

//go:build !no_sqlite

package hub

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// Chat search isolate-and-bound tests (ptone/scion#7586; design v3 sections
// 9.9 and 15) on SQLite. The Postgres counterparts run in the T1 Postgres
// jobs (chat_search_bound_postgres_test.go).

// TestSearchChatMessages_LiteralWildcards checks design 9.9: %, _ and \ in
// the term match literally, a term of "%" or "__" returns only messages
// holding those characters, and a term ending in a single backslash matches
// literally without an error.
func TestSearchChatMessages_LiteralWildcards(t *testing.T) {
	wcs, db := newTestWebChatStoreWithMessages(t)
	defer func() { _ = db.Close() }()
	now := time.Now().UTC()
	msgs := map[string]string{
		"pct":    "50% off today",
		"dogs":   "50 dogs today",
		"under":  "snake a_b case",
		"axb":    "snake axb case",
		"dunder": "x__y marker",
		"bs":     `path ab\ end`,
		"bs2":    `ab\% literal`,
		"plain":  "nothing special",
	}
	i := 0
	for id, m := range msgs {
		insertTestMessage(t, db, id, "proj-1", "topic-1", "user:a", m, now.Add(time.Duration(i)*time.Second))
		i++
	}
	cases := []struct {
		term string
		want []string
	}{
		{"50%", []string{"pct"}},
		{"%", []string{"pct", "bs2"}},
		{"a_b", []string{"under"}},
		{"__", []string{"dunder"}},
		{`ab\`, []string{"bs", "bs2"}},
		{`b\%`, []string{"bs2"}},
		{`\`, []string{"bs", "bs2"}},
	}
	for _, tc := range cases {
		got := searchIDs(t, wcs, ChatSearchFilter{Query: tc.term, ProjectID: "proj-1"})
		sort.Strings(got)
		want := append([]string(nil), tc.want...)
		sort.Strings(want)
		assert.Equal(t, want, got, "term %q", tc.term)
	}
}

func TestEscapeLikeTerm(t *testing.T) {
	for in, want := range map[string]string{
		"plain": "plain",
		"50%":   `50\%`,
		"a_b":   `a\_b`,
		`ab\`:   `ab\\`,
		`\%`:    `\\\%`,
		`%_\`:   `\%\_\\`,
		"":      "",
		"日本_語%": `日本\_語\%`,
	} {
		assert.Equal(t, want, escapeLikeTerm(in), "escapeLikeTerm(%q)", in)
	}
}

// TestSearchChatMessages_DeletedNotFound checks design 9.9 item 1 in the
// real delete order: soft-delete, then blank msg, then the retention purge.
// The deleted message must not match its old text after each step.
func TestSearchChatMessages_DeletedNotFound(t *testing.T) {
	wcs, db := newTestWebChatStoreWithMessages(t)
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	now := time.Now().UTC()
	insertTestMessage(t, db, "del", "proj-1", "topic-1", "user:a", "the secret plan", now)
	insertTestMessage(t, db, "keep", "proj-1", "topic-1", "user:a", "a public plan", now.Add(time.Second))
	f := ChatSearchFilter{Query: "secret plan", ProjectID: "proj-1"}
	require.Equal(t, []string{"del"}, searchIDs(t, wcs, f), "control: found before delete")

	require.NoError(t, wcs.SetMessageDeleted(ctx, "del", now))
	assert.Empty(t, searchIDs(t, wcs, f), "after soft-delete")
	require.NoError(t, wcs.UpdateMessageContent(ctx, "del", ""))
	assert.Empty(t, searchIDs(t, wcs, f), "after blanking")
	_, err := db.Exec(`DELETE FROM messages WHERE id = ?`, "del")
	require.NoError(t, err)
	assert.Empty(t, searchIDs(t, wcs, f), "after purge")
	assert.Equal(t, []string{"keep"}, searchIDs(t, wcs, ChatSearchFilter{Query: "public plan", ProjectID: "proj-1"}))
}

// TestSearchChatMessages_DeletedNotFoundWhenBlankingFails checks design 9.9
// item 2: with the blanking step failed (the text still in messages.msg),
// the soft-delete condition alone excludes the message.
func TestSearchChatMessages_DeletedNotFoundWhenBlankingFails(t *testing.T) {
	wcs, db := newTestWebChatStoreWithMessages(t)
	defer func() { _ = db.Close() }()
	now := time.Now().UTC()
	insertTestMessage(t, db, "del", "proj-1", "topic-1", "user:a", "the secret plan", now)
	require.NoError(t, wcs.SetMessageDeleted(context.Background(), "del", now))
	var msg string
	require.NoError(t, db.QueryRow(`SELECT msg FROM messages WHERE id = 'del'`).Scan(&msg))
	require.Equal(t, "the secret plan", msg, "fixture: the text was not blanked")
	assert.Empty(t, searchIDs(t, wcs, ChatSearchFilter{Query: "secret", ProjectID: "proj-1"}))
}

// TestSearchChatMessages_EditedText checks design 9.9 item 3: an edited
// message is found by its new text and not by its old text.
func TestSearchChatMessages_EditedText(t *testing.T) {
	wcs, db := newTestWebChatStoreWithMessages(t)
	defer func() { _ = db.Close() }()
	insertTestMessage(t, db, "ed", "proj-1", "topic-1", "user:a", "original wording", time.Now().UTC())
	require.NoError(t, wcs.UpdateMessageContent(context.Background(), "ed", "revised wording"))
	assert.Empty(t, searchIDs(t, wcs, ChatSearchFilter{Query: "original", ProjectID: "proj-1"}))
	assert.Equal(t, []string{"ed"}, searchIDs(t, wcs, ChatSearchFilter{Query: "revised", ProjectID: "proj-1"}))
}

// legacySearchIDs runs the search query of the previous release (an
// unescaped LIKE with no soft-delete join) for the differential test.
func legacySearchIDs(t *testing.T, db *sql.DB, term, projectID string, limit int) []string {
	t.Helper()
	rows, err := db.Query(`SELECT id FROM messages
 WHERE channel = 'web' AND msg LIKE '%' || ? || '%' AND project_id = ?
 ORDER BY created DESC, id DESC LIMIT ?`, term, projectID, limit)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	return ids
}

// TestSearchChatMessages_DifferentialAgainstPreviousRelease checks
// acceptance 15.4: for terms without %, _ or \, results (set and order)
// equal the previous release's query on the same fixture, including paging.
func TestSearchChatMessages_DifferentialAgainstPreviousRelease(t *testing.T) {
	wcs, db := newTestWebChatStoreWithMessages(t)
	defer func() { _ = db.Close() }()
	rng := rand.New(rand.NewSource(7586))
	words := []string{"alpha", "Beta", "gamma", "délta", "日本語", "emoji🙂", "plan", "PLAN", "meeting", "notes"}
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 600; i++ {
		var b strings.Builder
		for j := 0; j < 1+rng.Intn(6); j++ {
			b.WriteString(words[rng.Intn(len(words))])
			b.WriteByte(' ')
		}
		// Some rows share a timestamp, so the id tiebreak is exercised.
		insertTestMessage(t, db, fmt.Sprintf("m%04d", i), "proj-1", "topic-1", "user:a", b.String(),
			base.Add(time.Duration(i/3)*time.Second))
	}
	for _, term := range []string{"alpha", "beta", "PLAN", "délta", "日本", "🙂", "ta ga", "zz-absent", "me"} {
		want := legacySearchIDs(t, db, term, "proj-1", 1000)
		// Page through the new search with a small page size.
		var got []string
		cursor := ""
		for {
			res, next, err := wcs.SearchChatMessages(context.Background(),
				ChatSearchFilter{Query: term, ProjectID: "proj-1", Limit: 37, Cursor: cursor})
			require.NoError(t, err)
			for _, r := range res {
				got = append(got, r.MessageID)
			}
			if next == "" {
				break
			}
			cursor = next
		}
		assert.Equal(t, want, got, "term %q", term)
	}
}

// newReaderBackedSearchStore builds a file-backed SQLite hub database, a
// web chat store whose searches run on the read-only search handle
// (entc.OpenSQLiteSearchReader), and returns the store and the main handle.
func newReaderBackedSearchStore(t *testing.T) (WebChatStore, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hub.db")
	client, err := entc.OpenSQLite("file:"+path+"?cache=shared", entc.PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	main := entc.SQLDB(client.Driver())
	require.NotNil(t, main)
	reader, err := entc.OpenSQLiteSearchReader(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Close() })
	wcs := NewWebChatStore(main, "sqlite", WithSearchDB(reader))
	require.NoError(t, wcs.Init())
	_, err = main.Exec(`CREATE TABLE IF NOT EXISTS conversations (
    id TEXT PRIMARY KEY, project_id TEXT, kind TEXT NOT NULL DEFAULT 'group',
    surface TEXT NOT NULL DEFAULT 'native', external_ref TEXT NOT NULL DEFAULT '',
    parent_ref TEXT NOT NULL DEFAULT '', display_name TEXT NOT NULL DEFAULT '',
    default_agent_id TEXT, drift_state TEXT NOT NULL DEFAULT 'active',
    last_activity_at DATETIME, last_message_seq INTEGER NOT NULL DEFAULT 0,
    created_at DATETIME, deleted_at DATETIME)`)
	require.NoError(t, err)
	_, err = main.Exec(`CREATE TABLE IF NOT EXISTS messages (
    id TEXT PRIMARY KEY, project_id TEXT NOT NULL, sender TEXT NOT NULL DEFAULT '',
    sender_id TEXT NOT NULL DEFAULT '', type TEXT NOT NULL DEFAULT 'chat',
    msg TEXT NOT NULL DEFAULT '', channel TEXT, thread_id TEXT, conversation_id TEXT, created DATETIME NOT NULL)`)
	require.NoError(t, err)
	return wcs, main
}

// TestSearchChatMessages_ReadOnlyHandle checks design 6.1: with WithSearchDB
// the search reads committed rows through the read-only handle, keeps the
// visibility predicates, and a timed-out search fails with an error that
// matches context.DeadlineExceeded and leaves the handle usable.
func TestSearchChatMessages_ReadOnlyHandle(t *testing.T) {
	wcs, main := newReaderBackedSearchStore(t)
	now := time.Now().UTC()
	insertTestMessage(t, main, "p1", "proj-1", "topic-1", "user:a", "needle in proj-1", now)
	insertTestMessage(t, main, "p2", "proj-2", "topic-2", "user:a", "needle in proj-2", now.Add(time.Second))
	insertTestMessage(t, main, "dm", "proj-1", "dm:agent:x:user:other", "user:a", "needle in a dm", now.Add(2*time.Second))

	sq := wcs.(*sqliteWebChatStore)
	require.NotNil(t, sq.SearchDB(), "the store must search on the reader")
	assert.Equal(t, []string{"p1"}, searchIDs(t, wcs, ChatSearchFilter{Query: "needle", ProjectID: "proj-1", DMParticipantUserID: "me"}))
	assert.Equal(t, []string{"p2", "p1"}, searchIDs(t, wcs, ChatSearchFilter{Query: "needle", ProjectIDs: []string{"proj-1", "proj-2"}, DMParticipantUserID: "me"}))

	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	_, _, err := wcs.SearchChatMessages(expired, ChatSearchFilter{Query: "needle", ProjectID: "proj-1"})
	require.Error(t, err)
	assert.True(t, isChatSearchTimeout(err), "error must classify as a timeout: %v", err)
	assert.Equal(t, []string{"p1"}, searchIDs(t, wcs, ChatSearchFilter{Query: "needle", ProjectID: "proj-1", DMParticipantUserID: "me"}), "reusable after the timeout")
}

func TestSearchGate(t *testing.T) {
	g := newSearchGate(2)
	keyAlpha := chatSearchKey{query: "alpha", projectID: "proj-1", limit: 50}
	keyBeta := chatSearchKey{query: "beta", projectID: "proj-1", limit: 50}
	keyGamma := chatSearchKey{query: "gamma", projectID: "proj-1", limit: 50}

	fA1, st, finA1 := g.acquire(context.Background(), "alice", keyAlpha, true)
	require.Equal(t, searchAcquired, st)

	// Same principal + identical key joins without taking a second slot.
	fAJoin, st, leaveAJoin := g.acquire(context.Background(), "alice", keyAlpha, true)
	require.Equal(t, searchJoined, st)
	assert.Same(t, fA1, fAJoin)
	assert.Len(t, g.slots, 1, "joining must not consume a second global slot")
	leaveAJoin(nil)

	// Another principal is unaffected and takes the second global slot.
	fB, st, finB := g.acquire(context.Background(), "bob", keyBeta, true)
	require.Equal(t, searchAcquired, st)

	// Third principal hits the global cap.
	_, st, _ = g.acquire(context.Background(), "carol", keyBeta, true)
	assert.Equal(t, searchBusy, st, "the global cap is honoured")

	// Same principal + different key preempts alice's first flight and waits
	// for it to unwind before acquiring the slot; bob is unaffected.
	preemptDone := make(chan struct{})
	var (
		fA2   *searchFlight
		stA2  searchAcquireStatus
		finA2 func(*chatSearchFlightResult)
	)
	go func() {
		defer close(preemptDone)
		fA2, stA2, finA2 = g.acquire(context.Background(), "alice", keyGamma, true)
	}()

	// Wait for alice's first flight to be canceled by preemption.
	select {
	case <-fA1.ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for alice's first search to be preempted")
	}
	assert.True(t, fA1.preempted.Load(), "alice's first flight must be marked preempted")
	assert.NoError(t, fB.ctx.Err(), "bob's flight must be unaffected by alice's preemption")

	// Release alice's first flight (idempotent); alice's second flight now acquires the slot.
	finA1(nil)
	finA1(nil) // idempotent
	select {
	case <-preemptDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for alice's second search to acquire")
	}
	require.Equal(t, searchAcquired, stA2)
	assert.NotSame(t, fA1, fA2)
	assert.NoError(t, fB.ctx.Err(), "bob's flight is still unaffected")

	// Global cap is still honoured (alice + bob hold 2 slots).
	_, st, _ = g.acquire(context.Background(), "dave", keyBeta, true)
	assert.Equal(t, searchBusy, st, "the double release did not free a second slot")

	finA2(nil)
	finB(nil)
	assert.Len(t, g.slots, 0)
	assert.Empty(t, g.inFlight)
	assert.Empty(t, g.activeSlot)
}

func TestSearchGate_DoesNotJoinCanceledFlight(t *testing.T) {
	g := newSearchGate(2)
	keyAlpha := chatSearchKey{query: "alpha", projectID: "proj-1", limit: 50}

	ctx1, cancel1 := context.WithCancel(context.Background())
	f1, st1, fin1 := g.acquire(ctx1, "alice", keyAlpha, true)
	require.Equal(t, searchAcquired, st1)

	// Owner disconnects; f1 is canceled while it still holds the slot and
	// remains in inFlight until fin1 runs.
	cancel1()
	select {
	case <-f1.ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for canceled flight context")
	}

	// An identical search arriving while f1 is unwinding must not join the
	// canceled flight; it waits for f1 to release the slot and acquires a fresh flight.
	done2 := make(chan struct{})
	var (
		f2   *searchFlight
		st2  searchAcquireStatus
		fin2 func(*chatSearchFlightResult)
	)
	go func() {
		defer close(done2)
		f2, st2, fin2 = g.acquire(context.Background(), "alice", keyAlpha, true)
	}()

	require.Eventually(t, func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		cur := g.inFlight["alice"]
		return cur != nil && cur != f1
	}, 2*time.Second, 5*time.Millisecond, "new caller should replace canceled flight instead of joining it")

	assert.False(t, f1.preempted.Load(), "already-canceled flight must not be marked preempted")

	fin1(nil)
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second search to acquire")
	}
	require.Equal(t, searchAcquired, st2)
	assert.NotSame(t, f1, f2)
	assert.NoError(t, f2.ctx.Err())

	fin2(nil)
	assert.Len(t, g.slots, 0)
	assert.Empty(t, g.inFlight)
	assert.Empty(t, g.activeSlot)
}

// setupSearchServer returns a server with a web chat store, alice and bob,
// and a project both can read, holding one matching web message.
func setupSearchServer(t *testing.T) (*Server, WebChatStore, *store.User, *store.User, *store.Project) {
	t.Helper()
	srv, s, alice, bob, project := setupDemoPolicyTest(t)
	dbp, ok := s.(interface{ DB() *sql.DB })
	require.True(t, ok, "test store must expose DB()")
	wcs := NewWebChatStore(dbp.DB(), "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)
	require.NoError(t, s.CreateMessage(context.Background(), &store.Message{
		ID:             tid("msg-needle"),
		ProjectID:      project.ID,
		Sender:         "user:x",
		Recipient:      "agent:y",
		Msg:            "needle text",
		Type:           "instruction",
		Channel:        "web",
		ConversationID: testEnsureConvForKey(t, s, project.ID, "topic-x"),
		CreatedAt:      time.Now().UTC(),
	}))
	return srv, wcs, alice, bob, project
}

func TestChatSearch_QueryLengthLimit(t *testing.T) {
	srv, _, alice, _, project := setupSearchServer(t)
	base := "/api/v1/chat/search?projectId=" + project.ID + "&q="
	rec := doRequestAsUser(t, srv, alice, http.MethodGet, base+url.QueryEscape(strings.Repeat("é", ChatSearchMaxQueryRunes)), nil)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = doRequestAsUser(t, srv, alice, http.MethodGet, base+url.QueryEscape(strings.Repeat("é", ChatSearchMaxQueryRunes+1)), nil)
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "at most 256 characters")
}

// TestChatSearch_PerPrincipalCap checks that when other principals fill the
// hub-wide cap a new caller gets 429 with Retry-After: 1, and when a slot is
// free another principal is not blocked.
func TestChatSearch_PerPrincipalCap(t *testing.T) {
	srv, wcs, alice, bob, project := setupSearchServer(t)
	_, st1, fin1 := srv.chatSearchGateFor(wcs).acquire(context.Background(), "other-1", chatSearchKey{query: "x"}, true)
	require.Equal(t, searchAcquired, st1)
	_, st2, fin2 := srv.chatSearchGateFor(wcs).acquire(context.Background(), "other-2", chatSearchKey{query: "y"}, true)
	require.Equal(t, searchAcquired, st2)
	path := "/api/v1/chat/search?q=needle&projectId=" + project.ID

	rec := doRequestAsUser(t, srv, alice, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
	assert.Equal(t, "1", rec.Header().Get("Retry-After"))
	assert.Contains(t, rec.Body.String(), "SEARCH_BUSY")

	// Free one slot: bob is not blocked by the other principal.
	fin1(nil)
	rec = doRequestAsUser(t, srv, bob, http.MethodGet, "/api/v1/chat/search?q=needle", nil)
	assert.Equal(t, http.StatusOK, rec.Code, "bob is not blocked: %s", rec.Body.String())

	fin2(nil)
	rec = doRequestAsUser(t, srv, alice, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

// coordinatedSearchStore lets tests synchronize on SearchChatMessages calls,
// track per-user concurrency, and unblock or cancel individual searches.
type coordinatedSearchStore struct {
	WebChatStore
	mu             sync.Mutex
	calls          int
	inFlightByUser map[string]int
	maxByUser      map[string]int
	onEnter        func(filter ChatSearchFilter) (release <-chan struct{})
}

func (c *coordinatedSearchStore) SearchChatMessages(ctx context.Context, f ChatSearchFilter) ([]ChatSearchResult, string, error) {
	c.mu.Lock()
	c.calls++
	if c.inFlightByUser == nil {
		c.inFlightByUser = make(map[string]int)
		c.maxByUser = make(map[string]int)
	}
	c.inFlightByUser[f.DMParticipantUserID]++
	if cur := c.inFlightByUser[f.DMParticipantUserID]; cur > c.maxByUser[f.DMParticipantUserID] {
		c.maxByUser[f.DMParticipantUserID] = cur
	}
	onEnter := c.onEnter
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		c.inFlightByUser[f.DMParticipantUserID]--
		c.mu.Unlock()
	}()

	if onEnter != nil {
		if rel := onEnter(f); rel != nil {
			select {
			case <-rel:
			case <-ctx.Done():
				return nil, "", searchError(ctx, "search messages", ctx.Err())
			}
		}
	}
	if ctx.Err() != nil {
		return nil, "", searchError(ctx, "search messages", ctx.Err())
	}
	return c.WebChatStore.SearchChatMessages(ctx, f)
}

func collectChatSearchOutcomes(t *testing.T, reader *sdkmetric.ManualReader) (outcomes map[string]uint64, busy int64) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	outcomes = make(map[string]uint64)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case "hub.chat.search.duration":
				hist, ok := m.Data.(metricdata.Histogram[float64])
				require.True(t, ok)
				for _, dp := range hist.DataPoints {
					if v, ok := dp.Attributes.Value("outcome"); ok {
						outcomes[v.AsString()] += dp.Count
					}
				}
			case "hub.chat.search.busy":
				sum, ok := m.Data.(metricdata.Sum[int64])
				require.True(t, ok)
				for _, dp := range sum.DataPoints {
					busy += dp.Value
				}
			}
		}
	}
	return outcomes, busy
}

// TestChatSearch_PreemptOnChangedQuery checks ptone/scion#11292: a new search
// from the same user with a different query cancels and replaces their
// in-flight search, keeps per-user concurrency at 1, and records outcome=preempted.
func TestChatSearch_PreemptOnChangedQuery(t *testing.T) {
	srv, wcs, alice, _, project := setupSearchServer(t)
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	metrics, err := NewOTelChatSearchMetrics(mp)
	require.NoError(t, err)
	srv.SetChatSearchMetrics(metrics)

	firstEntered := make(chan struct{})
	firstBlock := make(chan struct{})
	cs := &coordinatedSearchStore{
		WebChatStore: wcs,
		onEnter: func(f ChatSearchFilter) <-chan struct{} {
			if f.Query == "first" {
				close(firstEntered)
				return firstBlock
			}
			return nil
		},
	}
	srv.SetWebChatStore(cs)
	buf := captureSlog(t)

	rec1Ch := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec1Ch <- doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/search?q=first&projectId="+project.ID, nil)
	}()

	select {
	case <-firstEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("first search did not enter store")
	}

	// Second search with a different query preempts the first and succeeds.
	rec2 := doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/search?q=needle&projectId="+project.ID, nil)
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	assert.Contains(t, rec2.Body.String(), "needle text")

	rec1 := <-rec1Ch
	assert.Equal(t, http.StatusConflict, rec1.Code, rec1.Body.String())
	assert.Contains(t, rec1.Body.String(), "SEARCH_PREEMPTED")
	assert.NotContains(t, buf.String(), "chat search slow", "preempted search must not log a slow-search warning")

	cs.mu.Lock()
	maxConc := cs.maxByUser[alice.ID]
	cs.mu.Unlock()
	assert.Equal(t, 1, maxConc, "per-user concurrency limit must remain 1")

	outcomes, busy := collectChatSearchOutcomes(t, reader)
	assert.Equal(t, uint64(1), outcomes[chatSearchOutcomePreempted])
	assert.Equal(t, uint64(1), outcomes[chatSearchOutcomeOK])
	assert.Zero(t, busy)
}

// TestChatSearch_PreemptOnChangedScope checks ptone/scion#11292: switching
// search scope (e.g. conversation -> all conversations) for the same query
// preempts the in-flight search instead of returning 429 SEARCH_BUSY.
func TestChatSearch_PreemptOnChangedScope(t *testing.T) {
	srv, wcs, alice, _, project := setupSearchServer(t)
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	metrics, err := NewOTelChatSearchMetrics(mp)
	require.NoError(t, err)
	srv.SetChatSearchMetrics(metrics)

	firstEntered := make(chan struct{})
	firstBlock := make(chan struct{})
	cs := &coordinatedSearchStore{
		WebChatStore: wcs,
		onEnter: func(f ChatSearchFilter) <-chan struct{} {
			if f.ProjectID == project.ID && len(f.ProjectIDs) == 0 {
				close(firstEntered)
				return firstBlock
			}
			return nil
		},
	}
	srv.SetWebChatStore(cs)

	rec1Ch := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec1Ch <- doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/search?q=needle&projectId="+project.ID, nil)
	}()

	select {
	case <-firstEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("scoped search did not enter store")
	}

	// Switch to "All conversations" (unscoped) for the same query.
	rec2 := doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/search?q=needle", nil)
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	assert.Contains(t, rec2.Body.String(), "needle text")

	rec1 := <-rec1Ch
	assert.Equal(t, http.StatusConflict, rec1.Code, rec1.Body.String())
	assert.Contains(t, rec1.Body.String(), "SEARCH_PREEMPTED")

	outcomes, busy := collectChatSearchOutcomes(t, reader)
	assert.Equal(t, uint64(1), outcomes[chatSearchOutcomePreempted])
	assert.Equal(t, uint64(1), outcomes[chatSearchOutcomeOK])
	assert.Zero(t, busy)
}

// TestChatSearch_JoinIdenticalQuery checks ptone/scion#11292: an identical
// concurrent search from the same user joins the in-progress search, runs the
// store query only once, and delivers the same result to both callers.
func TestChatSearch_JoinIdenticalQuery(t *testing.T) {
	srv, wcs, alice, _, project := setupSearchServer(t)
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	metrics, err := NewOTelChatSearchMetrics(mp)
	require.NoError(t, err)
	srv.SetChatSearchMetrics(metrics)

	entered := make(chan struct{})
	release := make(chan struct{})
	cs := &coordinatedSearchStore{
		WebChatStore: wcs,
		onEnter: func(ChatSearchFilter) <-chan struct{} {
			select {
			case <-entered:
			default:
				close(entered)
			}
			return release
		},
	}
	srv.SetWebChatStore(cs)

	path := "/api/v1/chat/search?q=needle&projectId=" + project.ID
	rec1Ch := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec1Ch <- doRequestAsUser(t, srv, alice, http.MethodGet, path, nil)
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("first search did not enter store")
	}

	rec2Ch := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec2Ch <- doRequestAsUser(t, srv, alice, http.MethodGet, path, nil)
	}()

	// Wait until the second caller has attached as a waiter on alice's flight.
	gate := srv.chatSearchGateFor(cs)
	require.Eventually(t, func() bool {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		f := gate.inFlight[alice.ID]
		return f != nil && f.waiters == 2
	}, 2*time.Second, 5*time.Millisecond, "second identical search should join in-flight search")

	close(release)

	rec1 := <-rec1Ch
	rec2 := <-rec2Ch
	require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	assert.Contains(t, rec1.Body.String(), "needle text")
	assert.Equal(t, rec1.Body.String(), rec2.Body.String())

	cs.mu.Lock()
	calls := cs.calls
	cs.mu.Unlock()
	assert.Equal(t, 1, calls, "joined search must not execute a second store query")

	outcomes, busy := collectChatSearchOutcomes(t, reader)
	assert.Equal(t, uint64(1), outcomes[chatSearchOutcomeOK])
	assert.Zero(t, outcomes[chatSearchOutcomePreempted])
	assert.Zero(t, busy)
}

// slowUnwindSearchStore holds its first SearchChatMessages call until
// firstRelease closes (even after ctx is canceled) so tests can exercise a
// new caller arriving while a canceled flight is still unwinding.
type slowUnwindSearchStore struct {
	WebChatStore
	calls        atomic.Int32
	firstEntered chan struct{}
	firstRelease chan struct{}
}

func (s *slowUnwindSearchStore) SearchChatMessages(ctx context.Context, f ChatSearchFilter) ([]ChatSearchResult, string, error) {
	if s.calls.Add(1) == 1 {
		close(s.firstEntered)
		<-s.firstRelease
		if ctx.Err() != nil {
			return nil, "", searchError(ctx, "search messages", ctx.Err())
		}
	}
	return s.WebChatStore.SearchChatMessages(ctx, f)
}

// TestChatSearch_DoesNotJoinCanceledFlight verifies that a new identical search
// arriving while the user's previous flight has been canceled (its caller left)
// and is still unwinding does not join the dying flight and receive an empty
// canceled response.
func TestChatSearch_DoesNotJoinCanceledFlight(t *testing.T) {
	srv, wcs, alice, _, project := setupSearchServer(t)
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	metrics, err := NewOTelChatSearchMetrics(mp)
	require.NoError(t, err)
	srv.SetChatSearchMetrics(metrics)

	firstEntered := make(chan struct{})
	firstRelease := make(chan struct{})
	ss := &slowUnwindSearchStore{
		WebChatStore: wcs,
		firstEntered: firstEntered,
		firstRelease: firstRelease,
	}
	srv.SetWebChatStore(ss)

	token, _, _, err := srv.userTokenService.GenerateTokenPair(alice.ID, alice.Email, alice.DisplayName, alice.Role, ClientTypeWeb)
	require.NoError(t, err)
	path := "/api/v1/chat/search?q=needle&projectId=" + project.ID

	reqCtx1, cancel1 := context.WithCancel(context.Background())
	req1 := httptest.NewRequest(http.MethodGet, path, nil).WithContext(reqCtx1)
	req1.Header.Set("Authorization", "Bearer "+token)
	rec1 := httptest.NewRecorder()
	req1Done := make(chan struct{})
	go func() {
		defer close(req1Done)
		srv.Handler().ServeHTTP(rec1, req1)
	}()

	select {
	case <-firstEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("first search did not enter store")
	}

	gate := srv.chatSearchGateFor(ss)
	gate.mu.Lock()
	f1 := gate.inFlight[alice.ID]
	gate.mu.Unlock()
	require.NotNil(t, f1)

	// Cancel the first request while its store call is still unwinding.
	cancel1()
	select {
	case <-f1.ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first flight to cancel")
	}

	// Send an identical search while f1 is still unwinding.
	rec2Ch := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec2Ch <- doRequestAsUser(t, srv, alice, http.MethodGet, path, nil)
	}()

	require.Eventually(t, func() bool {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		cur := gate.inFlight[alice.ID]
		return cur != nil && cur != f1
	}, 2*time.Second, 5*time.Millisecond, "second search should not join canceled flight")

	close(firstRelease)
	<-req1Done

	rec2 := <-rec2Ch
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	assert.Contains(t, rec2.Body.String(), "needle text")
	assert.Equal(t, int32(2), ss.calls.Load())

	outcomes, busy := collectChatSearchOutcomes(t, reader)
	assert.Equal(t, uint64(1), outcomes[chatSearchOutcomeCanceled])
	assert.Equal(t, uint64(1), outcomes[chatSearchOutcomeOK])
	assert.Zero(t, outcomes[chatSearchOutcomePreempted])
	assert.Zero(t, busy)
}

// TestChatSearch_AnotherUserUnaffected checks ptone/scion#11292: one user
// preempting their own in-flight search does not cancel or block another
// user's concurrent search.
func TestChatSearch_AnotherUserUnaffected(t *testing.T) {
	srv, wcs, alice, bob, project := setupSearchServer(t)

	bobEntered := make(chan struct{})
	bobRelease := make(chan struct{})
	aliceFirstEntered := make(chan struct{})
	aliceFirstBlock := make(chan struct{})
	cs := &coordinatedSearchStore{
		WebChatStore: wcs,
		onEnter: func(f ChatSearchFilter) <-chan struct{} {
			switch {
			case f.DMParticipantUserID == bob.ID:
				close(bobEntered)
				return bobRelease
			case f.DMParticipantUserID == alice.ID && f.Query == "first":
				close(aliceFirstEntered)
				return aliceFirstBlock
			default:
				return nil
			}
		},
	}
	srv.SetWebChatStore(cs)

	// Give bob his own project so his scoped search reaches SearchChatMessages.
	bobProject := &store.Project{
		ID:        tid("proj-bob"),
		Name:      "bob-proj",
		Slug:      "bob-proj",
		OwnerID:   bob.ID,
		CreatedBy: bob.ID,
		Created:   time.Now(),
		Updated:   time.Now(),
	}
	require.NoError(t, srv.store.CreateProject(context.Background(), bobProject))
	srv.seedProjectCreatorMembership(context.Background(), bobProject)
	bobRecCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		bobRecCh <- doRequestAsUser(t, srv, bob, http.MethodGet, "/api/v1/chat/search?q=bobterm&projectId="+bobProject.ID, nil)
	}()

	select {
	case <-bobEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("bob's search did not enter store")
	}

	// Alice starts a search and preempts it with a second search while bob is still running.
	aliceRec1Ch := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		aliceRec1Ch <- doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/search?q=first&projectId="+project.ID, nil)
	}()

	select {
	case <-aliceFirstEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("alice's first search did not enter store")
	}

	aliceRec2 := doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/search?q=needle&projectId="+project.ID, nil)
	require.Equal(t, http.StatusOK, aliceRec2.Code, aliceRec2.Body.String())
	assert.Contains(t, aliceRec2.Body.String(), "needle text")

	aliceRec1 := <-aliceRec1Ch
	assert.Equal(t, http.StatusConflict, aliceRec1.Code, aliceRec1.Body.String())

	// Release bob's search: it must still succeed unaffected.
	close(bobRelease)
	bobRec := <-bobRecCh
	assert.Equal(t, http.StatusOK, bobRec.Code, "bob's search must succeed unaffected: %s", bobRec.Body.String())
}

// blockingSearchStore wraps a WebChatStore; its search waits for the
// context to end, as an interrupted statement does, and returns its error.
type blockingSearchStore struct {
	WebChatStore
}

func (b blockingSearchStore) SearchChatMessages(ctx context.Context, _ ChatSearchFilter) ([]ChatSearchResult, string, error) {
	<-ctx.Done()
	return nil, "", searchError(ctx, "search messages", ctx.Err())
}

// TestChatSearch_TimeoutIs503 checks design 9.9: a timed-out search returns
// 503 SEARCH_TIMEOUT with no partial results, within the limit plus a
// margin, and releases its gate slot.
func TestChatSearch_TimeoutIs503(t *testing.T) {
	srv, wcs, alice, _, project := setupSearchServer(t)
	srv.config.ChatSearchTimeout = 50 * time.Millisecond
	srv.SetWebChatStore(blockingSearchStore{wcs})
	start := time.Now()
	rec := doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/search?q=needle&projectId="+project.ID, nil)
	elapsed := time.Since(start)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "SEARCH_TIMEOUT")
	assert.Contains(t, rec.Body.String(), "Search took too long. Try a longer phrase or search one space.")
	assert.NotContains(t, rec.Body.String(), "results")
	// A loose bound for default CI (loaded runners, -race); the tight
	// limit-plus-200-ms check is L2 in the chatsearchbench harness.
	assert.Less(t, elapsed, 50*time.Millisecond+2*time.Second)

	srv.SetWebChatStore(wcs)
	rec = doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/search?q=needle&projectId="+project.ID, nil)
	assert.Equal(t, http.StatusOK, rec.Code, "the slot was released: %s", rec.Body.String())
}

// TestChatSearch_SlowLogCarriesNoTermOrIdentifier checks acceptance 15.6:
// the slow-search line (here written for a timed-out search) carries the
// shape only, never the term, a conversation key, a user ID or a project ID.
func TestChatSearch_SlowLogCarriesNoTermOrIdentifier(t *testing.T) {
	srv, wcs, alice, _, project := setupSearchServer(t)
	srv.config.ChatSearchTimeout = 20 * time.Millisecond
	srv.SetWebChatStore(blockingSearchStore{wcs})
	buf := captureSlog(t)
	const term = "zq-distinctive-term"
	logged := 0
	for _, scope := range []string{"&projectId=" + project.ID, "&key=" + url.QueryEscape("dm:user:"+alice.ID+":user:"+tid("peer")), ""} {
		buf.Reset()
		rec := doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/search?q="+term+scope, nil)
		if rec.Code != http.StatusServiceUnavailable {
			continue // a scope refused before the search (e.g. a DM key check) writes no search line
		}
		logged++
		out := buf.String()
		require.Contains(t, out, "chat search slow", "scope %q", scope)
		assert.Contains(t, out, "term_len=19")
		for _, secret := range []string{term, alice.ID, project.ID, "dm:user"} {
			assert.NotContains(t, out, secret, "scope %q leaked %q", scope, secret)
		}
	}
	// Positive control: the project scope always reaches the search, so a
	// pass cannot come from every scope being skipped.
	require.GreaterOrEqual(t, logged, 1, "no scope reached the search")
}

// TestRecordChatSearch_OKFastIsSilent checks that a fast successful search
// writes no log line, nor do a busy refusal or a canceled search (a debug
// line at most), and that a slow search does.
func TestRecordChatSearch_OKFastIsSilent(t *testing.T) {
	srv, _ := testServer(t)
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	srv.recordChatSearch(context.Background(), logger, chatSearchShape{outcome: chatSearchOutcomeOK, duration: time.Millisecond})
	srv.recordChatSearchBusy(context.Background(), chatSearchShape{backend: "sqlite"})
	srv.recordChatSearch(context.Background(), logger, chatSearchShape{outcome: chatSearchOutcomeCanceled, duration: 5 * time.Second})
	srv.recordChatSearch(context.Background(), logger, chatSearchShape{outcome: chatSearchOutcomePreempted, duration: 5 * time.Second})
	assert.Empty(t, buf.String())
	srv.recordChatSearch(context.Background(), logger, chatSearchShape{outcome: chatSearchOutcomeOK, duration: time.Second})
	assert.Contains(t, buf.String(), "chat search slow")
}

// TestRecordChatSearch_SlowLineCarriesNoRequestID checks round-1 item R1-08:
// the slow-search line carries no request id even when the request context
// has one and the logger is the hub's request-id handler. A positive control
// shows that handler does add the id to a line logged with the context.
func TestRecordChatSearch_SlowLineCarriesNoRequestID(t *testing.T) {
	srv, _ := testServer(t)
	var buf bytes.Buffer
	logger := slog.New(logging.NewRequestIDHandler(slog.NewJSONHandler(&buf, nil)))
	ctx := logging.ContextWithRequestMeta(context.Background(), &logging.RequestMeta{RequestID: "req-zq-7586"})

	logger.WarnContext(ctx, "control")
	require.Contains(t, buf.String(), "req-zq-7586", "control: the handler adds the request id to a line with the context")
	buf.Reset()

	srv.recordChatSearch(ctx, logger, chatSearchShape{outcome: chatSearchOutcomeTimeout, duration: 3 * time.Second})
	out := buf.String()
	require.Contains(t, out, "chat search slow")
	assert.NotContains(t, out, "req-zq-7586")
	assert.NotContains(t, out, logging.AttrRequestID)
}

func TestEffectiveChatSearchCap(t *testing.T) {
	for _, tc := range []struct {
		configured int
		backend    string
		pool       int
		want       int
		clamped    bool
	}{
		{2, "postgres", 5, 1, true},
		{2, "postgres", 8, 2, false},
		{2, "postgres", 20, 2, false},
		{8, "postgres", 20, 5, true},
		{0, "postgres", 5, 1, true}, // the default (2) clamped at the default pool
		{0, "postgres", 0, 1, true}, // an unknown pool reads as the default 5
		{2, "postgres", 3, 1, true}, // never below 1
		{0, "sqlite", 0, 2, false},  // the default on SQLite
		{8, "sqlite", 1, 8, false},  // no clamp on SQLite
	} {
		got, clamped := EffectiveChatSearchCap(tc.configured, tc.backend, tc.pool)
		assert.Equal(t, tc.want, got, "%+v", tc)
		assert.Equal(t, tc.clamped, clamped, "%+v", tc)
	}
}

func TestChatSearchCapStartupLine(t *testing.T) {
	line, ok := ChatSearchCapStartupLine(2, "postgres", 5)
	require.True(t, ok)
	assert.Equal(t, "Chat search: max_concurrent 2 lowered to 1 (a quarter of the Postgres pool of 5)", line)
	_, ok = ChatSearchCapStartupLine(2, "postgres", 8)
	assert.False(t, ok, "no line when the clamp does not lower the value")
	_, ok = ChatSearchCapStartupLine(8, "sqlite", 1)
	assert.False(t, ok, "no clamp on SQLite")
}

// TestChatSearchGate_PostgresPoolFive checks design v4 erratum E1 on the
// gate: with the default Postgres pool of 5 the hub-wide cap is 1, so while
// one principal holds the slot a second principal is refused (429).
func TestChatSearchGate_PostgresPoolFive(t *testing.T) {
	srv, _ := testServer(t)
	srv.config.DatabaseMaxOpenConns = 5
	g := srv.chatSearchGateFor(&pgWebChatStore{})
	assert.Equal(t, 1, cap(g.slots))
	_, st, finishA := g.acquire(context.Background(), "alice", chatSearchKey{query: "a"}, true)
	require.Equal(t, searchAcquired, st)
	_, st, _ = g.acquire(context.Background(), "bob", chatSearchKey{query: "b"}, true)
	assert.Equal(t, searchBusy, st, "a second principal is refused while the one Postgres slot is held")
	finishA(nil)
	_, st, finishB := g.acquire(context.Background(), "bob", chatSearchKey{query: "b"}, true)
	assert.Equal(t, searchAcquired, st)
	finishB(nil)
}

// stallingListStore makes ListProjects wait for its context to end while
// armed, as an enumeration that crosses the search deadline does.
type stallingListStore struct {
	store.Store
	fault *storeFaultSwitch
}

func (s stallingListStore) ListProjects(ctx context.Context, f store.ProjectFilter, o store.ListOptions) (*store.ListResult[store.Project], error) {
	if s.fault.Active() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.Store.ListProjects(ctx, f, o)
}

// countingSearchStore counts SearchChatMessages calls.
type countingSearchStore struct {
	WebChatStore
	calls *atomic.Int64
}

func (c countingSearchStore) SearchChatMessages(ctx context.Context, f ChatSearchFilter) ([]ChatSearchResult, string, error) {
	c.calls.Add(1)
	return c.WebChatStore.SearchChatMessages(ctx, f)
}

// TestChatSearch_EnumerationDeadlineIs503 checks design v4 erratum E1: the
// limit covers project enumeration, and a deadline hit there answers 503
// SEARCH_TIMEOUT (never 500) without calling the store.
func TestChatSearch_EnumerationDeadlineIs503(t *testing.T) {
	srv, s, alice, _, _, _, fault := setupDemoPolicyTestWithFault(t, func(inner store.Store, f *storeFaultSwitch) stallingListStore {
		return stallingListStore{Store: inner, fault: f}
	})
	dbp, ok := s.(interface{ DB() *sql.DB })
	require.True(t, ok)
	wcs := NewWebChatStore(dbp.DB(), "sqlite")
	require.NoError(t, wcs.Init())
	var calls atomic.Int64
	srv.SetWebChatStore(countingSearchStore{WebChatStore: wcs, calls: &calls})
	srv.config.ChatSearchTimeout = 50 * time.Millisecond
	fault.Arm()

	rec := doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/search?q=needle", nil)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "SEARCH_TIMEOUT")
	assert.NotContains(t, rec.Body.String(), "failed to list projects")
	assert.Zero(t, calls.Load(), "the store is not called after an enumeration timeout")
}

// stallingTopicStore returns one topic result fast, then makes GetTopic (the
// name enrichment) wait for its context to end.
type stallingTopicStore struct {
	WebChatStore
	projectID string
}

func (s stallingTopicStore) SearchChatMessages(context.Context, ChatSearchFilter) ([]ChatSearchResult, string, error) {
	return []ChatSearchResult{{MessageID: "m1", ConversationKey: "topic-slow", ProjectID: s.projectID, Content: "needle"}}, "", nil
}

func (s stallingTopicStore) GetTopic(ctx context.Context, _ string) (*WebChatTopic, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestChatSearch_EnrichmentDeadlineKeepsResults checks design v4 erratum
// E1: name enrichment is best-effort, so a deadline that passes there answers
// 200 with the results (the names that did not resolve stay empty).
func TestChatSearch_EnrichmentDeadlineKeepsResults(t *testing.T) {
	srv, wcs, alice, _, project := setupSearchServer(t)
	srv.config.ChatSearchTimeout = 50 * time.Millisecond
	srv.SetWebChatStore(stallingTopicStore{WebChatStore: wcs, projectID: project.ID})
	rec := doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/search?q=needle&projectId="+project.ID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"messageId":"m1"`)
}

// TestChatSearch_ClientAbortIsCanceled checks round-1 item R1-04: a search
// whose client goes away is recorded as canceled, writes no slow line and no
// error body.
func TestChatSearch_ClientAbortIsCanceled(t *testing.T) {
	srv, wcs, alice, _, project := setupSearchServer(t)
	srv.SetWebChatStore(blockingSearchStore{wcs})
	buf := captureSlog(t)
	token, _, _, err := srv.userTokenService.GenerateTokenPair(alice.ID, alice.Email, alice.DisplayName, alice.Role, ClientTypeWeb)
	require.NoError(t, err)
	reqCtx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/api/v1/chat/search?q=needle&projectId="+project.ID, nil).WithContext(reqCtx)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	time.AfterFunc(50*time.Millisecond, cancel)
	srv.Handler().ServeHTTP(rec, req)
	assert.Empty(t, rec.Body.String(), "no error body for a client that went away")
	assert.NotContains(t, buf.String(), "chat search slow")
}

// TestChatSearch_InvalidCursorWritesNoSlowLine checks round-2 item R2-02: an
// invalid cursor is a client error that ran no query, so it answers 400 and
// writes no "chat search slow" line.
func TestChatSearch_InvalidCursorWritesNoSlowLine(t *testing.T) {
	srv, _, alice, _, project := setupSearchServer(t)
	buf := captureSlog(t)
	rec := doRequestAsUser(t, srv, alice, http.MethodGet,
		"/api/v1/chat/search?q=needle&projectId="+project.ID+"&cursor="+url.QueryEscape("not-a-time|x"), nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.NotContains(t, buf.String(), "chat search slow")
}

func TestChatSearchScope(t *testing.T) {
	assert.Equal(t, "conversation", chatSearchScope("topic-1", "proj-1"))
	assert.Equal(t, "project", chatSearchScope("", "proj-1"))
	assert.Equal(t, "all", chatSearchScope("", ""))
}

// TestChatSearch_ScopeLookupDeadlineKeepsScope checks round-3 item R3-01: a
// conversation-scoped search whose deadline passes inside the topic lookup
// answers 503 and is recorded with scope=conversation, not scope=all.
func TestChatSearch_ScopeLookupDeadlineKeepsScope(t *testing.T) {
	srv, wcs, alice, _, project := setupSearchServer(t)
	srv.config.ChatSearchTimeout = 50 * time.Millisecond
	srv.SetWebChatStore(stallingTopicStore{WebChatStore: wcs, projectID: project.ID})
	buf := captureSlog(t)
	rec := doRequestAsUser(t, srv, alice, http.MethodGet, "/api/v1/chat/search?q=needle&key=topic-slow", nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	out := buf.String()
	require.Contains(t, out, "chat search slow")
	assert.Contains(t, out, "scope=conversation")
	assert.NotContains(t, out, "scope=all")
}

// TestSearchChatMessages_ReaderPagesWithCursor checks round-3 item R3-02: the
// keyset cursor (bound as a time.Time against messages.created) pages through
// every row on the read-only search handle, whose DSN entc rebuilds, including
// rows that share a timestamp, newest first.
func TestSearchChatMessages_ReaderPagesWithCursor(t *testing.T) {
	wcs, main := newReaderBackedSearchStore(t)
	require.NotNil(t, wcs.(*sqliteWebChatStore).SearchDB(), "the store must search on the reader")
	base := time.Date(2026, 11, 9, 12, 0, 0, 123456789, time.UTC)
	for i := 0; i < 7; i++ {
		insertTestMessage(t, main, fmt.Sprintf("m%d", i), "proj-1", "topic-1", "user:a", "needle", base.Add(time.Duration(i)*time.Second))
	}
	insertTestMessage(t, main, "m3b", "proj-1", "topic-1", "user:a", "needle", base.Add(3*time.Second))
	want := []string{"m6", "m5", "m4", "m3b", "m3", "m2", "m1", "m0"}

	var got []string
	cursor := ""
	for page := 0; page < 10; page++ {
		res, next, err := wcs.SearchChatMessages(context.Background(),
			ChatSearchFilter{Query: "needle", ProjectID: "proj-1", Limit: 3, Cursor: cursor})
		require.NoError(t, err)
		for _, r := range res {
			got = append(got, r.MessageID)
		}
		if next == "" {
			break
		}
		cursor = next
	}
	assert.Equal(t, want, got)
}
