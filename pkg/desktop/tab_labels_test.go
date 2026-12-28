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

package desktop

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInputGate_TabLabels_UniqueMonotonicAndDuplicateDisplayNames(t *testing.T) {
	gate := NewInputGate(1, 1, nil)
	gate.SetInstanceID("alloc-tab-labels")

	baseTime := time.Date(2026, 12, 26, 20, 0, 0, 0, time.UTC)
	tick := 0
	gate.SetClock(func() time.Time {
		tick++
		return baseTime.Add(time.Duration(tick) * time.Second)
	})

	const (
		mayaAID = "11111111-1111-4111-8111-111111111111"
		mayaBID = "22222222-2222-4222-8222-222222222222"
		mayaCID = "33333333-3333-4333-8333-333333333333"
		anonID  = "44444444-4444-4444-8444-444444444444"
		dirtyID = "55555555-5555-4555-8555-555555555555"
		longID  = "66666666-6666-4666-8666-666666666666"
	)

	// 1. Two live tabs for the same human -> distinct stable labels.
	l1 := gate.RegisterViewerWithIdentity(ViewerIdentity{
		ViewerID:      "conn-a1",
		PrincipalID:   mayaAID,
		PrincipalKind: "human",
		Role:          "owner",
		DisplayName:   "Maya Chen",
	})
	l2 := gate.RegisterViewerWithIdentity(ViewerIdentity{
		ViewerID:      "conn-a2",
		PrincipalID:   mayaAID,
		PrincipalKind: "human",
		Role:          "owner",
		DisplayName:   "Maya Chen",
	})
	assert.Equal(t, "Maya Chen · Tab 1", l1)
	assert.Equal(t, "Maya Chen · Tab 2", l2)

	// 2. Duplicate display names (three distinct humans named "Maya Chen") ->
	// deterministic neutral ordinal disambiguation without UUIDs or contact data.
	lB1 := gate.RegisterViewerWithIdentity(ViewerIdentity{
		ViewerID:      "conn-b1",
		PrincipalID:   mayaBID,
		PrincipalKind: "human",
		Role:          "operator",
		DisplayName:   "Maya Chen",
	})
	lC1 := gate.RegisterViewerWithIdentity(ViewerIdentity{
		ViewerID:      "conn-c1",
		PrincipalID:   mayaCID,
		PrincipalKind: "human",
		Role:          "operator",
		DisplayName:   "Maya Chen",
	})
	assert.Equal(t, "Maya Chen (2) · Tab 1", lB1)
	assert.Equal(t, "Maya Chen (3) · Tab 1", lC1)

	// 3. Missing display name uses neutral "Participant" (never UUID or email).
	lAnon := gate.RegisterViewerWithIdentity(ViewerIdentity{
		ViewerID:      "conn-anon",
		PrincipalID:   anonID,
		PrincipalKind: "human",
		Role:          "operator",
	})
	assert.Equal(t, "Participant · Tab 1", lAnon)

	// 4. Control characters, BiDi overrides, and excessive whitespace are sanitized.
	lDirty := gate.RegisterViewerWithIdentity(ViewerIdentity{
		ViewerID:      "conn-dirty",
		PrincipalID:   dirtyID,
		PrincipalKind: "human",
		Role:          "operator",
		DisplayName:   "  \x00Alex\u202e\n\t   Rivera\r\x1b  ",
	})
	assert.Equal(t, "Alex Rivera · Tab 1", lDirty)

	// 5. Excessively long display names are bounded cleanly to maxTabDisplayNameRunes.
	lLong := gate.RegisterViewerWithIdentity(ViewerIdentity{
		ViewerID:      "conn-long",
		PrincipalID:   longID,
		PrincipalKind: "human",
		Role:          "operator",
		DisplayName:   strings.Repeat("A", 120),
	})
	assert.True(t, strings.HasSuffix(lLong, " · Tab 1"))
	longBase := strings.TrimSuffix(lLong, " · Tab 1")
	assert.Equal(t, maxTabDisplayNameRunes, utf8.RuneCountInString(longBase))

	// 6. Reconnect allocates a fresh monotonic label (never reuses Tab 1).
	gate.UnregisterViewer("conn-a1")
	l3 := gate.RegisterViewerWithIdentity(ViewerIdentity{
		ViewerID:      "conn-a3",
		PrincipalID:   mayaAID,
		PrincipalKind: "human",
		Role:          "owner",
		DisplayName:   "Maya Chen",
	})
	assert.Equal(t, "Maya Chen · Tab 3", l3)

	// Verify LiveViewers snapshot returns deterministic, unique, UUID-free labels.
	viewers, err := gate.LiveViewers("alloc-tab-labels")
	require.NoError(t, err)
	require.Len(t, viewers, 7)
	seenLabels := make(map[string]bool, len(viewers))
	for _, v := range viewers {
		assert.NotEmpty(t, v.TabLabel)
		assert.False(t, seenLabels[v.TabLabel], "duplicate tab label %q", v.TabLabel)
		seenLabels[v.TabLabel] = true
		for _, forbidden := range []string{mayaAID, mayaBID, mayaCID, anonID, dirtyID, longID, v.ConnectionID, "@"} {
			assert.NotContains(t, v.TabLabel, forbidden, "tab label must never expose raw IDs or contact data")
		}
	}

	// Wrong allocation_id fails closed.
	_, err = gate.LiveViewers("wrong-alloc")
	assert.ErrorIs(t, err, ErrInstanceMismatch)
}

func TestSessionMultiplexer_ObservationMarkerCarriesMatchingTabLabel(t *testing.T) {
	src := NewSyntheticCaptureSource(MakeLiveTestFrame(32, 24, 1, 0x33))
	mux := NewSessionMultiplexer("alloc-mux-label", "Tab Label Test", 1, 1, src)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mux.Start(ctx)
	defer func() { _ = mux.Close() }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = mux.ServeViewerWS(w, r, ViewerIdentity{
			PrincipalID:   r.Header.Get("X-Principal-ID"),
			PrincipalKind: "human",
			Role:          "operator",
			DisplayName:   r.Header.Get("X-Display-Name"),
		})
	}))
	defer srv.Close()

	dial := func(pid, name string) (*ObservationMarker, func()) {
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
		hdr := http.Header{
			ObservationMarkerHeader: []string{"1"},
			"X-Principal-ID":        []string{pid},
			"X-Display-Name":        []string{name},
		}
		ws, _ := dialRFBViewerWithHeaders(t, wsURL, hdr)
		marker := readObservationMarker(t, ws)
		return &marker, func() { _ = ws.Close() }
	}

	m1, close1 := dial("u-maya", "Maya Chen")
	defer close1()
	m2, close2 := dial("u-maya", "Maya Chen")
	defer close2()

	assert.Equal(t, "Maya Chen · Tab 1", m1.TabLabel)
	assert.Equal(t, "Maya Chen · Tab 2", m2.TabLabel)

	live, err := mux.LiveViewers("alloc-mux-label")
	require.NoError(t, err)
	require.Len(t, live, 2)
	byConn := map[string]LiveViewerInfo{}
	for _, v := range live {
		byConn[v.ConnectionID] = v
	}
	assert.Equal(t, m1.TabLabel, byConn[m1.ConnectionID].TabLabel)
	assert.Equal(t, m2.TabLabel, byConn[m2.ConnectionID].TabLabel)
}
