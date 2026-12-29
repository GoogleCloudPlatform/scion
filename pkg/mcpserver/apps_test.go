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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func newAppUnitTestServer(t *testing.T, appsEnabled *atomic.Bool, fakeHub http.Handler, logBuf *syncBuffer) *httptest.Server {
	t.Helper()
	var logger *slog.Logger
	if logBuf != nil {
		logger = slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	backend := NewBackend(BackendOptions{
		HubBaseURL: "http://in-process",
		Transport:  &InProcessTransport{Handler: fakeHub},
		ExperimentChecker: func(_ context.Context, _ Credential, name string) (bool, error) {
			switch name {
			case experiments.MCPServer:
				return true, nil
			case experiments.ArtifactsApps:
				return appsEnabled.Load(), nil
			default:
				return false, nil
			}
		},
		DisableTransportAuth: true,
	})
	srv, err := New(Options{
		PublicURL:  "https://hub.example.com/mcp",
		WebBaseURL: "https://hub.example.com",
		Backend:    backend,
		Logger:     logger,
		VerifyInteractiveHost: func(_ context.Context, _ *mcp.CallToolRequest) bool {
			return true
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func connectMCPAppClient(t *testing.T, ctx context.Context, endpoint, token string, withUICap bool) *mcp.ClientSession {
	t.Helper()
	var clientOpts *mcp.ClientOptions
	if withUICap {
		caps := &mcp.ClientCapabilities{}
		caps.AddExtension(MCPAppsExtensionID, map[string]any{
			"mimeTypes": []string{MCPAppMIMEType},
		})
		clientOpts = &mcp.ClientOptions{Capabilities: caps}
	}
	cl := mcp.NewClient(&mcp.Implementation{Name: "mcp-apps-test-client", Version: "1.0.0"}, clientOpts)
	hc := &http.Client{
		Transport: &staticHeaderTransport{
			base:    http.DefaultTransport,
			headers: map[string]string{"Authorization": "Bearer " + token},
		},
	}
	session, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   endpoint,
		HTTPClient: hc,
	}, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func extractToolVisibility(t *testing.T, tool *mcp.Tool) []string {
	t.Helper()
	if tool.Meta == nil {
		return nil
	}
	uiRaw, ok := tool.Meta["ui"]
	if !ok {
		return nil
	}
	uiMap, ok := uiRaw.(map[string]any)
	if !ok {
		t.Fatalf("tool %q _meta.ui has unexpected type %T", tool.Name, uiRaw)
	}
	visRaw, ok := uiMap["visibility"]
	if !ok {
		return nil
	}
	items, ok := visRaw.([]any)
	if !ok {
		t.Fatalf("tool %q _meta.ui.visibility has unexpected type %T", tool.Name, visRaw)
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		s, ok := it.(string)
		if !ok {
			t.Fatalf("tool %q _meta.ui.visibility element has unexpected type %T", tool.Name, it)
		}
		out = append(out, s)
	}
	return out
}

func TestMCPApps_ToolVisibilityAndExperimentGate(t *testing.T) {
	ctx := context.Background()
	var appsEnabled atomic.Bool

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/auth/me" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-ada", "email": "ada@example.com"})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	ts := newAppUnitTestServer(t, &appsEnabled, fakeHub, nil)

	// 1. hub.artifacts_apps OFF: only the 5 messaging tools, no ui://scion/app-shell,
	// no io.modelcontextprotocol/ui extension, and calling app tools is refused.
	sessOff := connectMCPAppClient(t, ctx, ts.URL+"/mcp", "scion_pat_ada", true)
	initResOff := sessOff.InitializeResult()
	if initResOff.Capabilities != nil && initResOff.Capabilities.Extensions != nil {
		if _, ok := initResOff.Capabilities.Extensions[MCPAppsExtensionID]; ok {
			t.Fatalf("unexpected %s extension when hub.artifacts_apps is disabled", MCPAppsExtensionID)
		}
	}
	toolsOff, err := sessOff.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools(off): %v", err)
	}
	if len(toolsOff.Tools) != 5 {
		t.Fatalf("ListTools(off) count = %d, want 5", len(toolsOff.Tools))
	}
	resOff, err := sessOff.ListResources(ctx, nil)
	if err != nil {
		t.Fatalf("ListResources(off): %v", err)
	}
	for _, r := range resOff.Resources {
		if r.URI == MCPAppShellResourceURI {
			t.Fatalf("unexpected %s resource when hub.artifacts_apps is disabled", MCPAppShellResourceURI)
		}
	}
	if _, err := sessOff.ReadResource(ctx, &mcp.ReadResourceParams{URI: MCPAppShellResourceURI}); err == nil {
		t.Fatal("ReadResource(ui://scion/app-shell) succeeded while hub.artifacts_apps disabled, want error")
	}
	for _, toolName := range []string{"find_app", "open_app", "open_app_in_panel", "open_app_fullscreen", "scion_apps", "app_select", "app_load", "app_action", "app_recent_checks", "app_wait"} {
		if _, err := sessOff.CallTool(ctx, &mcp.CallToolParams{Name: toolName, Arguments: map[string]any{}}); err == nil {
			t.Fatalf("CallTool(%s) succeeded while hub.artifacts_apps disabled, want error", toolName)
		}
	}

	// 2. hub.artifacts_apps ON: io.modelcontextprotocol/ui advertised, strict tool
	// visibility separation (5 messaging tools model-only, open_app model-only +
	// resourceUri, app_load/app_action/app_wait app-only, no list_apps).
	appsEnabled.Store(true)
	sessOn := connectMCPAppClient(t, ctx, ts.URL+"/mcp", "scion_pat_ada", true)
	initResOn := sessOn.InitializeResult()
	if initResOn.Capabilities == nil || initResOn.Capabilities.Extensions == nil {
		t.Fatalf("missing server extensions when hub.artifacts_apps enabled")
	}
	if _, ok := initResOn.Capabilities.Extensions[MCPAppsExtensionID]; !ok {
		t.Fatalf("missing %s extension when hub.artifacts_apps enabled", MCPAppsExtensionID)
	}

	toolsOn, err := sessOn.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools(on): %v", err)
	}
	if len(toolsOn.Tools) != 15 {
		t.Fatalf("ListTools(on) count = %d, want 15 (5 messaging + 10 app)", len(toolsOn.Tools))
	}
	byName := make(map[string]*mcp.Tool, len(toolsOn.Tools))
	for _, tl := range toolsOn.Tools {
		byName[tl.Name] = tl
	}
	if _, exists := byName["list_apps"]; exists {
		t.Fatal("list_apps must not be registered (deferred per interactive-apps.md §6)")
	}

	// General chat/workload tools must explicitly be model-only so hosts never expose them to the app surface.
	for _, name := range []string{"list_agents", "send_message", "list_conversations", "read_messages", "wait_for_messages"} {
		tl, ok := byName[name]
		if !ok {
			t.Fatalf("missing general tool %q", name)
		}
		vis := extractToolVisibility(t, tl)
		if len(vis) != 1 || vis[0] != "model" {
			t.Fatalf("general tool %q visibility = %v, want [model]", name, vis)
		}
	}

	findTool := byName["find_app"]
	if findTool == nil {
		t.Fatal("missing find_app tool")
	}
	if vis := extractToolVisibility(t, findTool); !slices.Equal(vis, []string{"model", "app"}) {
		t.Fatalf("find_app visibility = %v, want [model app]", vis)
	}
	if uiMap, ok := findTool.Meta["ui"].(map[string]any); ok {
		if _, hasRes := uiMap["resourceUri"]; hasRes {
			t.Fatalf("find_app must not declare resourceUri, got %v", uiMap)
		}
	}
	if findTool.Annotations == nil || !findTool.Annotations.ReadOnlyHint || findTool.Annotations.DestructiveHint == nil || *findTool.Annotations.DestructiveHint {
		t.Fatalf("find_app annotations = %+v, want ReadOnlyHint=true DestructiveHint=false", findTool.Annotations)
	}
	if !strings.Contains(strings.ToLower(findTool.Description), "untrusted data") {
		t.Fatalf("find_app description missing untrusted data note: %q", findTool.Description)
	}

	openTool := byName["open_app"]
	if openTool == nil {
		t.Fatal("missing open_app tool")
	}
	if vis := extractToolVisibility(t, openTool); len(vis) != 1 || vis[0] != "model" {
		t.Fatalf("open_app visibility = %v, want [model]", vis)
	}
	if uiMap, ok := openTool.Meta["ui"].(map[string]any); !ok || uiMap["resourceUri"] != MCPAppShellResourceURI {
		t.Fatalf("open_app _meta.ui.resourceUri = %v, want %q", openTool.Meta["ui"], MCPAppShellResourceURI)
	}
	if !strings.Contains(strings.ToLower(openTool.Description), "untrusted data") {
		t.Fatalf("open_app description missing untrusted data note: %q", openTool.Description)
	}

	for _, name := range []string{"app_load", "app_action", "app_recent_checks", "app_wait"} {
		tl := byName[name]
		if tl == nil {
			t.Fatalf("missing app tool %q", name)
		}
		vis := extractToolVisibility(t, tl)
		if len(vis) != 1 || vis[0] != "app" {
			t.Fatalf("app tool %q visibility = %v, want [app]", name, vis)
		}
	}
}

func TestMCPApps_StaticShellTwoViewersZeroLeakage(t *testing.T) {
	ctx := context.Background()
	var appsEnabled atomic.Bool
	appsEnabled.Store(true)

	adaToken := "scion_pat_ada_secret_token_12345"
	boToken := "scion_pat_bo_secret_token_67890"

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/auth/me" {
			switch r.Header.Get("Authorization") {
			case "Bearer " + adaToken:
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-ada", "email": "ada@example.com", "displayName": "Ada Lovelace"})
			case "Bearer " + boToken:
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-bo", "email": "bo@example.com", "displayName": "Bo Reviewer"})
			default:
				w.WriteHeader(http.StatusUnauthorized)
			}
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	ts := newAppUnitTestServer(t, &appsEnabled, fakeHub, nil)

	sessAda := connectMCPAppClient(t, ctx, ts.URL+"/mcp", adaToken, true)
	sessBo := connectMCPAppClient(t, ctx, ts.URL+"/mcp", boToken, true)

	readAda, err := sessAda.ReadResource(ctx, &mcp.ReadResourceParams{URI: MCPAppShellResourceURI})
	if err != nil {
		t.Fatalf("Ada ReadResource: %v", err)
	}
	readBo, err := sessBo.ReadResource(ctx, &mcp.ReadResourceParams{URI: MCPAppShellResourceURI})
	if err != nil {
		t.Fatalf("Bo ReadResource: %v", err)
	}
	if len(readAda.Contents) != 1 || len(readBo.Contents) != 1 {
		t.Fatalf("unexpected contents len: ada=%d bo=%d", len(readAda.Contents), len(readBo.Contents))
	}
	cAda := readAda.Contents[0]
	cBo := readBo.Contents[0]
	if cAda.MIMEType != MCPAppMIMEType {
		t.Fatalf("MIMEType = %q, want %q", cAda.MIMEType, MCPAppMIMEType)
	}
	if cAda.Text != cBo.Text {
		t.Fatal("cached ui://scion/app-shell bytes differ between Ada and Bo")
	}
	for _, forbidden := range []string{
		adaToken, boToken, "user-ada", "user-bo", "ada@example.com", "bo@example.com",
		"Ada Lovelace", "Bo Reviewer", "ab1.", "/api/v1/artifacts/view/",
		"action-panel", "confirm-panel", "result-panel", "binding:", "pending:",
	} {
		if strings.Contains(cAda.Text, forbidden) {
			t.Fatalf("static shell HTML leaked or kept forbidden string %q", forbidden)
		}
	}
	srcBytes, err := os.ReadFile(filepath.Join("appkit", "shell-build", "src", "mcp-shell-adapter.js"))
	if err != nil {
		t.Fatalf("read readable shell adapter source: %v", err)
	}
	if !strings.Contains(string(srcBytes), `validateCanonicalWebUrl(`) {
		t.Fatal("readable shell adapter source missing canonical URL validation before assigning link.href")
	}
	if !strings.Contains(cAda.Text, `/projects/`) || !strings.Contains(cAda.Text, `/artifacts/`) {
		t.Fatal("static shell HTML missing canonical artifact URL path validation")
	}
}

func TestMCPApps_OpenAppFallbackAndConfidentiality(t *testing.T) {
	ctx := context.Background()
	var appsEnabled atomic.Bool
	appsEnabled.Store(true)
	var logBuf syncBuffer

	artID := uuid.NewString()
	projID := uuid.NewString()
	adaToken := "scion_pat_ada_openapp_secret"

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-ada", "email": "ada@example.com"})
		case "/api/v1/artifacts/" + artID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"artifact": map[string]any{
					"id":         artID,
					"title":      "Q4 Variance Dashboard",
					"scopeKind":  "project",
					"scopeRef":   projID,
					"currentSeq": 2,
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ts := newAppUnitTestServer(t, &appsEnabled, fakeHub, &logBuf)

	wantWebURL := "https://hub.example.com/projects/" + projID + "/artifacts/" + artID + "/v/2"

	// 1. Host WITHOUT io.modelcontextprotocol/ui capability -> safe text + authenticated web link fallback.
	sessNoUI := connectMCPAppClient(t, ctx, ts.URL+"/mcp", adaToken, false)
	resNoUI, err := sessNoUI.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": artID},
	})
	if err != nil {
		t.Fatalf("open_app(no-ui): %v", err)
	}
	if resNoUI.IsError {
		t.Fatalf("open_app(no-ui) returned IsError: %+v", resNoUI.Content)
	}
	textNoUI := resNoUI.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(textNoUI, wantWebURL) {
		t.Fatalf("open_app(no-ui) text missing authenticated web URL %q: %s", wantWebURL, textNoUI)
	}
	for _, forbidden := range []string{adaToken, "ab1.", "/api/v1/artifacts/view/"} {
		if strings.Contains(textNoUI, forbidden) {
			t.Fatalf("open_app(no-ui) text leaked %q", forbidden)
		}
	}
	scNoUI, err := json.Marshal(resNoUI.StructuredContent)
	if err != nil {
		t.Fatalf("marshal StructuredContent: %v", err)
	}
	var outNoUI OpenAppOutput
	if err := json.Unmarshal(scNoUI, &outNoUI); err != nil {
		t.Fatalf("unmarshal OpenAppOutput: %v", err)
	}
	if outNoUI.HostUISupported || outNoUI.FallbackMode != "web_link" || outNoUI.WebURL != wantWebURL {
		t.Fatalf("unexpected OpenAppOutput(no-ui): %+v", outNoUI)
	}

	// 2. Host WITH io.modelcontextprotocol/ui capability -> ui_shell_with_web_fallback, still zero secrets/bindings.
	sessUI := connectMCPAppClient(t, ctx, ts.URL+"/mcp", adaToken, true)
	resUI, err := sessUI.CallTool(ctx, &mcp.CallToolParams{
		Name:      "open_app",
		Arguments: map[string]any{"artifact_id": artID},
	})
	if err != nil {
		t.Fatalf("open_app(ui): %v", err)
	}
	scUI, _ := json.Marshal(resUI.StructuredContent)
	var outUI OpenAppOutput
	_ = json.Unmarshal(scUI, &outUI)
	if !outUI.HostUISupported || outUI.FallbackMode != "ui_shell_with_web_fallback" || outUI.UIResourceURI != MCPAppShellResourceURI {
		t.Fatalf("unexpected OpenAppOutput(ui): %+v", outUI)
	}
	if strings.Contains(logBuf.String(), adaToken) {
		t.Fatal("bearer credential leaked into audit logs")
	}
}

