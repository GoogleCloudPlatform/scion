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

package logqueryhttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const testToken = "s3cret-token"

var allFilters = []string{"log", "agentId", "projectId", "brokerId", "participantId", "hub", "sources", "minSeverity", "search", "since", "until"}

// adapter is a stub adapter: caps answers capabilities, handle the rest.
type adapter struct {
	caps      Capabilities
	capsCalls int
	handle    http.HandlerFunc
}

func (a *adapter) start(t *testing.T) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+testToken {
			t.Errorf("Authorization = %q", got)
		}
		if r.URL.Path == "/base"+PathCapabilities {
			a.capsCalls++
			_ = json.NewEncoder(w).Encode(a.caps)
			return
		}
		a.handle(w, r)
	}))
	t.Cleanup(srv.Close)
	c, err := New(Config{URL: srv.URL + "/base/", Token: testToken})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func fullCaps() Capabilities {
	return Capabilities{Version: Version, Filters: allFilters, Features: []string{FeatureTail}}
}

func entry(id string, labels map[string]string) Entry {
	return Entry{Timestamp: time.Unix(1, 0).UTC(), Severity: "INFO", Message: id, InsertID: id, Labels: labels}
}

func ids(entries []Entry) string {
	var out []string
	for _, e := range entries {
		out = append(out, e.InsertID)
	}
	return strings.Join(out, ",")
}

func TestNew_Refuses(t *testing.T) {
	for _, cfg := range []Config{
		{URL: "", Token: "t"},
		{URL: "adapter:8080", Token: "t"},
		{URL: "ftp://adapter", Token: "t"},
		{URL: "http://", Token: "t"},
		{URL: "http://user:hunter2@adapter", Token: "t"},
		{URL: "http://adapter?x=1", Token: "t"},
		{URL: "http://adapter#f", Token: "t"},
		{URL: "http://user:hunter2@adapter:bad", Token: "t"},
		{URL: "http://adapter", Token: "  "},
	} {
		_, err := New(cfg)
		if err == nil {
			t.Errorf("New(%q) succeeded", cfg.URL)
		} else if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("New error leaks the password: %v", err)
		}
	}
}

func TestQuery_RequestAndScope(t *testing.T) {
	var got map[string]any
	a := &adapter{caps: fullCaps()}
	a.handle = func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/base"+PathQuery {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		_ = json.NewEncoder(w).Encode(QueryResponse{Entries: []Entry{
			entry("ok", map[string]string{"agent_id": "a1", "project_id": "p1"}),
			entry("other-agent", map[string]string{"agent_id": "a2", "project_id": "p1"}),
			entry("other-project", map[string]string{"agent_id": "a1", "project_id": "p2"}),
			entry("no-labels", nil),
		}})
	}
	c := a.start(t)
	since := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	entries, err := c.Query(context.Background(), QueryRequest{
		Filter: Filter{AgentID: "a1", ProjectID: "p1", MinSeverity: "ERROR"}, Since: &since, Limit: 5000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ids(entries) != "ok" {
		t.Errorf("entries = %s, want ok", ids(entries))
	}
	want := map[string]any{"agentId": "a1", "projectId": "p1", "minSeverity": "ERROR", "since": "2026-01-02T03:04:05.000000006Z", "limit": float64(MaxLimit)}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("body = %v, want %v", got, want)
	}
}

