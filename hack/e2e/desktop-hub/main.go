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

// Command desktop-hub starts a disposable, real Scion Hub + WebServer backed
// by a temporary SQLite store and an in-process BrokerDesktopManager +
// SyntheticCaptureSource for the Phase 1.2 [COMPONENT] Playwright suite.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/knadh/koanf/v2"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
)

const (
	e2eSessionSecret = "e2e-desktops-component-session-secret-0123456789abcdef"
	e2eDevToken      = "scion_dev_0123456789abcdef0123456789abcdef"
)

type readyPayload struct {
	HubURL              string `json:"hubUrl"`
	ControlURL          string `json:"controlUrl"`
	SessionSecret       string `json:"sessionSecret"`
	DevToken            string `json:"devToken"`
	EligibleProjectID   string `json:"eligibleProjectId"`
	IneligibleProjectID string `json:"ineligibleProjectId"`
	DesktopBrokerID     string `json:"desktopBrokerId"`
	AgentOnlyBrokerID   string `json:"agentOnlyBrokerId"`
	AliceEmail          string `json:"aliceEmail"`
	BobEmail            string `json:"bobEmail"`
}

func main() {
	assetsDir := flag.String("web-assets-dir", "", "Path to built web/dist/client directory")
	flag.Parse()

	if *assetsDir == "" {
		fmt.Fprintln(os.Stderr, "--web-assets-dir is required")
		os.Exit(2)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	tmpDir, err := os.MkdirTemp("", "scion-desktop-e2e-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "mktemp: %v\n", err)
		os.Exit(1)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	dbPath := filepath.Join(tmpDir, "desktops-e2e.db")
	entClient, err := entc.OpenSQLite(dbPath, entc.PoolConfig{MaxOpenConns: 1})
	if err != nil {
		fmt.Fprintf(os.Stderr, "open sqlite: %v\n", err)
		os.Exit(1)
	}
	defer func() { _ = entClient.Close() }()

	if err := entc.AutoMigrate(ctx, entClient); err != nil {
		fmt.Fprintf(os.Stderr, "automigrate: %v\n", err)
		os.Exit(1)
	}

	st := entadapter.NewCompositeStore(entClient)

	// Enable hub.desktops Hub-wide in operational settings.
	setExperiment := func(enabled bool) error {
		payload, mErr := json.Marshal(map[string]any{
			"overrides": map[string]bool{
				experiments.Desktops: enabled,
			},
		})
		if mErr != nil {
			return mErr
		}
		var ver int64
		if cur, gErr := st.GetHubSetting(ctx, "experiments"); gErr == nil && cur != nil {
			ver = cur.Revision
		}
		_, uErr := st.UpsertHubSetting(ctx, "experiments", payload, "e2e", ver, "managed")
		return uErr
	}
	if err := setExperiment(true); err != nil {
		fmt.Fprintf(os.Stderr, "seed experiment: %v\n", err)
		os.Exit(1)
	}

	// Seed projects and flat Runtime Brokers.
	eligibleProj := &store.Project{
		ID:     uuid.NewString(),
		Name:   "Desktops E2E Eligible",
		Slug:   "desktops-e2e-eligible",
		Labels: map[string]string{desktops.ProjectExperimentOptInLabel: "true"},
	}
	if err := st.CreateProject(ctx, eligibleProj); err != nil {
		fmt.Fprintf(os.Stderr, "create eligible project: %v\n", err)
		os.Exit(1)
	}

	ineligibleProj := &store.Project{
		ID:   uuid.NewString(),
		Name: "Desktops E2E Ineligible",
		Slug: "desktops-e2e-ineligible",
	}
	if err := st.CreateProject(ctx, ineligibleProj); err != nil {
		fmt.Fprintf(os.Stderr, "create ineligible project: %v\n", err)
		os.Exit(1)
	}

	desktopBroker := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   "flat-linux-desktop-broker",
		Slug:   "flat-linux-desktop-broker",
		Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
			EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		},
	}
	if err := st.CreateRuntimeBroker(ctx, desktopBroker); err != nil {
		fmt.Fprintf(os.Stderr, "create desktop broker: %v\n", err)
		os.Exit(1)
	}

	agentOnlyBroker := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   "agent-only-broker",
		Slug:   "agent-only-broker",
		Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			SupportedWorkloads: []string{store.BrokerWorkloadAgents},
			EnabledWorkloads:   []string{store.BrokerWorkloadAgents},
		},
	}
	if err := st.CreateRuntimeBroker(ctx, agentOnlyBroker); err != nil {
		fmt.Fprintf(os.Stderr, "create agent-only broker: %v\n", err)
		os.Exit(1)
	}

	for _, b := range []*store.RuntimeBroker{desktopBroker, agentOnlyBroker} {
		if err := st.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID:  eligibleProj.ID,
			BrokerID:   b.ID,
			BrokerName: b.Name,
			Status:     store.BrokerStatusOnline,
		}); err != nil {
			fmt.Fprintf(os.Stderr, "link provider %s: %v\n", b.Name, err)
			os.Exit(1)
		}
	}

	// Track per-desktop synthetic capture sources for deterministic frame/event inspection.
	var sourcesMu sync.RWMutex
	sources := make(map[string]*desktop.SyntheticCaptureSource)

	mgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           desktopBroker.ID,
		TargetID:           "linux:" + desktopBroker.ID,
		SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
		EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		MaxDesktops:        16,
		SourceFactory: func(_ context.Context, desktopID, _ string) (desktop.CaptureSource, error) {
			src := desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(320, 200, 1, 0x42))
			sourcesMu.Lock()
			sources[desktopID] = src
			sourcesMu.Unlock()
			return src, nil
		},
	})

	adapter := desktops.NewLocalBrokerAdapter()
	adapter.RegisterBroker(desktopBroker.ID, mgr)

	hubCfg := hub.DefaultServerConfig()
	hubCfg.DevAuthToken = e2eDevToken
	hubCfg.Debug = true
	hubCfg.DesktopBrokerAdapter = adapter
	hubCfg.SharedSigningSecret = e2eSessionSecret
	hubSrv, err := hub.New(hubCfg, st)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hub.New: %v\n", err)
		os.Exit(1)
	}
	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	if _, err := ops.Refresh(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "ops.Refresh: %v\n", err)
		os.Exit(1)
	}
	hubSrv.SetOperationalSettings(ops)
	defer func() { _ = hubSrv.Shutdown(context.Background()) }()

	// Bind Hub+Web listener on an ephemeral loopback port.
	hubLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen hub: %v\n", err)
		os.Exit(1)
	}
	hubPort := hubLn.Addr().(*net.TCPAddr).Port
	hubURL := fmt.Sprintf("http://127.0.0.1:%d", hubPort)

	webSrv := hub.NewWebServer(hub.WebServerConfig{
		Host:            "127.0.0.1",
		Port:            hubPort,
		BaseURL:         hubURL,
		AssetsDir:       *assetsDir,
		SessionSecret:   e2eSessionSecret,
		DevAuthToken:    e2eDevToken,
		EnableTestLogin: true,
	})
	webSrv.SetAccessSettingsProvider(hubSrv)
	webSrv.SetStore(hubSrv.GetStore())
	webSrv.SetUserTokenService(hubSrv.GetUserTokenService())
	webSrv.SetAuthzService(hubSrv.GetAuthzService())
	webSrv.MountHubAPI(hubSrv.Handler(), hubSrv.CleanupBackgroundResources)

	httpServer := &http.Server{
		Handler:           webSrv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = httpServer.Serve(hubLn)
	}()
	defer func() { _ = httpServer.Close() }()

	// Start separate loopback test-control server for pushing synthetic frames
	// and reading authoritative Host Input Gate state/events.
	ctrlMux := http.NewServeMux()
	ctrlMux.HandleFunc("/_test/frame", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			DesktopID string `json:"desktop_id"`
			Kind      string `json:"kind"` // "live", "gray", "stalled"
			Marker    uint8  `json:"marker"`
			Width     uint16 `json:"width"`
			Height    uint16 `json:"height"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		sourcesMu.RLock()
		src := sources[req.DesktopID]
		sourcesMu.RUnlock()
		if src == nil {
			http.Error(w, "desktop source not found", http.StatusNotFound)
			return
		}
		wpx, hpx := req.Width, req.Height
		if wpx == 0 {
			wpx = 320
		}
		if hpx == 0 {
			hpx = 200
		}
		switch req.Kind {
		case "gray":
			src.PushFrame(desktop.MakeGrayTestFrame(wpx, hpx, 1))
		case "stalled":
			if alloc, ok := mgr.GetByDesktopID(req.DesktopID); ok && alloc.Mux != nil {
				alloc.Mux.Gate().MarkCaptureStalled()
			}
			fb := desktop.MakeLiveTestFrame(wpx, hpx, 1, req.Marker)
			fb.CaptureStalled = true
			fb.CaptureHealthy = false
			src.PushFrame(fb)
		default:
			marker := req.Marker
			if marker == 0 {
				marker = 0x55
			}
			src.PushFrame(desktop.MakeLiveTestFrame(wpx, hpx, 1, marker))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})

	ctrlMux.HandleFunc("/_test/state", func(w http.ResponseWriter, r *http.Request) {
		desktopID := r.URL.Query().Get("desktop_id")
		sourcesMu.RLock()
		src := sources[desktopID]
		sourcesMu.RUnlock()
		var injected []desktop.InputEvent
		if src != nil {
			injected = src.InjectedEvents()
		}
		var gateStatus desktop.GateStatus
		var viewerCount int
		if alloc, ok := mgr.GetByDesktopID(desktopID); ok && alloc.Mux != nil {
			gateStatus = alloc.Mux.Status()
			viewerCount = alloc.Mux.LiveViewerCount()
		}
		used, _, releases := mgr.CapacitySnapshot()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"injected":         injected,
			"gate_status":      gateStatus,
			"viewer_count":     viewerCount,
			"allocation_count": used,
			"release_count":    releases,
		})
	})

	ctrlMux.HandleFunc("/_test/experiment", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Enabled bool `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := setExperiment(req.Enabled); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if _, err := ops.Refresh(ctx); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"enabled": req.Enabled})
	})

	ctrlLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen control: %v\n", err)
		os.Exit(1)
	}
	ctrlURL := fmt.Sprintf("http://127.0.0.1:%d", ctrlLn.Addr().(*net.TCPAddr).Port)
	ctrlServer := &http.Server{
		Handler:           ctrlMux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = ctrlServer.Serve(ctrlLn)
	}()
	defer func() { _ = ctrlServer.Close() }()

	// Emit single JSON readiness line for Playwright global-setup.
	ready := readyPayload{
		HubURL:              hubURL,
		ControlURL:          ctrlURL,
		SessionSecret:       e2eSessionSecret,
		DevToken:            e2eDevToken,
		EligibleProjectID:   eligibleProj.ID,
		IneligibleProjectID: ineligibleProj.ID,
		DesktopBrokerID:     desktopBroker.ID,
		AgentOnlyBrokerID:   agentOnlyBroker.ID,
		AliceEmail:          "alice@e2e.test",
		BobEmail:            "bob@e2e.test",
	}
	line, _ := json.Marshal(ready)
	fmt.Println(string(line))

	<-ctx.Done()
}
