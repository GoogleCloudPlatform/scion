// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package registry

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func desktopRec() SessionRecord {
	return SessionRecord{SessionID: "s", PrincipalKind: PrincipalDesktop, PrincipalID: "alloc-1", ProjectID: "proj-1",
		ExecScope: "dsk-1", RelayInstanceID: "r", RelayGeneration: 1, Transport: TransportWS, EndpointIncarnation: "inc-1"}
}

// TestDesktopSession_Validation: a desktop session row is project-fenced,
// carries the desktop id as exec_scope and a Hub-minted incarnation. A row
// that could never be routed is refused at handshake.
func TestDesktopSession_Validation(t *testing.T) {
	assert.NoError(t, validateSession(desktopRec()))
	mut := func(f func(*SessionRecord)) SessionRecord { r := desktopRec(); f(&r); return r }
	cases := map[string]SessionRecord{
		"no project":     mut(func(r *SessionRecord) { r.ProjectID = "" }),
		"no desktop id":  mut(func(r *SessionRecord) { r.ExecScope = "" }),
		"no incarnation": mut(func(r *SessionRecord) { r.EndpointIncarnation = "" }),
		"no allocation":  mut(func(r *SessionRecord) { r.PrincipalID = "" }),
	}
	reg := New(&FaultStore{}, Config{}) // Inner is nil: validation must reject before the store is touched
	for name, rec := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := reg.InsertSessionWithNextEpoch(context.Background(), rec)
			assert.ErrorIs(t, err, ErrInvalidInput)
		})
	}
}

// TestDesktopWant_FailsClosed: a desktop lookup names the project, the desktop
// id and the authoritative incarnation; no field can be omitted or waived.
func TestDesktopWant_FailsClosed(t *testing.T) {
	full := Want{ProjectID: "proj-1", ExecScope: "dsk-1", Incarnation: "inc-1"}
	_, err := checkWant(PrincipalDesktop, full)
	assert.NoError(t, err)
	mut := func(f func(*Want)) Want { w := full; f(&w); return w }
	for name, w := range map[string]Want{
		"no incarnation": mut(func(w *Want) { w.Incarnation = "" }),
		"no project":     mut(func(w *Want) { w.ProjectID = "" }),
		"no desktop id":  mut(func(w *Want) { w.ExecScope = "" }),
		"any exec scope": mut(func(w *Want) { w.ExecScope, w.AnyExecScope = "", true }),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := checkWant(PrincipalDesktop, w)
			assert.ErrorIs(t, err, ErrIncompleteWant)
		})
	}
}

func TestDesktopEpochCurrent(t *testing.T) {
	ps := PrincipalSessions{CurrentEpoch: 3, Sessions: []SessionView{
		{Session: SessionRecord{SessionID: "old", PrincipalKind: PrincipalDesktop, ConnectionEpoch: 2}},
		{Session: SessionRecord{SessionID: "new", PrincipalKind: PrincipalDesktop, ConnectionEpoch: 3}},
	}}
	assert.False(t, EpochCurrent(ps, ps.Sessions[0].Session), "the newest connection fences an older one")
	assert.True(t, EpochCurrent(ps, ps.Sessions[1].Session))
	assert.False(t, EpochCurrent(PrincipalSessions{}, SessionRecord{PrincipalKind: PrincipalDesktop}), "no counter row is never current")
}

// recordingStore records DeletePrincipalEpoch calls.
type recordingStore struct {
	Store
	deleted [][2]string
}

func (s *recordingStore) DeletePrincipalEpoch(_ context.Context, kind, id string) error {
	s.deleted = append(s.deleted, [2]string{kind, id})
	return nil
}

func TestForgetPrincipalEpoch_Kinds(t *testing.T) {
	st := &recordingStore{}
	r := New(st, Config{})
	ctx := context.Background()
	assert.NoError(t, r.ForgetPrincipalEpoch(ctx, PrincipalDesktop, "alloc-1"))
	assert.NoError(t, r.ForgetPrincipalEpoch(ctx, PrincipalAgent, "agent-1"))
	for _, kind := range []string{PrincipalBroker, PrincipalUser, PrincipalRelayPeer, "robot", ""} {
		assert.True(t, errors.Is(r.ForgetPrincipalEpoch(ctx, kind, "x"), ErrInvalidInput), kind)
	}
	assert.ErrorIs(t, r.ForgetPrincipalEpoch(ctx, PrincipalDesktop, ""), ErrInvalidInput)
	assert.Equal(t, [][2]string{{PrincipalDesktop, "alloc-1"}, {PrincipalAgent, "agent-1"}}, st.deleted,
		"only the named kinds' rows are deleted, each under its own kind")
}

// TestDesktopClassify: classification is the shared policy; a desktop row is
// admissible only for its project, desktop id, incarnation and current epoch.
func TestDesktopClassify(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	rec := desktopRec()
	rec.ConnectionEpoch, rec.LastSeen = 2, now
	ps := PrincipalSessions{PrincipalKind: PrincipalDesktop, PrincipalID: "alloc-1", CurrentEpoch: 2,
		Sessions: []SessionView{{Session: rec, Relay: &RelayInstance{InstanceID: "r", Generation: 1, LastSeen: now}}}}
	r := New(viewStore{ps: ps}, Config{Clock: ClockFunc(func() time.Time { return now })})
	good := Want{ProjectID: "proj-1", ExecScope: "dsk-1", Incarnation: "inc-1"}
	cases := []struct {
		name string
		w    Want
		want Reason
	}{
		{"match", good, ReasonOK},
		{"wrong project", Want{ProjectID: "proj-2", ExecScope: "dsk-1", Incarnation: "inc-1"}, ReasonProjectMismatch},
		{"wrong desktop", Want{ProjectID: "proj-1", ExecScope: "dsk-2", Incarnation: "inc-1"}, ReasonExecScopeMismatch},
		{"stale incarnation", Want{ProjectID: "proj-1", ExecScope: "dsk-1", Incarnation: "inc-0"}, ReasonIncarnationMismatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, r.classify(ps, ps.Sessions[0], tc.w, now))
		})
	}
	// The same row is never admissible as a different principal kind's
	// session: classify keys on the row's own kind, and the agent allow-list
	// does not widen to it.
	recs, err := r.Eligible(context.Background(), PrincipalDesktop, "alloc-1", good, now)
	assert.NoError(t, err)
	assert.Len(t, recs, 1)
	_, err = r.Eligible(context.Background(), PrincipalRelayPeer, "alloc-1", good, now)
	assert.ErrorIs(t, err, ErrNotRoutable)
}
