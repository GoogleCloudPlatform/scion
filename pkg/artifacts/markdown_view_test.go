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
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMarkdownViewHandler(t *testing.T) {
	f := newFixture(t, false)
	f.svc.SetViewKey(testViewKey)
	f.svc.SetLimits(func(context.Context) Limits { return Limits{PublicOrigin: "https://hub.example.com"} })
	f.svc.limiter = newRateLimiter(time.Now, 1000, 1000, 100000, 100000, 1000)

	rawMD := "# Hello\n\nBody with **bold** text."
	for _, name := range []string{"notes.md", "notes.markdown"} {
		t.Run(name, func(t *testing.T) {
			id := f.publish(userU, name, []byte(rawMD), "scope=project-1").Artifact.ID
			token, _ := f.mustMintLink(userU, id, "")
			redir := f.shared(RouteShared+token, "")
			if redir.Code != http.StatusSeeOther {
				t.Fatalf("shared: %d %s", redir.Code, redir.Body.String())
			}
			loc := redir.Header().Get("Location")
			capability := strings.Split(strings.TrimPrefix(loc, RouteView), "/")[0]

			// Default GET renders HTML with markdownViewCSP.
			rec := f.shared(loc, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("GET view: %d %s", rec.Code, rec.Body.String())
			}
			if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
				t.Errorf("Content-Type = %q", ct)
			}
			if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q", got)
			}
			if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
				t.Errorf("Referrer-Policy = %q", got)
			}
			if got := rec.Header().Get("Cache-Control"); got != "private, no-store" {
				t.Errorf("Cache-Control = %q", got)
			}
			if got := rec.Header().Get("Content-Disposition"); got != "inline" {
				t.Errorf("Content-Disposition = %q", got)
			}
			csp := rec.Header().Get("Content-Security-Policy")
			nonce := extractCSPNonce(t, csp)
			if want := markdownViewCSP("hub.example.com", capability, nonce); csp != want {
				t.Errorf("CSP = %q, want %q", csp, want)
			}
			if got := rec.Header().Get("Permissions-Policy"); got != artifactPermissionsPolicy {
				t.Errorf("Permissions-Policy = %q, want %q", got, artifactPermissionsPolicy)
			}
			body := rec.Body.String()
			if !strings.Contains(body, `<h1 id="hello">Hello</h1>`) || !strings.Contains(body, `<strong>bold</strong>`) {
				t.Errorf("rendered body missing expected HTML:\n%s", body)
			}
			if !strings.Contains(body, `href="?raw=1"`) || !strings.Contains(body, `id="scion-md-copy"`) {
				t.Errorf("rendered body missing controls:\n%s", body)
			}

			// ?raw=1 serves exact raw Markdown bytes under viewCSP.
			rawRec := f.shared(loc+"?raw=1", "")
			if rawRec.Code != http.StatusOK || rawRec.Body.String() != rawMD {
				t.Fatalf("GET ?raw=1: %d %q", rawRec.Code, rawRec.Body.String())
			}
			if ct := rawRec.Header().Get("Content-Type"); ct != "text/markdown; charset=utf-8" {
				t.Errorf("?raw=1 Content-Type = %q", ct)
			}
			if got, want := rawRec.Header().Get("Content-Security-Policy"), viewCSP("hub.example.com", capability); got != want {
				t.Errorf("?raw=1 CSP = %q, want %q", got, want)
			}
			if got := rawRec.Header().Get("Permissions-Policy"); got != artifactPermissionsPolicy {
				t.Errorf("?raw=1 Permissions-Policy = %q, want %q", got, artifactPermissionsPolicy)
			}
			if cd := rawRec.Header().Get("Content-Disposition"); cd != "inline" {
				t.Errorf("?raw=1 Content-Disposition = %q, want inline", cd)
			}

			// ?download=1 serves raw Markdown as explicit attachment.
			dlRec := f.shared(loc+"?download=1", "")
			if dlRec.Code != http.StatusOK || dlRec.Body.String() != rawMD {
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
			if got := headRec.Header().Get("Permissions-Policy"); got != artifactPermissionsPolicy {
				t.Errorf("HEAD Permissions-Policy = %q, want %q", got, artifactPermissionsPolicy)
			}
		})
	}

	// Non-Markdown files remain byte-for-byte unchanged under viewCSP.
	for _, tc := range []struct {
		name string
		data []byte
		ct   string
	}{
		{"plain.txt", []byte("# not markdown"), "text/plain; charset=utf-8"},
		{"data.json", []byte(`{"ok":true}`), "application/json; charset=utf-8"},
		{"page.html", []byte("<h1>raw html</h1>"), "text/html; charset=utf-8"},
		{"pic.png", testPNG, "image/png"},
	} {
		t.Run("non-md/"+tc.name, func(t *testing.T) {
			id := f.publish(userU, tc.name, tc.data, "scope=project-1").Artifact.ID
			token, _ := f.mustMintLink(userU, id, "")
			loc := f.shared(RouteShared+token, "").Header().Get("Location")
			capability := strings.Split(strings.TrimPrefix(loc, RouteView), "/")[0]

			rec := f.shared(loc, "")
			wantData := tc.data
			if tc.name == "page.html" {
				wantData = append(append([]byte(nil), tc.data...), htmlAttachmentLinkShim...)
			}
			if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), wantData) {
				t.Fatalf("GET %s: %d %q", tc.name, rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Content-Type"); got != tc.ct {
				t.Errorf("Content-Type = %q, want %q", got, tc.ct)
			}
			if got, want := rec.Header().Get("Content-Security-Policy"), viewCSP("hub.example.com", capability); got != want {
				t.Errorf("CSP = %q, want %q", got, want)
			}
		})
	}
}

