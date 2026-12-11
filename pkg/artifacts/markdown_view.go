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
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"path"
	"regexp"
	"strconv"

	"github.com/microcosm-cc/bluemonday"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
)

const (
	// maxMarkdownRenderBytes caps the raw Markdown blob size rendered
	// server-side on RouteView; larger files fall back to raw streaming.
	maxMarkdownRenderBytes int64 = 4 << 20

	// maxMarkdownOutputBytes caps the intermediate and rewritten HTML
	// fragment size to bound per-request memory amplification.
	maxMarkdownOutputBytes = 16 << 20

	// defaultMarkdownRenderConcurrency bounds simultaneous server-side
	// Markdown renders on a Service; excess requests fall back to raw
	// streaming rather than exhausting Hub memory/CPU.
	defaultMarkdownRenderConcurrency = 8

	// markdownNonceBytes is the entropy of each per-response CSP nonce.
	markdownNonceBytes = 16
)

var (
	errMarkdownOutputTooLarge = errors.New("rendered markdown output exceeds limit")

	markdownRenderer = goldmark.New(
		goldmark.WithExtensions(
			extension.NewTable(extension.WithTableCellAlignMethod(extension.TableCellAlignAttribute)),
			extension.Strikethrough,
			extension.TaskList,
			extension.Linkify,
		),
		goldmark.WithParserOptions(
			parser.WithAutoHeadingID(),
		),
	)

	markdownPolicy = newMarkdownPolicy()

	markdownViewTmpl = template.Must(template.New("markdown-view").Parse(
		`<!doctype html><html lang="en"><head>` +
			`<meta charset="utf-8">` +
			`<meta name="viewport" content="width=device-width, initial-scale=1">` +
			`<meta name="referrer" content="no-referrer">` +
			`<title>{{.Title}}</title>` +
			`<style nonce="{{.Nonce}}">{{.Style}}</style>` +
			`</head><body>` +
			`<main class="scion-md-body">{{.BodyHTML}}</main>` +
			`</body></html>`,
	))
)

type markdownViewData struct {
	Title    string
	FilePath string
	Nonce    string
	Style    template.CSS
	BodyHTML template.HTML
}

func newMarkdownPolicy() *bluemonday.Policy {
	p := bluemonday.NewPolicy()
	p.AllowURLSchemes("http", "https", "mailto")
	p.AllowRelativeURLs(true)
	p.AllowDataURIImages()

	p.AllowElements(
		"p", "br", "hr", "blockquote", "pre",
		"ul", "li",
		"table", "thead", "tbody", "tr",
		"strong", "b", "em", "i", "del", "s", "sup", "sub", "span",
	)
	p.AllowAttrs("id").Matching(regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)).OnElements("h1", "h2", "h3", "h4", "h5", "h6")
	p.AllowElements("h1", "h2", "h3", "h4", "h5", "h6")
	p.AllowAttrs("start").Matching(regexp.MustCompile(`^[0-9]+$`)).OnElements("ol")
	p.AllowElements("ol")
	p.AllowAttrs("class").Matching(regexp.MustCompile(`^language-[a-zA-Z0-9_+-]+$`)).OnElements("code")
	p.AllowElements("code")
	p.AllowAttrs("type").Matching(regexp.MustCompile(`^checkbox$`)).OnElements("input")
	p.AllowAttrs("disabled").Matching(regexp.MustCompile(`^(|disabled)$`)).OnElements("input")
	p.AllowAttrs("checked").Matching(regexp.MustCompile(`^(|checked)$`)).OnElements("input")
	p.AllowAttrs("align").Matching(regexp.MustCompile(`^(?i)(left|center|right)$`)).OnElements("th", "td")
	p.AllowElements("th", "td")
	p.AllowAttrs("href", "title").OnElements("a")
	p.AllowAttrs("src", "alt", "title").OnElements("img")
	return p
}

// limitedBuffer wraps a bytes.Buffer and fails with errMarkdownOutputTooLarge
// if a write would push its length past limit.
type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.buf.Len()+len(p) > l.limit {
		return 0, errMarkdownOutputTooLarge
	}
	return l.buf.Write(p)
}

