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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeLine is one log line held by fakeLoki.
type fakeLine struct {
	ts     time.Time
	line   string
	labels map[string]string
}

// fakeRequest is one query_range request fakeLoki received.
type fakeRequest struct {
	params  url.Values
	headers http.Header
	path    string
}

// fakeLoki serves GET /loki/api/v1/query_range over its lines. It does not
// evaluate the LogQL query: it returns every line in [start, end), in the
// requested direction, up to limit, grouped into streams by label set, as
// Loki does with structured metadata merged into the stream labels.
type fakeLoki struct {
	mu       sync.Mutex
	lines    []fakeLine
	requests []fakeRequest
	// status, when non-zero, is returned with body instead of results.
	status int
	body   string
}

func (f *fakeLoki) add(ts time.Time, line string, labels map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lines = append(f.lines, fakeLine{ts: ts, line: line, labels: labels})
}

func (f *fakeLoki) fail(status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.body = status, body
}

func (f *fakeLoki) snapshot() []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRequest(nil), f.requests...)
}

func (f *fakeLoki) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, fakeRequest{params: r.URL.Query(), headers: r.Header.Clone(), path: r.URL.Path})
	if f.status != 0 {
		http.Error(w, f.body, f.status)
		return
	}
	if !strings.HasSuffix(r.URL.Path, "/loki/api/v1/query_range") {
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	start, _ := strconv.ParseInt(q.Get("start"), 10, 64)
	end, _ := strconv.ParseInt(q.Get("end"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	forward := q.Get("direction") == "forward"

	var picked []fakeLine
	for _, l := range f.lines {
		ns := l.ts.UnixNano()
		if ns >= start && ns < end {
			picked = append(picked, l)
		}
	}
	sort.SliceStable(picked, func(i, j int) bool {
		if forward {
			return picked[i].ts.Before(picked[j].ts)
		}
		return picked[i].ts.After(picked[j].ts)
	})
	if limit > 0 && len(picked) > limit {
		picked = picked[:limit]
	}

	type stream struct {
		Stream map[string]string `json:"stream"`
		Values [][]string        `json:"values"`
	}
	byKey := map[string]*stream{}
	var order []string
	for _, l := range picked {
		key := labelKey(l.labels)
		s, ok := byKey[key]
		if !ok {
			s = &stream{Stream: l.labels}
			byKey[key] = s
			order = append(order, key)
		}
		s.Values = append(s.Values, []string{strconv.FormatInt(l.ts.UnixNano(), 10), l.line})
	}
	result := make([]*stream, 0, len(order))
	for _, k := range order {
		result = append(result, byKey[k])
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "success",
		"data": map[string]interface{}{
			"resultType": "streams",
			"result":     result,
		},
	})
}

func labelKey(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k + "=" + labels[k] + ",")
	}
	return b.String()
}

// startFakeLoki serves a fakeLoki and returns a Client for it.
func startFakeLoki(t *testing.T, cfg Config) (*fakeLoki, *Client) {
	t.Helper()
	f := &fakeLoki{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	cfg.URL = srv.URL + "/prefix/"
	c, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return f, c
}

// hubLine returns the labels of a hub server log line.
func hubLine(extra map[string]string) map[string]string {
	labels := map[string]string{
		"service_name":      "scion-hub",
		"service_namespace": "scion",
		"log_name":          "scion-server",
		"severity_number":   "9",
		"severity_text":     "INFO",
		"hub":               "hub-a",
		"subsystem":         "hub.agents",
		"scope_name":        "scion-hub",
	}
	for k, v := range extra {
		labels[k] = v
	}
	return labels
}