func TestMarkdownViewHeadSkipsBlobDownload(t *testing.T) {
	f := newFixture(t, false)
	cs := &countingStorage{LocalStorage: f.local}
	f.svc.SetBlobStorage(cs, "hub-1")
	f.svc.SetViewKey(testViewKey)
	f.svc.limiter = newRateLimiter(time.Now, 1000, 1000, 100000, 100000, 1000)

	id := f.publish(userU, "doc.md", []byte("# hi"), "scope=project-1").Artifact.ID
	token, _ := f.mustMintLink(userU, id, "")
	loc := f.shared(RouteShared+token, "").Header().Get("Location")

	before := cs.downloads.Load()
	headReq := httptest.NewRequest(http.MethodHead, loc, nil)
	headRec := httptest.NewRecorder()
	f.svc.ServeHTTP(headRec, headReq)
	if headRec.Code != http.StatusOK {
		t.Fatalf("HEAD: %d", headRec.Code)
	}
	if after := cs.downloads.Load(); after != before {
		t.Errorf("HEAD downloaded blob: before=%d after=%d", before, after)
	}
}

func TestMarkdownViewBundleAndRemoteImages(t *testing.T) {
	f := newFixture(t, false)
	f.svc.SetViewKey(testViewKey)
	f.svc.limiter = newRateLimiter(time.Now, 1000, 1000, 100000, 100000, 1000)
	f.useFetcher(&fakeFetcher{bodies: map[string][]byte{
		"https://cdn.example.com/ok.png": testPNG,
	}})

	b := bundle{
		"docs/readme.md": []byte("# Guide\n\n![local](img/a.png)\n\n![remote](https://cdn.example.com/ok.png)\n\n[next](other.md)\n"),
		"docs/img/a.png": testPNG,
		"docs/other.md":  []byte("# Other\n"),
	}
	req := b.manifest("docs/readme.md")
	req.Scope = "project-1"
	pub := f.publishBundle(userU, "/api/v1/artifacts", req, b)
	token, _ := f.mustMintLink(userU, pub.Artifact.ID, "")
	loc := f.shared(RouteShared+token, "").Header().Get("Location")
	capability := strings.Split(strings.TrimPrefix(loc, RouteView), "/")[0]

	rec := f.shared(loc, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET view: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	localImgURL := RouteView + capability + "/docs/img/a.png"
	otherDocURL := RouteView + capability + "/docs/other.md"
	if !strings.Contains(body, `src="`+localImgURL+`"`) {
		t.Errorf("missing rewritten local image URL %q in:\n%s", localImgURL, body)
	}
	if !strings.Contains(body, `href="`+otherDocURL+`"`) {
		t.Errorf("missing rewritten relative doc URL %q in:\n%s", otherDocURL, body)
	}
	remotePrefix := RouteView + capability + "/_remote/"
	if !strings.Contains(body, `src="`+remotePrefix) {
		t.Errorf("missing rewritten remote image URL under %q in:\n%s", remotePrefix, body)
	}

	// Rewritten local image loads under the same capability.
	imgRec := f.shared(localImgURL, "")
	if imgRec.Code != http.StatusOK || !bytes.Equal(imgRec.Body.Bytes(), testPNG) {
		t.Errorf("GET local image: %d len=%d", imgRec.Code, imgRec.Body.Len())
	}
	// Rewritten relative Markdown link also renders HTML under the same capability.
	otherRec := f.shared(otherDocURL, "")
	if otherRec.Code != http.StatusOK || !strings.Contains(otherRec.Body.String(), `<h1 id="other">Other</h1>`) {
		t.Errorf("GET relative md: %d %s", otherRec.Code, otherRec.Body.String())
	}
}

func TestMarkdownViewSizeCapFallback(t *testing.T) {
	f := newFixture(t, false)
	f.svc.SetViewKey(testViewKey)
	f.svc.SetLimits(func(context.Context) Limits {
		return Limits{
			MaxFileBytes:   16 << 20,
			MaxBundleBytes: 32 << 20,
			PublicOrigin:   "https://hub.example.com",
		}
	})
	f.svc.limiter = newRateLimiter(time.Now, 1000, 1000, 100000, 100000, 1000)

	big := append([]byte("# Big\n\n"), bytes.Repeat([]byte("a"), int(maxMarkdownRenderBytes))...)
	id := f.publish(userU, "big.md", big, "scope=project-1").Artifact.ID
	token, _ := f.mustMintLink(userU, id, "")
	loc := f.shared(RouteShared+token, "").Header().Get("Location")
	capability := strings.Split(strings.TrimPrefix(loc, RouteView), "/")[0]

	rec := f.shared(loc, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET big.md: %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/markdown; charset=utf-8" {
		t.Errorf("Content-Type = %q, want raw text/markdown fallback", ct)
	}
	if got, want := rec.Header().Get("Content-Security-Policy"), viewCSP("hub.example.com", capability); got != want {
		t.Errorf("CSP = %q, want viewCSP %q", got, want)
	}
	if !bytes.Equal(rec.Body.Bytes(), big) {
		t.Errorf("body length = %d, want %d", rec.Body.Len(), len(big))
	}
}

func TestMarkdownViewConcurrencySaturationFallback(t *testing.T) {
	f := newFixture(t, false)
	f.svc.SetViewKey(testViewKey)
	f.svc.SetLimits(func(context.Context) Limits { return Limits{PublicOrigin: "https://hub.example.com"} })
	f.svc.limiter = newRateLimiter(time.Now, 1000, 1000, 100000, 100000, 1000)
	f.svc.mdRenderSem = make(chan struct{}, 1)

	rawMD := "# Saturated"
	id := f.publish(userU, "doc.md", []byte(rawMD), "scope=project-1").Artifact.ID
	token, _ := f.mustMintLink(userU, id, "")
	loc := f.shared(RouteShared+token, "").Header().Get("Location")
	capability := strings.Split(strings.TrimPrefix(loc, RouteView), "/")[0]

	// Hold the only render slot to force saturation fallback.
	f.svc.mdRenderSem <- struct{}{}
	satRec := f.shared(loc, "")
	<-f.svc.mdRenderSem

	if satRec.Code != http.StatusOK || satRec.Body.String() != rawMD {
		t.Fatalf("saturated view: %d %q", satRec.Code, satRec.Body.String())
	}
	if ct := satRec.Header().Get("Content-Type"); ct != "text/markdown; charset=utf-8" {
		t.Errorf("saturated Content-Type = %q, want text/markdown; charset=utf-8", ct)
	}
	if got, want := satRec.Header().Get("Content-Security-Policy"), viewCSP("hub.example.com", capability); got != want {
		t.Errorf("saturated CSP = %q, want %q", got, want)
	}

	// Once released, rendering resumes normally.
	okRec := f.shared(loc, "")
	if okRec.Code != http.StatusOK || okRec.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("post-saturation view: %d %q", okRec.Code, okRec.Header().Get("Content-Type"))
	}
}