func TestFilterPermits(t *testing.T) {
	sent := entry("m", map[string]string{"sender_id": "u1", "recipient_id": "a1"})
	for name, tc := range map[string]struct {
		f    Filter
		e    Entry
		want bool
	}{
		"no scope":                          {Filter{Search: "x"}, sent, true},
		"message agent as recipient":        {Filter{Log: "scion-messages", AgentID: "a1"}, sent, true},
		"message agent as sender":           {Filter{Log: "scion-messages", AgentID: "u1"}, sent, true},
		"message of another agent":          {Filter{Log: "scion-messages", AgentID: "a2"}, sent, false},
		"agent_id is not a message party":   {Filter{Log: "scion-messages", AgentID: "a2"}, entry("m", map[string]string{"agent_id": "a2"}), false},
		"a party is not agent_id elsewhere": {Filter{AgentID: "a1"}, sent, false},
		"participant":                       {Filter{ParticipantID: "u1"}, sent, true},
		"other participant":                 {Filter{Log: "scion-messages", AgentID: "a1", ParticipantID: "u2"}, sent, false},
		"message log is not an agent log":   {Filter{AgentID: "a1"}, Entry{LogName: "projects/p/logs/scion-messages", Labels: map[string]string{"agent_id": "a1"}}, false},
		"agent log":                         {Filter{AgentID: "a1"}, Entry{LogName: "scion-agents", Labels: map[string]string{"agent_id": "a1"}}, true},
		"hub":                               {Filter{Hub: "h1"}, entry("h", map[string]string{"hub": "h1"}), true},
		"other hub":                         {Filter{Hub: "h1"}, entry("h", map[string]string{"hub": "h2"}), false},
		"no hub label":                      {Filter{Hub: "h1"}, sent, false},
		"participant on any log":            {Filter{ParticipantID: "u2"}, entry("s", map[string]string{"agent_id": "u2"}), false},
	} {
		if got := tc.f.permits(tc.e); got != tc.want {
			t.Errorf("%s: permits = %v, want %v", name, got, tc.want)
		}
	}
}

func TestQuery_LimitAndInsertID(t *testing.T) {
	resp := []Entry{entry("1", nil), entry("2", nil), entry("3", nil)}
	a := &adapter{caps: fullCaps(), handle: func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(QueryResponse{Entries: resp})
	}}
	c := a.start(t)
	entries, err := c.Query(context.Background(), QueryRequest{Limit: 2})
	if err != nil || ids(entries) != "1,2" {
		t.Errorf("entries = %s, %v; want 1,2", ids(entries), err)
	}
	resp = []Entry{entry("", nil)}
	if _, err := c.Query(context.Background(), QueryRequest{}); !errors.Is(err, errNoInsertID) {
		t.Errorf("err = %v, want errNoInsertID", err)
	}
	if a.capsCalls != 1 {
		t.Errorf("capabilities read %d times, want 1", a.capsCalls)
	}
}

