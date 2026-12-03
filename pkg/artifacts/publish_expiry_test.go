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

package artifacts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestParseExpiresIn(t *testing.T) {
	for _, tc := range []struct {
		in      string
		wantDur time.Duration
		never   bool
		wantErr bool
	}{
		{in: "", wantDur: 0, never: false},
		{in: "   ", wantDur: 0, never: false},
		{in: "never", never: true},
		{in: "NEVER", never: true},
		{in: " 24h ", wantDur: 24 * time.Hour},
		{in: "720h", wantDur: 720 * time.Hour},
		{in: "48h30m", wantDur: 48*time.Hour + 30*time.Minute},
		{in: "1d", wantDur: 24 * time.Hour},
		{in: "30d", wantDur: 30 * 24 * time.Hour},
		{in: "30D", wantDur: 30 * 24 * time.Hour},
		{in: "0h", wantErr: true},
		{in: "-24h", wantErr: true},
		{in: "0d", wantErr: true},
		{in: "-1d", wantErr: true},
		{in: "+1d", wantErr: true},
		{in: "1.5d", wantErr: true},
		{in: "d", wantErr: true},
		{in: "999999d", wantErr: true},
		{in: "bogus", wantErr: true},
	} {
		dur, never, err := ParseExpiresIn(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseExpiresIn(%q) = (%v, %v, nil), want error", tc.in, dur, never)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseExpiresIn(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if dur != tc.wantDur || never != tc.never {
			t.Errorf("ParseExpiresIn(%q) = (%v, %v), want (%v, %v)", tc.in, dur, never, tc.wantDur, tc.never)
		}
	}
}