func TestMCPApps_OpenAppPreviewCopy(t *testing.T) {
	ctx := context.Background()
	artID := uuid.NewString()
	projID := uuid.NewString()
	title := "Q4 Variance Dashboard"
	wantWebURL := "https://hub.example.com/projects/" + projID + "/artifacts/" + artID + "/v/2"

	newServer := func(t *testing.T, publicURL string) *httptest.Server {
		t.Helper()
		fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/auth/me":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-ada", "email": "ada@example.com"})
			case "/api/v1/artifacts/" + artID:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"artifact": map[string]any{
						"id":         artID,
						"title":      title,
						"scopeKind":  "project",
						"scopeRef":   projID,
						"currentSeq": 2,
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		backend := NewBackend(BackendOptions{
			HubBaseURL: "http://in-process",
			Transport:  &InProcessTransport{Handler: fakeHub},
			ExperimentChecker: func(_ context.Context, _ Credential, name string) (bool, error) {
				return name == experiments.MCPServer || name == experiments.ArtifactsApps, nil
			},
			DisableTransportAuth: true,
		})
		srv, err := New(Options{
			PublicURL:  publicURL,
			WebBaseURL: publicURL,
			Backend:    backend,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		t.Cleanup(ts.Close)
		return ts
	}

	cases := []struct {
		name      string
		publicURL string
		withUI    bool
		wantURL   bool
	}{
		{name: "ui_with_web_url", publicURL: "https://hub.example.com/mcp", withUI: true, wantURL: true},
		{name: "ui_without_web_url", publicURL: "", withUI: true, wantURL: false},
		{name: "non_ui_with_web_url", publicURL: "https://hub.example.com/mcp", withUI: false, wantURL: true},
		{name: "non_ui_without_web_url", publicURL: "", withUI: false, wantURL: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := newServer(t, tc.publicURL)
			sess := connectMCPAppClient(t, ctx, ts.URL+"/mcp", "scion_pat_ada", tc.withUI)
			res, err := sess.CallTool(ctx, &mcp.CallToolParams{
				Name:      "open_app",
				Arguments: map[string]any{"artifact_id": artID},
			})
			if err != nil {
				t.Fatalf("open_app: %v", err)
			}
			if res.IsError {
				t.Fatalf("open_app returned IsError: %+v", res.Content)
			}
			text := res.Content[0].(*mcp.TextContent).Text
			lower := strings.ToLower(text)

			if !strings.Contains(lower, "preview") {
				t.Errorf("tool text should identify artifact as a preview: %q", text)
			}
			if !strings.Contains(text, title) || !strings.Contains(text, "version 2") {
				t.Errorf("tool text should identify artifact title and version: %q", text)
			}
			if tc.withUI {
				if strings.Contains(lower, "interactive controls are only in scion web") {
					t.Errorf("UI preview-only tool text must not falsely claim interactive controls are only in Scion Web: %q", text)
				}
				if !strings.Contains(lower, "not supported in this mcp host") || !strings.Contains(lower, "only a preview") {
					t.Errorf("UI preview-only tool text should state unsupported-contract preview reason: %q", text)
				}
			} else if !strings.Contains(lower, "interactive controls are only in scion web") {
				t.Errorf("non-UI tool text should keep existing Web-only fallback wording: %q", text)
			}
			if strings.Contains(lower, "opened") {
				t.Errorf("tool text must not claim interactive app opened in host: %q", text)
			}
			if strings.Contains(lower, "frame-ancestors") {
				t.Errorf("tool text must not contain frame-ancestors wording: %q", text)
			}
			if tc.withUI && !strings.Contains(lower, "link card") {
				t.Errorf("UI tool text should identify the link card: %q", text)
			}
			if !tc.withUI && !strings.Contains(text, MCPAppsExtensionID) {
				t.Errorf("non-UI tool text should mention %s: %q", MCPAppsExtensionID, text)
			}
			const handoff = "Open in Scion Web to use this app"
			if tc.wantURL {
				if count := strings.Count(text, handoff); count != 1 {
					t.Errorf("tool text handoff %q count = %d, want 1: %q", handoff, count, text)
				}
				if !strings.Contains(text, wantWebURL) {
					t.Errorf("tool text missing web URL %q: %q", wantWebURL, text)
				}
			} else {
				if strings.Contains(text, handoff) {
					t.Errorf("tool text without URL must not include Web handoff: %q", text)
				}
				if !strings.Contains(lower, "no scion web link is available") {
					t.Errorf("tool text without URL should plainly state no Scion Web link is available: %q", text)
				}
			}
		})
	}

	t.Run("shell_copy_and_csp_unchanged", func(t *testing.T) {
		ts := newServer(t, "https://hub.example.com/mcp")
		sess := connectMCPAppClient(t, ctx, ts.URL+"/mcp", "scion_pat_ada", true)
		readRes, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: MCPAppShellResourceURI})
		if err != nil {
			t.Fatalf("ReadResource: %v", err)
		}
		if len(readRes.Contents) != 1 {
			t.Fatalf("contents len = %d, want 1", len(readRes.Contents))
		}
		c := readRes.Contents[0]
		html := c.Text
		lower := strings.ToLower(html)

		if strings.Contains(lower, "frame-ancestors") {
			t.Errorf("shell HTML must not contain frame-ancestors status wording")
		}
		if strings.Contains(lower, "opened scion interactive app") {
			t.Errorf("shell HTML must not claim interactive app opened")
		}
		if strings.Contains(lower, "open the authenticated scion web") {
			t.Errorf("shell HTML must not repeat alternate Web handoff wording")
		}
		if strings.Contains(lower, "interactive controls are only in scion web") {
			t.Errorf("shell HTML must not claim interactive controls are only in Scion Web")
		}
		const handoff = "Open in Scion Web to use this app"
		if count := strings.Count(html, handoff); count != 1 {
			t.Errorf("shell HTML handoff %q count = %d, want 1", handoff, count)
		}
		for _, id := range []string{`id="scion-app-shell"`, `id="app-title"`, `id="app-status"`, `id="web-fallback-link"`} {
			if !strings.Contains(html, id) {
				t.Errorf("shell HTML missing expected structure element %s", id)
			}
		}

		uiMeta, ok := c.Meta["ui"].(map[string]any)
		if !ok {
			t.Fatalf("shell resource missing _meta.ui: %+v", c.Meta)
		}
		cspMeta, ok := uiMeta["csp"].(map[string]any)
		if !ok {
			t.Fatalf("shell resource missing _meta.ui.csp: %+v", uiMeta)
		}
		for _, key := range []string{"connectDomains", "resourceDomains", "frameDomains"} {
			raw, exists := cspMeta[key]
			if !exists {
				t.Fatalf("shell resource _meta.ui.csp missing %q", key)
			}
			items, ok := raw.([]any)
			if !ok || len(items) != 0 {
				t.Fatalf("shell resource _meta.ui.csp.%s = %#v, want empty list", key, raw)
			}
		}
	})
}

