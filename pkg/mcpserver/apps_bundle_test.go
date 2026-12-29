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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func loadTicTacToeFixture(t *testing.T) map[string][]byte {
	t.Helper()
	dir := filepath.Join("testdata", "interactive-tictactoe")
	names := []string{
		"index.html",
		"styles.css",
		"app.js",
		"scion-app-helper.js",
		"scion-app.json",
		"scion-review.json",
	}
	out := make(map[string][]byte, len(names))
	for _, name := range names {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read fixture %s: %v", name, err)
		}
		out[name] = b
	}
	return out
}

func TestInlineAuthoredBundle_UnchangedTicTacToe(t *testing.T) {
	files := loadTicTacToeFixture(t)
	fetchLocal := func(rel string) ([]byte, string, error) {
		b, ok := files[rel]
		if !ok {
			return nil, "", fmt.Errorf("missing %q", rel)
		}
		return b, pickMediaType(rel, "", ""), nil
	}

	payload, err := inlineAuthoredBundle("index.html", files["index.html"], fetchLocal)
	if err != nil {
		t.Fatalf("inlineAuthoredBundle failed on unchanged interactive-tictactoe: %v", err)
	}
	if payload.Entry != "index.html" {
		t.Fatalf("Entry = %q, want index.html", payload.Entry)
	}

	// Verify relative assets were inlined and no external/relative script/stylesheet links remain.
	if strings.Contains(payload.SrcdocHTML, `src="./scion-app-helper.js"`) ||
		strings.Contains(payload.SrcdocHTML, `src="./app.js"`) ||
		strings.Contains(payload.SrcdocHTML, `href="./styles.css"`) {
		t.Fatalf("expected relative ./styles.css, ./scion-app-helper.js, and ./app.js to be inlined")
	}
	if !strings.Contains(payload.SrcdocHTML, `scion.app.v1:bootstrap`) {
		t.Fatalf("expected inlined scion-app-helper.js bootstrap handler in srcdoc HTML")
	}
	if !strings.Contains(payload.SrcdocHTML, `COORDS = ["A1"`) {
		t.Fatalf("expected inlined app.js content in srcdoc HTML")
	}
	if !strings.Contains(payload.SrcdocHTML, `<style>`) || !strings.Contains(payload.SrcdocHTML, `--scion-surface`) {
		t.Fatalf("expected inlined styles.css with --scion-* tokens in srcdoc HTML")
	}

	// Verify strict CSP meta tag was injected inside <head>.
	if !strings.Contains(payload.SrcdocHTML, `http-equiv="Content-Security-Policy"`) ||
		!strings.Contains(payload.SrcdocHTML, `connect-src &#39;none&#39;`) && !strings.Contains(payload.SrcdocHTML, `connect-src 'none'`) {
		t.Fatalf("expected strict CSP meta tag in srcdoc HTML")
	}

	// Verify all 6 data-review-id attributes match scion-review.json sidecar verbatim
	// using the canonical targets[{tag,file,label}] schema from pkg/artifacts.
	var sidecar struct {
		SchemaVersion int                          `json:"schemaVersion"`
		Targets       []artifacts.HTMLReviewTarget `json:"targets"`
	}
	dec := json.NewDecoder(bytes.NewReader(files["scion-review.json"]))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&sidecar); err != nil {
		t.Fatalf("unmarshal scion-review.json: %v", err)
	}
	if sidecar.SchemaVersion != artifacts.HTMLReviewIndexSchemaVersion {
		t.Fatalf("schemaVersion = %d, want %d", sidecar.SchemaVersion, artifacts.HTMLReviewIndexSchemaVersion)
	}
	if len(sidecar.Targets) != 6 {
		t.Fatalf("expected 6 review targets in sidecar, got %d", len(sidecar.Targets))
	}
	if len(payload.ReviewIDs) != len(sidecar.Targets) {
		t.Fatalf("len(payload.ReviewIDs) = %d, want %d (%v)", len(payload.ReviewIDs), len(sidecar.Targets), payload.ReviewIDs)
	}
	seen := make(map[string]bool, len(sidecar.Targets))
	for _, tgt := range sidecar.Targets {
		if !artifacts.ValidHTMLReviewTag(tgt.Tag) {
			t.Errorf("invalid review target tag %q", tgt.Tag)
		}
		if seen[tgt.Tag] {
			t.Errorf("duplicate review target tag %q", tgt.Tag)
		}
		seen[tgt.Tag] = true
		if tgt.File != "index.html" {
			t.Errorf("target %q file = %q, want index.html", tgt.Tag, tgt.File)
		}
		if strings.TrimSpace(tgt.Label) == "" {
			t.Errorf("target %q has empty label", tgt.Tag)
		}
		if !slices.Contains(payload.ReviewIDs, tgt.Tag) {
			t.Errorf("missing review ID %q in payload.ReviewIDs=%v", tgt.Tag, payload.ReviewIDs)
		}
		if !strings.Contains(payload.SrcdocHTML, `data-review-id="`+tgt.Tag+`"`) {
			t.Errorf("srcdoc HTML missing preserved data-review-id=%q", tgt.Tag)
		}
	}
}

