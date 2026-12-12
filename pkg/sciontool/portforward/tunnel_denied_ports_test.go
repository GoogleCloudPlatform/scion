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

package portforward

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	wire "github.com/GoogleCloudPlatform/scion/pkg/portforward"
	scionhub "github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
)

func TestManager_SetDeniedPorts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("parse server port: %v", err)
	}

	c := scionhub.NewClientWithConfig("http://127.0.0.1:9810", "tok", "agent-1")
	m := NewManager(c).SetDeniedPorts([]int{port})

	// Denied port is rejected before dialing across all loopback address forms.
	for _, host := range []string{"127.0.0.1", "localhost", "127.0.0.2", "::1"} {
		deniedResp := m.doLocalRequest(&wire.Request{
			StreamID: "s-" + host,
			Host:     host,
			Port:     port,
			Method:   http.MethodGet,
			Path:     "/scion/v1/healthz",
		})
		if deniedResp.Error == "" || !strings.Contains(deniedResp.Error, "denied") {
			t.Fatalf("host %q denied port response = %+v, want error containing 'denied'", host, deniedResp)
		}
	}

	// Clearing denied ports allows the same request through.
	m.SetDeniedPorts(nil)
	okResp := m.doLocalRequest(&wire.Request{
		StreamID: "s2",
		Host:     "127.0.0.1",
		Port:     port,
		Method:   http.MethodGet,
		Path:     "/ok",
	})
	if okResp.Error != "" || okResp.Status != http.StatusOK {
		t.Fatalf("allowed port response = %+v, want status 200 with no error", okResp)
	}
}

func TestManager_DoesNotFollowRedirectsToDeniedPort(t *testing.T) {
	var deniedHits atomic.Int32
	deniedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deniedHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("control-plane-secret"))
	}))
	t.Cleanup(deniedSrv.Close)

	deniedURL, err := url.Parse(deniedSrv.URL)
	if err != nil {
		t.Fatalf("parse denied server url: %v", err)
	}
	deniedPort, err := strconv.Atoi(deniedURL.Port())
	if err != nil {
		t.Fatalf("parse denied server port: %v", err)
	}

	allowedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, fmt.Sprintf("http://127.0.0.1:%d/scion/v1/healthz", deniedPort), http.StatusFound)
	}))
	t.Cleanup(allowedSrv.Close)

	allowedURL, err := url.Parse(allowedSrv.URL)
	if err != nil {
		t.Fatalf("parse allowed server url: %v", err)
	}
	allowedPort, err := strconv.Atoi(allowedURL.Port())
	if err != nil {
		t.Fatalf("parse allowed server port: %v", err)
	}

	c := scionhub.NewClientWithConfig("http://127.0.0.1:9810", "tok", "agent-1")
	m := NewManager(c).SetDeniedPorts([]int{deniedPort})

	resp := m.doLocalRequest(&wire.Request{
		StreamID: "s-redir",
		Host:     "127.0.0.1",
		Port:     allowedPort,
		Method:   http.MethodGet,
		Path:     "/jump",
	})
	if resp.Error != "" {
		t.Fatalf("redirect response returned unexpected error: %q", resp.Error)
	}
	if resp.Status != http.StatusFound {
		t.Fatalf("redirect response status = %d, want %d (must return 302 verbatim without following)", resp.Status, http.StatusFound)
	}
	if hits := deniedHits.Load(); hits != 0 {
		t.Fatalf("denied port received %d hits via redirect, want 0", hits)
	}
}