func TestMCPApps_RawCallRejectionAndWaitTimeout204(t *testing.T) {
	ctx := context.Background()
	var appsEnabled atomic.Bool
	appsEnabled.Store(true)
	var logBuf syncBuffer

	artID := uuid.NewString()
	reqID := uuid.NewString()
	adaToken := "scion_pat_ada_wait_secret"
	fakeBinding := "ab1.eyJ2IjoxfQ.deadbeef"
	privateAnswer := "CONFIDENTIAL_Q4_VARIANCE_20_SEATS"

	var waitMode atomic.Int32 // 0 = 204 timeout, 1 = 200 completed with private result

	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-ada", "email": "ada@example.com"})
		case "/api/v1/artifacts/" + artID + "/app/load":
			_ = json.NewEncoder(w).Encode(AppLoadResult{
				Seq:              1,
				OwnerDisplayName: "analyst",
				Digest:           "sha256:abc",
				Actions:          json.RawMessage(`[{"name":"explainVariance","label":"Explain variance"}]`),
				Enabled:          true,
				Binding:          fakeBinding,
				ExpiresAt:        "2026-12-20T18:00:00Z",
			})
		case "/api/v1/artifacts/" + artID + "/app/requests/" + reqID + "/wait":
			if waitMode.Load() == 0 {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			_ = json.NewEncoder(w).Encode(AppWaitResult{
				ID:       reqID,
				Seq:      1,
				Action:   "explainVariance",
				State:    "completed",
				Revision: 3,
				Result:   json.RawMessage(`{"explanation":"` + privateAnswer + `"}`),
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ts := newAppUnitTestServer(t, &appsEnabled, fakeHub, &logBuf)
	sess := connectMCPAppClient(t, ctx, ts.URL+"/mcp", adaToken, true)

	// 1. Raw app_action without binding is rejected before even reaching the Hub.
	rawRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_action",
		Arguments: map[string]any{
			"artifact_id":  artID,
			"binding":      "",
			"mount_id":     "m-1",
			"operation_id": uuid.NewString(),
			"action":       "explainVariance",
			"input":        map[string]any{"quarter": "Q4"},
		},
	})
	if err != nil {
		t.Fatalf("CallTool(app_action missing binding) transport err: %v", err)
	}
	if !rawRes.IsError {
		t.Fatal("app_action without binding succeeded, want IsError=true")
	}

	// 2. app_load delivers binding ONLY in _meta["scion/app"], never in Content text or StructuredContent.
	loadRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_load",
		Arguments: map[string]any{
			"artifact_id": artID,
			"mount_id":    "m-1",
		},
	})
	if err != nil {
		t.Fatalf("app_load: %v", err)
	}
	if loadRes.IsError {
		t.Fatalf("app_load IsError: %+v", loadRes.Content)
	}
	loadText := loadRes.Content[0].(*mcp.TextContent).Text
	loadSC, _ := json.Marshal(loadRes.StructuredContent)
	if strings.Contains(loadText, fakeBinding) || strings.Contains(string(loadSC), fakeBinding) {
		t.Fatalf("app_load leaked signed binding into model-visible Content or StructuredContent")
	}
	metaLoadBytes, _ := json.Marshal(loadRes.Meta[mcpAppMetaKey])
	if !strings.Contains(string(metaLoadBytes), fakeBinding) {
		t.Fatalf("app_load missing binding in _meta[%q]: %s", mcpAppMetaKey, string(metaLoadBytes))
	}

	// 3. app_wait 204 No Content long-poll timeout returns timed_out=true cleanly.
	waitMode.Store(0)
	waitTimeoutRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_wait",
		Arguments: map[string]any{
			"artifact_id": artID,
			"request_id":  reqID,
			"after":       1,
		},
	})
	if err != nil {
		t.Fatalf("app_wait(204): %v", err)
	}
	if waitTimeoutRes.IsError {
		t.Fatalf("app_wait(204) returned IsError: %+v", waitTimeoutRes.Content)
	}
	waitTimeoutSC, _ := json.Marshal(waitTimeoutRes.StructuredContent)
	var wt AppWaitToolSummary
	_ = json.Unmarshal(waitTimeoutSC, &wt)
	if !wt.TimedOut || wt.HasResult {
		t.Fatalf("app_wait(204) summary = %+v, want TimedOut=true HasResult=false", wt)
	}

	// 4. app_wait 200 completed delivers private result ONLY in _meta["scion/app"], never in Content/StructuredContent/logs.
	waitMode.Store(1)
	waitDoneRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "app_wait",
		Arguments: map[string]any{
			"artifact_id": artID,
			"request_id":  reqID,
			"after":       1,
		},
	})
	if err != nil {
		t.Fatalf("app_wait(200): %v", err)
	}
	waitDoneText := waitDoneRes.Content[0].(*mcp.TextContent).Text
	waitDoneSC, _ := json.Marshal(waitDoneRes.StructuredContent)
	if strings.Contains(waitDoneText, privateAnswer) || strings.Contains(string(waitDoneSC), privateAnswer) {
		t.Fatal("app_wait leaked private result payload into model-visible Content or StructuredContent")
	}
	metaWaitBytes, _ := json.Marshal(waitDoneRes.Meta[mcpAppMetaKey])
	if !strings.Contains(string(metaWaitBytes), privateAnswer) {
		t.Fatalf("app_wait missing private result in _meta[%q]: %s", mcpAppMetaKey, string(metaWaitBytes))
	}

	logs := logBuf.String()
	for _, secret := range []string{adaToken, fakeBinding, privateAnswer} {
		if strings.Contains(logs, secret) {
			t.Fatalf("sensitive value %q leaked into slog audit logs", secret)
		}
	}
}

func TestMCPApps_BuildArtifactWebURLAndOpenAppWithoutPublicURL(t *testing.T) {
	// Include "9820" in the artifact UUID so bare port-substring checks would false-positive.
	artID := "98202e19-1234-4567-89ab-cdef01234567"
	projID := uuid.NewString()
	summary := &ArtifactSummary{
		ID:         artID,
		Title:      "Q4 Variance Dashboard",
		ScopeKind:  "project",
		ScopeRef:   projID,
		CurrentSeq: 3,
	}

	cases := []struct {
		name         string
		publicURL    string
		webBaseURL   string
		hubPublicURL string
		want         string
	}{
		{name: "empty", publicURL: "https://mcp.example.com:9820/mcp", webBaseURL: "", want: ""},
		{name: "whitespace", publicURL: "https://mcp.example.com:9820/mcp", webBaseURL: "   ", want: ""},
		{name: "relative_path", webBaseURL: "/mcp", want: ""},
		{name: "missing_scheme", webBaseURL: "hub.example.com/mcp", want: ""},
		{name: "javascript_scheme", webBaseURL: "javascript:alert(1)", want: ""},
		{name: "invalid_url", webBaseURL: "://bad-url", want: ""},
		{name: "userinfo_rejected", webBaseURL: "https://user:pass@hub.example.com", want: ""},
		{name: "trailing_colon_rejected", webBaseURL: "https://hub.example.com:", want: ""},
		{name: "valid_https", webBaseURL: "https://hub.example.com", want: "https://hub.example.com/projects/" + projID + "/artifacts/" + artID + "/v/3"},
		{name: "valid_http", webBaseURL: "http://localhost:8080", want: "http://localhost:8080/projects/" + projID + "/artifacts/" + artID + "/v/3"},
		{name: "uppercase_scheme_normalized", webBaseURL: "HTTPS://hub.example.com/", want: "https://hub.example.com/projects/" + projID + "/artifacts/" + artID + "/v/3"},
		{name: "split_origin_prefers_web_base_url", publicURL: "https://mcp.example.com:9820/mcp", webBaseURL: "https://web.example.com", want: "https://web.example.com/projects/" + projID + "/artifacts/" + artID + "/v/3"},
		{name: "fallback_to_auth_me_hub_public_url", publicURL: "https://mcp.example.com:9820/mcp", webBaseURL: "", hubPublicURL: "https://web.example.com", want: "https://web.example.com/projects/" + projID + "/artifacts/" + artID + "/v/3"},
		{name: "invalid_web_base_url_fails_closed", publicURL: "https://mcp.example.com:9820/mcp", webBaseURL: "javascript:alert(1)", hubPublicURL: "https://web.example.com", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{opts: Options{PublicURL: tc.publicURL, WebBaseURL: tc.webBaseURL}}
			if got := s.buildArtifactWebURL(summary, 3, tc.hubPublicURL); got != tc.want {
				t.Fatalf("buildArtifactWebURL(webBase=%q, hubPublic=%q) = %q, want %q", tc.webBaseURL, tc.hubPublicURL, got, tc.want)
			}
		})
	}

	// Verify open_app omits web_url from structuredContent and informs caller when WebBaseURL is unset or invalid,
	// even when MCP PublicURL is configured.
	for _, badURL := range []string{"", "not-a-valid-url", "javascript:alert(1)"} {
		t.Run("open_app_"+badURL, func(t *testing.T) {
			ctx := context.Background()
			fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/auth/me":
					_ = json.NewEncoder(w).Encode(map[string]any{"id": "user-ada", "email": "ada@example.com"})
				case "/api/v1/artifacts/" + artID:
					_ = json.NewEncoder(w).Encode(map[string]any{
						"artifact": map[string]any{
							"id":         artID,
							"title":      "Q4 Variance Dashboard",
							"scopeKind":  "project",
							"scopeRef":   projID,
							"currentSeq": 3,
						},
					})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})
			backend := NewBackend(BackendOptions{
				HubBaseURL: "http://in-process",
				Transport:  &InProcessTransport{Handler: fakeHub},
				ExperimentChecker: func(_ context.Context, _ Credential, name string) (bool, error) {
					return name == experiments.MCPServer || name == experiments.ArtifactsApps, nil
				},
				DisableTransportAuth: true,
			})
			srv, err := New(Options{
				PublicURL:  "https://mcp.example.com:9820/mcp",
				WebBaseURL: badURL,
				Backend:    backend,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			ts := httptest.NewServer(srv.Handler())
			t.Cleanup(ts.Close)

			for _, withUI := range []bool{false, true} {
				sess := connectMCPAppClient(t, ctx, ts.URL+"/mcp", "scion_pat_ada", withUI)
				res, err := sess.CallTool(ctx, &mcp.CallToolParams{
					Name:      "open_app",
					Arguments: map[string]any{"artifact_id": artID},
				})
				if err != nil {
					t.Fatalf("open_app(withUI=%t): %v", withUI, err)
				}
				if res.IsError {
					t.Fatalf("open_app(withUI=%t) returned IsError: %+v", withUI, res.Content)
				}
				text := res.Content[0].(*mcp.TextContent).Text
				if !strings.Contains(strings.ToLower(text), "hub public url is not configured") {
					t.Fatalf("open_app(withUI=%t) text missing unconfigured WebBaseURL notice: %q", withUI, text)
				}
				if strings.Contains(text, "/projects/") || strings.Contains(text, "mcp.example.com") || strings.Contains(text, ":9820") {
					t.Fatalf("open_app(withUI=%t) text leaked path or MCP origin: %q", withUI, text)
				}
				rawSC, err := json.Marshal(res.StructuredContent)
				if err != nil {
					t.Fatalf("marshal StructuredContent: %v", err)
				}
				var scMap map[string]any
				if err := json.Unmarshal(rawSC, &scMap); err != nil {
					t.Fatalf("unmarshal StructuredContent map: %v", err)
				}
				if _, exists := scMap["web_url"]; exists {
					t.Fatalf("open_app(withUI=%t) structuredContent must omit web_url when WebBaseURL is unset/invalid, got: %s", withUI, string(rawSC))
				}
			}
		})
	}
}