func TestInlineAuthoredBundle_WorkedOptimisticTicTacToe(t *testing.T) {
	skillDir := filepath.Join("..", "..", "resources", "platform_skills", "scion-artifacts", "interactive-app")
	tttDir := filepath.Join(skillDir, "examples", "tictactoe")

	files := make(map[string][]byte)
	for _, name := range []string{"index.html", "styles.css", "app.js", "scion-app.json", "scion-review.json"} {
		b, err := os.ReadFile(filepath.Join(tttDir, name))
		if err != nil {
			t.Fatalf("read worked example %s: %v", name, err)
		}
		files[name] = b
	}
	for _, helper := range []string{"scion-app-helper.js", "scion-optimistic-helper.js"} {
		b, err := os.ReadFile(filepath.Join(skillDir, helper))
		if err != nil {
			t.Fatalf("read helper %s: %v", helper, err)
		}
		files[helper] = b
	}

	fetchLocal := func(rel string) ([]byte, string, error) {
		b, ok := files[rel]
		if !ok {
			return nil, "", fmt.Errorf("missing %q", rel)
		}
		return b, pickMediaType(rel, "", ""), nil
	}

	payload, err := inlineAuthoredBundle("index.html", files["index.html"], fetchLocal)
	if err != nil {
		t.Fatalf("inlineAuthoredBundle failed on worked optimistic tictactoe: %v", err)
	}
	if payload.Entry != "index.html" {
		t.Fatalf("Entry = %q, want index.html", payload.Entry)
	}
	for _, relRef := range []string{`src="./scion-app-helper.js"`, `src="./scion-optimistic-helper.js"`, `src="./app.js"`, `href="./styles.css"`} {
		if strings.Contains(payload.SrcdocHTML, relRef) {
			t.Fatalf("expected relative reference %s to be inlined", relRef)
		}
	}
	for _, want := range []string{`scion.app.v1:bootstrap`, `window.scionOptimistic`, `is-pending-mark`, `--scion-surface`} {
		if !strings.Contains(payload.SrcdocHTML, want) {
			t.Fatalf("expected inlined worked example srcdoc HTML to contain %q", want)
		}
	}
	if len(payload.ReviewIDs) != 6 {
		t.Fatalf("expected 6 preserved review IDs, got %d (%v)", len(payload.ReviewIDs), payload.ReviewIDs)
	}
}

func TestInlineAuthoredBundle_InlinesLocalImagesAndCSSURLs(t *testing.T) {
	files := map[string][]byte{
		"index.html":   []byte(`<!doctype html><html><head><link rel="stylesheet" href="./s.css"><link rel="icon" href="./img/icon.png"></head><body><img src="./img/icon.png"><script src="./helper.js"></script></body></html>`),
		"s.css":        []byte(`body { background: url('./img/icon.png'); }`),
		"img/icon.png": {0x89, 0x50, 0x4e, 0x47},
		"helper.js":    []byte(`/* scion.app.v1:bootstrap */ window.scionApp = {};`),
	}
	fetchLocal := func(rel string) ([]byte, string, error) {
		b, ok := files[rel]
		if !ok {
			return nil, "", fmt.Errorf("missing %q", rel)
		}
		return b, pickMediaType(rel, "", ""), nil
	}

	payload, err := inlineAuthoredBundle("index.html", files["index.html"], fetchLocal)
	if err != nil {
		t.Fatalf("inlineAuthoredBundle: %v", err)
	}
	if !strings.Contains(payload.SrcdocHTML, `data:image/png;base64,iVBORw==`) {
		t.Fatalf("expected local PNG image/icon/CSS url to be base64 data URI, got: %s", payload.SrcdocHTML)
	}
}