func TestPublishSingleFileExpiresIn(t *testing.T) {
	ctx := context.Background()

	t.Run("default retention 0 allows agent duration and never", func(t *testing.T) {
		f := newFixture(t, false)
		f.svc.SetLimits(func(context.Context) Limits { return Limits{DefaultRetention: 0} })

		before := time.Now().UTC()
		resp := f.publish(agentA, "demo.md", []byte("hi"), "expires_in=720h")
		after := time.Now().UTC()
		if resp.Artifact.ExpiresAt == nil {
			t.Fatal("expected ExpiresAt to be set")
		}
		if resp.Artifact.ExpiresAt.Before(before.Add(720*time.Hour-time.Second)) || resp.Artifact.ExpiresAt.After(after.Add(720*time.Hour+time.Second)) {
			t.Errorf("ExpiresAt = %v, want ~now+720h", resp.Artifact.ExpiresAt)
		}
		events, err := f.store.ListEvents(ctx, resp.Artifact.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(events) != 1 || events[0].Action != EventExpirySet || events[0].ActorKind != PrincipalKindAgent || events[0].ActorRef != agentA.ref || events[0].Authority != AuthorityOwner {
			t.Errorf("events = %+v, want single %s by agent:%s owner", events, EventExpirySet, agentA.ref)
		}

		// Agent can set "never" when DefaultRetention == 0.
		respNever := f.publish(agentA, "forever.md", []byte("hi"), "expires_in=never")
		if respNever.Artifact.ExpiresAt != nil {
			t.Errorf("ExpiresAt = %v, want nil for never", respNever.Artifact.ExpiresAt)
		}
		events, err = f.store.ListEvents(ctx, respNever.Artifact.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(events) != 1 || events[0].Action != EventExpiryCleared || events[0].ActorKind != PrincipalKindAgent || events[0].Authority != AuthorityOwner {
			t.Errorf("events = %+v, want single %s by agent owner", events, EventExpiryCleared)
		}

		// Agent at 24h floor succeeds; below 24h is refused.
		resp24 := f.publish(agentA, "day.md", []byte("hi"), "expires_in=24h")
		if resp24.Artifact.ExpiresAt == nil {
			t.Error("expected ExpiresAt for 24h")
		}
		if rec := f.do(&agentA, http.MethodPost, "/api/v1/artifacts?name=short.md&expires_in=23h59m", []byte("hi"), nil); rec.Code != http.StatusBadRequest {
			t.Errorf("below 24h status = %d, want 400 (%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("positive default retention caps agent and forbids never", func(t *testing.T) {
		f := newFixture(t, false)
		f.svc.SetLimits(func(context.Context) Limits { return Limits{DefaultRetention: 7 * 24 * time.Hour} })

		// Shortening within [24h, 7d] succeeds.
		before := time.Now().UTC()
		resp := f.publish(agentA, "short.md", []byte("hi"), "expires_in=48h")
		if resp.Artifact.ExpiresAt == nil || resp.Artifact.ExpiresAt.Before(before.Add(48*time.Hour-time.Second)) {
			t.Errorf("ExpiresAt = %v, want ~now+48h", resp.Artifact.ExpiresAt)
		}
		events, err := f.store.ListEvents(ctx, resp.Artifact.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(events) != 1 || events[0].Action != EventExpirySet || events[0].ActorKind != PrincipalKindAgent || events[0].Authority != AuthorityOwner {
			t.Errorf("events = %+v, want single %s by agent owner", events, EventExpirySet)
		}

		// Exact default retention succeeds.
		respEq := f.publish(agentA, "exact.md", []byte("hi"), "expires_in=7d")
		if respEq.Artifact.ExpiresAt == nil {
			t.Error("expected ExpiresAt for 7d")
		}

		// Exceeding default retention or "never" is refused for agent.
		if rec := f.do(&agentA, http.MethodPost, "/api/v1/artifacts?name=long.md&expires_in=169h", []byte("hi"), nil); rec.Code != http.StatusBadRequest {
			t.Errorf("above default retention status = %d, want 400 (%s)", rec.Code, rec.Body.String())
		}
		if rec := f.do(&agentA, http.MethodPost, "/api/v1/artifacts?name=never.md&expires_in=never", []byte("hi"), nil); rec.Code != http.StatusBadRequest {
			t.Errorf("never with positive default retention status = %d, want 400 (%s)", rec.Code, rec.Body.String())
		}

		// Without expires_in, behaves as today: default retention applied, no expiry event.
		respDefault := f.publish(agentA, "def.md", []byte("hi"), "")
		if respDefault.Artifact.ExpiresAt == nil {
			t.Fatal("expected default retention ExpiresAt")
		}
		events, err = f.store.ListEvents(ctx, respDefault.Artifact.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(events) != 0 {
			t.Errorf("default publish events = %+v, want none", events)
		}

		// User can set <24h, >default, and never.
		respUserShort := f.publish(userU, "u1.md", []byte("hi"), "scope=project-1&expires_in=1h")
		if respUserShort.Artifact.ExpiresAt == nil {
			t.Error("expected ExpiresAt for user 1h")
		}
		respUserNever := f.publish(userU, "u2.md", []byte("hi"), "scope=project-1&expires_in=never")
		if respUserNever.Artifact.ExpiresAt != nil {
			t.Errorf("user never ExpiresAt = %v, want nil", respUserNever.Artifact.ExpiresAt)
		}
		events, err = f.store.ListEvents(ctx, respUserNever.Artifact.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(events) != 1 || events[0].Action != EventExpiryCleared || events[0].ActorKind != PrincipalKindUser || events[0].Authority != AuthorityOwner {
			t.Errorf("user never events = %+v", events)
		}
	})

	t.Run("invalid expires_in rejected", func(t *testing.T) {
		f := newFixture(t, false)
		for _, bad := range []string{"0h", "-1h", "bogus", "999999d"} {
			if rec := f.do(&agentA, http.MethodPost, "/api/v1/artifacts?name=a.md&expires_in="+bad, []byte("hi"), nil); rec.Code != http.StatusBadRequest {
				t.Errorf("expires_in=%q status = %d, want 400", bad, rec.Code)
			}
		}
	})
}

func TestPublishManifestAndKeyedExpiresIn(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, false)
	f.svc.SetLimits(func(context.Context) Limits { return Limits{DefaultRetention: 30 * 24 * time.Hour} })

	body1 := []byte("v1")
	manifest := func(key, expiresIn string, body []byte) []byte {
		req := CreateVersionRequest{
			Title:     "Demo",
			Key:       key,
			Entry:     "demo.md",
			ExpiresIn: expiresIn,
			Files:     []ManifestFile{{Path: "demo.md", Size: int64(len(body)), SHA256: sha(body)}},
		}
		b, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	// Create keyed artifact with expiresIn=720h (30d == default retention).
	rec := f.do(&agentA, http.MethodPost, "/api/v1/artifacts", manifest("demo-key", "720h", body1), map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create v1 status = %d: %s", rec.Code, rec.Body.String())
	}
	var pend1 PendingVersionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &pend1); err != nil {
		t.Fatal(err)
	}
	if pend1.Artifact.ExpiresAt == nil {
		t.Fatal("v1 ExpiresAt is nil")
	}
	v1Exp := *pend1.Artifact.ExpiresAt

	// Upload and finalize v1.
	rec = f.do(&agentA, http.MethodPut, "/api/v1/artifacts/"+pend1.Artifact.ID+"/versions/1/files/demo.md", body1, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("upload v1 status = %d: %s", rec.Code, rec.Body.String())
	}
	rec = f.do(&agentA, http.MethodPost, "/api/v1/artifacts/"+pend1.Artifact.ID+"/versions/1/finalize", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("finalize v1 status = %d: %s", rec.Code, rec.Body.String())
	}

	// Re-publish same key with shorter expiresIn=48h -> updates artifact expiry and records event.
	body2 := []byte("v2")
	before := time.Now().UTC()
	rec = f.do(&agentA, http.MethodPost, "/api/v1/artifacts", manifest("demo-key", "48h", body2), map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create v2 status = %d: %s", rec.Code, rec.Body.String())
	}
	var pend2 PendingVersionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &pend2); err != nil {
		t.Fatal(err)
	}
	if pend2.Artifact.ID != pend1.Artifact.ID {
		t.Fatalf("v2 created new artifact %s, want %s", pend2.Artifact.ID, pend1.Artifact.ID)
	}
	if pend2.Artifact.ExpiresAt == nil || !pend2.Artifact.ExpiresAt.Before(v1Exp) || pend2.Artifact.ExpiresAt.Before(before.Add(48*time.Hour-time.Second)) {
		t.Errorf("v2 ExpiresAt = %v, want ~now+48h (< %v)", pend2.Artifact.ExpiresAt, v1Exp)
	}
	events, err := f.store.ListEvents(ctx, pend1.Artifact.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[1].Action != EventExpirySet || events[1].ActorKind != PrincipalKindAgent || events[1].Authority != AuthorityOwner {
		t.Errorf("events after v2 = %+v, want 2 %s events by agent owner", events, EventExpirySet)
	}

	// Re-publish same key with disallowed expiresIn (<24h or >30d or never) -> 400, no new version.
	for _, bad := range []string{"12h", "721h", "never"} {
		rec = f.do(&agentA, http.MethodPost, "/api/v1/artifacts", manifest("demo-key", bad, []byte("v3")), map[string]string{"Content-Type": "application/json"})
		if rec.Code != http.StatusBadRequest {
			t.Errorf("keyed expiresIn=%q status = %d, want 400 (%s)", bad, rec.Code, rec.Body.String())
		}
	}

	// Re-publish same key WITHOUT expiresIn -> keeps v2 expiry, no new expiry event.
	rec = f.do(&agentA, http.MethodPost, "/api/v1/artifacts", manifest("demo-key", "", []byte("v3")), map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create v3 status = %d: %s", rec.Code, rec.Body.String())
	}
	var pend3 PendingVersionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &pend3); err != nil {
		t.Fatal(err)
	}
	if pend3.Artifact.ExpiresAt == nil || !pend3.Artifact.ExpiresAt.Equal(*pend2.Artifact.ExpiresAt) {
		t.Errorf("v3 ExpiresAt = %v, want unchanged %v", pend3.Artifact.ExpiresAt, pend2.Artifact.ExpiresAt)
	}
	events, err = f.store.ListEvents(ctx, pend1.Artifact.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 {
		t.Errorf("events after v3 without expiresIn = %d, want 2", len(events))
	}

	// POST /{id}/versions refuses expiresIn.
	vReq, _ := json.Marshal(CreateVersionRequest{
		Entry:     "demo.md",
		ExpiresIn: "48h",
		Files:     []ManifestFile{{Path: "demo.md", Size: 2, SHA256: sha([]byte("v4"))}},
	})
	rec = f.do(&agentA, http.MethodPost, "/api/v1/artifacts/"+pend1.Artifact.ID+"/versions", vReq, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("POST /{id}/versions with expiresIn status = %d, want 400", rec.Code)
	}
}

func TestPublishKeyedExpiresInLengthening(t *testing.T) {
	ctx := context.Background()
	manifest := func(key, scope, expiresIn string, body []byte) []byte {
		req := CreateVersionRequest{
			Title:     "Demo",
			Key:       key,
			Scope:     scope,
			Entry:     "demo.md",
			ExpiresIn: expiresIn,
			Files:     []ManifestFile{{Path: "demo.md", Size: int64(len(body)), SHA256: sha(body)}},
		}
		b, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	t.Run("positive default retention refuses agent lengthening without creating pending version", func(t *testing.T) {
		f := newFixture(t, false)
		f.svc.SetLimits(func(context.Context) Limits { return Limits{DefaultRetention: 30 * 24 * time.Hour} })

		// Create keyed artifact with 48h expiry.
		rec := f.do(&agentA, http.MethodPost, "/api/v1/artifacts", manifest("k", "", "48h", []byte("v1")), map[string]string{"Content-Type": "application/json"})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create v1 status = %d: %s", rec.Code, rec.Body.String())
		}
		var pend1 PendingVersionResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &pend1); err != nil {
			t.Fatal(err)
		}
		if pend1.Artifact.ExpiresAt == nil {
			t.Fatal("v1 ExpiresAt is nil")
		}
		origExp := *pend1.Artifact.ExpiresAt

		// Re-publishing with a longer expiry (720h, within default retention) is refused.
		rec = f.do(&agentA, http.MethodPost, "/api/v1/artifacts", manifest("k", "", "720h", []byte("v2")), map[string]string{"Content-Type": "application/json"})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("keyed lengthen under retention status = %d, want 400 (%s)", rec.Code, rec.Body.String())
		}

		// Expiry is unchanged and no pending v2 was created.
		got, err := f.store.GetArtifact(ctx, pend1.Artifact.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.ExpiresAt == nil || !got.ExpiresAt.Equal(origExp) {
			t.Errorf("ExpiresAt after refused lengthen = %v, want unchanged %v", got.ExpiresAt, origExp)
		}
		if _, err := f.store.GetVersion(ctx, pend1.Artifact.ID, 2); err != ErrNotFound {
			t.Errorf("GetVersion(v2) err = %v, want ErrNotFound (no pending version left behind)", err)
		}
		events, err := f.store.ListEvents(ctx, pend1.Artifact.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(events) != 1 {
			t.Errorf("events after refused lengthen = %d, want 1", len(events))
		}

		// Shortening from 48h to 24h is still allowed.
		rec = f.do(&agentA, http.MethodPost, "/api/v1/artifacts", manifest("k", "", "24h", []byte("v2")), map[string]string{"Content-Type": "application/json"})
		if rec.Code != http.StatusCreated {
			t.Fatalf("keyed shorten 48h->24h status = %d, want 201 (%s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("positive default retention allows agent shortening from nil expiry", func(t *testing.T) {
		f := newFixture(t, false)
		// Create with DefaultRetention == 0 so current ExpiresAt is nil.
		f.svc.SetLimits(func(context.Context) Limits { return Limits{DefaultRetention: 0} })
		rec := f.do(&agentA, http.MethodPost, "/api/v1/artifacts", manifest("k-nil", "", "", []byte("v1")), map[string]string{"Content-Type": "application/json"})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create v1 status = %d: %s", rec.Code, rec.Body.String())
		}
		var pend1 PendingVersionResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &pend1); err != nil {
			t.Fatal(err)
		}
		if pend1.Artifact.ExpiresAt != nil {
			t.Fatalf("v1 ExpiresAt = %v, want nil", pend1.Artifact.ExpiresAt)
		}

		// Turn on DefaultRetention = 30d; setting finite 48h on nil expiry is a shortening and allowed.
		f.svc.SetLimits(func(context.Context) Limits { return Limits{DefaultRetention: 30 * 24 * time.Hour} })
		rec = f.do(&agentA, http.MethodPost, "/api/v1/artifacts", manifest("k-nil", "", "48h", []byte("v2")), map[string]string{"Content-Type": "application/json"})
		if rec.Code != http.StatusCreated {
			t.Fatalf("keyed nil->48h under retention status = %d, want 201 (%s)", rec.Code, rec.Body.String())
		}
		var pend2 PendingVersionResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &pend2); err != nil {
			t.Fatal(err)
		}
		if pend2.Artifact.ExpiresAt == nil {
			t.Fatal("v2 ExpiresAt is nil, want ~now+48h")
		}
	})

	t.Run("zero default retention allows agent lengthening and clearing", func(t *testing.T) {
		f := newFixture(t, false)
		f.svc.SetLimits(func(context.Context) Limits { return Limits{DefaultRetention: 0} })

		rec := f.do(&agentA, http.MethodPost, "/api/v1/artifacts", manifest("k0", "", "48h", []byte("v1")), map[string]string{"Content-Type": "application/json"})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create v1 status = %d: %s", rec.Code, rec.Body.String())
		}
		var pend1 PendingVersionResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &pend1); err != nil {
			t.Fatal(err)
		}
		if pend1.Artifact.ExpiresAt == nil {
			t.Fatal("v1 ExpiresAt is nil")
		}
		v1Exp := *pend1.Artifact.ExpiresAt

		// Lengthening 48h -> 720h succeeds when DefaultRetention == 0.
		rec = f.do(&agentA, http.MethodPost, "/api/v1/artifacts", manifest("k0", "", "720h", []byte("v2")), map[string]string{"Content-Type": "application/json"})
		if rec.Code != http.StatusCreated {
			t.Fatalf("keyed lengthen under retention=0 status = %d, want 201 (%s)", rec.Code, rec.Body.String())
		}
		var pend2 PendingVersionResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &pend2); err != nil {
			t.Fatal(err)
		}
		if pend2.Artifact.ExpiresAt == nil || !pend2.Artifact.ExpiresAt.After(v1Exp) {
			t.Errorf("v2 ExpiresAt = %v, want > %v", pend2.Artifact.ExpiresAt, v1Exp)
		}

		// Clearing with "never" succeeds when DefaultRetention == 0.
		rec = f.do(&agentA, http.MethodPost, "/api/v1/artifacts", manifest("k0", "", "never", []byte("v3")), map[string]string{"Content-Type": "application/json"})
		if rec.Code != http.StatusCreated {
			t.Fatalf("keyed clear under retention=0 status = %d, want 201 (%s)", rec.Code, rec.Body.String())
		}
		var pend3 PendingVersionResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &pend3); err != nil {
			t.Fatal(err)
		}
		if pend3.Artifact.ExpiresAt != nil {
			t.Errorf("v3 ExpiresAt = %v, want nil", pend3.Artifact.ExpiresAt)
		}
	})

	t.Run("user owner can lengthen and clear under positive default retention", func(t *testing.T) {
		f := newFixture(t, false)
		f.svc.SetLimits(func(context.Context) Limits { return Limits{DefaultRetention: 30 * 24 * time.Hour} })

		rec := f.do(&userU, http.MethodPost, "/api/v1/artifacts", manifest("ku", "project-1", "48h", []byte("v1")), map[string]string{"Content-Type": "application/json"})
		if rec.Code != http.StatusCreated {
			t.Fatalf("user create v1 status = %d: %s", rec.Code, rec.Body.String())
		}
		var pend1 PendingVersionResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &pend1); err != nil {
			t.Fatal(err)
		}
		v1Exp := *pend1.Artifact.ExpiresAt

		rec = f.do(&userU, http.MethodPost, "/api/v1/artifacts", manifest("ku", "project-1", "720h", []byte("v2")), map[string]string{"Content-Type": "application/json"})
		if rec.Code != http.StatusCreated {
			t.Fatalf("user lengthen status = %d, want 201 (%s)", rec.Code, rec.Body.String())
		}
		var pend2 PendingVersionResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &pend2); err != nil {
			t.Fatal(err)
		}
		if pend2.Artifact.ExpiresAt == nil || !pend2.Artifact.ExpiresAt.After(v1Exp) {
			t.Errorf("user v2 ExpiresAt = %v, want > %v", pend2.Artifact.ExpiresAt, v1Exp)
		}

		rec = f.do(&userU, http.MethodPost, "/api/v1/artifacts", manifest("ku", "project-1", "never", []byte("v3")), map[string]string{"Content-Type": "application/json"})
		if rec.Code != http.StatusCreated {
			t.Fatalf("user clear status = %d, want 201 (%s)", rec.Code, rec.Body.String())
		}
		var pend3 PendingVersionResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &pend3); err != nil {
			t.Fatal(err)
		}
		if pend3.Artifact.ExpiresAt != nil {
			t.Errorf("user v3 ExpiresAt = %v, want nil", pend3.Artifact.ExpiresAt)
		}
	})
}

