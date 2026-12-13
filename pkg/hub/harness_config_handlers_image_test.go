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

package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/imagecheck"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
)

type neverConnectedTunnel struct{}

func (n *neverConnectedTunnel) IsConnected(string) bool { return false }
func (n *neverConnectedTunnel) TunnelRequest(context.Context, string, *wsprotocol.RequestEnvelope) (*wsprotocol.ResponseEnvelope, error) {
	return nil, fmt.Errorf("not connected")
}

func TestIsNodeBoundBroker(t *testing.T) {
	tests := []struct {
		name     string
		profiles []store.BrokerProfile
		want     bool
	}{
		{"docker", []store.BrokerProfile{{Type: "docker"}}, true},
		{"podman", []store.BrokerProfile{{Type: "podman"}}, true},
		{"apple", []store.BrokerProfile{{Type: "apple"}}, true},
		{"kubernetes", []store.BrokerProfile{{Type: "kubernetes"}}, false},
		{"cloudrun", []store.BrokerProfile{{Type: "cloudrun"}}, false},
		{"mixed_with_docker", []store.BrokerProfile{{Type: "kubernetes"}, {Type: "docker"}}, true},
		{"empty", nil, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := &store.RuntimeBroker{Profiles: tc.profiles}
			got := isNodeBoundBroker(b)
			if got != tc.want {
				t.Errorf("isNodeBoundBroker(%v) = %v, want %v", tc.profiles, got, tc.want)
			}
		})
	}
}

// fakeBrokerServer creates an httptest server that responds to /api/v1/images/status.
// statusCode controls the response code; body is returned for 200.
func fakeBrokerServer(statusCode int, body *BrokerImageStatusResponse) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if statusCode == http.StatusNotFound {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if statusCode != http.StatusOK {
			w.WriteHeader(statusCode)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}))
}

func TestImageStatusHandler_SingleReachableBroker(t *testing.T) {
	srv, db := setupImageStatusTest(t)

	brokerTS := fakeBrokerServer(http.StatusOK, &BrokerImageStatusResponse{
		LocalShort: &BrokerImageEntityState{Exists: true, Hash: "sha256:abc123"},
	})
	defer brokerTS.Close()

	createTestBroker(t, db, "broker1", "test-broker", brokerTS.URL, []store.BrokerProfile{{Type: "docker"}}, nil)
	hc := createTestHarnessConfig(t, db, "hc1", "my-image:latest")

	transport := newBrokerHTTPTransport(false, nil)
	srv.brokerClient = &HybridBrokerClient{
		controlChannel: &ControlChannelBrokerClient{manager: &neverConnectedTunnel{}},
		httpClient:     transport,
	}

	req := imageStatusRequest(http.MethodGet, "/api/v1/harness-configs/"+hc.ID+"/image-status")
	rr := httptest.NewRecorder()
	srv.handleHarnessConfigImageStatus(rr, req, hc)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp AggregatedImageStatusResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode: %v", err)
	}

	if len(resp.Brokers) != 1 {
		t.Fatalf("expected 1 broker, got %d", len(resp.Brokers))
	}
	if !resp.Brokers[0].Reachable {
		t.Error("expected broker to be reachable")
	}
	if resp.Brokers[0].LocalShort == nil || !resp.Brokers[0].LocalShort.Exists {
		t.Error("expected local_short to exist")
	}
}

func TestImageStatusHandler_UnreachableBroker(t *testing.T) {
	srv, db := setupImageStatusTest(t)

	createTestBroker(t, db, "broker1", "dead-broker", "http://127.0.0.1:1", []store.BrokerProfile{{Type: "docker"}}, nil)
	hc := createTestHarnessConfig(t, db, "hc1", "my-image:latest")

	transport := newBrokerHTTPTransport(false, nil)
	srv.brokerClient = &HybridBrokerClient{
		controlChannel: &ControlChannelBrokerClient{manager: &neverConnectedTunnel{}},
		httpClient:     transport,
	}

	req := imageStatusRequest(http.MethodGet, "/api/v1/harness-configs/"+hc.ID+"/image-status")
	rr := httptest.NewRecorder()
	srv.handleHarnessConfigImageStatus(rr, req, hc)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp AggregatedImageStatusResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode: %v", err)
	}

	if len(resp.Brokers) != 1 {
		t.Fatalf("expected 1 broker, got %d", len(resp.Brokers))
	}
	if resp.Brokers[0].Reachable {
		t.Error("expected broker to be unreachable")
	}
}