func newCSPNonce() (string, error) {
	var raw [markdownNonceBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

// markdownViewCSP returns the Content-Security-Policy for a server-rendered
// Markdown view response. Unlike viewCSP, script-src and style-src admit only
// the per-response nonce (dropping 'unsafe-inline' and bundle script sources),
// while preserving the opaque-origin sandbox and connect-src 'none'.
func markdownViewCSP(sourceHost, capability, nonce string) string {
	imgSrc := "data:"
	if validCSPHost(sourceHost) {
		imgSrc = sourceHost + RouteView + capability + "/ data:"
	}
	return "sandbox allow-scripts; default-src 'none'; " +
		"script-src 'nonce-" + nonce + "'; " +
		"style-src 'nonce-" + nonce + "'; " +
		"img-src " + imgSrc + "; " +
		"font-src 'none'; media-src 'none'; connect-src 'none'; " +
		"frame-src 'none'; worker-src 'none'; object-src 'none'; " +
		"form-action 'none'; base-uri 'none'; frame-ancestors 'self'"
}

func (s *Service) markdownRenderSem() chan struct{} {
	s.mdRenderOnce.Do(func() {
		if s.mdRenderSem == nil {
			s.mdRenderSem = make(chan struct{}, defaultMarkdownRenderConcurrency)
		}
	})
	return s.mdRenderSem
}

func (s *Service) serveMarkdownView(w http.ResponseWriter, r *http.Request, b backend, capability string, v *Version, f *File) {
	ctx := r.Context()
	if r.Method == http.MethodHead {
		nonce, err := newCSPNonce()
		if err != nil {
			slog.ErrorContext(ctx, "artifacts: markdown nonce failed", "error", err)
			writeError(w, http.StatusInternalServerError, "internal", "could not render the file")
			return
		}
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Security-Policy", markdownViewCSP(b.viewSourceHost(ctx), capability, nonce))
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "private, no-store")
		h.Set("Content-Disposition", "inline")
		w.WriteHeader(http.StatusOK)
		return
	}

	sem := s.markdownRenderSem()
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	default:
		s.serveRawView(w, r, b, capability, f)
		return
	}

	rc, _, err := b.blobs.Download(ctx, BlobPath(b.hubID, f.SHA256))
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: blob read failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read the file")
		return
	}
	raw, readErr := io.ReadAll(io.LimitReader(rc, maxMarkdownRenderBytes+1))
	_ = rc.Close()
	if readErr != nil {
		slog.ErrorContext(ctx, "artifacts: markdown blob read failed", "error", readErr)
		writeError(w, http.StatusInternalServerError, "internal", "could not read the file")
		return
	}
	if int64(len(raw)) > maxMarkdownRenderBytes {
		s.serveRawView(w, r, b, capability, f)
		return
	}

	files, err := b.store.ListFiles(ctx, v.ID)
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: list files failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read the file")
		return
	}

	rendered, csp, err := renderMarkdownView(f.Path, capability, raw, files, b.viewSourceHost(ctx))
	if errors.Is(err, errMarkdownOutputTooLarge) {
		s.serveRawView(w, r, b, capability, f)
		return
	}
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: markdown render failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not render the file")
		return
	}

	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(rendered)))
	h.Set("Content-Security-Policy", csp)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "private, no-store")
	h.Set("Content-Disposition", "inline")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(rendered); err != nil {
		slog.WarnContext(ctx, "artifacts: markdown response write interrupted", "error", err)
	}
}

func renderMarkdownView(filePath, capability string, raw []byte, files []File, sourceHost string) ([]byte, string, error) {
	_ = files
	var mdBuf limitedBuffer
	mdBuf.limit = maxMarkdownOutputBytes
	if err := markdownRenderer.Convert(raw, &mdBuf); err != nil {
		return nil, "", err
	}
	sanitized := markdownPolicy.SanitizeBytes(mdBuf.buf.Bytes())
	if len(sanitized) > maxMarkdownOutputBytes {
		return nil, "", errMarkdownOutputTooLarge
	}

	nonce, err := newCSPNonce()
	if err != nil {
		return nil, "", err
	}
	csp := markdownViewCSP(sourceHost, capability, nonce)

	var out bytes.Buffer
	err = markdownViewTmpl.Execute(&out, markdownViewData{
		Title:    path.Base(filePath),
		FilePath: filePath,
		Nonce:    nonce,
		Style:    markdownViewCSS,
		BodyHTML: template.HTML(sanitized), //nolint:gosec // sanitized by goldmark safe mode + bluemonday allowlist
	})
	if err != nil {
		return nil, "", err
	}
	return out.Bytes(), csp, nil
}

const markdownViewCSS = template.CSS(`html,body{margin:0;background:#ffffff;color:#1e293b}
body{font:0.9375rem/1.7 system-ui,-apple-system,'Segoe UI',sans-serif;overflow-wrap:break-word}
.scion-md-body{max-width:52rem;margin:0 auto;padding:1.5rem 2rem}
.scion-md-body>:first-child{margin-top:0}
h1,h2,h3,h4,h5,h6{margin:1.5em 0 .5em;font-weight:600;line-height:1.3}
h1{font-size:1.75rem;border-bottom:1px solid #e2e8f0;padding-bottom:.3em}
h2{font-size:1.375rem;border-bottom:1px solid #e2e8f0;padding-bottom:.3em}
h3{font-size:1.125rem}h4{font-size:1rem}
p{margin:0 0 1em}
a{color:#2563eb;text-decoration:none}a:hover{text-decoration:underline}
code{font-family:'SF Mono','Fira Code',monospace;font-size:.85em;background:#f8fafc;padding:.15em .35em;border-radius:0.25rem;border:1px solid #e2e8f0}
pre{background:#f8fafc;border:1px solid #e2e8f0;border-radius:0.5rem;padding:1rem;overflow-x:auto;margin:0 0 1em}
pre code{background:none;border:none;padding:0;font-size:.8125rem}
blockquote{border-left:4px solid #e2e8f0;margin:0 0 1em;padding:.5em 1em;color:#64748b;background:#f8fafc}
ul,ol{margin:0 0 1em;padding-left:1.5em}li{margin-bottom:.25em}
table{border-collapse:collapse;width:100%;margin:0 0 1em}
th,td{border:1px solid #e2e8f0;padding:.5em .75em;text-align:left}th{background:#f8fafc;font-weight:600}
hr{border:none;border-top:1px solid #e2e8f0;margin:1.5em 0}
img{max-width:100%;height:auto}
.image-placeholder{display:inline-block;padding:.2em .5em;border:1px dashed #e2e8f0;border-radius:0.25rem;color:#64748b;background:#f8fafc;font-size:.8125rem}
.image-placeholder.failed{border-color:#fca5a5;color:#991b1b;background:#fef2f2}`)