type forbidSetExpiryStore struct {
	Store
}

func (forbidSetExpiryStore) SetExpiry(context.Context, string, *time.Time, *Actor) (*Artifact, error) {
	return nil, errors.New("SetExpiry must not be called as a second transaction during publish")
}

// TestPublishExplicitExpiryAtomic verifies D4 across all five publish/create
// paths on every available store backend (SQLite and Postgres): explicit
// publish-time expires_in/expiresIn commits atomically inside CreatePublished,
// CreatePending, AppendPublishedVersion, and CreateVersion (never via a second
// SetExpiry transaction), sets expiry_source='manual' (or NULL for never), and
// rejects invalid PublishExpiry without committing.
func TestPublishExplicitExpiryAtomic(t *testing.T) {
	ctx := context.Background()

	readExpirySource := func(t *testing.T, st Store, id string) sql.NullString {
		t.Helper()
		sqlSt := st.(*sqlStore)
		var src sql.NullString
		if err := sqlSt.db.QueryRowContext(ctx, sqlSt.rebind(`SELECT expiry_source FROM artifact WHERE id = ?`), id).Scan(&src); err != nil {
			t.Fatalf("read expiry_source for %s: %v", id, err)
		}
		return src
	}

	for _, b := range testBackends() {
		t.Run(b.name, func(t *testing.T) {
			openStore := func(t *testing.T) (*sql.DB, Store) {
				t.Helper()
				db, _ := b.open(t)
				st := NewStore(db, b.driver)
				if err := st.Init(ctx); err != nil {
					t.Fatalf("Init: %v", err)
				}
				return db, st
			}

			t.Run("single_file_CreatePublished_does_not_call_SetExpiry", func(t *testing.T) {
				db, st := openStore(t)
				f := newFixture(t, false)
				f.db, f.store = db, st
				f.svc.SetLimits(func(context.Context) Limits { return Limits{DefaultRetention: 0} })
				f.svc.SetStore(forbidSetExpiryStore{Store: st})

				before := time.Now().UTC()
				rec := f.do(&agentA, http.MethodPost, "/api/v1/artifacts?name=ephemeral.md&expires_in=24h", []byte("temp"), nil)
				if rec.Code != http.StatusCreated {
					t.Fatalf("POST single-file status = %d: %s", rec.Code, rec.Body.String())
				}
				var resp ArtifactResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
					t.Fatal(err)
				}
				if resp.Artifact.ExpiresAt == nil || resp.Artifact.ExpiresAt.Before(before.Add(24*time.Hour-time.Second)) {
					t.Fatalf("ExpiresAt = %v, want ~now+24h", resp.Artifact.ExpiresAt)
				}
				if src := readExpirySource(t, st, resp.Artifact.ID); !src.Valid || src.String != expirySourceManual {
					t.Errorf("expiry_source = %+v, want %q", src, expirySourceManual)
				}
				events, err := st.ListEvents(ctx, resp.Artifact.ID)
				if err != nil {
					t.Fatal(err)
				}
				if len(events) != 1 || events[0].Action != EventExpirySet {
					t.Errorf("events = %+v, want single %s", events, EventExpirySet)
				}
			})

			t.Run("manifest_CreatePending_and_keyed_CreateVersion_do_not_call_SetExpiry", func(t *testing.T) {
				db, st := openStore(t)
				f := newFixture(t, false)
				f.db, f.store = db, st
				f.svc.SetLimits(func(context.Context) Limits { return Limits{DefaultRetention: 0} })
				f.svc.SetStore(forbidSetExpiryStore{Store: st})

				manifest := func(key, expiresIn string, body []byte) []byte {
					b, err := json.Marshal(CreateVersionRequest{
						Title:     "Bundle",
						Key:       key,
						Entry:     "doc.md",
						ExpiresIn: expiresIn,
						Files:     []ManifestFile{{Path: "doc.md", Size: int64(len(body)), SHA256: sha(body)}},
					})
					if err != nil {
						t.Fatal(err)
					}
					return b
				}

				// CreatePending with explicit expiresIn.
				rec := f.do(&agentA, http.MethodPost, "/api/v1/artifacts", manifest("k-atomic", "48h", []byte("v1")), map[string]string{"Content-Type": "application/json"})
				if rec.Code != http.StatusCreated {
					t.Fatalf("CreatePending status = %d: %s", rec.Code, rec.Body.String())
				}
				var pend1 PendingVersionResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &pend1); err != nil {
					t.Fatal(err)
				}
				if pend1.Artifact.ExpiresAt == nil {
					t.Fatal("CreatePending ExpiresAt is nil")
				}
				if src := readExpirySource(t, st, pend1.Artifact.ID); !src.Valid || src.String != expirySourceManual {
					t.Errorf("CreatePending expiry_source = %+v, want %q", src, expirySourceManual)
				}

				// Simulate stale orphan_policy before keyed re-publish via CreateVersion.
				sqlSt := st.(*sqlStore)
				if _, err := sqlSt.db.ExecContext(ctx, sqlSt.rebind(`UPDATE artifact SET expiry_source = ? WHERE id = ?`),
					expirySourceOrphanPolicy, pend1.Artifact.ID); err != nil {
					t.Fatalf("seed orphan_policy: %v", err)
				}

				// Keyed CreateVersion with explicit expiresIn.
				rec = f.do(&agentA, http.MethodPost, "/api/v1/artifacts", manifest("k-atomic", "24h", []byte("v2")), map[string]string{"Content-Type": "application/json"})
				if rec.Code != http.StatusCreated {
					t.Fatalf("CreateVersion status = %d: %s", rec.Code, rec.Body.String())
				}
				var pend2 PendingVersionResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &pend2); err != nil {
					t.Fatal(err)
				}
				if pend2.Artifact.ExpiresAt == nil || !pend2.Artifact.ExpiresAt.Before(*pend1.Artifact.ExpiresAt) {
					t.Errorf("CreateVersion ExpiresAt = %v, want < %v", pend2.Artifact.ExpiresAt, pend1.Artifact.ExpiresAt)
				}
				if src := readExpirySource(t, st, pend1.Artifact.ID); !src.Valid || src.String != expirySourceManual {
					t.Errorf("CreateVersion expiry_source = %+v, want %q", src, expirySourceManual)
				}
				events, err := st.ListEvents(ctx, pend1.Artifact.ID)
				if err != nil {
					t.Fatal(err)
				}
				if len(events) != 2 || events[0].Action != EventExpirySet || events[1].Action != EventExpirySet {
					t.Errorf("events = %+v, want 2 %s events", events, EventExpirySet)
				}
			})

			t.Run("fromAttachment_CreatePublished_and_AppendPublishedVersion_do_not_call_SetExpiry", func(t *testing.T) {
				db, st := openStore(t)
				f := newAttachmentFixture(t, false)
				f.db, f.store = db, st
				f.svc.SetStore(st)
				f.svc.SetLimits(func(context.Context) Limits { return Limits{DefaultRetention: 0} })
				attID := f.send(userU, "msg-atomic-exp", []byte("attachment-bytes"))
				f.mh.allowMessage(agentA, "msg-atomic-exp")
				f.svc.SetStore(forbidSetExpiryStore{Store: st})

				// First keyed publish from attachment (CreatePublished).
				req1, _ := json.Marshal(map[string]any{
					"fromAttachment": attID,
					"key":            "att-atomic",
					"expiresIn":      "48h",
				})
				rec := f.do(&agentA, http.MethodPost, "/api/v1/artifacts", req1, map[string]string{"Content-Type": "application/json"})
				if rec.Code != http.StatusCreated {
					t.Fatalf("fromAttachment create status = %d: %s", rec.Code, rec.Body.String())
				}
				var resp1 ArtifactResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &resp1); err != nil {
					t.Fatal(err)
				}
				if resp1.Artifact.ExpiresAt == nil {
					t.Fatal("fromAttachment create ExpiresAt is nil")
				}
				if src := readExpirySource(t, st, resp1.Artifact.ID); !src.Valid || src.String != expirySourceManual {
					t.Errorf("fromAttachment create expiry_source = %+v, want %q", src, expirySourceManual)
				}

				// Second keyed publish from attachment (AppendPublishedVersion).
				req2, _ := json.Marshal(map[string]any{
					"fromAttachment": attID,
					"key":            "att-atomic",
					"expiresIn":      "24h",
				})
				rec = f.do(&agentA, http.MethodPost, "/api/v1/artifacts", req2, map[string]string{"Content-Type": "application/json"})
				if rec.Code != http.StatusCreated {
					t.Fatalf("fromAttachment append status = %d: %s", rec.Code, rec.Body.String())
				}
				var resp2 ArtifactResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &resp2); err != nil {
					t.Fatal(err)
				}
				if resp2.Artifact.ID != resp1.Artifact.ID {
					t.Fatalf("fromAttachment append created %s, want %s", resp2.Artifact.ID, resp1.Artifact.ID)
				}
				if resp2.Artifact.ExpiresAt == nil || !resp2.Artifact.ExpiresAt.Before(*resp1.Artifact.ExpiresAt) {
					t.Errorf("fromAttachment append ExpiresAt = %v, want < %v", resp2.Artifact.ExpiresAt, resp1.Artifact.ExpiresAt)
				}
				if src := readExpirySource(t, st, resp1.Artifact.ID); !src.Valid || src.String != expirySourceManual {
					t.Errorf("fromAttachment append expiry_source = %+v, want %q", src, expirySourceManual)
				}
				events, err := st.ListEvents(ctx, resp1.Artifact.ID)
				if err != nil {
					t.Fatal(err)
				}
				if len(events) != 2 || events[0].Action != EventExpirySet || events[1].Action != EventExpirySet {
					t.Errorf("events = %+v, want 2 %s events", events, EventExpirySet)
				}
			})

			t.Run("store_rejects_invalid_publish_expiry_without_committing", func(t *testing.T) {
				_, st := openStore(t)
				now := time.Now().UTC().Truncate(time.Microsecond)
				exp := now.Add(24 * time.Hour)
				badExp := &PublishExpiry{ExpiresAt: &exp, Actor: &Actor{}}

				// CreatePublished with invalid PublishExpiry commits nothing.
				a1 := &Artifact{
					ID: uuid.NewString(), ScopeKind: ScopeKindProject, ScopeRef: "project-1",
					OwnerKind: PrincipalKindAgent, OwnerRef: agentA.ref, Title: "bad-pub",
					CurrentSeq: 1, CreatedAt: now, UpdatedAt: now,
				}
				v1 := &Version{
					ID: uuid.NewString(), ArtifactID: a1.ID, Seq: 1, Kind: VersionKindPublish,
					EntryPath: "a.md", CreatedByKind: PrincipalKindAgent, CreatedByRef: agentA.ref,
					CreatedAt: now, State: VersionStateReady,
				}
				if err := st.CreatePublished(ctx, a1, v1, nil, nil, badExp); err == nil {
					t.Fatal("CreatePublished with invalid PublishExpiry succeeded, want error")
				}
				if _, err := st.GetArtifact(ctx, a1.ID); !errors.Is(err, ErrNotFound) {
					t.Fatalf("CreatePublished leaked artifact on bad PublishExpiry: err=%v", err)
				}

				// CreatePending with invalid PublishExpiry commits nothing.
				a2 := &Artifact{
					ID: uuid.NewString(), ScopeKind: ScopeKindProject, ScopeRef: "project-1",
					OwnerKind: PrincipalKindAgent, OwnerRef: agentA.ref, Title: "bad-pend",
					CreatedAt: now, UpdatedAt: now,
				}
				v2 := &Version{
					ID: uuid.NewString(), ArtifactID: a2.ID, Seq: 1, Kind: VersionKindPublish,
					EntryPath: "a.md", CreatedByKind: PrincipalKindAgent, CreatedByRef: agentA.ref,
					CreatedAt: now, State: VersionStatePending,
				}
				if err := st.CreatePending(ctx, a2, v2, nil, nil, badExp); err == nil {
					t.Fatal("CreatePending with invalid PublishExpiry succeeded, want error")
				}
				if _, err := st.GetArtifact(ctx, a2.ID); !errors.Is(err, ErrNotFound) {
					t.Fatalf("CreatePending leaked artifact on bad PublishExpiry: err=%v", err)
				}

				// Seed a valid artifact and verify CreateVersion / AppendPublishedVersion with invalid PublishExpiry commit nothing.
				live := &Artifact{
					ID: uuid.NewString(), ScopeKind: ScopeKindProject, ScopeRef: "project-1",
					OwnerKind: PrincipalKindAgent, OwnerRef: agentA.ref, Title: "live.md",
					CurrentSeq: 1, CreatedAt: now, UpdatedAt: now,
				}
				liveV := &Version{
					ID: uuid.NewString(), ArtifactID: live.ID, Seq: 1, Kind: VersionKindPublish,
					EntryPath: "live.md", CreatedByKind: PrincipalKindAgent, CreatedByRef: agentA.ref,
					CreatedAt: now, State: VersionStateReady,
				}
				if err := st.CreatePublished(ctx, live, liveV, nil, nil); err != nil {
					t.Fatalf("seed live artifact: %v", err)
				}
				vPend := &Version{
					ID: uuid.NewString(), ArtifactID: live.ID, Kind: VersionKindPublish,
					EntryPath: "live.md", CreatedByKind: PrincipalKindAgent, CreatedByRef: agentA.ref,
					CreatedAt: now, State: VersionStatePending,
				}
				if err := st.CreateVersion(ctx, vPend, nil, MaxPendingVersions, badExp); err == nil {
					t.Fatal("CreateVersion with invalid PublishExpiry succeeded, want error")
				}
				if _, err := st.GetVersion(ctx, live.ID, 2); !errors.Is(err, ErrNotFound) {
					t.Fatalf("CreateVersion leaked version 2 on bad PublishExpiry: err=%v", err)
				}

				vReady := &Version{
					ID: uuid.NewString(), ArtifactID: live.ID, Kind: VersionKindPublish,
					EntryPath: "live.md", CreatedByKind: PrincipalKindAgent, CreatedByRef: agentA.ref,
					CreatedAt: now, State: VersionStateReady,
				}
				if _, err := st.AppendPublishedVersion(ctx, vReady, nil, badExp); err == nil {
					t.Fatal("AppendPublishedVersion with invalid PublishExpiry succeeded, want error")
				}
				if _, err := st.GetVersion(ctx, live.ID, 2); !errors.Is(err, ErrNotFound) {
					t.Fatalf("AppendPublishedVersion leaked version 2 on bad PublishExpiry: err=%v", err)
				}
			})
		})
	}
}