func TestImageStatusHandler_OldBroker404(t *testing.T) {
	srv, db := setupImageStatusTest(t)

	brokerTS := fakeBrokerServer(http.StatusNotFound, nil)
	defer brokerTS.Close()

	createTestBroker(t, db, "broker1", "old-broker", brokerTS.URL, []store.BrokerProfile{{Type: "docker"}}, nil)
	hc := createTestHarnessConfig(t, db, "hc1", "my-image:latest")

	transport := newBrokerHTTPTransport(false, nil)
	srv.brokerClient = &HybridBrokerClient{
		controlChannel: &ControlChannelBrokerClient{manager: &neverConnectedTunnel{}},
		httpClient:     transport,
	}

	req := imageStatusRequest(http.MethodGet, "/api/v1/harness-configs/"+hc.ID+"/image-status")
	rr := httptest.NewRecorder()
	srv.handleHarnessConfigImageStatus(rr, req, hc)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp AggregatedImageStatusResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode: %v", err)
	}

	if len(resp.Brokers) != 1 {
		t.Fatalf("expected 1 broker, got %d", len(resp.Brokers))
	}
	b := resp.Brokers[0]
	if !b.Reachable {
		t.Error("expected broker to be reachable (it responded, just doesn't support the endpoint)")
	}
	if !b.Unsupported {
		t.Error("expected broker to be marked unsupported")
	}
}

func TestImageStatusHandler_NoNodeBoundBrokers(t *testing.T) {
	srv, db := setupImageStatusTest(t)

	createTestBroker(t, db, "broker1", "k8s-broker", "", []store.BrokerProfile{{Type: "kubernetes"}}, nil)
	hc := createTestHarnessConfig(t, db, "hc1", "my-image:latest")

	transport := newBrokerHTTPTransport(false, nil)
	srv.brokerClient = &HybridBrokerClient{
		controlChannel: &ControlChannelBrokerClient{manager: &neverConnectedTunnel{}},
		httpClient:     transport,
	}

	req := imageStatusRequest(http.MethodGet, "/api/v1/harness-configs/"+hc.ID+"/image-status")
	rr := httptest.NewRecorder()
	srv.handleHarnessConfigImageStatus(rr, req, hc)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp AggregatedImageStatusResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode: %v", err)
	}

	if len(resp.Brokers) != 0 {
		t.Errorf("expected 0 node-bound brokers, got %d", len(resp.Brokers))
	}
	if len(resp.ProxyBrokers) != 1 {
		t.Errorf("expected 1 proxy broker, got %d", len(resp.ProxyBrokers))
	}
}

func TestImageStatusHandler_ProxyBrokersWithLocalImageManager(t *testing.T) {
	srv, db := setupImageStatusTest(t)

	createTestBroker(t, db, "broker1", "k8s-broker", "", []store.BrokerProfile{{Type: "kubernetes"}}, nil)
	hc := createTestHarnessConfig(t, db, "hc1", "my-image:latest")

	transport := newBrokerHTTPTransport(false, nil)
	srv.brokerClient = &HybridBrokerClient{
		controlChannel: &ControlChannelBrokerClient{manager: &neverConnectedTunnel{}},
		httpClient:     transport,
	}

	mgr := &fakeImageManager{exists: map[string]bool{"my-image:latest": true}}
	srv.imageManager = mgr
	srv.imageChecker.SetLocal(mgr)

	req := imageStatusRequest(http.MethodGet, "/api/v1/harness-configs/"+hc.ID+"/image-status")
	rr := httptest.NewRecorder()
	srv.handleHarnessConfigImageStatus(rr, req, hc)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp AggregatedImageStatusResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode: %v", err)
	}

	if len(resp.Brokers) != 1 {
		t.Fatalf("expected 1 broker entry (local), got %d", len(resp.Brokers))
	}
	if !resp.Brokers[0].Reachable {
		t.Error("expected local entry to be reachable")
	}
	if resp.Brokers[0].BrokerName != "Podman" {
		t.Errorf("expected broker name %q, got %q", "Podman", resp.Brokers[0].BrokerName)
	}
	if len(resp.ProxyBrokers) != 1 {
		t.Errorf("expected 1 proxy broker, got %d", len(resp.ProxyBrokers))
	}
}