func TestCapabilities(t *testing.T) {
	a := &adapter{handle: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"entries":[]}`)) }}
	c := a.start(t)
	ctx := context.Background()
	now := time.Now()
	c.now = func() time.Time { return now }

	a.caps = Capabilities{Version: 2, Filters: allFilters}
	if _, err := c.Query(ctx, QueryRequest{}); err == nil || !strings.Contains(err.Error(), "version 2") {
		t.Errorf("version mismatch: err = %v", err)
	}
	// An unsupported filter is refused before the query is sent.
	now = now.Add(capabilitiesRetry)
	a.caps = Capabilities{Version: Version, Filters: []string{"agentId"}}
	if _, err := c.Query(ctx, QueryRequest{Filter: Filter{AgentID: "a", ParticipantID: "u"}}); !errors.Is(err, ErrUnsupportedFilter) || !strings.Contains(err.Error(), "participantId") {
		t.Errorf("unsupported filter: err = %v", err)
	}
	if _, _, err := c.Tail(ctx, Filter{AgentID: "a"}); !errors.Is(err, ErrTailUnsupported) {
		t.Errorf("tail: err = %v", err)
	}
	if _, err := c.Query(ctx, QueryRequest{Filter: Filter{AgentID: "a"}}); err != nil {
		t.Errorf("supported filter: err = %v", err)
	}
	// Refused requests reuse the capabilities for capabilitiesRetry.
	if a.capsCalls != 2 {
		t.Errorf("capabilities read %d times, want 2", a.capsCalls)
	}
	// An upgraded adapter is then seen without waiting for the TTL.
	a.caps = fullCaps()
	now = now.Add(capabilitiesRetry)
	if _, err := c.Query(ctx, QueryRequest{Filter: Filter{ParticipantID: "u"}}); err != nil {
		t.Errorf("after upgrade: %v", err)
	}
	// So is one that adds a feature.
	a.caps = Capabilities{Version: Version, Filters: allFilters}
	now = now.Add(capabilitiesTTL)
	if _, _, err := c.Tail(ctx, Filter{}); !errors.Is(err, ErrTailUnsupported) {
		t.Errorf("tail after the feature was removed: err = %v", err)
	}
	a.caps = fullCaps()
	now = now.Add(capabilitiesRetry)
	if err := c.checkCapabilities(ctx, nil, true); err != nil {
		t.Errorf("tail after upgrade: %v", err)
	}
	calls := a.capsCalls
	now = now.Add(capabilitiesTTL)
	if _, err := c.Query(ctx, QueryRequest{}); err != nil || a.capsCalls != calls+1 {
		t.Errorf("after the TTL: err = %v, calls %d -> %d", err, calls, a.capsCalls)
	}
}

type otherTransport struct{ http.RoundTripper }

// TestNew_ReplacedDefaultTransport checks that New works when another
// package has wrapped http.DefaultTransport.
func TestNew_ReplacedDefaultTransport(t *testing.T) {
	saved := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = saved })
	http.DefaultTransport = otherTransport{saved}
	c, err := New(Config{URL: "http://adapter", Token: "t"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tr := c.http.Transport.(*http.Transport)
	if tr.DialContext == nil || tr.TLSHandshakeTimeout == 0 || tr.IdleConnTimeout == 0 || tr.MaxIdleConns == 0 || !tr.ForceAttemptHTTP2 {
		t.Errorf("fallback transport lacks a timeout or limit: %+v", tr)
	}
}

// TestTail_OpeningIsBounded checks that an adapter that stalls while a tail
// opens cannot hold the caller, with either transport.
func TestTail_OpeningIsBounded(t *testing.T) {
	stalls := map[string]http.HandlerFunc{
		"headers": func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body) // lets the server notice the client leaving
			<-r.Context().Done()
		},
		"error body": func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("partial"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		},
	}
	saved := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = saved })
	for transport, rt := range map[string]http.RoundTripper{"default": saved, "wrapped": otherTransport{saved}} {
		for name, handle := range stalls {
			t.Run(transport+"/"+name, func(t *testing.T) {
				http.DefaultTransport = rt
				c := (&adapter{caps: fullCaps(), handle: handle}).start(t)
				// Read the capabilities before the timeout is shortened.
				if err := c.checkCapabilities(context.Background(), nil, true); err != nil {
					t.Fatal(err)
				}
				c.timeout = 100 * time.Millisecond
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_, _, err := c.Tail(ctx, Filter{})
				if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
					t.Errorf("Tail = %v (caller's context: %v), want the client's own deadline", err, ctx.Err())
				}
				if name == "error body" && (err == nil || !strings.Contains(err.Error(), "HTTP 502")) {
					t.Errorf("Tail = %v, want the status kept", err)
				}
			})
		}
	}
}

// TestTail_OutlivesOpeningTimeout checks that the bound on opening a tail
// does not cut the stream.
func TestTail_OutlivesOpeningTimeout(t *testing.T) {
	const timeout = 500 * time.Millisecond
	c := (&adapter{caps: fullCaps(), handle: func(w http.ResponseWriter, _ *http.Request) {
		w.(http.Flusher).Flush()
		time.Sleep(2 * timeout)
		_ = json.NewEncoder(w).Encode(TailLine{Entry: &Entry{InsertID: "late"}})
	}}).start(t)
	c.timeout = timeout
	ch, stop, err := c.Tail(context.Background(), Filter{})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if e := <-ch; e.InsertID != "late" {
		t.Errorf("entry = %q, want late", e.InsertID)
	}
}

func TestQuery_EmptyRange(t *testing.T) {
	a := &adapter{caps: fullCaps(), handle: func(http.ResponseWriter, *http.Request) { t.Error("the adapter was queried") }}
	c := a.start(t)
	at := time.Now()
	before := at.Add(-time.Second)
	for _, until := range []time.Time{at, before} {
		entries, err := c.Query(context.Background(), QueryRequest{Since: &at, Until: &until})
		if err != nil || entries == nil || len(entries) != 0 {
			t.Errorf("Query = %v, %v; want an empty list", entries, err)
		}
	}
}

func TestAdapterError_Truncated(t *testing.T) {
	for _, msg := range []string{strings.Repeat("x", maxTailLineBytes), strings.Repeat("é", maxErrorText), "x" + strings.Repeat("é", maxErrorText)} {
		got := adapterError(ErrorBody{Code: "backend", Message: msg}).Error()
		if len(got) > len("adapter error ")+maxErrorText+len("...") || !utf8.ValidString(got) || !strings.HasSuffix(got, "...") {
			t.Errorf("adapterError: %d bytes, valid UTF-8 %v", len(got), utf8.ValidString(got))
		}
	}
}

func TestQuery_Errors(t *testing.T) {
	for name, tc := range map[string]struct {
		handle http.HandlerFunc
		want   string
	}{
		"adapter error": {func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"unsupported_filter","message":"a\nb"}}`))
		}, "HTTP 400: adapter error unsupported_filter: a b"},
		"other body": {func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "<html>\n"+strings.Repeat("x", 500), http.StatusBadGateway)
		}, `HTTP 502: "<html>\n` + strings.Repeat("x", maxErrorSnippet-len("<html>\n")) + `"`},
		"redirect": {func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", http.StatusFound) }, "HTTP 302"},
		"not JSON": {func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("nope")) }, "decoding query response"},
	} {
		c := (&adapter{caps: fullCaps(), handle: tc.handle}).start(t)
		if _, err := c.Query(context.Background(), QueryRequest{}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

func TestTail(t *testing.T) {
	released := make(chan struct{})
	a := &adapter{caps: fullCaps(), handle: func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/base"+PathTail {
			t.Errorf("path = %s", r.URL.Path)
		}
		enc := json.NewEncoder(w)
		for _, e := range []Entry{
			entry("mine", map[string]string{"sender_id": "u1"}),
			entry("theirs", map[string]string{"sender_id": "u2"}),
			entry("mine2", map[string]string{"recipient_id": "u1"}),
		} {
			_ = enc.Encode(TailLine{Entry: &e})
			_, _ = w.Write([]byte("\n")) // keepalive
		}
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(released)
	}}
	ch, stop, err := a.start(t).Tail(context.Background(), Filter{ParticipantID: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"mine", "mine2"} {
		if e := <-ch; e.InsertID != want {
			t.Errorf("entry = %q, want %q", e.InsertID, want)
		}
	}
	stop()
	if _, open := <-ch; open {
		t.Error("channel delivered an entry after stop")
	}
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Error("the adapter's request was not cancelled")
	}
}

func TestTail_EndsOnBadLine(t *testing.T) {
	for _, bad := range []string{`{"error":{"code":"backend","message":"down"}}`, `{}`, `nope`, `{"entry":{"message":"no id"}}`} {
		a := &adapter{caps: fullCaps(), handle: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, "{\"entry\":{\"insertId\":\"1\"}}\n%s\n{\"entry\":{\"insertId\":\"2\"}}\n", bad)
		}}
		ch, stop, err := a.start(t).Tail(context.Background(), Filter{})
		if err != nil {
			t.Fatal(err)
		}
		var got []Entry
		for e := range ch {
			got = append(got, e)
		}
		stop()
		if ids(got) != "1" {
			t.Errorf("%s: entries = %s, want 1", bad, ids(got))
		}
	}
}