func TestInlineAuthoredBundle_EscapesScriptAndStyleCloseTags(t *testing.T) {
	files := map[string][]byte{
		"index.html": []byte(`<!doctype html><html><head><link rel="stylesheet" href="./s.css"></head><body><script src="./h.js"></script></body></html>`),
		"s.css":      []byte(`/* </style><script>alert(1)</script> */ body{}`),
		"h.js":       []byte(`const s = "</script><div>scion.app.v1:bootstrap</div>";`),
	}
	fetchLocal := func(rel string) ([]byte, string, error) {
		return files[rel], pickMediaType(rel, "", ""), nil
	}
	payload, err := inlineAuthoredBundle("index.html", files["index.html"], fetchLocal)
	if err != nil {
		t.Fatalf("inlineAuthoredBundle: %v", err)
	}
	if strings.Contains(payload.SrcdocHTML, `const s = "</script>`) {
		t.Fatalf("unescaped </script> leaked into srcdoc HTML")
	}
	if strings.Contains(payload.SrcdocHTML, `/* </style>`) {
		t.Fatalf("unescaped </style> leaked into srcdoc HTML")
	}
}

func TestResolveBundleRelativePath(t *testing.T) {
	validCases := []struct {
		base string
		ref  string
		want string
	}{
		{base: "index.html", ref: "./app.js", want: "app.js"},
		{base: "index.html", ref: "img/icon.png", want: "img/icon.png"},
		{base: "css/styles.css", ref: "../img/icon.png", want: "img/icon.png"},
		{base: "index.html", ref: "app.js?v=1#top", want: "app.js"},
	}
	for _, tc := range validCases {
		got, err := resolveBundleRelativePath(tc.base, tc.ref)
		if err != nil {
			t.Errorf("resolveBundleRelativePath(%q, %q) unexpected error: %v", tc.base, tc.ref, err)
			continue
		}
		if got != tc.want {
			t.Errorf("resolveBundleRelativePath(%q, %q) = %q, want %q", tc.base, tc.ref, got, tc.want)
		}
	}

	invalidCases := []struct {
		name       string
		base       string
		ref        string
		wantSubstr string
	}{
		{name: "empty", base: "index.html", ref: "   ", wantSubstr: "empty"},
		{name: "http scheme", base: "index.html", ref: "http://cdn.example/x.js", wantSubstr: "disallowed asset scheme"},
		{name: "https scheme", base: "index.html", ref: "https://cdn.example/x.js", wantSubstr: "disallowed asset scheme"},
		{name: "protocol-relative", base: "index.html", ref: "//cdn.example/x.js", wantSubstr: "disallowed asset scheme"},
		{name: "javascript scheme", base: "index.html", ref: "javascript:alert(1)", wantSubstr: "disallowed asset scheme"},
		{name: "data scheme", base: "index.html", ref: "data:text/javascript,1", wantSubstr: "disallowed asset scheme"},
		{name: "file scheme", base: "index.html", ref: "file:///etc/passwd", wantSubstr: "disallowed asset scheme"},
		{name: "blob scheme", base: "index.html", ref: "blob:https://example/1", wantSubstr: "disallowed asset scheme"},
		{name: "absolute path", base: "index.html", ref: "/etc/passwd", wantSubstr: "invalid relative path"},
		{name: "backslash path", base: "index.html", ref: `img\icon.png`, wantSubstr: "invalid relative path"},
		{name: "nul byte", base: "index.html", ref: "app\x00.js", wantSubstr: "invalid relative path"},
		{name: "parent traversal from root", base: "index.html", ref: "../escape.js", wantSubstr: "path escapes bundle root"},
		{name: "bare dotdot", base: "index.html", ref: "..", wantSubstr: "path escapes bundle root"},
		{name: "nested traversal beyond root", base: "css/styles.css", ref: "../../escape.png", wantSubstr: "path escapes bundle root"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveBundleRelativePath(tc.base, tc.ref)
			if err == nil {
				t.Fatalf("resolveBundleRelativePath(%q, %q) = %q, want error containing %q", tc.base, tc.ref, got, tc.wantSubstr)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("resolveBundleRelativePath(%q, %q) error = %q, want substring %q", tc.base, tc.ref, err.Error(), tc.wantSubstr)
			}
		})
	}
}

