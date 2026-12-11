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

package artifacts

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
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

func TestMarkdownViewCSP(t *testing.T) {
	csp := markdownViewCSP("links.example.net", "cap123", "testnonce")
	for _, want := range []string{
		"sandbox allow-scripts;",
		"default-src 'none';",
		"script-src 'nonce-testnonce';",
		"style-src 'nonce-testnonce';",
		"img-src links.example.net" + RouteView + "cap123/ data:;",
		"connect-src 'none';",
		"base-uri 'none';",
		"frame-ancestors 'self'",
	} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP missing %q:\n%s", want, csp)
		}
	}
	for _, forbid := range []string{"unsafe-inline", "allow-same-origin", "allow-popups"} {
		if strings.Contains(csp, forbid) {
			t.Errorf("CSP must not contain %q:\n%s", forbid, csp)
		}
	}

	// Empty or invalid sourceHost emits "img-src data:;" (valid CSP3, no "'none' data:").
	for _, badHost := range []string{"", "evil.com; script-src *"} {
		noHostCSP := markdownViewCSP(badHost, "cap123", "n")
		if !strings.Contains(noHostCSP, "img-src data:;") {
			t.Errorf("host %q: expected img-src data:;, got %q", badHost, noHostCSP)
		}
		if strings.Contains(noHostCSP, "'none' data:") {
			t.Errorf("host %q: invalid CSP3 'none' data: in %q", badHost, noHostCSP)
		}
	}
}

func TestResolveBundlePath(t *testing.T) {
	cases := []struct {
		entry string
		src   string
		want  string
		ok    bool
	}{
		{"doc.md", "img/a.png", "img/a.png", true},
		{"docs/guide.md", "./img/a.png?v=1#top", "docs/img/a.png", true},
		{"docs/sub/guide.md", "../shared/logo.png", "docs/shared/logo.png", true},
		{"docs/guide.md", "my%20pic+1.png", "docs/my pic+1.png", true},
		{"doc.md", "../escape.png", "", false},
		{"docs/guide.md", "../../escape.png", "", false},
		{"doc.md", "/rooted.png", "", false},
		{"doc.md", `\backslash.png`, "", false},
		{"doc.md", "a%2Fb.png", "", false},
		{"doc.md", "a%5Cb.png", "", false},
		{"doc.md", "%ZZ.png", "", false},
		{"doc.md", "", "", false},
		{"doc.md", "?onlyquery", "", false},
		{"doc.md", "#onlyfrag", "", false},
	}
	for _, tc := range cases {
		got, ok := resolveBundlePath(tc.entry, tc.src)
		if ok != tc.ok || got != tc.want {
			t.Errorf("resolveBundlePath(%q, %q) = (%q, %v), want (%q, %v)", tc.entry, tc.src, got, ok, tc.want, tc.ok)
		}
	}
}

func TestRenderMarkdownViewFeatures(t *testing.T) {
	md := strings.Join([]string{
		"# Title",
		"",
		"Paragraph with **bold**, *italic*, ~~strike~~, and `inline()`.",
		"",
		"> A blockquote",
		"",
		"```go",
		"func main() {}",
		"```",
		"",
		"| Left | Center | Right |",
		"|:---|:---:|---:|",
		"| a | b | c |",
		"",
		"- [ ] todo",
		"- [x] done",
		"",
		"Autolink: https://example.com/auto",
	}, "\n")

	htmlBytes, csp, err := renderMarkdownView("docs/readme.md", "cap1", []byte(md), nil, "hub.example.com")
	if err != nil {
		t.Fatalf("renderMarkdownView: %v", err)
	}
	doc := string(htmlBytes)
	nonce := extractCSPNonce(t, csp)

	for _, want := range []string{
		`<meta name="referrer" content="no-referrer">`,
		`<title>readme.md</title>`,
		`<style nonce="` + nonce + `">`,
		`<script nonce="` + nonce + `">`,
		`<a href="?raw=1" id="scion-md-raw" class="scion-md-btn">View source</a>`,
		`<button type="button" id="scion-md-copy" class="scion-md-btn" hidden>Copy Markdown</button>`,
		`<h1 id="title">Title</h1>`,
		`<strong>bold</strong>`,
		`<em>italic</em>`,
		`<del>strike</del>`,
		`<code>inline()</code>`,
		`<blockquote>`,
		`<code class="language-go">func main() {}`,
		`<th align="left">Left</th>`,
		`<th align="center">Center</th>`,
		`<th align="right">Right</th>`,
		`type="checkbox"`,
		`disabled=""`,
		`checked=""`,
		`<a href="https://example.com/auto" rel="noopener noreferrer">https://example.com/auto</a>`,
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("rendered HTML missing %q\n---\n%s", want, doc)
		}
	}

	// Verify chrome and JSON source appear before <main> in DOM order.
	barIdx := strings.Index(doc, `id="scion-md-copy"`)
	srcIdx := strings.Index(doc, `id="scion-md-source"`)
	mainIdx := strings.Index(doc, `<main class="scion-md-body">`)
	if !(barIdx >= 0 && srcIdx > barIdx && mainIdx > srcIdx) {
		t.Errorf("unexpected DOM order: bar=%d src=%d main=%d", barIdx, srcIdx, mainIdx)
	}

	// Nonces must be fresh across renders.
	_, csp2, err := renderMarkdownView("docs/readme.md", "cap1", []byte(md), nil, "hub.example.com")
	if err != nil {
		t.Fatalf("second render: %v", err)
	}
	if extractCSPNonce(t, csp2) == nonce {
		t.Error("CSP nonce was reused across renders")
	}
}