func TestImageStatusHandler_BareImageCheck(t *testing.T) {
	srv, db := setupImageStatusTest(t)

	brokerTS := fakeBrokerServer(http.StatusOK, &BrokerImageStatusResponse{
		LocalShort: &BrokerImageEntityState{Exists: true, Hash: "sha256:bare123"},
	})
	defer brokerTS.Close()

	createTestBroker(t, db, "broker1", "docker-broker", brokerTS.URL, []store.BrokerProfile{{Type: "docker"}}, nil)
	hc := createTestHarnessConfig(t, db, "hc1", "my-custom-image")

	transport := newBrokerHTTPTransport(false, nil)
	srv.brokerClient = &HybridBrokerClient{
		controlChannel: &ControlChannelBrokerClient{manager: &neverConnectedTunnel{}},
		httpClient:     transport,
	}

	req := imageStatusRequest(http.MethodPost, "/api/v1/harness-configs/"+hc.ID+"/check-image")
	rr := httptest.NewRecorder()
	srv.handleHarnessConfigCheckImage(rr, req, hc)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode: %v", err)
	}

	status, ok := resp["image_status"].(string)
	if !ok {
		t.Fatal("image_status not found in response")
	}
	if status != store.HarnessConfigImageStatusValid {
		t.Errorf("expected status %q, got %q", store.HarnessConfigImageStatusValid, status)
	}
	if source, _ := resp["source"].(string); source != "local" {
		t.Errorf("expected source %q, got %q", "local", source)
	}
}

func TestImageStatusHandler_MultipleBrokersMixed(t *testing.T) {
	srv, db := setupImageStatusTest(t)

	reachableTS := fakeBrokerServer(http.StatusOK, &BrokerImageStatusResponse{
		LocalShort: &BrokerImageEntityState{Exists: true, Hash: "sha256:abc"},
	})
	defer reachableTS.Close()

	createTestBroker(t, db, "broker1", "good-broker", reachableTS.URL, []store.BrokerProfile{{Type: "docker"}}, nil)
	createTestBroker(t, db, "broker2", "bad-broker", "http://127.0.0.1:1", []store.BrokerProfile{{Type: "podman"}}, nil)

	hc := createTestHarnessConfig(t, db, "hc1", "my-image:latest")

	transport := newBrokerHTTPTransport(false, nil)
	srv.brokerClient = &HybridBrokerClient{
		controlChannel: &ControlChannelBrokerClient{manager: &neverConnectedTunnel{}},
		httpClient:     transport,
	}

	req := imageStatusRequest(http.MethodGet, "/api/v1/harness-configs/"+hc.ID+"/image-status")
	rr := httptest.NewRecorder()
	srv.handleHarnessConfigImageStatus(rr, req, hc)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp AggregatedImageStatusResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode: %v", err)
	}

	if len(resp.Brokers) != 2 {
		t.Fatalf("expected 2 brokers, got %d", len(resp.Brokers))
	}

	var reachableCount, unreachableCount int
	for _, b := range resp.Brokers {
		if b.Reachable {
			reachableCount++
		} else {
			unreachableCount++
		}
	}
	if reachableCount != 1 || unreachableCount != 1 {
		t.Errorf("expected 1 reachable and 1 unreachable, got %d reachable and %d unreachable", reachableCount, unreachableCount)
	}
}

func TestBrokerUnsupportedError(t *testing.T) {
	err := &BrokerUnsupportedError{StatusCode: 404}
	if err.Error() != "broker does not support this endpoint (HTTP 404)" {
		t.Errorf("unexpected error message: %s", err.Error())
	}
}

// fakeRegistryClient answers every registry request with statusCode and
// counts the requests it served.
type fakeRegistryClient struct {
	statusCode int
	calls      atomic.Int32
}

func (f *fakeRegistryClient) Do(req *http.Request) (*http.Response, error) {
	f.calls.Add(1)
	return &http.Response{
		StatusCode: f.statusCode,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    req,
	}, nil
}

