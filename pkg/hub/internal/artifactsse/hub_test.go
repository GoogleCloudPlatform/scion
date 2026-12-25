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

package artifactsse

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestServeVersionChanges_InitGapSignalPollHeartbeatAndRevocation(t *testing.T) {
	t.Run("gap close, local signal, coalesced jump, and reauth revocation", func(t *testing.T) {
		hub := NewHub(func() time.Duration { return 30 * time.Second })
		hub.SetIntervals(500*time.Millisecond, 25*time.Millisecond)

		var curSeq atomic.Int64
		curSeq.Store(5)
		var allowed atomic.Bool
		allowed.Store(true)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		req := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/a1/changes?afterSeq=3", nil).WithContext(ctx)
		rec := httptest.NewRecorder()

		done := make(chan struct{})
		go func() {
			defer close(done)
			hub.ServeVersionChanges(rec, req, VersionStreamRequest{
				ArtifactID:   "a1",
				PrincipalKey: "user:u1",
				AfterSeq:     3,
				InitialSeq:   5,
				Reauthorize: func(context.Context) (bool, error) {
					return allowed.Load(), nil
				},
				ReadCurrentSeq: func(context.Context) (int, error) {
					return int(curSeq.Load()), nil
				},
			})
		}()

		time.Sleep(30 * time.Millisecond)
		// Jump from 5 -> 7 and wake locally (verifies coalescing & fast local delivery).
		curSeq.Store(7)
		hub.NotifyArtifact("a1")

		time.Sleep(30 * time.Millisecond)
		allowed.Store(false)

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("ServeVersionChanges did not exit after revocation")
		}

		if got := rec.Header().Get("Cache-Control"); got != "private, no-store" {
			t.Fatalf("Cache-Control = %q, want private, no-store", got)
		}
		if got := rec.Header().Get("Content-Type"); got != "text/event-stream" {
			t.Fatalf("Content-Type = %q, want text/event-stream", got)
		}

		body := rec.Body.String()
		if !strings.Contains(body, "id: 5\nevent: init\ndata: {\"currentSeq\":5}\n\n") {
			t.Fatalf("missing init frame:\n%s", body)
		}
		if !strings.Contains(body, "id: 5\nevent: version\ndata: {\"currentSeq\":5}\n\n") {
			t.Fatalf("missing gap-closing version 5 frame:\n%s", body)
		}
		if !strings.Contains(body, "id: 7\nevent: version\ndata: {\"currentSeq\":7}\n\n") {
			t.Fatalf("missing local-signal version 7 frame:\n%s", body)
		}
		if !strings.Contains(body, "event: revoked\ndata: {\"reason\":\"unauthorized\"}\n\n") {
			t.Fatalf("missing revoked frame:\n%s", body)
		}
	})

	t.Run("cross-replica DB poll fallback delivers without local signal", func(t *testing.T) {
		hub := NewHub(func() time.Duration { return 30 * time.Second })
		hub.SetIntervals(15*time.Millisecond, 500*time.Millisecond)

		var curSeq atomic.Int64
		curSeq.Store(2)

		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer cancel()

		req := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/a2/changes?afterSeq=2", nil).WithContext(ctx)
		rec := httptest.NewRecorder()

		done := make(chan struct{})
		go func() {
			defer close(done)
			hub.ServeVersionChanges(rec, req, VersionStreamRequest{
				ArtifactID:   "a2",
				PrincipalKey: "user:u2",
				AfterSeq:     2,
				InitialSeq:   2,
				Reauthorize:  func(context.Context) (bool, error) { return true, nil },
				ReadCurrentSeq: func(context.Context) (int, error) {
					return int(curSeq.Load()), nil
				},
			})
		}()

		time.Sleep(25 * time.Millisecond)
		// Advance without calling NotifyArtifact (simulates publish on another replica).
		curSeq.Store(3)

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("ServeVersionChanges did not exit on context timeout")
		}

		body := rec.Body.String()
		if strings.Contains(body, "id: 2\nevent: version") {
			t.Fatalf("unexpected duplicate version 2 when afterSeq == InitialSeq:\n%s", body)
		}
		if !strings.Contains(body, "id: 3\nevent: version\ndata: {\"currentSeq\":3}\n\n") {
			t.Fatalf("missing DB-polled version 3 frame:\n%s", body)
		}
	})

	t.Run("reauthorizes immediately before version emit and suppresses unauthorized event", func(t *testing.T) {
		hub := NewHub(func() time.Duration { return 30 * time.Second })
		hub.SetIntervals(15*time.Millisecond, 10*time.Second)

		var curSeq atomic.Int64
		curSeq.Store(1)
		var allowed atomic.Bool
		allowed.Store(false)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		req := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/a3/changes?afterSeq=1", nil).WithContext(ctx)
		rec := httptest.NewRecorder()

		done := make(chan struct{})
		go func() {
			defer close(done)
			hub.ServeVersionChanges(rec, req, VersionStreamRequest{
				ArtifactID:   "a3",
				PrincipalKey: "user:u3",
				AfterSeq:     1,
				InitialSeq:   1,
				Reauthorize:  func(context.Context) (bool, error) { return allowed.Load(), nil },
				ReadCurrentSeq: func(context.Context) (int, error) {
					return int(curSeq.Load()), nil
				},
			})
		}()

		time.Sleep(20 * time.Millisecond)
		curSeq.Store(2)
		hub.NotifyArtifact("a3")

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("ServeVersionChanges did not exit after pre-emit revocation")
		}

		body := rec.Body.String()
		if strings.Contains(body, "event: version") {
			t.Fatalf("must not emit version event when pre-emit Reauthorize fails:\n%s", body)
		}
		if !strings.Contains(body, "event: revoked\ndata: {\"reason\":\"unauthorized\"}\n\n") {
			t.Fatalf("missing revoked frame:\n%s", body)
		}
	})

	t.Run("store error or deletion closes with unavailable", func(t *testing.T) {
		hub := NewHub(func() time.Duration { return 30 * time.Second })
		hub.SetIntervals(15*time.Millisecond, 10*time.Second)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		req := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/a4/changes?afterSeq=1", nil).WithContext(ctx)
		rec := httptest.NewRecorder()

		hub.ServeVersionChanges(rec, req, VersionStreamRequest{
			ArtifactID:   "a4",
			PrincipalKey: "user:u4",
			AfterSeq:     1,
			InitialSeq:   1,
			Reauthorize:  func(context.Context) (bool, error) { return true, nil },
			ReadCurrentSeq: func(context.Context) (int, error) {
				return 0, errors.New("deleted")
			},
		})

		body := rec.Body.String()
		if !strings.Contains(body, "event: revoked\ndata: {\"reason\":\"unavailable\"}\n\n") {
			t.Fatalf("missing unavailable revoked frame:\n%s", body)
		}
	})

	t.Run("keepalive heartbeat and max age reconnect", func(t *testing.T) {
		hub := NewHub(func() time.Duration { return 75 * time.Millisecond })
		hub.SetIntervals(500*time.Millisecond, 500*time.Millisecond)
		hub.SetHeartbeatInterval(20 * time.Millisecond)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		req := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/a5/changes?afterSeq=1", nil).WithContext(ctx)
		rec := httptest.NewRecorder()

		hub.ServeVersionChanges(rec, req, VersionStreamRequest{
			ArtifactID:     "a5",
			PrincipalKey:   "user:u5",
			AfterSeq:       1,
			InitialSeq:     1,
			Reauthorize:    func(context.Context) (bool, error) { return true, nil },
			ReadCurrentSeq: func(context.Context) (int, error) { return 1, nil },
		})

		body := rec.Body.String()
		if !strings.Contains(body, ": keepalive\n\n") {
			t.Fatalf("missing keepalive comment:\n%s", body)
		}
		if !strings.Contains(body, "event: reconnect\ndata: {\"reason\":\"max_age\"}\n\n") {
			t.Fatalf("missing max_age reconnect frame:\n%s", body)
		}
	})

	t.Run("idle poll ticks do not call Reauthorize before reauthInterval", func(t *testing.T) {
		hub := NewHub(func() time.Duration { return 30 * time.Second })
		hub.SetIntervals(10*time.Millisecond, 200*time.Millisecond)

		var reads, reauths atomic.Int64
		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()

		req := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/a6/changes?afterSeq=1", nil).WithContext(ctx)
		rec := httptest.NewRecorder()

		hub.ServeVersionChanges(rec, req, VersionStreamRequest{
			ArtifactID:   "a6",
			PrincipalKey: "user:u6",
			AfterSeq:     1,
			InitialSeq:   1,
			Reauthorize: func(context.Context) (bool, error) {
				reauths.Add(1)
				return true, nil
			},
			ReadCurrentSeq: func(context.Context) (int, error) {
				reads.Add(1)
				return 1, nil
			},
		})

		if reads.Load() < 3 {
			t.Fatalf("expected >= 3 idle poll reads, got %d", reads.Load())
		}
		if reauths.Load() != 0 {
			t.Fatalf("expected 0 Reauthorize calls during idle polls, got %d", reauths.Load())
		}
	})
}

