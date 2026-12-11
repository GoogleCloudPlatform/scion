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

package artifacts

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

var cspNonceRe = regexp.MustCompile(`script-src 'nonce-([A-Za-z0-9_-]+)'`)

func extractCSPNonce(t *testing.T, csp string) string {
	t.Helper()
	m := cspNonceRe.FindStringSubmatch(csp)
	if len(m) != 2 || m[1] == "" {
		t.Fatalf("CSP missing script-src nonce: %q", csp)
	}
	return m[1]
}

func TestMarkdownViewPhase1Basics(t *testing.T) {
	f := newFixture(t, false)
	f.svc.SetViewKey(testViewKey)
	f.svc.limiter = newRateLimiter(time.Now, 1000, 1000, 100000, 100000, 1000)

	id := f.publish(userU, "notes.markdown", []byte("# Hello\n\nBody text."), "scope=project-1").Artifact.ID
	token, _ := f.mustMintLink(userU, id, "")
	loc := f.shared(RouteShared+token, "").Header().Get("Location")

	// Default GET renders HTML.
	rec := f.shared(loc, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET view: %d %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	if !strings.Contains(rec.Body.String(), `<h1 id="hello">Hello</h1>`) {
		t.Errorf("missing rendered heading: %s", rec.Body.String())
	}

	// ?raw=1 serves raw Markdown.
	rawRec := f.shared(loc+"?raw=1", "")
	if rawRec.Code != http.StatusOK || rawRec.Body.String() != "# Hello\n\nBody text." {
		t.Fatalf("GET ?raw=1: %d %q", rawRec.Code, rawRec.Body.String())
	}
	if ct := rawRec.Header().Get("Content-Type"); ct != "text/markdown; charset=utf-8" {
		t.Errorf("?raw=1 Content-Type = %q", ct)
	}

	// ?download=1 serves raw Markdown as attachment.
	dlRec := f.shared(loc+"?download=1", "")
	if dlRec.Code != http.StatusOK || dlRec.Body.String() != "# Hello\n\nBody text." {
		t.Fatalf("GET ?download=1: %d %q", dlRec.Code, dlRec.Body.String())
	}
	if cd := dlRec.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment;") {
		t.Errorf("?download=1 Content-Disposition = %q, want attachment", cd)
	}

	// HEAD returns 200 text/html with markdownViewCSP and empty body.
	headReq := httptest.NewRequest(http.MethodHead, loc, nil)
	headRec := httptest.NewRecorder()
	f.svc.ServeHTTP(headRec, headReq)
	if headRec.Code != http.StatusOK {
		t.Fatalf("HEAD view: %d", headRec.Code)
	}
	if ct := headRec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("HEAD Content-Type = %q", ct)
	}
	if headRec.Body.Len() != 0 {
		t.Errorf("HEAD body not empty: %d bytes", headRec.Body.Len())
	}
	_ = extractCSPNonce(t, headRec.Header().Get("Content-Security-Policy"))
}