// setupCheckImageTest returns a server whose registry checks are answered by
// a fake registry with registryStatus, and a harness config for image.
func setupCheckImageTest(t *testing.T, image string, registryStatus int) (*Server, store.Store, *store.HarnessConfig, *fakeRegistryClient) {
	t.Helper()
	t.Setenv("SCION_IMAGE_REGISTRY", "")
	srv, db := setupImageStatusTest(t)
	reg := &fakeRegistryClient{statusCode: registryStatus}
	srv.imageChecker = imagecheck.NewChecker(imagecheck.WithHTTPClient(reg))
	hc := createTestHarnessConfig(t, db, "hc1", image)
	return srv, db, hc, reg
}

// useHTTPBrokerClient points srv's broker client at plain HTTP brokers.
func useHTTPBrokerClient(srv *Server) {
	srv.brokerClient = &HybridBrokerClient{
		controlChannel: &ControlChannelBrokerClient{manager: &neverConnectedTunnel{}},
		httpClient:     newBrokerHTTPTransport(false, nil),
	}
}

// doCheckImage runs the check-image handler and returns image_status and source.
func doCheckImage(t *testing.T, srv *Server, hc *store.HarnessConfig) (status, source string) {
	t.Helper()
	req := imageStatusRequest(http.MethodPost, "/api/v1/harness-configs/"+hc.ID+"/check-image")
	rr := httptest.NewRecorder()
	srv.handleHarnessConfigCheckImage(rr, req, hc)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var resp map[string]any
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode: %v", err)
	}
	status, _ = resp["image_status"].(string)
	source, _ = resp["source"].(string)
	return status, source
}

const qualifiedTestImage = "registry.example.com/team/agent:dev"

func TestCheckImage_QualifiedLocalOnBroker_Registry404(t *testing.T) {
	srv, db, hc, reg := setupCheckImageTest(t, qualifiedTestImage, http.StatusNotFound)
	// The stored status reflects registry validity only, so a local find
	// must leave this earlier registry result in place.
	if err := db.UpdateHarnessConfigImageStatus(context.Background(), hc.ID, store.HarnessConfigImageStatusInvalid, time.Now()); err != nil {
		t.Fatalf("UpdateHarnessConfigImageStatus: %v", err)
	}
	brokerTS := fakeBrokerServer(http.StatusOK, &BrokerImageStatusResponse{
		LocalLong: &BrokerImageEntityState{Exists: true, Hash: "sha256:built-locally"},
	})
	defer brokerTS.Close()
	createTestBroker(t, db, "broker1", "docker-broker", brokerTS.URL, []store.BrokerProfile{{Type: "docker"}}, nil)
	useHTTPBrokerClient(srv)

	status, source := doCheckImage(t, srv, hc)
	if status != store.HarnessConfigImageStatusValid || source != "local" {
		t.Fatalf("got status %q source %q, want %q from %q", status, source, store.HarnessConfigImageStatusValid, "local")
	}
	if n := reg.calls.Load(); n != 0 {
		t.Errorf("registry probed %d times for an image present locally, want 0", n)
	}
	got, err := db.GetHarnessConfig(context.Background(), hc.ID)
	if err != nil {
		t.Fatalf("GetHarnessConfig: %v", err)
	}
	if got.ImageStatus != store.HarnessConfigImageStatusInvalid {
		t.Errorf("stored image status %q after a local-only find, want it unchanged at %q", got.ImageStatus, store.HarnessConfigImageStatusInvalid)
	}
}

func TestCheckImage_QualifiedAbsentOnBroker_RegistryPresent(t *testing.T) {
	srv, db, hc, _ := setupCheckImageTest(t, qualifiedTestImage, http.StatusOK)
	brokerTS := fakeBrokerServer(http.StatusOK, &BrokerImageStatusResponse{
		LocalLong: &BrokerImageEntityState{Exists: false},
	})
	defer brokerTS.Close()
	createTestBroker(t, db, "broker1", "docker-broker", brokerTS.URL, []store.BrokerProfile{{Type: "docker"}}, nil)
	useHTTPBrokerClient(srv)

	status, source := doCheckImage(t, srv, hc)
	if status != store.HarnessConfigImageStatusValid || source != "registry" {
		t.Fatalf("got status %q source %q, want %q from %q", status, source, store.HarnessConfigImageStatusValid, "registry")
	}
}

