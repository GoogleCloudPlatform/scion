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

package runtimebroker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/templatecache"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
)

func TestHydrateTemplate_CarriesAgentIDQueryParam(t *testing.T) {
	fileContent := []byte("harness: claude\n")
	fileHash := transfer.HashBytes(fileContent)

	var mu sync.Mutex
	var gotAgentIDs []string
	var serverURL string

	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAgentIDs = append(gotAgentIDs, r.URL.Path+"|"+r.URL.Query().Get(api.AgentIDQueryParam))
		mu.Unlock()

		switch r.URL.Path {
		case "/api/v1/templates/user-tpl-1":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(hubclient.Template{
				ID:          "user-tpl-1",
				Name:        "user-tpl",
				Scope:       "user",
				ContentHash: fileHash,
				Files: []hubclient.TemplateFile{
					{Path: "scion-agent.yaml", Size: int64(len(fileContent)), Hash: fileHash, Mode: "0644"},
				},
			})
		case "/api/v1/templates/user-tpl-1/download":
			agentID := r.URL.Query().Get(api.AgentIDQueryParam)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(hubclient.DownloadResponse{
				ContentHash: fileHash,
				Files: []hubclient.DownloadURLInfo{
					{
						Path: "scion-agent.yaml",
						URL:  serverURL + "/api/v1/templates/user-tpl-1/files/scion-agent.yaml?raw=1&agentId=" + agentID,
						Size: int64(len(fileContent)),
						Hash: fileHash,
						Mode: "0644",
					},
				},
			})
		case "/api/v1/templates/user-tpl-1/files/scion-agent.yaml":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(fileContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer hubSrv.Close()
	serverURL = hubSrv.URL

	hc, err := hubclient.New(hubSrv.URL)
	if err != nil {
		t.Fatalf("hubclient.New: %v", err)
	}
	cache, err := templatecache.New(t.TempDir(), 1024*1024)
	if err != nil {
		t.Fatalf("templatecache.New: %v", err)
	}
	conn := &HubConnection{
		HubClient: hc,
		Hydrator:  templatecache.NewHydrator(cache, hc),
	}

	srv := &Server{}
	ctx := hubclient.WithTemplateAgentID(context.Background(), "agent-uuid-42")
	path, err := srv.hydrateTemplate(ctx, &CreateAgentConfig{
		Template:     "user-tpl",
		TemplateID:   "user-tpl-1",
		TemplateHash: fileHash,
	}, conn)
	if err != nil {
		t.Fatalf("hydrateTemplate: %v", err)
	}
	if path == "" {
		t.Fatal("expected non-empty hydrated template path")
	}

	mu.Lock()
	defer mu.Unlock()
	want := []string{
		"/api/v1/templates/user-tpl-1|agent-uuid-42",
		"/api/v1/templates/user-tpl-1/download|agent-uuid-42",
		"/api/v1/templates/user-tpl-1/files/scion-agent.yaml|agent-uuid-42",
	}
	if len(gotAgentIDs) != len(want) {
		t.Fatalf("got requests %v, want %v", gotAgentIDs, want)
	}
	for i := range want {
		if gotAgentIDs[i] != want[i] {
			t.Errorf("request[%d] = %q, want %q", i, gotAgentIDs[i], want[i])
		}
	}
}

func TestApplyStartTemplateEnvSource_PassesAgentID(t *testing.T) {
	fileContent := []byte("harness: claude\n")
	fileHash := transfer.HashBytes(fileContent)

	var gotAgentID string
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/templates/user-tpl-restart" {
			gotAgentID = r.URL.Query().Get(api.AgentIDQueryParam)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(hubclient.Template{
				ID:          "user-tpl-restart",
				Name:        "user-tpl",
				Scope:       "user",
				ContentHash: fileHash,
				Files: []hubclient.TemplateFile{
					{Path: "scion-agent.yaml", Size: int64(len(fileContent)), Hash: fileHash, Mode: "0644"},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer hubSrv.Close()

	hc, err := hubclient.New(hubSrv.URL)
	if err != nil {
		t.Fatalf("hubclient.New: %v", err)
	}
	cache, err := templatecache.New(t.TempDir(), 1024*1024)
	if err != nil {
		t.Fatalf("templatecache.New: %v", err)
	}
	// Pre-populate cache so applyStartTemplateEnvSource completes after metadata GET.
	key := templatecache.EntryKey([]transfer.FileInfo{{Path: "scion-agent.yaml", Hash: fileHash, Mode: "0644"}})
	if _, err := cache.PutWithModes(key, map[string][]byte{"scion-agent.yaml": fileContent}, map[string]os.FileMode{"scion-agent.yaml": 0o644}); err != nil {
		t.Fatalf("cache.Put: %v", err)
	}
	conn := &HubConnection{
		HubClient: hc,
		Hydrator:  templatecache.NewHydrator(cache, hc),
	}

	srv := &Server{}
	opts := &api.StartOptions{}
	srv.applyStartTemplateEnvSource(context.Background(), startContextInputs{
		AgentID:      "agent-uuid-restart",
		TemplateID:   "user-tpl-restart",
		TemplateHash: fileHash,
	}, opts, conn, "user-tpl")

	if gotAgentID != "agent-uuid-restart" {
		t.Fatalf("metadata GET agentId = %q, want %q", gotAgentID, "agent-uuid-restart")
	}
	if opts.TemplateEnvSource == "" {
		t.Fatal("expected TemplateEnvSource to be populated from cache hit")
	}
}

func TestHydrateHarnessConfig_CarriesAgentIDQueryParam(t *testing.T) {
	fileContent := []byte("harness: claude\n")
	fileHash := transfer.HashBytes(fileContent)

	var mu sync.Mutex
	var gotAgentIDs []string
	var serverURL string

	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAgentIDs = append(gotAgentIDs, r.URL.Path+"|"+r.URL.Query().Get(api.AgentIDQueryParam))
		mu.Unlock()

		switch r.URL.Path {
		case "/api/v1/harness-configs/user-hc-1":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(hubclient.HarnessConfig{
				ID:          "user-hc-1",
				Name:        "user-hc",
				Scope:       "user",
				Harness:     "claude",
				ContentHash: fileHash,
				Files: []hubclient.TemplateFile{
					{Path: "config.yaml", Size: int64(len(fileContent)), Hash: fileHash, Mode: "0644"},
				},
			})
		case "/api/v1/harness-configs/user-hc-1/download":
			agentID := r.URL.Query().Get(api.AgentIDQueryParam)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(hubclient.DownloadResponse{
				ContentHash: fileHash,
				Files: []hubclient.DownloadURLInfo{
					{
						Path: "config.yaml",
						URL:  serverURL + "/api/v1/harness-configs/user-hc-1/files/config.yaml?raw=1&agentId=" + agentID,
						Size: int64(len(fileContent)),
						Hash: fileHash,
						Mode: "0644",
					},
				},
			})
		case "/api/v1/harness-configs/user-hc-1/files/config.yaml":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(fileContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer hubSrv.Close()
	serverURL = hubSrv.URL

	hc, err := hubclient.New(hubSrv.URL)
	if err != nil {
		t.Fatalf("hubclient.New: %v", err)
	}
	cache, err := templatecache.New(t.TempDir(), 1024*1024)
	if err != nil {
		t.Fatalf("templatecache.New: %v", err)
	}
	conn := &HubConnection{
		HubClient:  hc,
		HCResolver: templatecache.NewHarnessConfigResolver(cache, hc),
	}

	srv := &Server{}
	ctx := hubclient.WithHarnessConfigAgentID(context.Background(), "agent-uuid-99")
	path, err := srv.hydrateHarnessConfig(ctx, &CreateAgentConfig{
		HarnessConfig:     "user-hc",
		HarnessConfigID:   "user-hc-1",
		HarnessConfigHash: fileHash,
	}, conn)
	if err != nil {
		t.Fatalf("hydrateHarnessConfig: %v", err)
	}
	if path == "" {
		t.Fatal("expected non-empty hydrated harness-config path")
	}

	mu.Lock()
	defer mu.Unlock()
	want := []string{
		"/api/v1/harness-configs/user-hc-1|agent-uuid-99",
		"/api/v1/harness-configs/user-hc-1/download|agent-uuid-99",
		"/api/v1/harness-configs/user-hc-1/files/config.yaml|agent-uuid-99",
	}
	if len(gotAgentIDs) != len(want) {
		t.Fatalf("got requests %v, want %v", gotAgentIDs, want)
	}
	for i := range want {
		if gotAgentIDs[i] != want[i] {
			t.Errorf("request[%d] = %q, want %q", i, gotAgentIDs[i], want[i])
		}
	}
}