func TestRenderMarkdownViewXSSAndEscaping(t *testing.T) {
	rawMD := strings.Join([]string{
		"# scion-md-copy",
		"",
		`<script>alert("xss1")</script>`,
		`<img src="x" onerror="alert('xss2')">`,
		`<svg onload="alert('xss3')"><script>alert(4)</script></svg>`,
		`<iframe src="https://evil.test"></iframe>`,
		`<style>body{display:none}</style>`,
		"",
		`[js](javascript:alert(1))`,
		`[data](data:text/html,<script>alert(1)</script>)`,
		`[vbs](vbscript:msgbox(1))`,
		`[authless1](https:foo)`,
		`[authless2](https:///evil.com)`,
		`[proto](//evil.com/x)`,
		"",
		`![svg](data:image/svg+xml;base64,PHN2Zy8+)`,
		`![png](data:image/png;base64,iVBORw0KGgo=)`,
		"",
		"Breakout test: `</script><script>alert(9)</script>` & \"quotes\"",
	}, "\n")

	trickyName := `dir/notes<a href="evil.test">"&'.md`
	htmlBytes, _, err := renderMarkdownView(trickyName, "cap1", []byte(rawMD), nil, "hub.example.com")
	if err != nil {
		t.Fatalf("renderMarkdownView: %v", err)
	}
	doc := string(htmlBytes)

	// Extract <main>...</main> body for content assertions.
	mainStart := strings.Index(doc, `<main class="scion-md-body">`)
	mainEnd := strings.Index(doc, `</main>`)
	if mainStart < 0 || mainEnd <= mainStart {
		t.Fatalf("missing <main> in %s", doc)
	}
	mainHTML := doc[mainStart:mainEnd]

	for _, forbid := range []string{
		"<script", "onerror=", "onload=", "<svg", "<iframe", "<style",
		"javascript:", "vbscript:", "data:text/html", "data:image/svg+xml",
		`href="https:foo"`, `href="https:///evil.com"`, `href="//evil.com/x"`,
		`id="scion-md-copy"`,
	} {
		if strings.Contains(strings.ToLower(mainHTML), strings.ToLower(forbid)) {
			t.Errorf("<main> must not contain %q:\n%s", forbid, mainHTML)
		}
	}

	// Raster PNG data URI is preserved; SVG data URI is NOT preserved.
	if !strings.Contains(mainHTML, `src="data:image/png;base64,iVBORw0KGgo="`) {
		t.Errorf("expected raster PNG data URI preserved:\n%s", mainHTML)
	}

	// Filename HTML injection is safely escaped in <title> and chrome.
	if strings.Contains(doc, `<a href="evil.test">`) {
		t.Errorf("unescaped filename injected HTML into chrome:\n%s", doc)
	}
	if !strings.Contains(doc, `<title>notes&lt;a href=&#34;evil.test&#34;&gt;&#34;&amp;&#39;.md</title>`) {
		t.Errorf("<title> did not escape filename as expected:\n%s", doc)
	}

	// Embedded JSON source escapes </script> and round-trips raw Markdown byte-for-byte.
	srcTag := `<script type="application/json" id="scion-md-source">`
	sStart := strings.Index(doc, srcTag)
	if sStart < 0 {
		t.Fatalf("missing scion-md-source script tag")
	}
	sStart += len(srcTag)
	sEnd := strings.Index(doc[sStart:], `</script>`)
	if sEnd < 0 {
		t.Fatalf("unterminated scion-md-source script tag")
	}
	jsonPayload := doc[sStart : sStart+sEnd]
	if strings.Contains(strings.ToLower(jsonPayload), "</script>") {
		t.Errorf("raw </script> leaked into JSON source block: %s", jsonPayload)
	}
	var decoded string
	if err := json.Unmarshal([]byte(jsonPayload), &decoded); err != nil {
		t.Fatalf("json.Unmarshal(scion-md-source): %v", err)
	}
	if decoded != rawMD {
		t.Errorf("decoded source mismatch:\ngot:  %q\nwant: %q", decoded, rawMD)
	}
}