func TestCheckImage_QualifiedAbsentEverywhere(t *testing.T) {
	srv, db, hc, _ := setupCheckImageTest(t, qualifiedTestImage, http.StatusNotFound)
	brokerTS := fakeBrokerServer(http.StatusOK, &BrokerImageStatusResponse{
		LocalLong: &BrokerImageEntityState{Exists: false},
	})
	defer brokerTS.Close()
	createTestBroker(t, db, "broker1", "docker-broker", brokerTS.URL, []store.BrokerProfile{{Type: "docker"}}, nil)
	useHTTPBrokerClient(srv)

	status, _ := doCheckImage(t, srv, hc)
	if status != store.HarnessConfigImageStatusInvalid {
		t.Fatalf("got status %q, want %q", status, store.HarnessConfigImageStatusInvalid)
	}
}

func TestCheckImage_QualifiedLocalOnHubRuntime_Registry404(t *testing.T) {
	srv, _, hc, reg := setupCheckImageTest(t, qualifiedTestImage, http.StatusNotFound)
	srv.imageManager = &fakeImageManager{exists: map[string]bool{qualifiedTestImage: true}}

	status, source := doCheckImage(t, srv, hc)
	if status != store.HarnessConfigImageStatusValid || source != "local" {
		t.Fatalf("got status %q source %q, want %q from %q", status, source, store.HarnessConfigImageStatusValid, "local")
	}
	if n := reg.calls.Load(); n != 0 {
		t.Errorf("registry probed %d times for an image present locally, want 0", n)
	}
}

// With neither a broker nor a hub runtime there is no local store to ask, so
// the registry result is reported as before.
func TestCheckImage_QualifiedNoLocalSource(t *testing.T) {
	tests := []struct {
		name           string
		registryStatus int
		wantStatus     string
		wantSource     string
	}{
		{"registry 404", http.StatusNotFound, store.HarnessConfigImageStatusInvalid, ""},
		{"registry 200", http.StatusOK, store.HarnessConfigImageStatusValid, "registry"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, hc, reg := setupCheckImageTest(t, qualifiedTestImage, tc.registryStatus)
			status, source := doCheckImage(t, srv, hc)
			if status != tc.wantStatus || source != tc.wantSource {
				t.Fatalf("got status %q source %q, want %q from %q", status, source, tc.wantStatus, tc.wantSource)
			}
			if n := reg.calls.Load(); n != 1 {
				t.Errorf("registry probed %d times, want 1", n)
			}
		})
	}
}

// An error from one broker must not mask a find on another.
func TestCheckImage_QualifiedBrokerErrorDoesNotMaskFind(t *testing.T) {
	srv, db, hc, _ := setupCheckImageTest(t, qualifiedTestImage, http.StatusNotFound)
	failingTS := fakeBrokerServer(http.StatusInternalServerError, nil)
	defer failingTS.Close()
	holdingTS := fakeBrokerServer(http.StatusOK, &BrokerImageStatusResponse{
		LocalLong: &BrokerImageEntityState{Exists: true},
	})
	defer holdingTS.Close()
	createTestBroker(t, db, "broker1", "failing-broker", failingTS.URL, []store.BrokerProfile{{Type: "docker"}}, nil)
	createTestBroker(t, db, "broker2", "holding-broker", holdingTS.URL, []store.BrokerProfile{{Type: "podman"}}, nil)
	useHTTPBrokerClient(srv)

	status, source := doCheckImage(t, srv, hc)
	if status != store.HarnessConfigImageStatusValid || source != "local" {
		t.Fatalf("got status %q source %q, want %q from %q", status, source, store.HarnessConfigImageStatusValid, "local")
	}
}

// A malformed reference (Docker rejects upper-case repository names, so the
// broker's ImageExists call fails) is not found locally and ends invalid
// through the registry check.
func TestCheckImage_QualifiedMalformedReference(t *testing.T) {
	srv, db, hc, reg := setupCheckImageTest(t, "registry.example.com/Team/Agent:dev", http.StatusNotFound)
	brokerTS := fakeBrokerServer(http.StatusInternalServerError, nil)
	defer brokerTS.Close()
	createTestBroker(t, db, "broker1", "docker-broker", brokerTS.URL, []store.BrokerProfile{{Type: "docker"}}, nil)
	useHTTPBrokerClient(srv)

	status, _ := doCheckImage(t, srv, hc)
	if status != store.HarnessConfigImageStatusInvalid {
		t.Fatalf("got status %q, want %q", status, store.HarnessConfigImageStatusInvalid)
	}
	if n := reg.calls.Load(); n != 1 {
		t.Errorf("registry probed %d times, want 1", n)
	}
}