func TestMCPApps_ShellInitializeHandshake(t *testing.T) {
	// Static assertions on the embedded shell HTML so this test always validates
	// the handshake contract even in environments without Node.js.
	for _, want := range []string{
		`"ui/initialize"`,
		`"ui/notifications/initialized"`,
		`hostContext`,
	} {
		if !strings.Contains(appShellHTML, want) {
			t.Fatalf("appShellHTML missing %s", want)
		}
	}

	startTag := "<script>"
	endTag := "</script>"
	startIdx := strings.Index(appShellHTML, startTag)
	endIdx := strings.Index(appShellHTML, endTag)
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatal("appShellHTML missing inline <script> block")
	}
	shellScript := appShellHTML[startIdx+len(startTag) : endIdx]

	t.Run("node_handshake_execution", func(t *testing.T) {
		nodePath, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not available in PATH")
		}

		harness := `
const vm = require("vm");
const assert = require("assert");
const fs = require("fs");

const shellScript = fs.readFileSync(0, "utf8");

function runSandbox() {
  const posted = [];
  const listeners = {};
  const elements = {
    "app-title": { textContent: "" },
    "app-status": { textContent: "" },
    "web-fallback-link": {
      href: "",
      hidden: true,
      removeAttribute(attr) { if (attr === "href") this.href = ""; }
    }
  };
  const docEl = { style: {}, dataset: {} };
  const parentObj = {
    postMessage(msg, targetOrigin) {
      posted.push({ msg, targetOrigin });
    }
  };
  const winObj = {
    parent: parentObj,
    addEventListener(type, fn) {
      listeners[type] = listeners[type] || [];
      listeners[type].push(fn);
    },
    removeEventListener(type, fn) {
      const arr = listeners[type];
      if (!arr) return;
      const idx = arr.indexOf(fn);
      if (idx >= 0) arr.splice(idx, 1);
    }
  };
  const sandbox = {
    window: winObj,
    document: {
      documentElement: docEl,
      getElementById(id) { return elements[id]; }
    },
    console: { debug() {}, log() {}, warn() {}, error() {} },
    URL,
    setTimeout,
    clearTimeout,
    Map,
    Promise,
    Number,
    String,
    Math,
    Date
  };
  vm.runInNewContext(shellScript, sandbox);
  function dispatchMessage(source, data) {
    for (const fn of (listeners.message || [])) {
      fn({ source, data });
    }
  }
  const flush = () => new Promise((r) => setImmediate(r));
  return { posted, elements, docEl, parentObj, dispatchMessage, flush };
}

(async () => {
  // 1. Happy path: ui/initialize -> host result -> ui/notifications/initialized + theme -> tool-result.
  {
    const s = runSandbox();
    await s.flush();
    assert.strictEqual(s.posted.length, 1, "expected initial ui/initialize postMessage");
    const initMsg = s.posted[0].msg;
    assert.strictEqual(initMsg.jsonrpc, "2.0");
    assert.strictEqual(typeof initMsg.id, "number");
    assert.strictEqual(initMsg.method, "ui/initialize");
    assert.strictEqual(initMsg.params.protocolVersion, "2026-01-26");

    // Messages from non-parent sources must be ignored.
    s.dispatchMessage({}, {
      jsonrpc: "2.0",
      id: initMsg.id,
      result: {
        protocolVersion: "2026-01-26",
        hostInfo: { name: "other", version: "1.0.0" },
        hostCapabilities: {},
        hostContext: { theme: "dark" }
      }
    });
    await s.flush();
    assert.strictEqual(s.posted.length, 1, "non-parent response must not trigger initialized notification");
    assert.strictEqual(s.docEl.style.colorScheme, undefined);

    // Valid ui/initialize result from window.parent immediately posts ui/notifications/initialized and applies theme.
    s.dispatchMessage(s.parentObj, {
      jsonrpc: "2.0",
      id: initMsg.id,
      result: {
        protocolVersion: "2026-01-26",
        hostInfo: { name: "test-host", version: "1.0.0" },
        hostCapabilities: {},
        hostContext: { theme: "dark" }
      }
    });
    await s.flush();
    assert.strictEqual(s.posted.length, 2, "expected ui/notifications/initialized immediately after ui/initialize result");
    const notif = JSON.parse(JSON.stringify(s.posted[1].msg));
    assert.strictEqual(notif.jsonrpc, "2.0");
    assert.strictEqual(notif.method, "ui/notifications/initialized");
    assert.strictEqual("id" in notif, false, "JSON-RPC notification must not include id");
    assert.strictEqual(s.docEl.style.colorScheme, "dark");
    assert.strictEqual(s.docEl.dataset.theme, "dark");

    // Duplicate ui/initialize result must not re-send ui/notifications/initialized.
    s.dispatchMessage(s.parentObj, {
      jsonrpc: "2.0",
      id: initMsg.id,
      result: {
        protocolVersion: "2026-01-26",
        hostInfo: { name: "test-host", version: "1.0.0" },
        hostCapabilities: {},
        hostContext: { theme: "light" }
      }
    });
    await s.flush();
    assert.strictEqual(s.posted.length, 2, "duplicate ui/initialize result must not send second initialized notification");

    // Subsequent tool-result notification renders title and web link.
    s.dispatchMessage(s.parentObj, {
      jsonrpc: "2.0",
      method: "ui/notifications/tool-result",
      params: {
        structuredContent: {
          artifact_id: "art-1",
          title: "Variance Dashboard",
          seq: 2,
          web_url: "https://hub.example.com/artifacts/art-1/v/2"
        }
      }
    });
    await s.flush();
    assert.strictEqual(s.elements["app-title"].textContent, "Variance Dashboard");
    assert.strictEqual(s.elements["web-fallback-link"].hidden, false);
    assert.strictEqual(s.elements["web-fallback-link"].href, "https://hub.example.com/artifacts/art-1/v/2");
    assert.ok(s.elements["app-status"].textContent.includes("Preview link card for version 2"));
    assert.ok(s.elements["app-status"].textContent.includes("Open in Scion Web to use this app"));
    assert.ok(!s.elements["app-status"].textContent.toLowerCase().includes("frame-ancestors"));

    // tool-result without web_url hides link and states Web link is unavailable without handoff.
    s.dispatchMessage(s.parentObj, {
      jsonrpc: "2.0",
      method: "ui/notifications/tool-result",
      params: {
        structuredContent: {
          artifact_id: "art-1",
          title: "Variance Dashboard",
          seq: 2
        }
      }
    });
    await s.flush();
    assert.strictEqual(s.elements["web-fallback-link"].hidden, true);
    assert.strictEqual(s.elements["web-fallback-link"].href, "");
    assert.ok(s.elements["app-status"].textContent.includes("Preview link card for version 2"));
    assert.ok(s.elements["app-status"].textContent.toLowerCase().includes("unavailable"));
    assert.ok(!s.elements["app-status"].textContent.includes("Open in Scion Web to use this app"));
  }

  // 2. Error response to ui/initialize must NOT send ui/notifications/initialized.
  {
    const s = runSandbox();
    await s.flush();
    assert.strictEqual(s.posted.length, 1);
    s.dispatchMessage(s.parentObj, {
      jsonrpc: "2.0",
      id: s.posted[0].msg.id,
      error: { code: -32601, message: "method not found" }
    });
    await s.flush();
    assert.strictEqual(s.posted.length, 1, "error response must not send ui/notifications/initialized");
    assert.ok(s.elements["app-status"].textContent.includes("Host bridge unavailable"));
  }
  process.exit(0);
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
		cmd := exec.Command(nodePath, "-e", harness)
		cmd.Stdin = strings.NewReader(shellScript)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("node handshake test failed: %v\noutput:\n%s", err, string(out))
		}
	})
}

func TestMCPApps_WebOriginThreeProjections(t *testing.T) {
	// Include "9820" in the artifact UUID so bare port-substring checks would false-positive.
	artID := "98202e19-1234-4567-89ab-cdef01234567"
	projID := uuid.NewString()
	pathSuffix := "/projects/" + projID + "/artifacts/" + artID + "/v/2"

	startTag := "<script>"
	endTag := "</script>"
	startIdx := strings.Index(appShellHTML, startTag)
	endIdx := strings.Index(appShellHTML, endTag)
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatal("appShellHTML missing inline <script> block")
	}
	shellScript := appShellHTML[startIdx+len(startTag) : endIdx]
	nodePath, nodeErr := exec.LookPath("node")

	evalShellLink := func(t *testing.T, structuredContentJSON []byte) (href string, hidden bool, statusText string) {
		t.Helper()
		if nodeErr != nil {
			t.Skip("node not available in PATH")
		}
		harness := `
const vm = require("vm");
const fs = require("fs");
const input = JSON.parse(fs.readFileSync(0, "utf8"));
const listeners = {};
const elements = {
  "app-title": { textContent: "" },
  "app-status": { textContent: "" },
  "web-fallback-link": {
    href: "",
    hidden: true,
    removeAttribute(attr) { if (attr === "href") this.href = ""; }
  }
};
const parentObj = { postMessage() {} };
const sandbox = {
  window: {
    parent: parentObj,
    addEventListener(type, fn) {
      listeners[type] = listeners[type] || [];
      listeners[type].push(fn);
    },
    removeEventListener(type, fn) {
      const arr = listeners[type];
      if (!arr) return;
      const idx = arr.indexOf(fn);
      if (idx >= 0) arr.splice(idx, 1);
    }
  },
  document: {
    documentElement: { style: {}, dataset: {} },
    getElementById(id) { return elements[id]; }
  },
  console: { debug() {}, log() {}, warn() {}, error() {} },
  URL,
  setTimeout,
  clearTimeout,
  Map, Promise, Number, String, Math, Date
};
vm.runInNewContext(input.script, sandbox);
(async () => {
  await new Promise((r) => setImmediate(r));
  for (const fn of (listeners.message || [])) {
    fn({
      source: parentObj,
      data: {
        jsonrpc: "2.0",
        method: "ui/notifications/tool-result",
        params: { structuredContent: input.structuredContent }
      }
    });
  }
  await new Promise((r) => setImmediate(r));
  process.stdout.write(JSON.stringify({
    href: elements["web-fallback-link"].href,
    hidden: elements["web-fallback-link"].hidden,
    status: elements["app-status"].textContent
  }));
  process.exit(0);
})();
`
		payload, err := json.Marshal(map[string]any{
			"script":            shellScript,
			"structuredContent": json.RawMessage(structuredContentJSON),
		})
		if err != nil {
			t.Fatalf("marshal node payload: %v", err)
		}
		cmd := exec.Command(nodePath, "-e", harness)
		cmd.Stdin = strings.NewReader(string(payload))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("node shell eval failed: %v\noutput:\n%s", err, string(out))
		}
		var res struct {
			Href   string `json:"href"`
			Hidden bool   `json:"hidden"`
			Status string `json:"status"`
		}
		if err := json.Unmarshal(out, &res); err != nil {
			t.Fatalf("unmarshal node shell result %q: %v", string(out), err)
		}
		return res.Href, res.Hidden, res.Status
	}

	cases := []struct {
		name           string
		mcpPublicURL   string
		webBaseURL     string
		authMeHubPub   string
		wantWebURL     string
		forbiddenInTxt []string
	}{
		{
			name:           "separate_origins_options_web_base_url",
			mcpPublicURL:   "https://mcp.example.com:9820/mcp",
			webBaseURL:     "https://web.example.com",
			wantWebURL:     "https://web.example.com" + pathSuffix,
			forbiddenInTxt: []string{"mcp.example.com", ":9820"},
		},
		{
			name:           "separate_origins_localhost_ports",
			mcpPublicURL:   "http://127.0.0.1:9820/mcp",
			webBaseURL:     "http://localhost:8080",
			wantWebURL:     "http://localhost:8080" + pathSuffix,
			forbiddenInTxt: []string{"127.0.0.1:9820", ":9820"},
		},
		{
			name:           "separate_origins_standalone_auth_me_fallback",
			mcpPublicURL:   "https://mcp.example.com:9820/mcp",
			webBaseURL:     "",
			authMeHubPub:   "https://web.example.com",
			wantWebURL:     "https://web.example.com" + pathSuffix,
			forbiddenInTxt: []string{"mcp.example.com", ":9820"},
		},
		{
			name:         "same_origin",
			mcpPublicURL: "https://scion.example.com/mcp",
			webBaseURL:   "https://scion.example.com",
			wantWebURL:   "https://scion.example.com" + pathSuffix,
		},
		{
			name:           "no_web_origin_available",
			mcpPublicURL:   "https://mcp.example.com:9820/mcp",
			webBaseURL:     "",
			authMeHubPub:   "",
			wantWebURL:     "",
			forbiddenInTxt: []string{"mcp.example.com", ":9820", "/projects/"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/auth/me":
					resp := map[string]any{"id": "user-ada", "email": "ada@example.com"}
					if tc.authMeHubPub != "" {
						resp["hubPublicUrl"] = tc.authMeHubPub
					}
					_ = json.NewEncoder(w).Encode(resp)
				case "/api/v1/artifacts/" + artID:
					_ = json.NewEncoder(w).Encode(map[string]any{
						"artifact": map[string]any{
							"id":         artID,
							"title":      "Q4 Variance Dashboard",
							"scopeKind":  "project",
							"scopeRef":   projID,
							"currentSeq": 2,
						},
					})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})
			backend := NewBackend(BackendOptions{
				HubBaseURL: "http://in-process",
				Transport:  &InProcessTransport{Handler: fakeHub},
				ExperimentChecker: func(_ context.Context, _ Credential, name string) (bool, error) {
					return name == experiments.MCPServer || name == experiments.ArtifactsApps || name == experiments.MCPOAuth, nil
				},
				DisableTransportAuth: true,
			})
			srv, err := New(Options{
				PublicURL:  tc.mcpPublicURL,
				WebBaseURL: tc.webBaseURL,
				Backend:    backend,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			ts := httptest.NewServer(srv.Handler())
			t.Cleanup(ts.Close)

			// Verify OAuth PRM metadata header still advertises the MCP PublicURL, not WebBaseURL.
			unauthResp, err := http.Post(ts.URL+"/mcp", "application/json", strings.NewReader(`{}`))
			if err != nil {
				t.Fatalf("unauth POST /mcp: %v", err)
			}
			_ = unauthResp.Body.Close()
			if unauthResp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("unauth POST /mcp status = %d, want 401", unauthResp.StatusCode)
			}
			wwwAuth := unauthResp.Header.Get("WWW-Authenticate")
			if _, wantPRM, ok := canonicalResourceAndPRMURL(tc.mcpPublicURL, DefaultPath); ok {
				if !strings.Contains(wwwAuth, `resource_metadata="`+wantPRM+`"`) {
					t.Fatalf("WWW-Authenticate = %q, want MCP resource_metadata %q", wwwAuth, wantPRM)
				}
			}

			for _, withUI := range []bool{false, true} {
				sess := connectMCPAppClient(t, ctx, ts.URL+"/mcp", "scion_pat_ada", withUI)
				res, err := sess.CallTool(ctx, &mcp.CallToolParams{
					Name:      "open_app",
					Arguments: map[string]any{"artifact_id": artID},
				})
				if err != nil {
					t.Fatalf("open_app(withUI=%t): %v", withUI, err)
				}
				if res.IsError {
					t.Fatalf("open_app(withUI=%t) returned IsError: %+v", withUI, res.Content)
				}

				// Projection 1: text link
				text := res.Content[0].(*mcp.TextContent).Text
				if tc.wantWebURL != "" {
					if !strings.Contains(text, tc.wantWebURL) {
						t.Fatalf("withUI=%t text missing wantWebURL %q: %q", withUI, tc.wantWebURL, text)
					}
				} else {
					if !strings.Contains(strings.ToLower(text), "no scion web link is available") {
						t.Fatalf("withUI=%t text missing unavailable notice: %q", withUI, text)
					}
				}
				for _, forbidden := range tc.forbiddenInTxt {
					if strings.Contains(text, forbidden) {
						t.Fatalf("withUI=%t text leaked forbidden %q: %q", withUI, forbidden, text)
					}
				}

				// Projection 2: structuredContent.web_url
				rawSC, err := json.Marshal(res.StructuredContent)
				if err != nil {
					t.Fatalf("marshal StructuredContent: %v", err)
				}
				var scMap map[string]any
				if err := json.Unmarshal(rawSC, &scMap); err != nil {
					t.Fatalf("unmarshal StructuredContent: %v", err)
				}
				gotWebURL, hasWebURL := scMap["web_url"].(string)
				if tc.wantWebURL != "" {
					if !hasWebURL || gotWebURL != tc.wantWebURL {
						t.Fatalf("withUI=%t structuredContent.web_url = %q (present=%t), want %q", withUI, gotWebURL, hasWebURL, tc.wantWebURL)
					}
				} else if _, exists := scMap["web_url"]; exists {
					t.Fatalf("withUI=%t structuredContent must omit web_url, got: %s", withUI, string(rawSC))
				}

				// Projection 3: shell href (evaluated against appShellHTML)
				if nodeErr == nil {
					href, hidden, status := evalShellLink(t, rawSC)
					if tc.wantWebURL != "" {
						if hidden || href != tc.wantWebURL {
							t.Fatalf("withUI=%t shell link = (href=%q, hidden=%t), want (href=%q, hidden=false)", withUI, href, hidden, tc.wantWebURL)
						}
					} else {
						if !hidden || href != "" {
							t.Fatalf("withUI=%t shell link = (href=%q, hidden=%t), want (href=\"\", hidden=true)", withUI, href, hidden)
						}
						if !strings.Contains(strings.ToLower(status), "unavailable") {
							t.Fatalf("withUI=%t shell status missing unavailable notice: %q", withUI, status)
						}
					}
				}
			}
		})
	}
}

func TestMCPApps_ShellSizeChangedAndLayoutFallback(t *testing.T) {
	// Static assertions so sizing, narrow-host fallback, keyboard reachability,
	// and #12829 preview-only copy are always checked even without Node.js.
	for _, want := range []string{
		`"ui/notifications/size-changed"`,
		`ResizeObserver`,
		`addEventListener("resize"`,
		`document.fonts`,
		`overflow-wrap:anywhere`,
		`:focus-visible`,
	} {
		if !strings.Contains(appShellHTML, want) {
			t.Fatalf("appShellHTML missing %q", want)
		}
	}

	// Verify primary Web link is placed in the top header region alongside the
	// title (before status and preview-only copy) so hosts retaining a short
	// 150px fallback viewport keep it in the first visible region and reachable
	// on the first keyboard Tab pass.
	titleIdx := strings.Index(appShellHTML, `id="app-title"`)
	linkIdx := strings.Index(appShellHTML, `id="web-fallback-link"`)
	statusIdx := strings.Index(appShellHTML, `id="app-status"`)
	if titleIdx < 0 || linkIdx < 0 || statusIdx < 0 {
		t.Fatalf("appShellHTML missing expected elements (title=%d link=%d status=%d)", titleIdx, linkIdx, statusIdx)
	}
	if titleIdx >= linkIdx || linkIdx >= statusIdx {
		t.Fatalf("expected #web-fallback-link between #app-title and #app-status for top-region visibility, got title=%d link=%d status=%d", titleIdx, linkIdx, statusIdx)
	}
	// Ensure the link has no negative tabindex that would break keyboard Tab reachability.
	if strings.Contains(appShellHTML, `tabindex="-1"`) {
		t.Fatal("appShellHTML must not remove #web-fallback-link from keyboard tab order")
	}
	// Ensure scrolling is not suppressed on narrow/short fallback hosts.
	if strings.Contains(appShellHTML, `overflow:hidden`) || strings.Contains(appShellHTML, `overflow-y:hidden`) {
		t.Fatal("appShellHTML must preserve vertical scrolling for narrow/short fallback hosts")
	}
	// Ensure contract-aware preview-only note starts hidden and does not claim all controls are Web-only.
	if !strings.Contains(appShellHTML, `id="preview-only-note" class="muted" hidden>This app contract is not supported for inline controls in this MCP host yet, so a preview is shown here.</p>`) {
		t.Fatal("appShellHTML missing contract-aware hidden #preview-only-note markup")
	}
	if strings.Contains(strings.ToLower(appShellHTML), "interactive controls are only in scion web") {
		t.Fatal("appShellHTML must not claim interactive controls are only in Scion Web")
	}

	startTag := "<script>"
	endTag := "</script>"
	startIdx := strings.Index(appShellHTML, startTag)
	endIdx := strings.Index(appShellHTML, endTag)
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatal("appShellHTML missing inline <script> block")
	}
	shellScript := appShellHTML[startIdx+len(startTag) : endIdx]

	t.Run("node_size_changed_notifications", func(t *testing.T) {
		nodePath, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not available in PATH")
		}

		harness := `
const vm = require("vm");
const assert = require("assert");
const fs = require("fs");

const shellScript = fs.readFileSync(0, "utf8");

function runSandbox(opts = {}) {
  const posted = [];
  const winListeners = {};
  const fontListeners = {};
  let resolveFontsReady;
  const fontsReady = new Promise((r) => { resolveFontsReady = r; });

  const bodyBox = { width: opts.width ?? 600, height: opts.height ?? 112.3 };
  const bodyEl = {
    get scrollWidth() { return Math.floor(bodyBox.width); },
    get scrollHeight() { return Math.floor(bodyBox.height); },
    getBoundingClientRect() { return { width: bodyBox.width, height: bodyBox.height }; }
  };

  const elements = {
    "scion-app-shell": bodyEl,
    "app-title": { textContent: "" },
    "app-status": { textContent: "" },
    "web-fallback-link": {
      href: "",
      hidden: true,
      removeAttribute(attr) { if (attr === "href") this.href = ""; }
    }
  };
  const docEl = { style: {}, dataset: {} };
  const parentObj = {
    postMessage(msg, targetOrigin) {
      posted.push({ msg, targetOrigin });
    }
  };
  const winObj = {
    parent: parentObj,
    addEventListener(type, fn) {
      winListeners[type] = winListeners[type] || [];
      winListeners[type].push(fn);
    },
    removeEventListener(type, fn) {
      const arr = winListeners[type];
      if (!arr) return;
      const idx = arr.indexOf(fn);
      if (idx >= 0) arr.splice(idx, 1);
    }
  };

  const observed = [];
  const roCallbacks = [];
  class FakeResizeObserver {
    constructor(cb) { roCallbacks.push(cb); }
    observe(target) { observed.push(target); }
    disconnect() {}
  }

  const docObj = {
    documentElement: docEl,
    body: bodyEl,
    getElementById(id) { return elements[id] || null; }
  };
  if (opts.withFonts !== false) {
    docObj.fonts = {
      ready: fontsReady,
      addEventListener(type, fn) {
        fontListeners[type] = fontListeners[type] || [];
        fontListeners[type].push(fn);
      }
    };
  }

  const sandbox = {
    window: winObj,
    document: docObj,
    console: { debug() {}, log() {}, warn() {}, error() {} },
    URL,
    setTimeout,
    clearTimeout,
    Map, Promise, Number, String, Math, Date
  };
  if (opts.withResizeObserver !== false) {
    sandbox.ResizeObserver = FakeResizeObserver;
    winObj.ResizeObserver = FakeResizeObserver;
  }

  vm.runInNewContext(shellScript, sandbox);

  function dispatchMessage(source, data) {
    for (const fn of (winListeners.message || [])) fn({ source, data });
  }
  function dispatchResize() {
    for (const fn of (winListeners.resize || [])) fn();
  }
  function triggerResizeObserver() {
    for (const cb of roCallbacks) cb([]);
  }
  function triggerFontsLoadingDone() {
    for (const fn of (fontListeners.loadingdone || [])) fn();
  }
  function sizeNotifications() {
    return posted
      .map((p) => JSON.parse(JSON.stringify(p.msg)))
      .filter((m) => m.method === "ui/notifications/size-changed");
  }
  const flush = () => new Promise((r) => setImmediate(r));

  return {
    posted,
    bodyBox,
    elements,
    parentObj,
    observed,
    roCallbacks,
    dispatchMessage,
    dispatchResize,
    triggerResizeObserver,
    triggerFontsLoadingDone,
    resolveFontsReady,
    sizeNotifications,
    flush
  };
}

(async () => {
  // 1. Initial size-changed sent only after ui/initialize completes, with integer ceiled dimensions and no id.
  {
    const s = runSandbox({ width: 600, height: 112.3 });
    await s.flush();
    assert.strictEqual(s.roCallbacks.length, 1, "expected exactly one ResizeObserver instance");
    assert.strictEqual(s.sizeNotifications().length, 0, "must not send size-changed before bridge is initialized");

    // Pre-init resize events must not emit size-changed.
    s.triggerResizeObserver();
    s.dispatchResize();
    await s.flush();
    assert.strictEqual(s.sizeNotifications().length, 0, "pre-init resize must not send size-changed");

    // Complete ui/initialize handshake.
    s.dispatchMessage(s.parentObj, {
      jsonrpc: "2.0",
      id: s.posted[0].msg.id,
      result: {
        protocolVersion: "2026-01-26",
        hostInfo: { name: "test-host", version: "1.0.0" },
        hostCapabilities: {},
        hostContext: { theme: "light" }
      }
    });
    await s.flush();
    assert.strictEqual(s.posted[1].msg.method, "ui/notifications/initialized");
    assert.strictEqual(s.roCallbacks.length, 1, "SDK must not attach a second ResizeObserver after connect");
    const initSizes = s.sizeNotifications();
    assert.strictEqual(initSizes.length, 1, "expected initial size-changed right after initialized");
    assert.deepStrictEqual(initSizes[0], {
      jsonrpc: "2.0",
      method: "ui/notifications/size-changed",
      params: { width: 600, height: 113 }
    });
    assert.strictEqual("id" in initSizes[0], false, "size-changed notification must not include id");

    // 2. Duplicate consecutive identical dimensions must be suppressed.
    s.triggerResizeObserver();
    s.dispatchResize();
    await s.flush();
    assert.strictEqual(s.sizeNotifications().length, 1, "duplicate identical dimensions must be suppressed");

    // 3. Tool-result rendering that changes content height emits updated size-changed.
    s.bodyBox.height = 144.8;
    s.dispatchMessage(s.parentObj, {
      jsonrpc: "2.0",
      method: "ui/notifications/tool-result",
      params: {
        structuredContent: {
          artifact_id: "art-1",
          title: "Very Long Artifact Title That Wraps Across Multiple Lines On Narrow Hosts",
          seq: 3,
          web_url: "https://hub.example.com/projects/p1/artifacts/art-1/v/3"
        }
      }
    });
    await s.flush();
    assert.strictEqual(s.elements["web-fallback-link"].hidden, false);
    assert.strictEqual(s.sizeNotifications().length, 2, "expected size-changed after tool-result changed height");
    assert.deepStrictEqual(s.sizeNotifications()[1].params, { width: 600, height: 145 });

    // Repeating tool-result with identical resulting size is suppressed.
    s.dispatchMessage(s.parentObj, {
      jsonrpc: "2.0",
      method: "ui/notifications/tool-result",
      params: {
        structuredContent: {
          artifact_id: "art-1",
          title: "Very Long Artifact Title That Wraps Across Multiple Lines On Narrow Hosts",
          seq: 3,
          web_url: "https://hub.example.com/projects/p1/artifacts/art-1/v/3"
        }
      }
    });
    await s.flush();
    assert.strictEqual(s.sizeNotifications().length, 2, "unchanged size on repeated tool-result must be suppressed");

    // 4. Viewport width narrowing (e.g. 820x860 host) triggers ResizeObserver remeasurement.
    assert.ok(s.observed.length >= 1, "expected ResizeObserver to observe content root");
    s.bodyBox.width = 360;
    s.bodyBox.height = 188;
    s.triggerResizeObserver();
    await s.flush();
    assert.strictEqual(s.sizeNotifications().length, 3, "expected size-changed on ResizeObserver callback");
    assert.deepStrictEqual(s.sizeNotifications()[2].params, { width: 360, height: 188 });

    // 5. Font loading completion remeasures and emits when dimensions change.
    s.bodyBox.height = 194;
    s.resolveFontsReady();
    await s.flush();
    assert.strictEqual(s.sizeNotifications().length, 4, "expected size-changed after document.fonts.ready");
    assert.deepStrictEqual(s.sizeNotifications()[3].params, { width: 360, height: 194 });

    s.bodyBox.height = 198;
    s.triggerFontsLoadingDone();
    await s.flush();
    assert.strictEqual(s.sizeNotifications().length, 5, "expected size-changed on document.fonts loadingdone");
    assert.deepStrictEqual(s.sizeNotifications()[4].params, { width: 360, height: 198 });

    // 6. Shrinking back to a previously emitted size is NOT a consecutive duplicate and must emit.
    s.bodyBox.width = 600;
    s.bodyBox.height = 112.3;
    s.triggerResizeObserver();
    await s.flush();
    assert.strictEqual(s.sizeNotifications().length, 6, "returning to an earlier size after a change must emit");
    assert.deepStrictEqual(s.sizeNotifications()[5].params, { width: 600, height: 113 });
  }

  // 7. Safe fallback when ResizeObserver and document.fonts are unavailable: window resize still remeasures.
  {
    const s = runSandbox({ width: 500, height: 110, withResizeObserver: false, withFonts: false });
    await s.flush();
    s.dispatchMessage(s.parentObj, {
      jsonrpc: "2.0",
      id: s.posted[0].msg.id,
      result: {
        protocolVersion: "2026-01-26",
        hostInfo: { name: "test-host", version: "1.0.0" },
        hostCapabilities: {},
        hostContext: {}
      }
    });
    await s.flush();
    assert.strictEqual(s.sizeNotifications().length, 1);
    assert.deepStrictEqual(s.sizeNotifications()[0].params, { width: 500, height: 110 });

    s.bodyBox.width = 320;
    s.bodyBox.height = 160;
    s.dispatchResize();
    await s.flush();
    assert.strictEqual(s.sizeNotifications().length, 2, "window resize fallback must emit size-changed");
    assert.deepStrictEqual(s.sizeNotifications()[1].params, { width: 320, height: 160 });

    // Duplicate on fallback is also suppressed.
    s.dispatchResize();
    await s.flush();
    assert.strictEqual(s.sizeNotifications().length, 2, "duplicate on window resize fallback must be suppressed");
  }

  // 8. Non-positive dimensions (0x0) must never be emitted.
  {
    const s = runSandbox({ width: 0, height: 0 });
    await s.flush();
    s.dispatchMessage(s.parentObj, {
      jsonrpc: "2.0",
      id: s.posted[0].msg.id,
      result: {
        protocolVersion: "2026-01-26",
        hostInfo: { name: "test-host", version: "1.0.0" },
        hostCapabilities: {},
        hostContext: {}
      }
    });
    await s.flush();
    assert.strictEqual(s.sizeNotifications().length, 0, "zero dimensions must not emit size-changed");
  }

  // 9. Error response to ui/initialize must not emit size-changed.
  {
    const s = runSandbox({ width: 500, height: 110 });
    await s.flush();
    s.dispatchMessage(s.parentObj, {
      jsonrpc: "2.0",
      id: s.posted[0].msg.id,
      error: { code: -32601, message: "method not found" }
    });
    await s.flush();
    assert.strictEqual(s.sizeNotifications().length, 0, "failed ui/initialize must not emit size-changed");
  }
  process.exit(0);
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
		cmd := exec.Command(nodePath, "-e", harness)
		cmd.Stdin = strings.NewReader(shellScript)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("node size-changed test failed: %v\noutput:\n%s", err, string(out))
		}
	})
}

