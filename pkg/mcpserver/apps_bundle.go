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

package mcpserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"path"
	"regexp"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

const (
	maxAuthoredBundleFiles = 50
	maxAuthoredBundleBytes = 2 << 20 // 2 MiB raw bundle budget
	maxAuthoredSrcdocBytes = 4 << 20 // 4 MiB inlined srcdoc budget

	authoredBundleCSP = "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:; font-src data:; connect-src 'none'; frame-src 'none'; object-src 'none'; base-uri 'none'; form-action 'none';"

	scionAppBootstrapMarker = "scion.app.v1:bootstrap"
)

// AuthoredBundlePayload is the derived single-document srcdoc HTML prepared
// adapter-side from an unchanged scion.app.v1 HTML artifact bundle. It is
// delivered strictly inside app-only _meta["scion/app"] and never placed in
// model-visible tool text or StructuredContent.
type AuthoredBundlePayload struct {
	Entry      string   `json:"entry"`
	SrcdocHTML string   `json:"srcdocHtml"`
	ReviewIDs  []string `json:"reviewIds,omitempty"`
}

var (
	reScriptClose = regexp.MustCompile(`(?i)</(script)`)
	reStyleClose  = regexp.MustCompile(`(?i)</(style)`)
	reCSSURL      = regexp.MustCompile(`(?i)url\(\s*(?:'([^']+)'|"([^"]+)"|([^)'"\s]+))\s*\)`)
)

func (s *Server) buildAuthoredBundleForMCP(ctx context.Context, cred Credential, artifactID string, seq int) *AuthoredBundlePayload {
	ver, err := s.backend.GetArtifactVersion(ctx, cred, artifactID, seq)
	if err != nil || ver == nil {
		return nil
	}
	entry := strings.TrimSpace(ver.EntryPath)
	if !isHTMLEntryPath(entry) {
		return nil
	}
	if len(ver.Files) == 0 || len(ver.Files) > maxAuthoredBundleFiles {
		return nil
	}

	var totalSize int64
	fileMeta := make(map[string]ArtifactVersionFile, len(ver.Files))
	for _, f := range ver.Files {
		if f.Size < 0 || f.Size > maxAuthoredBundleBytes {
			return nil
		}
		totalSize += f.Size
		if totalSize > maxAuthoredBundleBytes {
			return nil
		}
		fileMeta[f.Path] = f
	}
	if _, ok := fileMeta[entry]; !ok {
		return nil
	}

	entryBytes, entryMT, err := s.backend.GetArtifactFile(ctx, cred, artifactID, seq, entry)
	if err != nil {
		return nil
	}

	files := map[string][]byte{entry: entryBytes}
	mediaTypes := map[string]string{entry: pickMediaType(entry, entryMT, fileMeta[entry].MediaType)}

	// Lazily fetch only referenced local assets so sidecar manifests or unused
	// files do not add unnecessary Hub round trips.
	fetchLocal := func(relPath string) ([]byte, string, error) {
		if b, ok := files[relPath]; ok {
			return b, mediaTypes[relPath], nil
		}
		meta, ok := fileMeta[relPath]
		if !ok {
			return nil, "", fmt.Errorf("referenced local asset %q not found in version", relPath)
		}
		b, mt, err := s.backend.GetArtifactFile(ctx, cred, artifactID, seq, relPath)
		if err != nil {
			return nil, "", err
		}
		resolvedMT := pickMediaType(relPath, mt, meta.MediaType)
		files[relPath] = b
		mediaTypes[relPath] = resolvedMT
		return b, resolvedMT, nil
	}

	payload, err := inlineAuthoredBundle(entry, entryBytes, fetchLocal)
	if err != nil {
		return nil
	}
	return payload
}

func isHTMLEntryPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "..") || strings.Contains(p, "\\") {
		return false
	}
	lower := strings.ToLower(path.Ext(p))
	return lower == ".html" || lower == ".htm"
}

func pickMediaType(filePath, respMT, metaMT string) string {
	for _, cand := range []string{metaMT, respMT} {
		cand = strings.TrimSpace(cand)
		if semi := strings.IndexByte(cand, ';'); semi >= 0 {
			cand = strings.TrimSpace(cand[:semi])
		}
		if cand != "" && cand != "application/octet-stream" {
			return cand
		}
	}
	if byExt := mime.TypeByExtension(strings.ToLower(path.Ext(filePath))); byExt != "" {
		if semi := strings.IndexByte(byExt, ';'); semi >= 0 {
			byExt = strings.TrimSpace(byExt[:semi])
		}
		return byExt
	}
	return "application/octet-stream"
}