// An empty image is the only reference the image parser rejects; the handler
// refuses it before any check runs.
func TestCheckImage_EmptyImageRejected(t *testing.T) {
	srv, _, hc, reg := setupCheckImageTest(t, "", http.StatusOK)
	req := imageStatusRequest(http.MethodPost, "/api/v1/harness-configs/"+hc.ID+"/check-image")
	rr := httptest.NewRecorder()
	srv.handleHarnessConfigCheckImage(rr, req, hc)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "no_image") {
		t.Errorf("expected error code no_image, got %s", rr.Body.String())
	}
	if n := reg.calls.Load(); n != 0 {
		t.Errorf("registry probed %d times, want 0", n)
	}
}

// With no node-bound broker, a bare name is checked against the hub's
// co-located runtime.
func TestCheckImage_BareOnHubRuntime(t *testing.T) {
	srv, _, hc, _ := setupCheckImageTest(t, "my-custom-image", http.StatusNotFound)
	srv.imageManager = &fakeImageManager{exists: map[string]bool{"my-custom-image": true}}

	status, source := doCheckImage(t, srv, hc)
	if status != store.HarnessConfigImageStatusValid || source != "local" {
		t.Fatalf("got status %q source %q, want %q from %q", status, source, store.HarnessConfigImageStatusValid, "local")
	}
}