func TestInlineAuthoredBundle_RejectsIneligibleBundles(t *testing.T) {
	helper := []byte(`/* scion.app.v1:bootstrap */`)
	// Disallowed paths are intentionally present in extra so that rejection must
	// come from the path/scheme guards rather than a missing-file error.
	cases := []struct {
		name       string
		entry      string
		html       string
		extra      map[string][]byte
		wantSubstr string
	}{
		{
			name:       "non-html entry",
			entry:      "README.md",
			html:       "# hello",
			wantSubstr: "not an HTML file",
		},
		{
			name:       "missing scion-app-helper",
			entry:      "index.html",
			html:       `<!doctype html><html><body><p>Plain page</p></body></html>`,
			wantSubstr: "does not include scion.app.v1 helper",
		},
		{
			name:  "external script",
			entry: "index.html",
			html:  `<!doctype html><html><body><script src="https://cdn.example/x.js"></script><script src="./h.js"></script></body></html>`,
			extra: map[string][]byte{
				"h.js":                     helper,
				"https://cdn.example/x.js": []byte(`console.log("x");`),
			},
			wantSubstr: "disallowed asset scheme",
		},
		{
			name:  "protocol-relative script",
			entry: "index.html",
			html:  `<!doctype html><html><body><script src="//cdn.example/x.js"></script><script src="./h.js"></script></body></html>`,
			extra: map[string][]byte{
				"h.js":               helper,
				"//cdn.example/x.js": []byte(`console.log("x");`),
				"cdn.example/x.js":   []byte(`console.log("x");`),
			},
			wantSubstr: "disallowed asset scheme",
		},
		{
			name:  "external stylesheet",
			entry: "index.html",
			html:  `<!doctype html><html><head><link rel="stylesheet" href="https://cdn.example/a.css"></head><body><script src="./h.js"></script></body></html>`,
			extra: map[string][]byte{
				"h.js":                      helper,
				"https://cdn.example/a.css": []byte(`body{}`),
			},
			wantSubstr: "disallowed asset scheme",
		},
		{
			name:  "path traversal script",
			entry: "index.html",
			html:  `<!doctype html><html><body><script src="../escape.js"></script><script src="./h.js"></script></body></html>`,
			extra: map[string][]byte{
				"h.js":         helper,
				"../escape.js": []byte(`console.log("escaped");`),
			},
			wantSubstr: "path escapes bundle root",
		},
		{
			name:  "path traversal css url",
			entry: "index.html",
			html:  `<!doctype html><html><head><link rel="stylesheet" href="./s.css"></head><body><script src="./h.js"></script></body></html>`,
			extra: map[string][]byte{
				"h.js":          helper,
				"s.css":         []byte(`body { background: url('../escape.png'); }`),
				"../escape.png": {0x89, 0x50, 0x4e, 0x47},
			},
			wantSubstr: "path escapes bundle root",
		},
		{
			name:       "missing local script",
			entry:      "index.html",
			html:       `<!doctype html><html><body><script src="./missing.js"></script><script src="./h.js"></script></body></html>`,
			extra:      map[string][]byte{"h.js": helper},
			wantSubstr: `missing "missing.js"`,
		},
		{
			name:       "nested iframe",
			entry:      "index.html",
			html:       `<!doctype html><html><body><iframe src="https://evil.example"></iframe><script src="./h.js"></script></body></html>`,
			extra:      map[string][]byte{"h.js": helper},
			wantSubstr: "unsupported nested or base element <iframe>",
		},
		{
			name:       "disallowed meta csp",
			entry:      "index.html",
			html:       `<!doctype html><html><head><meta http-equiv="Content-Security-Policy" content="default-src *"></head><body><script src="./h.js"></script></body></html>`,
			extra:      map[string][]byte{"h.js": helper},
			wantSubstr: "disallowed <meta",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fetchLocal := func(rel string) ([]byte, string, error) {
				if tc.extra != nil {
					if b, ok := tc.extra[rel]; ok {
						return b, pickMediaType(rel, "", ""), nil
					}
				}
				return nil, "", fmt.Errorf("missing %q", rel)
			}
			_, err := inlineAuthoredBundle(tc.entry, []byte(tc.html), fetchLocal)
			if err == nil {
				t.Fatalf("expected inlineAuthoredBundle to reject %s, but got nil error", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("inlineAuthoredBundle(%s) error = %q, want substring %q", tc.name, err.Error(), tc.wantSubstr)
			}
		})
	}
}