func TestMarkdownViewRefusalParity(t *testing.T) {
	f := newFixture(t, false)
	f.svc.SetViewKey(testViewKey)
	f.svc.limiter = newRateLimiter(time.Now, 1000, 1000, 100000, 100000, 1000)

	// Missing file baseline 404.
	id0 := f.publish(userU, "doc.md", []byte("# ok"), "scope=project-1").Artifact.ID
	tok0, _ := f.mustMintLink(userU, id0, "")
	loc0 := f.shared(RouteShared+tok0, "").Header().Get("Location")
	missingPath := strings.TrimSuffix(loc0, "doc.md") + "missing.md"
	want404 := response(f.shared(missingPath, ""))
	if got := response(f.shared(missingPath+"?raw=1", "")); got != want404 {
		t.Errorf("missing ?raw=1 differs from default 404:\n%s\nvs\n%s", got, want404)
	}

	// Revoked link.
	tokRev, respRev := f.mustMintLink(userU, id0, "")
	locRev := f.shared(RouteShared+tokRev, "").Header().Get("Location")
	if rec := f.do(&userU, http.MethodDelete, linksPath(id0)+"/"+respRev.Link.ID, nil, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("revoke link: %d", rec.Code)
	}
	for _, target := range []string{locRev, locRev + "?raw=1"} {
		if got := response(f.shared(target, "")); got != want404 {
			t.Errorf("revoked %s differs from baseline 404:\n%s\nvs\n%s", target, got, want404)
		}
	}

	// Expired link (via clock advance).
	now := time.Now().UTC().Truncate(time.Second)
	f.svc.nowFn = func() time.Time { return now }
	tokExp, _ := f.mustMintLink(userU, id0, `{"ttlHours":1}`)
	locExp := f.shared(RouteShared+tokExp, "").Header().Get("Location")
	f.svc.nowFn = func() time.Time { return now.Add(2 * time.Hour) }
	for _, target := range []string{locExp, locExp + "?raw=1"} {
		if got := response(f.shared(target, "")); got != want404 {
			t.Errorf("expired link %s differs from baseline 404:\n%s\nvs\n%s", target, got, want404)
		}
	}
	f.svc.nowFn = nil

	// Expired artifact.
	f.svc.SetLimits(func(context.Context) Limits { return Limits{DefaultRetention: time.Hour} })
	f.svc.nowFn = func() time.Time { return now }
	idExpArt := f.publish(userU, "exp.md", []byte("# exp"), "scope=project-1").Artifact.ID
	tokExpArt, _ := f.mustMintLink(userU, idExpArt, "")
	locExpArt := f.shared(RouteShared+tokExpArt, "").Header().Get("Location")
	f.svc.nowFn = func() time.Time { return now.Add(2 * time.Hour) }
	for _, target := range []string{locExpArt, locExpArt + "?raw=1"} {
		if got := response(f.shared(target, "")); got != want404 {
			t.Errorf("expired artifact %s differs from baseline 404:\n%s\nvs\n%s", target, got, want404)
		}
	}
	f.svc.nowFn = nil

	// Deleted artifact.
	idDel := f.publish(userU, "doc.md", []byte("# del"), "scope=project-1").Artifact.ID
	tokDel, _ := f.mustMintLink(userU, idDel, "")
	locDel := f.shared(RouteShared+tokDel, "").Header().Get("Location")
	if rec := f.do(&userU, http.MethodDelete, "/api/v1/artifacts/"+idDel, nil, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete artifact: %d", rec.Code)
	}
	for _, target := range []string{locDel, locDel + "?raw=1"} {
		if got := response(f.shared(target, "")); got != want404 {
			t.Errorf("deleted artifact %s differs from baseline 404:\n%s\nvs\n%s", target, got, want404)
		}
	}
}