func TestHubSharedPerPrincipalCap(t *testing.T) {
	hub := NewHub(func() time.Duration { return 30 * time.Second })
	hub.SetIntervals(500*time.Millisecond, 500*time.Millisecond)

	cancels := make([]context.CancelFunc, 0, MaxStreamsPerPrincipal)
	dones := make([]chan struct{}, 0, MaxStreamsPerPrincipal)

	for i := 0; i < MaxStreamsPerPrincipal; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		cancels = append(cancels, cancel)
		done := make(chan struct{})
		dones = append(dones, done)
		go func() {
			defer close(done)
			req := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/cap/changes", nil).WithContext(ctx)
			rec := httptest.NewRecorder()
			hub.ServeVersionChanges(rec, req, VersionStreamRequest{
				ArtifactID:     "cap",
				PrincipalKey:   "user:shared-cap",
				AfterSeq:       1,
				InitialSeq:     1,
				Reauthorize:    func(context.Context) (bool, error) { return true, nil },
				ReadCurrentSeq: func(context.Context) (int, error) { return 1, nil },
			})
		}()
	}
	defer func() {
		for _, c := range cancels {
			c()
		}
		for _, d := range dones {
			<-d
		}
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if hub.ActiveStreams("user:shared-cap") == MaxStreamsPerPrincipal {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := hub.ActiveStreams("user:shared-cap"); got != MaxStreamsPerPrincipal {
		t.Fatalf("ActiveStreams = %d, want %d", got, MaxStreamsPerPrincipal)
	}

	// 7th stream for the same principal must be rejected with 429 rate_limited.
	rec7 := httptest.NewRecorder()
	req7 := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/cap/changes", nil)
	hub.ServeVersionChanges(rec7, req7, VersionStreamRequest{
		ArtifactID:   "cap",
		PrincipalKey: "user:shared-cap",
	})
	if rec7.Code != http.StatusTooManyRequests {
		t.Fatalf("7th stream status = %d, want 429 (body: %s)", rec7.Code, rec7.Body.String())
	}
	if got := rec7.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("429 Cache-Control = %q, want private, no-store", got)
	}
	if !strings.Contains(rec7.Body.String(), `"rate_limited"`) {
		t.Fatalf("429 body missing rate_limited: %s", rec7.Body.String())
	}

	// Different principal is not affected by user:shared-cap's slots.
	ctxOther, cancelOther := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancelOther()
	recOther := httptest.NewRecorder()
	reqOther := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/cap/changes", nil).WithContext(ctxOther)
	hub.ServeVersionChanges(recOther, reqOther, VersionStreamRequest{
		ArtifactID:     "cap",
		PrincipalKey:   "user:other-principal",
		AfterSeq:       1,
		InitialSeq:     1,
		Reauthorize:    func(context.Context) (bool, error) { return true, nil },
		ReadCurrentSeq: func(context.Context) (int, error) { return 1, nil },
	})
	if recOther.Code != http.StatusOK {
		t.Fatalf("other principal status = %d, want 200", recOther.Code)
	}

	// Releasing one slot allows user:shared-cap to reconnect.
	cancels[0]()
	<-dones[0]

	ctx8, cancel8 := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel8()
	rec8 := httptest.NewRecorder()
	req8 := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/cap/changes", nil).WithContext(ctx8)
	hub.ServeVersionChanges(rec8, req8, VersionStreamRequest{
		ArtifactID:     "cap",
		PrincipalKey:   "user:shared-cap",
		AfterSeq:       1,
		InitialSeq:     1,
		Reauthorize:    func(context.Context) (bool, error) { return true, nil },
		ReadCurrentSeq: func(context.Context) (int, error) { return 1, nil },
	})
	if rec8.Code != http.StatusOK {
		t.Fatalf("stream after release status = %d, want 200", rec8.Code)
	}
}