func resolveBundleRelativePath(baseFile, rawRef string) (string, error) {
	ref := strings.TrimSpace(rawRef)
	if ref == "" {
		return "", errors.New("empty asset reference")
	}
	// Strip query or fragment if present on a relative path.
	if idx := strings.IndexAny(ref, "?#"); idx >= 0 {
		ref = ref[:idx]
	}
	lower := strings.ToLower(ref)
	if strings.HasPrefix(lower, "http:") ||
		strings.HasPrefix(lower, "https:") ||
		strings.HasPrefix(lower, "//") ||
		strings.HasPrefix(lower, "javascript:") ||
		strings.HasPrefix(lower, "vbscript:") ||
		strings.HasPrefix(lower, "blob:") ||
		strings.HasPrefix(lower, "file:") ||
		strings.HasPrefix(lower, "data:") {
		return "", fmt.Errorf("disallowed asset scheme in %q", rawRef)
	}
	if strings.HasPrefix(ref, "/") || strings.Contains(ref, "\\") || strings.ContainsRune(ref, 0) {
		return "", fmt.Errorf("invalid relative path %q", rawRef)
	}
	baseDir := path.Dir(baseFile)
	joined := ref
	if baseDir != "." && baseDir != "" {
		joined = baseDir + "/" + ref
	}
	cleaned := path.Clean(joined)
	if cleaned == "." || cleaned == "" || strings.HasPrefix(cleaned, "/") || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("path escapes bundle root: %q", rawRef)
	}
	return cleaned, nil
}

func isDataURI(raw string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(raw)), "data:")
}

func normalizeDataURIMediaType(mediaType string) string {
	mt := strings.TrimSpace(mediaType)
	if mt == "" {
		return "application/octet-stream"
	}
	return mt
}

func encodedDataURILen(mediaType string, rawLen int) int {
	mt := normalizeDataURIMediaType(mediaType)
	return len("data:") + len(mt) + len(";base64,") + base64.StdEncoding.EncodedLen(rawLen)
}

func encodeDataURI(mediaType string, data []byte) string {
	mt := normalizeDataURIMediaType(mediaType)
	return "data:" + mt + ";base64," + base64.StdEncoding.EncodeToString(data)
}

type srcdocBudget struct {
	used  int
	limit int
}

func (b *srcdocBudget) add(n int) error {
	if n <= 0 {
		return nil
	}
	if n > b.limit-b.used {
		return fmt.Errorf("inlined srcdoc exceeds %d byte limit", b.limit)
	}
	b.used += n
	return nil
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if len(p) > l.limit-l.buf.Len() {
		return 0, fmt.Errorf("inlined srcdoc exceeds %d byte limit", l.limit)
	}
	return l.buf.Write(p)
}

func rewriteCSSURLs(
	cssPath string,
	cssBytes []byte,
	inlineDataURI func(resolved string) (string, error),
) (string, error) {
	cssText := string(cssBytes)
	var out strings.Builder
	pos := 0
	for pos < len(cssText) {
		loc := reCSSURL.FindStringSubmatchIndex(cssText[pos:])
		if loc == nil {
			out.WriteString(cssText[pos:])
			break
		}
		matchStart := pos + loc[0]
		matchEnd := pos + loc[1]
		out.WriteString(cssText[pos:matchStart])

		var rawTarget string
		for _, grp := range [][2]int{{loc[2], loc[3]}, {loc[4], loc[5]}, {loc[6], loc[7]}} {
			if grp[0] >= 0 && grp[1] >= 0 {
				if cand := strings.TrimSpace(cssText[pos+grp[0] : pos+grp[1]]); cand != "" {
					rawTarget = cand
					break
				}
			}
		}
		if rawTarget == "" || strings.HasPrefix(rawTarget, "#") || isDataURI(rawTarget) {
			out.WriteString(cssText[matchStart:matchEnd])
			pos = matchEnd
			continue
		}
		resolved, err := resolveBundleRelativePath(cssPath, rawTarget)
		if err != nil {
			return "", err
		}
		dataURI, err := inlineDataURI(resolved)
		if err != nil {
			return "", err
		}
		if strings.ContainsAny(dataURI, "\"\\\n\r") {
			fmt.Fprintf(&out, "url(%q)", dataURI)
		} else {
			out.WriteString(`url("`)
			out.WriteString(dataURI)
			out.WriteString(`")`)
		}
		pos = matchEnd
	}
	return reStyleClose.ReplaceAllString(out.String(), `<\/$1`), nil
}