func TestRenderMarkdownViewImagesAndLinks(t *testing.T) {
	files := []File{
		{Path: "docs/guide.md", SHA256: "aaa", Origin: FileOriginUpload},
		{Path: "docs/img/diagram.png", SHA256: "bbb", Origin: FileOriginUpload},
		{Path: "shared/logo.png", SHA256: "ccc", Origin: FileOriginUpload},
		{Path: "docs/other.md", SHA256: "ddd", Origin: FileOriginUpload},
		{
			Path:        "_remote/1111deadbeef",
			SHA256:      "1111deadbeef",
			Origin:      FileOriginRemote,
			SourceURL:   "https://cdn.example.com/ok.png",
			FetchStatus: FetchStatusOK,
		},
		{
			Path:        "_remote/2222deadbeef",
			Origin:      FileOriginRemote,
			SourceURL:   "https://cdn.example.com/fail.png",
			FetchStatus: FetchStatusFailed,
		},
	}

	md := strings.Join([]string{
		`![diag](img/diagram.png)`,
		`![logo](../shared/logo.png)`,
		`![gone](img/missing.png)`,
		`![remote-ok](https://CDN.EXAMPLE.COM/ok.png)`,
		`![remote-fail](https://cdn.example.com/fail.png)`,
		`![remote-unfetched](https://cdn.example.com/unfetched.png)`,
		`![bad-scheme](ftp://cdn.example.com/file.png)`,
		"",
		`[ext](https://example.com/page)`,
		`[mail](mailto:hi@example.com)`,
		`[frag](#section-1)`,
		`[rel](other.md#top)`,
		`[missing-rel](nope.md)`,
	}, "\n")

	htmlBytes, _, err := renderMarkdownView("docs/guide.md", "cap42", []byte(md), files, "hub.example.com")
	if err != nil {
		t.Fatalf("renderMarkdownView: %v", err)
	}
	doc := string(htmlBytes)

	for _, want := range []string{
		`src="/api/v1/artifacts/view/cap42/docs/img/diagram.png" alt="diag" loading="lazy"`,
		`src="/api/v1/artifacts/view/cap42/shared/logo.png" alt="logo" loading="lazy"`,
		`<span class="image-placeholder missing">Image not in this version: gone</span>`,
		`src="/api/v1/artifacts/view/cap42/_remote/1111deadbeef" alt="remote-ok" loading="lazy"`,
		`<span class="image-placeholder failed">Image could not be fetched: remote-fail</span>`,
		`<span class="image-placeholder not-fetched">Image not fetched: remote-unfetched</span>`,
		`bad-scheme</span>`,
		`<a href="https://example.com/page" rel="noopener noreferrer">ext</a>`,
		`<a href="mailto:hi@example.com" rel="noopener noreferrer">mail</a>`,
		`<a href="#section-1">frag</a>`,
		`<a href="/api/v1/artifacts/view/cap42/docs/other.md#top">rel</a>`,
		`<a>missing-rel</a>`,
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("missing %q in:\n%s", want, doc)
		}
	}
	if strings.Contains(doc, `target="_blank"`) {
		t.Errorf("must not emit target=\"_blank\":\n%s", doc)
	}
	if strings.Contains(doc, `src="https://`) || strings.Contains(doc, `src="ftp://`) {
		t.Errorf("external image src leaked:\n%s", doc)
	}

	// Verify layer 3 (rewriteMarkdownHTML) independently rejects non-HTTP schemes
	// and data:image/svg+xml even if handed raw HTML directly.
	direct, err := rewriteMarkdownHTML(
		[]byte(`<img src="ftp://cdn.example.com/file.png" alt="ftp"><img src="data:image/svg+xml;base64,PHN2Zy8+" alt="svg">`),
		"docs/guide.md", "cap42", files,
	)
	if err != nil {
		t.Fatalf("rewriteMarkdownHTML: %v", err)
	}
	for _, want := range []string{
		`<span class="image-placeholder not-fetched">Image not fetched: ftp</span>`,
		`<span class="image-placeholder not-fetched">Image not fetched: svg</span>`,
	} {
		if !strings.Contains(string(direct), want) {
			t.Errorf("direct rewrite missing %q:\n%s", want, string(direct))
		}
	}
}

func TestLimitedBufferCap(t *testing.T) {
	lb := &limitedBuffer{limit: 10}
	if _, err := lb.Write([]byte("12345")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err := lb.Write([]byte("678901")); !errors.Is(err, errMarkdownOutputTooLarge) {
		t.Fatalf("got %v, want errMarkdownOutputTooLarge", err)
	}
}