func TestInlineAuthoredBundle_RunningBudgetFailsFastOnRepeatedAsset(t *testing.T) {
	helper := []byte(`/* scion.app.v1:bootstrap */`)
	// 100 KiB raw PNG -> ~136 KiB base64 data URI.
	// 4 MiB budget fits at most ~30 copies; 1,000 references would amplify to ~136 MiB without a running budget.
	bigPNG := make([]byte, 100<<10)
	copy(bigPNG, []byte{0x89, 0x50, 0x4e, 0x47})

	t.Run("repeated HTML img refs", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString(`<!doctype html><html><body><script src="./h.js"></script>`)
		for range 1000 {
			sb.WriteString(`<img src="./big.png">`)
		}
		sb.WriteString(`</body></html>`)

		var imgFetches int
		fetchLocal := func(rel string) ([]byte, string, error) {
			switch rel {
			case "h.js":
				return helper, "text/javascript", nil
			case "big.png":
				imgFetches++
				return bigPNG, "image/png", nil
			default:
				return nil, "", fmt.Errorf("missing %q", rel)
			}
		}

		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := inlineAuthoredBundle("index.html", []byte(sb.String()), fetchLocal)
		runtime.ReadMemStats(&after)
		if err == nil {
			t.Fatalf("expected error when repeated img references exceed srcdoc budget")
		}
		if !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("error = %q, want budget limit error", err.Error())
		}
		if imgFetches > 35 {
			t.Fatalf("expected inliner to abort as soon as running budget is exceeded, but fetched big.png %d times (out of 1000 refs)", imgFetches)
		}
		if allocDelta := after.TotalAlloc - before.TotalAlloc; allocDelta > 16<<20 {
			t.Fatalf("expected bounded allocation on repeated img refs, allocated %d bytes (>16 MiB)", allocDelta)
		}
	})

	t.Run("repeated CSS url refs", func(t *testing.T) {
		var css strings.Builder
		for i := range 5000 {
			fmt.Fprintf(&css, ".c%d{background:url('./big.png');}", i)
		}
		htmlDoc := `<!doctype html><html><head><link rel="stylesheet" href="./s.css"></head><body><script src="./h.js"></script></body></html>`

		var imgFetches int
		fetchLocal := func(rel string) ([]byte, string, error) {
			switch rel {
			case "h.js":
				return helper, "text/javascript", nil
			case "s.css":
				return []byte(css.String()), "text/css", nil
			case "big.png":
				imgFetches++
				return bigPNG, "image/png", nil
			default:
				return nil, "", fmt.Errorf("missing %q", rel)
			}
		}

		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := inlineAuthoredBundle("index.html", []byte(htmlDoc), fetchLocal)
		runtime.ReadMemStats(&after)
		if err == nil {
			t.Fatalf("expected error when repeated CSS url() references exceed srcdoc budget")
		}
		if !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("error = %q, want budget limit error", err.Error())
		}
		if imgFetches > 35 {
			t.Fatalf("expected CSS url rewriter to abort as soon as running budget is exceeded, but fetched big.png %d times (out of 5000 refs)", imgFetches)
		}
		// Without a running budget, 5,000 × 136 KiB would allocate ~680 MiB;
		// with the running budget, total allocation stays O(4 MiB budget).
		if allocDelta := after.TotalAlloc - before.TotalAlloc; allocDelta > 32<<20 {
			t.Fatalf("expected bounded allocation on repeated CSS url() refs, allocated %d bytes (>32 MiB)", allocDelta)
		}
	})

	t.Run("repeated script refs", func(t *testing.T) {
		bigJS := append([]byte(`/* scion.app.v1:bootstrap */`), make([]byte, 100<<10)...)
		for i := len(`/* scion.app.v1:bootstrap */`); i < len(bigJS); i++ {
			bigJS[i] = ' '
		}
		var sb strings.Builder
		sb.WriteString(`<!doctype html><html><body>`)
		for range 100 {
			sb.WriteString(`<script src="./big.js"></script>`)
		}
		sb.WriteString(`</body></html>`)

		var jsFetches int
		fetchLocal := func(rel string) ([]byte, string, error) {
			if rel == "big.js" {
				jsFetches++
				return bigJS, "text/javascript", nil
			}
			return nil, "", fmt.Errorf("missing %q", rel)
		}

		_, err := inlineAuthoredBundle("index.html", []byte(sb.String()), fetchLocal)
		if err == nil {
			t.Fatalf("expected error when repeated script references exceed srcdoc budget")
		}
		if !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("error = %q, want budget limit error", err.Error())
		}
		if jsFetches > 45 {
			t.Fatalf("expected script inliner to abort as soon as running budget is exceeded, but fetched big.js %d times (out of 100 refs)", jsFetches)
		}
	})
}

