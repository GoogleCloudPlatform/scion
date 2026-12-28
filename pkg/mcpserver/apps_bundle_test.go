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
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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

	// Verify all 6 data-review-id attributes match scion-review.json sidecar verbatim.
	var sidecar struct {
		Files map[string]struct {
			Targets []struct {
				ID string `json:"id"`
			} `json:"targets"`
		} `json:"files"`
	}
	if err := json.Unmarshal(files["scion-review.json"], &sidecar); err != nil {
		t.Fatalf("unmarshal scion-review.json: %v", err)
	}
	var wantIDs []string
	for _, tgt := range sidecar.Files["index.html"].Targets {
		wantIDs = append(wantIDs, tgt.ID)
	}
	if len(wantIDs) != 6 {
		t.Fatalf("expected 6 review targets in sidecar, got %d", len(wantIDs))
	}
	for _, id := range wantIDs {
		if !slices.Contains(payload.ReviewIDs, id) {
			t.Errorf("missing review ID %q in payload.ReviewIDs=%v", id, payload.ReviewIDs)
		}
		if !strings.Contains(payload.SrcdocHTML, `data-review-id="`+id+`"`) {
			t.Errorf("srcdoc HTML missing preserved data-review-id=%q", id)
		}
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

func TestInlineAuthoredBundle_RejectsIneligibleBundles(t *testing.T) {
	helper := []byte(`/* scion.app.v1:bootstrap */`)
	cases := []struct {
		name  string
		entry string
		html  string
		extra map[string][]byte
	}{
		{
			name:  "non-html entry",
			entry: "README.md",
			html:  "# hello",
		},
		{
			name:  "missing scion-app-helper",
			entry: "index.html",
			html:  `<!doctype html><html><body><p>Plain page</p></body></html>`,
		},
		{
			name:  "external script",
			entry: "index.html",
			html:  `<!doctype html><html><body><script src="https://cdn.example/x.js"></script><script src="./h.js"></script></body></html>`,
			extra: map[string][]byte{"h.js": helper},
		},
		{
			name:  "external stylesheet",
			entry: "index.html",
			html:  `<!doctype html><html><head><link rel="stylesheet" href="https://cdn.example/a.css"></head><body><script src="./h.js"></script></body></html>`,
			extra: map[string][]byte{"h.js": helper},
		},
		{
			name:  "path traversal script",
			entry: "index.html",
			html:  `<!doctype html><html><body><script src="../escape.js"></script><script src="./h.js"></script></body></html>`,
			extra: map[string][]byte{"h.js": helper},
		},
		{
			name:  "missing local script",
			entry: "index.html",
			html:  `<!doctype html><html><body><script src="./missing.js"></script><script src="./h.js"></script></body></html>`,
			extra: map[string][]byte{"h.js": helper},
		},
		{
			name:  "nested iframe",
			entry: "index.html",
			html:  `<!doctype html><html><body><iframe src="https://evil.example"></iframe><script src="./h.js"></script></body></html>`,
			extra: map[string][]byte{"h.js": helper},
		},
		{
			name:  "disallowed meta csp",
			entry: "index.html",
			html:  `<!doctype html><html><head><meta http-equiv="Content-Security-Policy" content="default-src *"></head><body><script src="./h.js"></script></body></html>`,
			extra: map[string][]byte{"h.js": helper},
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
			if _, err := inlineAuthoredBundle(tc.entry, []byte(tc.html), fetchLocal); err == nil {
				t.Fatalf("expected inlineAuthoredBundle to reject %s, but got nil error", tc.name)
			}
		})
	}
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