// inlineAuthoredBundle transforms an unchanged scion.app.v1 HTML entry and its
// local relative assets into a self-contained srcdoc HTML string with a strict
// inline CSP meta tag. All data-review-id attributes are preserved verbatim.
func inlineAuthoredBundle(
	entryPath string,
	entryBytes []byte,
	fetchLocal func(relPath string) (data []byte, mediaType string, err error),
) (*AuthoredBundlePayload, error) {
	if !isHTMLEntryPath(entryPath) {
		return nil, fmt.Errorf("entry %q is not an HTML file", entryPath)
	}
	budget := &srcdocBudget{limit: maxAuthoredSrcdocBytes}
	if err := budget.add(len(entryBytes)); err != nil {
		return nil, err
	}

	doc, err := html.Parse(bytes.NewReader(entryBytes))
	if err != nil {
		return nil, fmt.Errorf("parse entry HTML: %w", err)
	}

	dataURICache := make(map[string]string)
	inlineDataURI := func(resolved string) (string, error) {
		if cached, ok := dataURICache[resolved]; ok {
			if err := budget.add(len(cached)); err != nil {
				return "", err
			}
			return cached, nil
		}
		b, mt, err := fetchLocal(resolved)
		if err != nil {
			return "", err
		}
		if err := budget.add(encodedDataURILen(mt, len(b))); err != nil {
			return "", err
		}
		uri := encodeDataURI(mt, b)
		dataURICache[resolved] = uri
		return uri, nil
	}

	var (
		hasHelper bool
		reviewIDs []string
		seenRev   = make(map[string]bool)
		headNode  *html.Node
		htmlNode  *html.Node
	)

	var walk func(n *html.Node) error
	walk = func(n *html.Node) error {
		if n.Type == html.ElementNode {
			tag := strings.ToLower(n.Data)
			if tag == "html" && htmlNode == nil {
				htmlNode = n
			}
			if tag == "head" && headNode == nil {
				headNode = n
			}

			// Preserve data-review-id verbatim and record its inventory.
			for _, a := range n.Attr {
				if a.Key == "data-review-id" {
					id := strings.TrimSpace(a.Val)
					if id != "" && !seenRev[id] {
						seenRev[id] = true
						reviewIDs = append(reviewIDs, id)
					}
				}
			}

			switch tag {
			case "iframe", "object", "embed", "applet", "base":
				return fmt.Errorf("unsupported nested or base element <%s> in authored bundle", tag)

			case "meta":
				for _, a := range n.Attr {
					if strings.EqualFold(a.Key, "http-equiv") {
						v := strings.ToLower(strings.TrimSpace(a.Val))
						if v == "content-security-policy" || v == "refresh" {
							return fmt.Errorf("disallowed <meta http-equiv=%q> in authored bundle", a.Val)
						}
					}
				}

			case "script":
				srcIdx := -1
				for i, a := range n.Attr {
					if a.Key == "src" {
						srcIdx = i
						break
					}
				}
				if srcIdx >= 0 {
					resolved, err := resolveBundleRelativePath(entryPath, n.Attr[srcIdx].Val)
					if err != nil {
						return fmt.Errorf("script src: %w", err)
					}
					jsBytes, _, err := fetchLocal(resolved)
					if err != nil {
						return fmt.Errorf("inline script %q: %w", resolved, err)
					}
					if err := budget.add(len(jsBytes)); err != nil {
						return fmt.Errorf("inline script %q: %w", resolved, err)
					}
					jsText := string(jsBytes)
					if strings.Contains(jsText, scionAppBootstrapMarker) {
						hasHelper = true
					}
					escaped := reScriptClose.ReplaceAllString(jsText, `<\/$1`)
					if extra := len(escaped) - len(jsBytes); extra > 0 {
						if err := budget.add(extra); err != nil {
							return fmt.Errorf("inline script %q: %w", resolved, err)
						}
					}
					// Drop src, integrity, crossorigin; keep other attributes (e.g. type, data-review-id).
					filtered := make([]html.Attribute, 0, len(n.Attr))
					for _, a := range n.Attr {
						if a.Key == "src" || a.Key == "integrity" || a.Key == "crossorigin" {
							continue
						}
						filtered = append(filtered, a)
					}
					n.Attr = filtered
					for c := n.FirstChild; c != nil; {
						next := c.NextSibling
						n.RemoveChild(c)
						c = next
					}
					n.AppendChild(&html.Node{Type: html.TextNode, Data: escaped})
				} else {
					var sb strings.Builder
					for c := n.FirstChild; c != nil; c = c.NextSibling {
						if c.Type == html.TextNode {
							sb.WriteString(c.Data)
						}
					}
					if strings.Contains(sb.String(), scionAppBootstrapMarker) {
						hasHelper = true
					}
				}

			case "link":
				rel := ""
				hrefIdx := -1
				for i, a := range n.Attr {
					switch a.Key {
					case "rel":
						rel = strings.ToLower(strings.TrimSpace(a.Val))
					case "href":
						hrefIdx = i
					}
				}
				if hrefIdx >= 0 {
					relTokens := strings.Fields(rel)
					isStylesheet := false
					isIcon := false
					for _, tok := range relTokens {
						switch tok {
						case "stylesheet":
							isStylesheet = true
						case "icon", "shortcut", "apple-touch-icon":
							isIcon = true
						}
					}
					if isStylesheet {
						resolved, err := resolveBundleRelativePath(entryPath, n.Attr[hrefIdx].Val)
						if err != nil {
							return fmt.Errorf("stylesheet href: %w", err)
						}
						cssBytes, _, err := fetchLocal(resolved)
						if err != nil {
							return fmt.Errorf("inline stylesheet %q: %w", resolved, err)
						}
						if err := budget.add(len(cssBytes)); err != nil {
							return fmt.Errorf("inline stylesheet %q: %w", resolved, err)
						}
						inlinedCSS, err := rewriteCSSURLs(resolved, cssBytes, inlineDataURI)
						if err != nil {
							return fmt.Errorf("rewrite css %q: %w", resolved, err)
						}
						styleNode := &html.Node{
							Type:     html.ElementNode,
							DataAtom: atom.Style,
							Data:     "style",
						}
						styleNode.AppendChild(&html.Node{Type: html.TextNode, Data: inlinedCSS})
						if n.Parent != nil {
							n.Parent.InsertBefore(styleNode, n)
							n.Parent.RemoveChild(n)
						}
						return nil
					}
					if isIcon {
						if !isDataURI(n.Attr[hrefIdx].Val) {
							resolved, err := resolveBundleRelativePath(entryPath, n.Attr[hrefIdx].Val)
							if err != nil {
								return fmt.Errorf("icon href: %w", err)
							}
							uri, err := inlineDataURI(resolved)
							if err != nil {
								return fmt.Errorf("inline icon %q: %w", resolved, err)
							}
							n.Attr[hrefIdx].Val = uri
						}
					} else if strings.HasPrefix(strings.ToLower(strings.TrimSpace(n.Attr[hrefIdx].Val)), "http") ||
						strings.HasPrefix(strings.TrimSpace(n.Attr[hrefIdx].Val), "//") {
						return fmt.Errorf("external <link href=%q> not permitted in authored bundle", n.Attr[hrefIdx].Val)
					}
				}

			case "img", "source", "audio", "video":
				for i, a := range n.Attr {
					if a.Key == "src" && strings.TrimSpace(a.Val) != "" {
						if isDataURI(a.Val) {
							continue
						}
						resolved, err := resolveBundleRelativePath(entryPath, a.Val)
						if err != nil {
							return fmt.Errorf("<%s src>: %w", tag, err)
						}
						uri, err := inlineDataURI(resolved)
						if err != nil {
							return fmt.Errorf("inline <%s src=%q>: %w", tag, resolved, err)
						}
						n.Attr[i].Val = uri
					}
				}
			}
		}

		for c := n.FirstChild; c != nil; {
			next := c.NextSibling
			if err := walk(c); err != nil {
				return err
			}
			c = next
		}
		return nil
	}

	if err := walk(doc); err != nil {
		return nil, err
	}
	if !hasHelper {
		return nil, errors.New("authored bundle does not include scion.app.v1 helper")
	}

	// Inject strict inline CSP meta tag as the first child of <head>.
	cspMeta := &html.Node{
		Type:     html.ElementNode,
		DataAtom: atom.Meta,
		Data:     "meta",
		Attr: []html.Attribute{
			{Key: "http-equiv", Val: "Content-Security-Policy"},
			{Key: "content", Val: authoredBundleCSP},
		},
	}
	if headNode == nil && htmlNode != nil {
		headNode = &html.Node{
			Type:     html.ElementNode,
			DataAtom: atom.Head,
			Data:     "head",
		}
		htmlNode.InsertBefore(headNode, htmlNode.FirstChild)
	}
	if headNode != nil {
		headNode.InsertBefore(cspMeta, headNode.FirstChild)
	}

	out := &limitedBuffer{limit: maxAuthoredSrcdocBytes}
	if err := html.Render(out, doc); err != nil {
		return nil, fmt.Errorf("render inlined HTML: %w", err)
	}

	return &AuthoredBundlePayload{
		Entry:      entryPath,
		SrcdocHTML: out.buf.String(),
		ReviewIDs:  reviewIDs,
	}, nil
}