// A bare harness image (like bundled "scion-antigravity:latest") built locally
// under the configured registry (e.g. "localhost/scion-uat/scion-antigravity:latest")
// must be found locally on a node-bound broker and reported as valid/local
// without probing the registry (ptone/scion#7536).
func TestCheckImage_BareImageLocalWithConfiguredRegistry_OnBroker(t *testing.T) {
	srv, db, hc, reg := setupCheckImageTest(t, "scion-antigravity:latest", http.StatusNotFound)
	srv.config.NodeImageRegistry = "localhost/scion-uat"

	const wantLong = "localhost/scion-uat/scion-antigravity:latest"
	var gotShort, gotLong string
	brokerTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotShort = r.URL.Query().Get("short")
		gotLong = r.URL.Query().Get("long")
		w.Header().Set("Content-Type", "application/json")
		resp := BrokerImageStatusResponse{
			LocalShort: &BrokerImageEntityState{Exists: false},
			LocalLong:  &BrokerImageEntityState{Exists: gotLong == wantLong, Hash: "sha256:local-uat"},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer brokerTS.Close()

	createTestBroker(t, db, "broker1", "docker-broker", brokerTS.URL, []store.BrokerProfile{{Type: "docker"}}, nil)
	useHTTPBrokerClient(srv)

	status, source := doCheckImage(t, srv, hc)
	if gotShort != "scion-antigravity:latest" || gotLong != wantLong {
		t.Fatalf("broker query got short=%q long=%q, want short=%q long=%q", gotShort, gotLong, "scion-antigravity:latest", wantLong)
	}
	if status != store.HarnessConfigImageStatusValid || source != "local" {
		t.Fatalf("got status %q source %q, want %q from %q", status, source, store.HarnessConfigImageStatusValid, "local")
	}
	if n := reg.calls.Load(); n != 0 {
		t.Errorf("registry probed %d times for an image present locally, want 0", n)
	}
}

// Same scenario on the hub's co-located runtime (workstation mode with no
// node-bound broker): a bare image built locally under the configured registry
// must be reported as valid/local (ptone/scion#7536).
func TestCheckImage_BareImageLocalWithConfiguredRegistry_OnHubRuntime(t *testing.T) {
	srv, _, hc, reg := setupCheckImageTest(t, "scion-antigravity:latest", http.StatusNotFound)
	srv.config.NodeImageRegistry = "localhost/scion-uat"
	srv.imageManager = &fakeImageManager{
		exists: map[string]bool{"localhost/scion-uat/scion-antigravity:latest": true},
	}

	status, source := doCheckImage(t, srv, hc)
	if status != store.HarnessConfigImageStatusValid || source != "local" {
		t.Fatalf("got status %q source %q, want %q from %q", status, source, store.HarnessConfigImageStatusValid, "local")
	}
	if n := reg.calls.Load(); n != 0 {
		t.Errorf("registry probed %d times for an image present locally, want 0", n)
	}
}

// A bare harness image that has already been pulled from a remote registry
// (present locally under the registry-qualified name) must report source
// "local" rather than falling through to "registry".
func TestCheckImage_BareImagePulledFromRemoteRegistry_ReportsLocal(t *testing.T) {
	srv, db, hc, reg := setupCheckImageTest(t, "scion-claude:latest", http.StatusOK)
	srv.config.NodeImageRegistry = "ghcr.io/example"

	const wantLong = "ghcr.io/example/scion-claude:latest"
	brokerTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		resp := BrokerImageStatusResponse{
			LocalShort: &BrokerImageEntityState{Exists: false},
			LocalLong:  &BrokerImageEntityState{Exists: r.URL.Query().Get("long") == wantLong, Hash: "sha256:pulled"},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer brokerTS.Close()

	createTestBroker(t, db, "broker1", "docker-broker", brokerTS.URL, []store.BrokerProfile{{Type: "docker"}}, nil)
	useHTTPBrokerClient(srv)

	status, source := doCheckImage(t, srv, hc)
	if status != store.HarnessConfigImageStatusValid || source != "local" {
		t.Fatalf("got status %q source %q, want %q from %q", status, source, store.HarnessConfigImageStatusValid, "local")
	}
	if n := reg.calls.Load(); n != 0 {
		t.Errorf("registry probed %d times for an image present locally, want 0", n)
	}
}

func TestImageStatusHandler_ImageBuildsDisabledOnHA(t *testing.T) {
	tests := []struct {
		name              string
		ha                bool
		withBrokerClient  bool
		withImageManager  bool
		wantDisabledField bool
	}{
		{
			name:              "single-node without broker client omits image_builds_disabled",
			ha:                false,
			withBrokerClient:  false,
			withImageManager:  false,
			wantDisabledField: false,
		},
		{
			name:              "HA without broker client sets image_builds_disabled",
			ha:                true,
			withBrokerClient:  false,
			withImageManager:  false,
			wantDisabledField: true,
		},
		{
			name:              "HA with local image manager sets image_builds_disabled",
			ha:                true,
			withBrokerClient:  false,
			withImageManager:  true,
			wantDisabledField: true,
		},
		{
			name:              "single-node with broker client omits image_builds_disabled",
			ha:                false,
			withBrokerClient:  true,
			withImageManager:  false,
			wantDisabledField: false,
		},
		{
			name:              "HA with broker client sets image_builds_disabled",
			ha:                true,
			withBrokerClient:  true,
			withImageManager:  false,
			wantDisabledField: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, db := setupImageStatusTest(t)
			srv.config.HA = tc.ha
			hc := createTestHarnessConfig(t, db, "hc-ha", "my-image:latest")

			if tc.withImageManager {
				srv.imageManager = &fakeImageManager{exists: map[string]bool{}}
			}
			if tc.withBrokerClient {
				useHTTPBrokerClient(srv)
			}

			req := imageStatusRequest(http.MethodGet, "/api/v1/harness-configs/"+hc.ID+"/image-status")
			rr := httptest.NewRecorder()
			srv.handleHarnessConfigImageStatus(rr, req, hc)

			if rr.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
			}

			var raw map[string]json.RawMessage
			if err := json.Unmarshal(rr.Body.Bytes(), &raw); err != nil {
				t.Fatalf("failed to decode raw JSON: %v", err)
			}
			_, hasField := raw["image_builds_disabled"]
			if hasField != tc.wantDisabledField {
				t.Errorf("image_builds_disabled presence = %v, want %v (body: %s)", hasField, tc.wantDisabledField, rr.Body.String())
			}

			var resp AggregatedImageStatusResponse
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatalf("failed to decode response: %v", err)
			}
			if resp.ImageBuildsDisabled != tc.wantDisabledField {
				t.Errorf("ImageBuildsDisabled = %v, want %v", resp.ImageBuildsDisabled, tc.wantDisabledField)
			}
		})
	}
}