func TestHubFailClosedEmptyPrincipalAndNilReauthorize(t *testing.T) {
	t.Run("empty principalKey is rejected fail-closed", func(t *testing.T) {
		hub := NewHub(func() time.Duration { return 30 * time.Second })
		hub.SetIntervals(20*time.Millisecond, 20*time.Millisecond)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/empty-p/changes", nil)
		hub.ServeVersionChanges(rec, req, VersionStreamRequest{
			ArtifactID:     "empty-p",
			PrincipalKey:   "",
			AfterSeq:       1,
			InitialSeq:     1,
			Reauthorize:    func(context.Context) (bool, error) { return true, nil },
			ReadCurrentSeq: func(context.Context) (int, error) { return 1, nil },
		})
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("empty principalKey status = %d, want 429 (body: %s)", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != "private, no-store" {
			t.Fatalf("Cache-Control = %q, want private, no-store", got)
		}
		if got := hub.ActiveStreams(""); got != 0 {
			t.Fatalf("ActiveStreams(\"\") = %d, want 0", got)
		}
	})

	t.Run("nil Reauthorize fails closed on idle reauth tick", func(t *testing.T) {
		hub := NewHub(func() time.Duration { return 30 * time.Second })
		hub.SetIntervals(500*time.Millisecond, 20*time.Millisecond)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/nil-reauth-idle/changes", nil).WithContext(ctx)
		hub.ServeVersionChanges(rec, req, VersionStreamRequest{
			ArtifactID:     "nil-reauth-idle",
			PrincipalKey:   "user:nil-reauth-idle",
			AfterSeq:       1,
			InitialSeq:     1,
			Reauthorize:    nil,
			ReadCurrentSeq: func(context.Context) (int, error) { return 1, nil },
		})

		body := rec.Body.String()
		if !strings.Contains(body, "event: revoked\ndata: {\"reason\":\"unauthorized\"}\n\n") {
			t.Fatalf("expected revoked frame on idle reauth tick with nil Reauthorize, got:\n%s", body)
		}
	})

	t.Run("nil Reauthorize fails closed before version emit", func(t *testing.T) {
		hub := NewHub(func() time.Duration { return 30 * time.Second })
		hub.SetIntervals(500*time.Millisecond, 10*time.Second)

		var curSeq atomic.Int64
		curSeq.Store(1)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/nil-reauth-emit/changes", nil).WithContext(ctx)

		done := make(chan struct{})
		go func() {
			defer close(done)
			hub.ServeVersionChanges(rec, req, VersionStreamRequest{
				ArtifactID:   "nil-reauth-emit",
				PrincipalKey: "user:nil-reauth-emit",
				AfterSeq:     1,
				InitialSeq:   1,
				Reauthorize:  nil,
				ReadCurrentSeq: func(context.Context) (int, error) {
					return int(curSeq.Load()), nil
				},
			})
		}()

		time.Sleep(20 * time.Millisecond)
		curSeq.Store(2)
		hub.NotifyArtifact("nil-reauth-emit")

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("ServeVersionChanges did not exit with nil Reauthorize on version advance")
		}

		body := rec.Body.String()
		if strings.Contains(body, "event: version") {
			t.Fatalf("must not emit version event when Reauthorize is nil:\n%s", body)
		}
		if !strings.Contains(body, "event: revoked\ndata: {\"reason\":\"unauthorized\"}\n\n") {
			t.Fatalf("expected revoked frame before emit with nil Reauthorize, got:\n%s", body)
		}
	})
}
