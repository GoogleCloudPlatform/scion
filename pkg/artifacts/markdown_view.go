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
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/microcosm-cc/bluemonday"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	xhtml "golang.org/x/net/html"
	"golang.org/x/net/html/atom"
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

	// schemePrefixRe matches an RFC 3986 scheme prefix (e.g. "https:", "mailto:", "javascript:").
	schemePrefixRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*:`)

	// rasterDataImageRe matches only base64-encoded raster data: image URIs,
	// excluding data:image/svg+xml.
	rasterDataImageRe = regexp.MustCompile(`(?i)^data:image/(png|jpeg|gif|webp);base64,`)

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
			`<header class="scion-md-bar">` +
			`<span class="scion-md-name" title="{{.FilePath}}">{{.Title}}</span>` +
			`<div class="scion-md-actions">` +
			`<a href="?raw=1" id="scion-md-raw" class="scion-md-btn">View source</a>` +
			`<button type="button" id="scion-md-copy" class="scion-md-btn" hidden>Copy Markdown</button>` +
			`</div>` +
			`</header>` +
			`<script type="application/json" id="scion-md-source">{{.SourceJSON}}</script>` +
			`<main class="scion-md-body">{{.BodyHTML}}</main>` +
			`<script nonce="{{.Nonce}}">{{.CopyJS}}</script>` +
			`</body></html>`,
	))
)

type markdownViewData struct {
	Title      string
	FilePath   string
	Nonce      string
	Style      template.CSS
	SourceJSON template.JS
	BodyHTML   template.HTML
	CopyJS     template.JS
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
		h.Set("Permissions-Policy", artifactPermissionsPolicy)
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
	h.Set("Permissions-Policy", artifactPermissionsPolicy)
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
	var mdBuf limitedBuffer
	mdBuf.limit = maxMarkdownOutputBytes
	if err := markdownRenderer.Convert(raw, &mdBuf); err != nil {
		return nil, "", err
	}
	sanitized := markdownPolicy.SanitizeBytes(mdBuf.buf.Bytes())
	if len(sanitized) > maxMarkdownOutputBytes {
		return nil, "", errMarkdownOutputTooLarge
	}

	rewritten, err := rewriteMarkdownHTML(sanitized, filePath, capability, files)
	if err != nil {
		return nil, "", err
	}

	sourceJSON, err := json.Marshal(string(raw))
	if err != nil {
		return nil, "", err
	}

	nonce, err := newCSPNonce()
	if err != nil {
		return nil, "", err
	}
	csp := markdownViewCSP(sourceHost, capability, nonce)

	var out bytes.Buffer
	err = markdownViewTmpl.Execute(&out, markdownViewData{
		Title:      path.Base(filePath),
		FilePath:   filePath,
		Nonce:      nonce,
		Style:      markdownViewCSS,
		SourceJSON: template.JS(sourceJSON),  //nolint:gosec // json.Marshal escapes <, >, &, \u2028, \u2029
		BodyHTML:   template.HTML(rewritten), //nolint:gosec // sanitized by goldmark safe mode + bluemonday allowlist + x/net/html rewrite
		CopyJS:     markdownCopyJS,
	})
	if err != nil {
		return nil, "", err
	}
	return out.Bytes(), csp, nil
}

// resolveBundlePath resolves a relative path against entryPath's directory,
// matching web/src/client/artifact-preview.ts's resolveBundlePath.
func resolveBundlePath(entryPath, src string) (string, bool) {
	bare := src
	if i := strings.IndexAny(bare, "?#"); i >= 0 {
		bare = bare[:i]
	}
	if bare == "" || strings.HasPrefix(bare, "/") || strings.HasPrefix(bare, "\\") {
		return "", false
	}
	var parts []string
	if dir := path.Dir(entryPath); dir != "." && dir != "/" {
		parts = strings.Split(dir, "/")
	}
	for _, raw := range strings.Split(bare, "/") {
		seg, err := url.PathUnescape(raw)
		if err != nil {
			return "", false
		}
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if len(parts) == 0 {
				return "", false
			}
			parts = parts[:len(parts)-1]
			continue
		}
		if strings.ContainsAny(seg, "/\\") {
			return "", false
		}
		parts = append(parts, seg)
	}
	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, "/"), true
}

func stripASCIITabNewlines(s string) string {
	if !strings.ContainsAny(s, "\t\n\r") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if c := s[i]; c != '\t' && c != '\n' && c != '\r' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func trimC0AndSpace(s string) string {
	start := 0
	for start < len(s) && s[start] <= ' ' {
		start++
	}
	end := len(s)
	for end > start && s[end-1] <= ' ' {
		end--
	}
	return s[start:end]
}

func getAttr(n *xhtml.Node, key string) (string, bool) {
	for _, a := range n.Attr {
		if a.Namespace == "" && a.Key == key {
			return a.Val, true
		}
	}
	return "", false
}

func setAttr(n *xhtml.Node, key, val string) {
	for i := range n.Attr {
		if n.Attr[i].Namespace == "" && n.Attr[i].Key == key {
			n.Attr[i].Val = val
			return
		}
	}
	n.Attr = append(n.Attr, xhtml.Attribute{Key: key, Val: val})
}

func delAttr(n *xhtml.Node, keys ...string) {
	out := n.Attr[:0]
	for _, a := range n.Attr {
		drop := false
		if a.Namespace == "" {
			for _, k := range keys {
				if a.Key == k {
					drop = true
					break
				}
			}
		}
		if !drop {
			out = append(out, a)
		}
	}
	n.Attr = out
}

func newImagePlaceholder(kind, label, alt string) *xhtml.Node {
	text := label
	if alt != "" {
		text = label + ": " + alt
	}
	span := &xhtml.Node{
		Type:     xhtml.ElementNode,
		DataAtom: atom.Span,
		Data:     "span",
		Attr: []xhtml.Attribute{
			{Key: "class", Val: "image-placeholder " + kind},
		},
	}
	span.AppendChild(&xhtml.Node{
		Type: xhtml.TextNode,
		Data: text,
	})
	return span
}

func rewriteMarkdownHTML(sanitized []byte, filePath, capability string, files []File) ([]byte, error) {
	bundleFiles := make(map[string]struct{}, len(files))
	remoteFiles := make(map[string]File)
	for _, f := range files {
		if f.Origin == FileOriginRemote {
			if f.SourceURL != "" {
				var steps int
				if canon, ok := canonicalHTTPURL(f.SourceURL, &steps); ok {
					remoteFiles[canon] = f
				}
			}
			continue
		}
		if !f.Pending && f.SHA256 != "" {
			bundleFiles[f.Path] = struct{}{}
		}
	}

	container := &xhtml.Node{
		Type:     xhtml.ElementNode,
		DataAtom: atom.Div,
		Data:     "div",
	}
	nodes, err := xhtml.ParseFragment(bytes.NewReader(sanitized), container)
	if err != nil {
		return nil, err
	}
	for _, n := range nodes {
		container.AppendChild(n)
	}

	viewPrefix := RouteView + capability + "/"

	var walk func(n *xhtml.Node)
	walk = func(n *xhtml.Node) {
		for child := n.FirstChild; child != nil; {
			next := child.NextSibling
			if child.Type != xhtml.ElementNode {
				child = next
				continue
			}

			// Strip any id colliding with chrome element IDs ("scion-md-*").
			if id, ok := getAttr(child, "id"); ok && strings.HasPrefix(strings.ToLower(id), "scion-md-") {
				delAttr(child, "id")
			}

			switch child.DataAtom {
			case atom.Img:
				delAttr(child, "srcset", "sizes")
				rawSrc, _ := getAttr(child, "src")
				alt, _ := getAttr(child, "alt")
				val := strings.TrimSpace(stripASCIITabNewlines(rawSrc))

				switch {
				case rasterDataImageRe.MatchString(val):
					// Raster data:image/ URI is preserved as-is.
				case schemePrefixRe.MatchString(val) || strings.HasPrefix(val, "//"):
					lookup := val
					if strings.HasPrefix(val, "//") {
						lookup = "https:" + val
					}
					var steps int
					canon, ok := canonicalHTTPURL(lookup, &steps)
					if !ok {
						n.InsertBefore(newImagePlaceholder("not-fetched", "Image not fetched", alt), child)
						n.RemoveChild(child)
						child = next
						continue
					}
					rf, found := remoteFiles[canon]
					if !found {
						n.InsertBefore(newImagePlaceholder("not-fetched", "Image not fetched", alt), child)
						n.RemoveChild(child)
						child = next
						continue
					}
					if rf.FetchStatus == FetchStatusOK && rf.SHA256 != "" && !rf.Pending {
						setAttr(child, "src", viewPrefix+escapePath(rf.Path))
						setAttr(child, "loading", "lazy")
					} else {
						n.InsertBefore(newImagePlaceholder("failed", "Image could not be fetched", alt), child)
						n.RemoveChild(child)
						child = next
						continue
					}
				default:
					resolved, ok := resolveBundlePath(filePath, val)
					if ok {
						if _, exists := bundleFiles[resolved]; exists {
							setAttr(child, "src", viewPrefix+escapePath(resolved))
							setAttr(child, "loading", "lazy")
							child = next
							continue
						}
					}
					n.InsertBefore(newImagePlaceholder("missing", "Image not in this version", alt), child)
					n.RemoveChild(child)
					child = next
					continue
				}

			case atom.A:
				if rawHref, ok := getAttr(child, "href"); ok {
					val := stripASCIITabNewlines(trimC0AndSpace(rawHref))
					switch {
					case val == "" || strings.HasPrefix(val, "//") || strings.HasPrefix(val, `\\`) ||
						strings.HasPrefix(val, `/\`) || strings.HasPrefix(val, `\/`):
						delAttr(child, "href", "rel")
					case strings.HasPrefix(val, "#"):
						if len(val) > 1 {
							setAttr(child, "href", val)
						} else {
							delAttr(child, "href", "rel")
						}
					case schemePrefixRe.MatchString(val):
						u, err := url.Parse(val)
						scheme := ""
						if err == nil {
							scheme = strings.ToLower(u.Scheme)
						}
						if err == nil && (((scheme == "http" || scheme == "https") && u.Host != "") || scheme == "mailto") {
							setAttr(child, "href", u.String())
							setAttr(child, "rel", "noopener noreferrer")
						} else {
							delAttr(child, "href", "rel")
						}
					default:
						relPath, frag, hasFrag := strings.Cut(val, "#")
						resolved, ok := resolveBundlePath(filePath, relPath)
						if ok {
							if _, exists := bundleFiles[resolved]; exists {
								target := viewPrefix + escapePath(resolved)
								if hasFrag && frag != "" {
									target += "#" + frag
								}
								setAttr(child, "href", target)
								break
							}
						}
						delAttr(child, "href", "rel")
					}
				}
			}

			walk(child)
			child = next
		}
	}
	walk(container)

	var out limitedBuffer
	out.limit = maxMarkdownOutputBytes
	for c := container.FirstChild; c != nil; c = c.NextSibling {
		if err := xhtml.Render(&out, c); err != nil {
			return nil, err
		}
	}
	return out.buf.Bytes(), nil
}

const markdownCopyJS = template.JS(`(function(){
var btn=document.getElementById('scion-md-copy');
var src=document.getElementById('scion-md-source');
if(!btn||!src)return;
var text;
try{text=JSON.parse(src.textContent||'""');}catch(e){return;}
btn.hidden=false;
var timer;
function flash(label){
btn.textContent=label;
clearTimeout(timer);
timer=setTimeout(function(){btn.textContent='Copy Markdown';},2000);
}
function fallbackCopy(){
var ta=document.createElement('textarea');
ta.value=text;
ta.setAttribute('readonly','');
ta.className='scion-md-offscreen';
document.body.appendChild(ta);
ta.select();
var ok=false;
try{ok=document.execCommand('copy');}catch(e){ok=false;}
document.body.removeChild(ta);
flash(ok?'Copied':'Copy failed');
}
btn.addEventListener('click',function(){
if(navigator.clipboard&&typeof navigator.clipboard.writeText==='function'){
navigator.clipboard.writeText(text).then(function(){flash('Copied');},fallbackCopy);
}else{fallbackCopy();}
});
})();`)

const markdownViewCSS = template.CSS(`html,body{margin:0;background:#ffffff;color:#1e293b}
body{font:0.9375rem/1.7 system-ui,-apple-system,'Segoe UI',sans-serif;overflow-wrap:break-word}
.scion-md-bar{display:flex;align-items:center;justify-content:space-between;gap:1rem;padding:.65rem 1.25rem;background:#f8fafc;border-bottom:1px solid #e2e8f0;font-size:.875rem}
.scion-md-name{font-weight:600;color:#1e293b;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.scion-md-actions{display:flex;align-items:center;gap:.5rem;flex-shrink:0}
.scion-md-btn{display:inline-flex;align-items:center;padding:.3rem .65rem;font:inherit;font-size:.8125rem;line-height:1.3;color:#1e293b;background:#ffffff;border:1px solid #cbd5e1;border-radius:0.375rem;text-decoration:none;cursor:pointer}
.scion-md-btn:hover{background:#f1f5f9;text-decoration:none}
.scion-md-offscreen{position:fixed;top:-9999px;left:-9999px;opacity:0}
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