func TestMCPApps_AppLoadIncludeBundle_MetadataOnlyAndFallback(t *testing.T) {
	files := loadTicTacToeFixture(t)
	eligibleArtID := uuid.NewString()
	ineligibleArtID := uuid.NewString()

	hubTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/auth/me":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "user-1",
				"email":  "ada@example.com",
				"status": "active",
				"kind":   "human",
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/app/load"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"seq":               1,
				"ownerDisplayName":  "TicTacToe Owner",
				"ownerAvailability": "available",
				"digest":            "sha256:abc",
				"actions":           json.RawMessage(`[{"name":"new_game","label":"New game","mode":"typed","input":{},"output":{"ok":{"type":"boolean"}}}]`),
				"enabled":           true,
				"binding":           "ab1.payload.sig",
				"expiresAt":         time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339),
				"stateScope":        "shared",
				"state":             map[string]any{"turn": "X", "move_count": 0},
				"stateRevision":     1,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/artifacts/"+eligibleArtID+"/versions/1":
			var list []map[string]any
			for p, b := range files {
				list = append(list, map[string]any{"path": p, "size": len(b), "mediaType": pickMediaType(p, "", "")})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version": map[string]any{"seq": 1, "entryPath": "index.html", "files": list},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/artifacts/"+eligibleArtID+"/versions/1/files/"):
			rel := strings.TrimPrefix(r.URL.Path, "/api/v1/artifacts/"+eligibleArtID+"/versions/1/files/")
			b, ok := files[rel]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", pickMediaType(rel, "", ""))
			_, _ = w.Write(b)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/artifacts/"+ineligibleArtID+"/versions/1":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version": map[string]any{
					"seq":       1,
					"entryPath": "index.html",
					"files":     []map[string]any{{"path": "index.html", "size": 32, "mediaType": "text/html"}},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/artifacts/"+ineligibleArtID+"/versions/1/files/index.html":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body>no helper</body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer hubTS.Close()

	backend := NewBackend(BackendOptions{
		HubBaseURL:           hubTS.URL,
		Transport:            hubTS.Client().Transport,
		DisableTransportAuth: true,
		ExperimentChecker: func(context.Context, Credential, string) (bool, error) {
			return true, nil
		},
	})
	srv, err := New(Options{
		Backend: backend,
		VerifyInteractiveHost: func(context.Context, *mcp.CallToolRequest) bool {
			return true
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mcpTS := httptest.NewServer(srv.Handler())
	defer mcpTS.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	client := mcp.NewClient(&mcp.Implementation{Name: "bundle-test", Version: "1.0.0"}, &mcp.ClientOptions{
		Capabilities: &mcp.ClientCapabilities{
			Extensions: map[string]any{MCPAppsExtensionID: map[string]any{}},
		},
	})
	sess, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   mcpTS.URL + "/mcp",
		HTTPClient: &http.Client{Transport: bundleTestBearerRT{base: mcpTS.Client().Transport, token: "scion_pat_bundle_test"}},
	}, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer func() { _ = sess.Close() }()

	// 1. include_bundle=true on eligible unchanged Tic-Tac-Toe returns authoredBundle ONLY in _meta["scion/app"].
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_load",
		Arguments: map[string]any{
			"artifact_id":    eligibleArtID,
			"seq":            1,
			"mount_id":       "mount-bundle-1",
			"include_bundle": true,
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("app_load(include_bundle=true) failed: err=%v res=%+v", err, res)
	}
	// Ensure srcdocHtml never leaks into Content text or StructuredContent.
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok && strings.Contains(tc.Text, "Tic-Tac-Toe") {
			t.Fatalf("authored HTML leaked into model-visible Content text")
		}
	}
	scBytes, _ := json.Marshal(res.StructuredContent)
	if strings.Contains(string(scBytes), "srcdocHtml") || strings.Contains(string(scBytes), "authoredBundle") {
		t.Fatalf("authoredBundle leaked into StructuredContent: %s", string(scBytes))
	}
	metaRaw, _ := json.Marshal(res.Meta[mcpAppMetaKey])
	var metaLoaded AppLoadResult
	if err := json.Unmarshal(metaRaw, &metaLoaded); err != nil {
		t.Fatalf("unmarshal _meta[scion/app]: %v", err)
	}
	if metaLoaded.AuthoredBundle == nil || !strings.Contains(metaLoaded.AuthoredBundle.SrcdocHTML, `data-review-id="board-grid"`) {
		t.Fatalf("expected authoredBundle with preserved data-review-id in _meta[scion/app], got %+v", metaLoaded.AuthoredBundle)
	}
	if len(metaLoaded.AuthoredBundle.ReviewIDs) != 6 {
		t.Fatalf("expected 6 reviewIds, got %v", metaLoaded.AuthoredBundle.ReviewIDs)
	}

	// 2. include_bundle omitted returns authoredBundle == nil (used on state reloads).
	resNoBundle, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_load",
		Arguments: map[string]any{
			"artifact_id": eligibleArtID,
			"seq":         1,
			"mount_id":    "mount-bundle-1",
		},
	})
	if err != nil || resNoBundle.IsError {
		t.Fatalf("app_load(default) failed: err=%v res=%+v", err, resNoBundle)
	}
	metaNoBundleRaw, _ := json.Marshal(resNoBundle.Meta[mcpAppMetaKey])
	var metaNoBundle AppLoadResult
	_ = json.Unmarshal(metaNoBundleRaw, &metaNoBundle)
	if metaNoBundle.AuthoredBundle != nil {
		t.Fatalf("expected nil authoredBundle when include_bundle is omitted")
	}

	// 3. Ineligible bundle returns authoredBundle == nil cleanly (explicit fallback to generic card).
	resInelig, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_load",
		Arguments: map[string]any{
			"artifact_id":    ineligibleArtID,
			"seq":            1,
			"mount_id":       "mount-bundle-2",
			"include_bundle": true,
		},
	})
	if err != nil || resInelig.IsError {
		t.Fatalf("app_load(ineligible) failed: err=%v res=%+v", err, resInelig)
	}
	metaIneligRaw, _ := json.Marshal(resInelig.Meta[mcpAppMetaKey])
	var metaInelig AppLoadResult
	_ = json.Unmarshal(metaIneligRaw, &metaInelig)
	if metaInelig.AuthoredBundle != nil {
		t.Fatalf("expected nil authoredBundle for ineligible bundle, got %+v", metaInelig.AuthoredBundle)
	}
}

type bundleTestBearerRT struct {
	base  http.RoundTripper
	token string
}

func (rt bundleTestBearerRT) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+rt.token)
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}