func TestMCPApps_ContractAwareCopyMatrix(t *testing.T) {
	ctx := context.Background()
	artID := uuid.NewString()
	projID := uuid.NewString()
	title := "Status Monitor"
	wantWebURL := "https://hub.example.com/projects/" + projID + "/artifacts/" + artID + "/v/2"

	newServer := func(t *testing.T, publicURL string, eligible bool) *httptest.Server {
		t.Helper()
		fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/auth/me":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":           "user-ada",
					"email":        "ada@example.com",
					"hubPublicURL": publicURL,
				})
			case "/api/v1/artifacts/" + artID:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"artifact": map[string]any{
						"id":         artID,
						"title":      title,
						"scopeKind":  "project",
						"scopeRef":   projID,
						"currentSeq": 2,
					},
				})
			case "/api/v1/artifacts/" + artID + "/app/requests":
				if !eligible {
					w.WriteHeader(http.StatusNotFound)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": "unsupported contract"})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"requests": []any{}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		backend := NewBackend(BackendOptions{
			HubBaseURL: "http://in-process",
			Transport:  &InProcessTransport{Handler: fakeHub},
			ExperimentChecker: func(_ context.Context, _ Credential, name string) (bool, error) {
				return name == experiments.MCPServer || name == experiments.ArtifactsApps, nil
			},
			DisableTransportAuth: true,
		})
		srv, err := New(Options{
			PublicURL:  publicURL,
			WebBaseURL: publicURL,
			Backend:    backend,
			VerifyInteractiveHost: func(_ context.Context, _ *mcp.CallToolRequest) bool {
				return true
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ts := httptest.NewServer(srv.Handler())
		t.Cleanup(ts.Close)
		return ts
	}

	tools := []struct {
		name string
		args map[string]any
	}{
		{name: "open_app", args: map[string]any{"artifact_id": artID}},
		{name: "open_app_in_panel", args: map[string]any{"artifact_id": artID, "seq": 2}},
	}

	cases := []struct {
		name      string
		kind      string // "supported" | "unsupported" | "no_ui_host"
		withUI    bool
		eligible  bool
		publicURL string
		wantURL   bool
	}{
		{name: "supported_with_url", kind: "supported", withUI: true, eligible: true, publicURL: "https://hub.example.com/mcp", wantURL: true},
		{name: "supported_without_url", kind: "supported", withUI: true, eligible: true, publicURL: "", wantURL: false},
		{name: "unsupported_with_url", kind: "unsupported", withUI: true, eligible: false, publicURL: "https://hub.example.com/mcp", wantURL: true},
		{name: "unsupported_without_url", kind: "unsupported", withUI: true, eligible: false, publicURL: "", wantURL: false},
		{name: "no_ui_host_with_url", kind: "no_ui_host", withUI: false, eligible: true, publicURL: "https://hub.example.com/mcp", wantURL: true},
		{name: "no_ui_host_without_url", kind: "no_ui_host", withUI: false, eligible: true, publicURL: "", wantURL: false},
	}

	for _, tool := range tools {
		for _, tc := range cases {
			t.Run(tool.name+"/"+tc.name, func(t *testing.T) {
				ts := newServer(t, tc.publicURL, tc.eligible)
				sess := connectMCPAppClient(t, ctx, ts.URL+"/mcp", "scion_pat_ada", tc.withUI)
				res, err := sess.CallTool(ctx, &mcp.CallToolParams{
					Name:      tool.name,
					Arguments: tool.args,
				})
				if err != nil {
					t.Fatalf("%s: %v", tool.name, err)
				}
				if res.IsError {
					t.Fatalf("%s returned IsError: %+v", tool.name, res.Content)
				}
				text := res.Content[0].(*mcp.TextContent).Text
				lower := strings.ToLower(text)

				if !strings.Contains(text, title) || !strings.Contains(text, "version 2") {
					t.Errorf("tool text missing title/version: %q", text)
				}

				switch tc.kind {
				case "supported":
					if strings.Contains(lower, "interactive controls are only in scion web") {
						t.Errorf("supported %s must not claim controls are Web-only: %q", tool.name, text)
					}
					if strings.Contains(lower, "preview link card") {
						t.Errorf("supported %s must not describe card as preview link card: %q", tool.name, text)
					}
					if !strings.Contains(lower, "interactive controls are available") || !strings.Contains(lower, "in this host") {
						t.Errorf("supported %s should state interactive controls are available in this host: %q", tool.name, text)
					}
					if tc.wantURL {
						if !strings.Contains(lower, "you can also open the full app in scion web") {
							t.Errorf("supported %s with URL should mention Scion Web as optional alternative: %q", tool.name, text)
						}
						if !strings.Contains(text, wantWebURL) {
							t.Errorf("supported %s missing web URL %q: %q", tool.name, wantWebURL, text)
						}
					} else {
						if strings.Contains(lower, "you can also open") {
							t.Errorf("supported %s without URL must not offer Web link: %q", tool.name, text)
						}
						if !strings.Contains(lower, "no scion web link is available") {
							t.Errorf("supported %s without URL should state no Scion Web link is available: %q", tool.name, text)
						}
					}

				case "unsupported":
					if strings.Contains(lower, "interactive controls are only in scion web") {
						t.Errorf("unsupported %s must not falsely claim controls are Web-only: %q", tool.name, text)
					}
					if !strings.Contains(lower, "not supported in this mcp host") || !strings.Contains(lower, "only a preview") {
						t.Errorf("unsupported %s must explain preview-only reason: %q", tool.name, text)
					}
					if tc.wantURL {
						if !strings.Contains(text, "Open in Scion Web to use this app") || !strings.Contains(text, wantWebURL) {
							t.Errorf("unsupported %s with URL must offer Web link: %q", tool.name, text)
						}
					} else {
						if strings.Contains(text, "Open in Scion Web to use this app") {
							t.Errorf("unsupported %s without URL must not offer Web handoff: %q", tool.name, text)
						}
						if !strings.Contains(lower, "no scion web link is available") {
							t.Errorf("unsupported %s without URL should state no Scion Web link is available: %q", tool.name, text)
						}
					}

				case "no_ui_host":
					if !strings.Contains(text, MCPAppsExtensionID) {
						t.Errorf("no-UI-host %s must mention %s: %q", tool.name, MCPAppsExtensionID, text)
					}
					if !strings.Contains(lower, "interactive controls are only in scion web") {
						t.Errorf("no-UI-host %s should preserve existing fallback wording: %q", tool.name, text)
					}
					if tc.wantURL {
						if !strings.Contains(text, "Open in Scion Web to use this app") || !strings.Contains(text, wantWebURL) {
							t.Errorf("no-UI-host %s with URL must offer Web link: %q", tool.name, text)
						}
					} else {
						if strings.Contains(text, "Open in Scion Web to use this app") {
							t.Errorf("no-UI-host %s without URL must not offer Web handoff: %q", tool.name, text)
						}
						if !strings.Contains(lower, "no scion web link is available") {
							t.Errorf("no-UI-host %s without URL should state no Scion Web link is available: %q", tool.name, text)
						}
					}
				}
			})
		}
	}
}

func TestMCPApps_ShellAdapterContractAwareCopy_Node(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	startTag := "<script>"
	endTag := "</script>"
	startIdx := strings.Index(appShellHTML, startTag)
	endIdx := strings.Index(appShellHTML, endTag)
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatal("appShellHTML missing inline <script> block")
	}
	shellScript := appShellHTML[startIdx+len(startTag) : endIdx]

	harness := `
const vm = require("vm");
const assert = require("assert");
const fs = require("fs");
const crypto = require("crypto");

const shellScript = fs.readFileSync(0, "utf8");

class FakeNode {
  constructor(tag) {
    this.tagName = tag ? tag.toUpperCase() : "#TEXT";
    this.children = [];
    this.attrs = {};
    this.listeners = {};
    this.textContent = "";
    this.hidden = false;
    this.disabled = false;
    this.checked = false;
    this.selected = false;
    this.value = "";
    this.id = "";
    this.type = "";
    this.className = "";
    this.href = "";
    this.style = {};
    this.dataset = {};
    this.shadowRoot = null;
    this.ownerDocument = null;
    this.parentNode = null;
  }
  get firstChild() { return this.children[0] || null; }
  appendChild(ch) {
    ch.parentNode = this;
    if (!ch.ownerDocument) ch.ownerDocument = this.ownerDocument;
    this.children.push(ch);
    if (typeof ch.connectedCallback === "function") ch.connectedCallback();
    return ch;
  }
  removeChild(ch) {
    const idx = this.children.indexOf(ch);
    if (idx >= 0) this.children.splice(idx, 1);
    return ch;
  }
  setAttribute(k, v) { this.attrs[k] = String(v); if (k === "id") this.id = String(v); }
  getAttribute(k) { return Object.prototype.hasOwnProperty.call(this.attrs, k) ? this.attrs[k] : null; }
  removeAttribute(k) { delete this.attrs[k]; if (k === "href") this.href = ""; }
  addEventListener(type, fn) {
    this.listeners[type] = this.listeners[type] || [];
    this.listeners[type].push(fn);
  }
  dispatchEvent(ev) {
    const list = this.listeners[ev.type] || [];
    for (const fn of list) fn(ev);
    if (ev.bubbles && this.parentNode) this.parentNode.dispatchEvent(ev);
    return true;
  }
  attachShadow() {
    this.shadowRoot = new FakeNode("#SHADOW");
    this.shadowRoot.ownerDocument = this.ownerDocument;
    return this.shadowRoot;
  }
}

function createHarness() {
  const posted = [];
  const winListeners = {};
  const registry = new Map();
  const ids = {
    "scion-app-shell": new FakeNode("main"),
    "app-title": new FakeNode("h1"),
    "web-fallback-link": new FakeNode("a"),
    "app-status": new FakeNode("p"),
    "preview-only-note": new FakeNode("p"),
    "interactive-mount": new FakeNode("div")
  };
  ids["web-fallback-link"].hidden = true;
  ids["preview-only-note"].hidden = true;
  ids["interactive-mount"].hidden = true;

  const doc = {
    documentElement: { style: {}, dataset: {} },
    body: { scrollWidth: 600, scrollHeight: 200, getBoundingClientRect: () => ({ width: 600, height: 200 }) },
    getElementById: (id) => ids[id] || null,
    createElement: (tag) => {
      const Ctor = registry.get(String(tag).toLowerCase());
      const el = Ctor ? new Ctor() : new FakeNode(tag);
      el.ownerDocument = doc;
      return el;
    },
    createTextNode: (t) => { const n = new FakeNode("#TEXT"); n.textContent = String(t); return n; }
  };
  for (const k of Object.keys(ids)) ids[k].ownerDocument = doc;

  const parentObj = { postMessage(msg) { posted.push(msg); } };
  const win = {
    parent: parentObj,
    addEventListener(type, fn) { (winListeners[type] = winListeners[type] || []).push(fn); },
    removeEventListener(type, fn) {
      const arr = winListeners[type];
      if (!arr) return;
      const idx = arr.indexOf(fn);
      if (idx >= 0) arr.splice(idx, 1);
    }
  };
  const customElements = {
    define(name, ctor) { registry.set(name, ctor); },
    get(name) { return registry.get(name); }
  };

  class CustomEvent {
    constructor(type, init = {}) {
      this.type = type;
      this.detail = init.detail;
      this.bubbles = Boolean(init.bubbles);
    }
  }

  const sandbox = {
    window: win,
    document: doc,
    HTMLElement: FakeNode,
    CustomEvent,
    customElements,
    crypto: { randomUUID: () => crypto.randomUUID() },
    console: { debug() {}, log() {}, warn() {}, error() {} },
    URL,
    setTimeout,
    clearTimeout,
    Map,
    Promise,
    Date,
    Math,
    Number,
    String,
    Boolean,
    Array,
    Object,
    JSON,
    RegExp,
    isFinite
  };
  sandbox.globalThis = sandbox;
  vm.runInNewContext(shellScript, sandbox);

  function dispatch(data) {
    for (const fn of (winListeners.message || [])) {
      fn({ source: parentObj, data });
    }
  }
  function latestLoadCall() {
    return posted.filter((m) => m.method === "tools/call" && m.params.name === "app_load").pop();
  }
  const flush = () => new Promise((r) => setImmediate(r));
  return { ids, posted, dispatch, latestLoadCall, flush };
}

(async () => {
  const h = createHarness();
  await h.flush();
  h.dispatch({
    jsonrpc: "2.0",
    id: h.posted[0].id,
    result: {
      protocolVersion: "2026-01-26",
      hostInfo: { name: "test-host", version: "1.0.0" },
      hostCapabilities: {},
      hostContext: {}
    }
  });
  await h.flush();

  const webUrl = "https://hub.example.com/projects/p1/artifacts/art-1/v/2";
  const futureExp = new Date(Date.now() + 300000).toISOString();
  const checkOwnerActions = [
    { name: "checkOwner", label: "Check owner", mode: "request", input: {}, output: { status: { kind: "string" } } }
  ];
  const typedActions = [
    { name: "add_item", label: "Add item", mode: "typed", input: { title: { kind: "string" } }, output: { ok: { kind: "boolean" } } }
  ];
  const unsupportedActions = [
    { name: "future_v2", label: "Future", mode: "typed", input: { x: { kind: "string", type: "integer" } }, output: { ok: { kind: "boolean" } } }
  ];

  // 1. Supported checkOwner contract WITH public URL
  h.dispatch({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: { artifact_id: "art-1", title: "Status App", seq: 2, web_url: webUrl },
      _meta: { "scion/app": { interactiveEligible: true } }
    }
  });
  await h.flush();
  // While loading: preview-only-note stays hidden and status never claims Web-only.
  assert.strictEqual(h.ids["preview-only-note"].hidden, true);
  assert.ok(h.ids["app-status"].textContent.includes("Loading interactive controls"));
  assert.ok(!h.ids["app-status"].textContent.toLowerCase().includes("only in scion web"));

  h.dispatch({
    jsonrpc: "2.0",
    id: h.latestLoadCall().id,
    result: {
      _meta: {
        "scion/app": {
          seq: 2, enabled: true, ownerDisplayName: "Owner", ownerAvailability: "available",
          digest: "sha256:ok", binding: "ab1.ok.sig", expiresAt: futureExp,
          actions: checkOwnerActions
        }
      }
    }
  });
  await h.flush();
  assert.strictEqual(h.ids["interactive-mount"].hidden, false);
  assert.strictEqual(h.ids["preview-only-note"].hidden, true);
  assert.strictEqual(h.ids["web-fallback-link"].hidden, false);
  assert.ok(h.ids["app-status"].textContent.includes("Interactive controls are available in this host for version 2"));
  assert.ok(h.ids["app-status"].textContent.includes("You can also open the full app in Scion Web"));
  assert.ok(!h.ids["app-status"].textContent.toLowerCase().includes("only in scion web"));

  // 2. Supported checkOwner contract WITHOUT public URL
  h.dispatch({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: { artifact_id: "art-1", title: "Status App", seq: 2 },
      _meta: { "scion/app": { interactiveEligible: true } }
    }
  });
  await h.flush();
  h.dispatch({
    jsonrpc: "2.0",
    id: h.latestLoadCall().id,
    result: {
      _meta: {
        "scion/app": {
          seq: 2, enabled: true, ownerDisplayName: "Owner", ownerAvailability: "available",
          digest: "sha256:ok", binding: "ab1.ok.sig", expiresAt: futureExp,
          actions: checkOwnerActions
        }
      }
    }
  });
  await h.flush();
  assert.strictEqual(h.ids["interactive-mount"].hidden, false);
  assert.strictEqual(h.ids["preview-only-note"].hidden, true);
  assert.strictEqual(h.ids["web-fallback-link"].hidden, true);
  assert.ok(h.ids["app-status"].textContent.includes("Interactive controls are available in this host for version 2"));
  assert.ok(h.ids["app-status"].textContent.includes("No Scion Web link is available"));
  assert.ok(!h.ids["app-status"].textContent.includes("You can also open"));

  // 3. Supported typed contract WITH public URL
  h.dispatch({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: { artifact_id: "art-2", title: "Todo App", seq: 1, web_url: "https://hub.example.com/projects/p1/artifacts/art-2/v/1" },
      _meta: { "scion/app": { interactiveEligible: true } }
    }
  });
  await h.flush();
  h.dispatch({
    jsonrpc: "2.0",
    id: h.latestLoadCall().id,
    result: {
      _meta: {
        "scion/app": {
          seq: 1, enabled: true, ownerDisplayName: "Owner", ownerAvailability: "available",
          digest: "sha256:typed", binding: "ab1.typed.sig", expiresAt: futureExp,
          actions: typedActions
        }
      }
    }
  });
  await h.flush();
  assert.strictEqual(h.ids["interactive-mount"].hidden, false);
  assert.strictEqual(h.ids["preview-only-note"].hidden, true);
  assert.ok(h.ids["app-status"].textContent.includes("Interactive controls are available in this host for version 1"));
  assert.ok(h.ids["app-status"].textContent.includes("You can also open the full app in Scion Web"));

  // 4. Unsupported contract WITH public URL
  h.dispatch({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: { artifact_id: "art-3", title: "Future App", seq: 3, web_url: "https://hub.example.com/projects/p1/artifacts/art-3/v/3" },
      _meta: { "scion/app": { interactiveEligible: true } }
    }
  });
  await h.flush();
  h.dispatch({
    jsonrpc: "2.0",
    id: h.latestLoadCall().id,
    result: {
      _meta: {
        "scion/app": {
          seq: 3, enabled: true, ownerDisplayName: "Owner", ownerAvailability: "available",
          digest: "sha256:bad", binding: "ab1.bad.sig", expiresAt: futureExp,
          actions: unsupportedActions
        }
      }
    }
  });
  await h.flush();
  assert.strictEqual(h.ids["interactive-mount"].hidden, true);
  assert.strictEqual(h.ids["preview-only-note"].hidden, false);
  assert.strictEqual(h.ids["web-fallback-link"].hidden, false);
  assert.ok(h.ids["preview-only-note"].textContent.includes("not supported for inline controls in this MCP host yet"));
  assert.ok(!h.ids["preview-only-note"].textContent.toLowerCase().includes("only in scion web"));
  assert.ok(h.ids["app-status"].textContent.includes("Preview link card for version 3"));
  assert.ok(h.ids["app-status"].textContent.includes("Open in Scion Web to use this app"));

  // 5. Unsupported contract WITHOUT public URL
  h.dispatch({
    jsonrpc: "2.0",
    method: "ui/notifications/tool-result",
    params: {
      structuredContent: { artifact_id: "art-3", title: "Future App", seq: 3 },
      _meta: { "scion/app": { interactiveEligible: true } }
    }
  });
  await h.flush();
  h.dispatch({
    jsonrpc: "2.0",
    id: h.latestLoadCall().id,
    result: {
      _meta: {
        "scion/app": {
          seq: 3, enabled: true, ownerDisplayName: "Owner", ownerAvailability: "available",
          digest: "sha256:bad", binding: "ab1.bad.sig", expiresAt: futureExp,
          actions: unsupportedActions
        }
      }
    }
  });
  await h.flush();
  assert.strictEqual(h.ids["interactive-mount"].hidden, true);
  assert.strictEqual(h.ids["preview-only-note"].hidden, false);
  assert.strictEqual(h.ids["web-fallback-link"].hidden, true);
  assert.ok(h.ids["preview-only-note"].textContent.includes("not supported for inline controls in this MCP host yet"));
  assert.ok(h.ids["preview-only-note"].textContent.includes("no Scion Web link is available"));
  assert.ok(!h.ids["preview-only-note"].textContent.toLowerCase().includes("only in scion web"));
  assert.ok(h.ids["app-status"].textContent.includes("Scion Web link is unavailable"));
  assert.ok(!h.ids["app-status"].textContent.includes("Open in Scion Web to use this app"));

  // 6. Bridge unavailable error does not falsely claim controls are only in Scion Web
  const hErr = createHarness();
  await hErr.flush();
  hErr.dispatch({ jsonrpc: "2.0", id: hErr.posted[0].id, error: { code: -32601, message: "unsupported" } });
  await hErr.flush();
  assert.ok(hErr.ids["app-status"].textContent.includes("Host bridge unavailable"));
  assert.ok(!hErr.ids["app-status"].textContent.toLowerCase().includes("only in scion web"));
  process.exit(0);
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.Command(nodePath, "-e", harness)
	cmd.Stdin = strings.NewReader(shellScript)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node contract-aware copy test failed: %v\noutput:\n%s", err, string(out))
	}
}
