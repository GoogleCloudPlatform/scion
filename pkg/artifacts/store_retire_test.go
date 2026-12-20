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
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// testActor is the actor store tests make changes as.
var testActor = &Actor{Kind: PrincipalKindUser, Ref: "user-t", Authority: AuthorityOwner}

// seedOwned writes a published artifact owned by kind:ref in project-1.
func seedOwned(t *testing.T, st Store, kind, ref string) *Artifact {
	t.Helper()
	now := time.Now()
	a := &Artifact{ID: uuid.NewString(), ScopeKind: ScopeKindProject, ScopeRef: "project-1", OwnerKind: kind,
		OwnerRef: ref, Title: "T", CreatedAt: now, UpdatedAt: now}
	v := &Version{ID: uuid.NewString(), ArtifactID: a.ID, Seq: 1, Kind: VersionKindPublish, EntryPath: "a.md",
		TotalBytes: 1, FileCount: 1, CreatedAt: now, State: VersionStateReady}
	f := File{VersionID: v.ID, Path: "a.md", Size: 1, SHA256: sha([]byte(a.ID)), MediaType: "text/markdown"}
	g := Grant{ID: uuid.NewString(), ArtifactID: a.ID, SubjectKind: SubjectScope, SubjectRef: "project-1", Permission: GrantRead, CreatedAt: now}
	if err := st.CreatePublished(context.Background(), a, v, []File{f}, []Grant{g}); err != nil {
		t.Fatal(err)
	}
	return a
}

func eventsOf(t *testing.T, st Store, id string) []Event {
	t.Helper()
	evs, err := st.ListEvents(context.Background(), id)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	return evs
}

// onlyEvent asserts that id has exactly one event with action and actor,
// and returns it.
func onlyEvent(t *testing.T, st Store, id, action string, actor *Actor) Event {
	t.Helper()
	var match []Event
	for _, e := range eventsOf(t, st, id) {
		if e.Action == action {
			match = append(match, e)
		}
	}
	if len(match) != 1 {
		t.Fatalf("%s events of %s = %+v; want one", action, id, match)
	}
	e := match[0]
	if e.ActorKind != actor.Kind || e.ActorRef != actor.Ref || e.Authority != actor.Authority || e.At.IsZero() || e.ID == "" {
		t.Errorf("%s event = %+v; want actor %+v", action, e, *actor)
	}
	return e
}

// TestStoreMigratesOrphans: a database at migration 0006 is upgraded by
// Init to the orphan columns and the event table; existing rows keep every
// value (no expiry change, no orphan mark) and Init stays idempotent.
func TestStoreMigratesOrphans(t *testing.T) {
	for _, b := range testBackends() {
		t.Run(b.name, func(t *testing.T) {
			db, _ := b.open(t)
			st := NewStore(db, b.driver).(*sqlStore)
			ledger := ledgerSQLite
			if st.dialect == dialectPostgres {
				ledger = ledgerPostgres
			}
			if _, err := db.Exec(ledger); err != nil {
				t.Fatal(err)
			}
			for _, m := range migrations {
				if m.name == migrationOrphans {
					break
				}
				ddl := m.sqlite
				if st.dialect == dialectPostgres {
					ddl = m.postgres
				}
				if _, err := db.Exec(ddl); err != nil {
					t.Fatalf("%s: %v", m.name, err)
				}
				if _, err := db.Exec(st.rebind("INSERT INTO artifact_migrations (name, applied_at) VALUES (?, ?)"), m.name, st.timeArg(time.Now())); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now()
			exp := now.Add(48 * time.Hour)
			if _, err := db.Exec(st.rebind(`INSERT INTO artifact (id, scope_kind, scope_ref, owner_kind, owner_ref, title, current_seq,
				expires_at, created_at, updated_at) VALUES ('a1', 'project', 'p', 'agent', 'gone', 't', 1, ?, ?, ?)`),
				st.timeArg(exp), st.timeArg(now), st.timeArg(now)); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if err := st.Init(ctx); err != nil {
				t.Fatalf("Init over 0006: %v", err)
			}
			a, err := st.GetArtifact(ctx, "a1")
			if err != nil {
				t.Fatal(err)
			}
			if a.OrphanedAt != nil || a.ExpiresAt == nil || !a.ExpiresAt.Equal(dbRounded(exp)) {
				t.Errorf("migrated row = %+v", a)
			}
			var nonNull int
			if err := db.QueryRow(`SELECT COUNT(*) FROM artifact WHERE orphaned_at IS NOT NULL OR sponsor_ref IS NOT NULL
				OR expiry_source IS NOT NULL OR former_owner_kind IS NOT NULL OR former_owner_ref IS NOT NULL
				OR transferred_at IS NOT NULL OR former_key IS NOT NULL`).Scan(&nonNull); err != nil || nonNull != 0 {
				t.Errorf("rows with a new column set = %d, %v; want 0 (no backfill)", nonNull, err)
			}
			if evs := eventsOf(t, st, "a1"); len(evs) != 0 {
				t.Errorf("events after migration = %+v", evs)
			}
			var n int
			if err := db.QueryRow("SELECT COUNT(*) FROM artifact_migrations").Scan(&n); err != nil || n != len(migrations) {
				t.Errorf("ledger rows = %d, %v; want %d", n, err, len(migrations))
			}
			if err := st.Init(ctx); err != nil {
				t.Errorf("Init again: %v", err)
			}
		})
	}
}

// TestStoreDeleteArtifact: the one soft delete removes grants and links
// with the artifact and records one deleted event with the counts, in one
// transaction; it needs an actor, refuses a deleted artifact, and with
// ExpiredAt deletes only an expired one.
func TestStoreDeleteArtifact(t *testing.T) {
	forEachBackend(t, func(t *testing.T, db *sql.DB, st Store, reopen func() *sql.DB) {
		ctx := context.Background()
		a := seedOwned(t, st, PrincipalKindAgent, "agent-1")
		if _, err := st.PutGrant(ctx, &Grant{ID: uuid.NewString(), ArtifactID: a.ID, SubjectKind: SubjectPrincipal,
			SubjectRef: "user:x", Permission: GrantRead, CreatedAt: time.Now()}, 10, true, testActor); err != nil {
			t.Fatal(err)
		}
		if err := st.CreateLink(ctx, linkGrant(a.ID, LinkTokenHash("tok"), time.Now().Add(time.Hour)), 5, time.Now(), testActor); err != nil {
			t.Fatal(err)
		}
		setup := len(eventsOf(t, st, a.ID)) // grant_created, link_created

		for _, bad := range []*Actor{nil, {Kind: "user"}, {Kind: "user", Ref: "u"}} {
			if _, err := st.DeleteArtifact(ctx, a.ID, DeleteOptions{Actor: bad}); !errors.Is(err, errNoActor) {
				t.Errorf("DeleteArtifact with actor %+v: %v", bad, err)
			}
		}
		future := time.Now().Add(-time.Hour)
		if _, err := st.DeleteArtifact(ctx, a.ID, DeleteOptions{Actor: testActor, ExpiredAt: &future}); !errors.Is(err, ErrNotFound) {
			t.Errorf("ExpiredAt on an artifact without expiry: %v", err)
		}
		if _, err := st.GetArtifact(ctx, a.ID); err != nil {
			t.Fatalf("refused deletes changed the artifact: %v", err)
		}
		if evs := eventsOf(t, st, a.ID); len(evs) != setup {
			t.Fatalf("refused deletes recorded events: %+v", evs)
		}

		res, err := st.DeleteArtifact(ctx, a.ID, DeleteOptions{Actor: testActor})
		if err != nil || res.Grants != 2 || res.Links != 1 {
			t.Fatalf("DeleteArtifact = %+v, %v; want 2 grants, 1 link", res, err)
		}
		if _, err := st.GetArtifact(ctx, a.ID); !errors.Is(err, ErrNotFound) {
			t.Errorf("GetArtifact after delete: %v", err)
		}
		if gs, err := st.ListGrants(ctx, a.ID); err != nil || len(gs) != 0 {
			t.Errorf("grants after delete = %+v, %v", gs, err)
		}
		if _, _, err := st.ResolveLink(ctx, LinkTokenHash("tok"), time.Now()); !errors.Is(err, ErrNotFound) {
			t.Errorf("link after delete: %v", err)
		}
		e := onlyEvent(t, st, a.ID, EventDeleted, testActor)
		if e.Detail["grantsRemoved"] != float64(2) || e.Detail["linksRevoked"] != float64(1) {
			t.Errorf("deleted detail = %+v", e.Detail)
		}
		if _, err := st.DeleteArtifact(ctx, a.ID, DeleteOptions{Actor: testActor}); !errors.Is(err, ErrNotFound) {
			t.Errorf("second delete: %v", err)
		}
		if _, err := st.DeleteArtifact(ctx, uuid.NewString(), DeleteOptions{Actor: testActor}); !errors.Is(err, ErrNotFound) {
			t.Errorf("delete of a missing artifact: %v", err)
		}
		if n := len(eventsOf(t, st, a.ID)); n != setup+1 {
			t.Errorf("events after refused second delete = %d; want %d", n, setup+1)
		}

		// The expiry sweep goes through the same primitive: actor system,
		// authority retention.
		x := seedOwned(t, st, PrincipalKindUser, "user-1")
		past := time.Now().Add(-time.Minute)
		if _, err := st.SetExpiry(ctx, x.ID, &past, testActor); err != nil {
			t.Fatal(err)
		}
		if ids, err := st.SweepExpired(ctx, time.Now(), 10); err != nil || len(ids) != 1 {
			t.Fatalf("SweepExpired = %d, %v", len(ids), err)
		}
		e = onlyEvent(t, st, x.ID, EventDeleted, &retentionActor)
		if e.Detail["grantsRemoved"] != float64(1) {
			t.Errorf("sweep detail = %+v", e.Detail)
		}
	})
}

// TestStoreEventsOnOwnerPaths: an expiry change, a move, a grant removal
// and a link revoke each record one event by the actor in the change's own
// transaction; without an actor the change is refused and nothing changes.
func TestStoreEventsOnOwnerPaths(t *testing.T) {
	forEachBackend(t, func(t *testing.T, db *sql.DB, st Store, reopen func() *sql.DB) {
		ctx := context.Background()
		a := seedOwned(t, st, PrincipalKindUser, "user-1")
		g := &Grant{ID: uuid.NewString(), ArtifactID: a.ID, SubjectKind: SubjectPrincipal, SubjectRef: "user:x",
			Permission: GrantWrite, CreatedAt: time.Now()}
		if _, err := st.PutGrant(ctx, g, 10, true, testActor); err != nil {
			t.Fatal(err)
		}
		link := linkGrant(a.ID, LinkTokenHash("tok"), time.Now().Add(time.Hour))
		if err := st.CreateLink(ctx, link, 5, time.Now(), testActor); err != nil {
			t.Fatal(err)
		}
		exp := time.Now().Add(72 * time.Hour)
		setup := len(eventsOf(t, st, a.ID)) // grant_created, link_created

		// No actor: refused, nothing changed, nothing recorded.
		if _, err := st.SetExpiry(ctx, a.ID, &exp, nil); !errors.Is(err, errNoActor) {
			t.Errorf("SetExpiry without actor: %v", err)
		}
		if _, err := st.UpdateArtifact(ctx, a.ID, ArtifactUpdate{HomeGrant: scopeGrant(a.ID, "project-2", GrantRead), MaxGrants: 10}); !errors.Is(err, errNoActor) {
			t.Errorf("move without actor: %v", err)
		}
		if err := st.DeleteGrant(ctx, a.ID, g.ID, nil); !errors.Is(err, errNoActor) {
			t.Errorf("DeleteGrant without actor: %v", err)
		}
		if err := st.RevokeLink(ctx, a.ID, link.ID, &Actor{Kind: "user", Ref: "u"}); !errors.Is(err, errNoActor) {
			t.Errorf("RevokeLink without authority: %v", err)
		}
		got, _ := st.GetArtifact(ctx, a.ID)
		if gs, _ := st.ListGrants(ctx, a.ID); len(gs) != 3 || got.ExpiresAt != nil || got.ScopeRef != "project-1" {
			t.Fatalf("refused changes applied: %+v grants %+v", got, gs)
		}
		if evs := eventsOf(t, st, a.ID); len(evs) != setup {
			t.Fatalf("refused changes recorded: %+v", evs)
		}

		admin := &Actor{Kind: PrincipalKindUser, Ref: "user-9", Authority: AuthorityAdminGrant}
		if _, err := st.SetExpiry(ctx, a.ID, &exp, testActor); err != nil {
			t.Fatal(err)
		}
		e := onlyEvent(t, st, a.ID, EventExpirySet, testActor)
		if e.Detail["newExpiresAt"] != dbRounded(exp).Format(time.RFC3339Nano) || e.Detail["oldExpiresAt"] != nil {
			t.Errorf("expiry_set detail = %+v", e.Detail)
		}
		if _, err := st.SetExpiry(ctx, a.ID, nil, admin); err != nil {
			t.Fatal(err)
		}
		e = onlyEvent(t, st, a.ID, EventExpiryCleared, admin)
		if e.Detail["oldExpiresAt"] != dbRounded(exp).Format(time.RFC3339Nano) || e.Detail["newExpiresAt"] != nil {
			t.Errorf("expiry_cleared detail = %+v", e.Detail)
		}

		if err := st.DeleteGrant(ctx, a.ID, g.ID, admin); err != nil {
			t.Fatal(err)
		}
		e = onlyEvent(t, st, a.ID, EventGrantRemoved, admin)
		if e.Detail["grantId"] != g.ID || e.Detail["subjectRef"] != "user:x" || e.Detail["permission"] != GrantWrite {
			t.Errorf("grant_removed detail = %+v", e.Detail)
		}
		if err := st.DeleteGrant(ctx, a.ID, g.ID, admin); !errors.Is(err, ErrNotFound) {
			t.Errorf("second DeleteGrant: %v", err)
		}

		if err := st.RevokeLink(ctx, a.ID, link.ID, testActor); err != nil {
			t.Fatal(err)
		}
		e = onlyEvent(t, st, a.ID, EventLinkRevoked, testActor)
		if e.Detail["linkId"] != link.ID {
			t.Errorf("link_revoked detail = %+v", e.Detail)
		}

		home, _ := st.ListGrants(ctx, a.ID)
		if len(home) != 1 {
			t.Fatalf("grants before move = %+v", home)
		}
		if _, err := st.UpdateArtifact(ctx, a.ID, ArtifactUpdate{HomeGrant: scopeGrant(a.ID, "project-2", GrantRead),
			MaxGrants: 10, Actor: testActor}); err != nil {
			t.Fatal(err)
		}
		e = onlyEvent(t, st, a.ID, EventMoved, testActor)
		if e.Detail["fromScope"] != "project-1" || e.Detail["toScope"] != "project-2" || e.Detail["droppedGrantId"] != home[0].ID {
			t.Errorf("moved detail = %+v", e.Detail)
		}
		if n := len(eventsOf(t, st, a.ID)); n != setup+5 {
			t.Errorf("events = %d; want %d", n, setup+5)
		}
		// A move to the current home is no move and records nothing.
		if _, err := st.UpdateArtifact(ctx, a.ID, ArtifactUpdate{HomeGrant: scopeGrant(a.ID, "project-2", GrantRead),
			MaxGrants: 10, Actor: testActor}); err != nil {
			t.Fatal(err)
		}
		if n := len(eventsOf(t, st, a.ID)); n != setup+5 {
			t.Errorf("events after a no-op move = %d; want %d", n, setup+5)
		}
	})
}

// TestStoreOwnerReconcilerQueries: owners page in (kind, ref) order with
// their mark counts, deleted artifacts do not count, and SetOwnerOrphaned
// sets and clears the mark once per artifact, a batch at a time, with one
// event each.
func TestStoreOwnerReconcilerQueries(t *testing.T) {
	forEachBackend(t, func(t *testing.T, db *sql.DB, st Store, reopen func() *sql.DB) {
		ctx := context.Background()
		gone := []*Artifact{seedOwned(t, st, PrincipalKindAgent, "a-1"), seedOwned(t, st, PrincipalKindAgent, "a-1"),
			seedOwned(t, st, PrincipalKindAgent, "a-1")}
		seedOwned(t, st, PrincipalKindAgent, "a-2")
		seedOwned(t, st, PrincipalKindUser, "u-1")
		dead := seedOwned(t, st, PrincipalKindUser, "u-dead")
		if _, err := st.DeleteArtifact(ctx, dead.ID, DeleteOptions{Actor: testActor}); err != nil {
			t.Fatal(err)
		}

		if n, err := st.CountLiveOwners(ctx, nil); err != nil || n != 3 {
			t.Errorf("CountLiveOwners = %d, %v; want 3", n, err)
		}
		page, err := st.ListLiveOwners(ctx, nil, 2)
		if err != nil || len(page) != 2 || page[0] != (Owner{Kind: "agent", Ref: "a-1", Unmarked: 3}) || page[1].Ref != "a-2" {
			t.Fatalf("first page = %+v, %v", page, err)
		}
		after := &Owner{Kind: page[1].Kind, Ref: page[1].Ref}
		if n, err := st.CountLiveOwners(ctx, after); err != nil || n != 1 {
			t.Errorf("CountLiveOwners after a-2 = %d, %v; want 1", n, err)
		}
		page, err = st.ListLiveOwners(ctx, after, 2)
		if err != nil || len(page) != 1 || page[0].Kind != "user" || page[0].Ref != "u-1" {
			t.Fatalf("second page = %+v, %v", page, err)
		}
		if _, err := st.ListLiveOwners(ctx, nil, 0); err == nil {
			t.Error("ListLiveOwners with no limit accepted")
		}

		now := time.Now()
		owner := Owner{Kind: PrincipalKindAgent, Ref: "a-1"}
		if ids, err := st.SetOwnerOrphaned(ctx, owner, true, now, 2); err != nil || len(ids) != 2 {
			t.Fatalf("first batch = %d, %v; want 2", len(ids), err)
		} else {
			for _, ref := range ids {
				if ref.ScopeRef != gone[0].ScopeRef {
					t.Errorf("changed %s has scope %q, want %q", ref.ID, ref.ScopeRef, gone[0].ScopeRef)
				}
			}
		}
		if ids, err := st.SetOwnerOrphaned(ctx, owner, true, now, 2); err != nil || len(ids) != 1 {
			t.Fatalf("second batch = %d, %v; want 1", len(ids), err)
		}
		if ids, err := st.SetOwnerOrphaned(ctx, owner, true, now.Add(time.Hour), 2); err != nil || len(ids) != 0 {
			t.Fatalf("marking again = %d, %v; want 0", len(ids), err)
		}
		for _, a := range gone {
			got, err := st.GetArtifact(ctx, a.ID)
			if err != nil || got.OrphanedAt == nil || !got.OrphanedAt.Equal(dbRounded(now)) {
				t.Errorf("artifact %s after marking = %+v, %v", a.ID, got, err)
			}
			e := onlyEvent(t, st, a.ID, EventOrphaned, &reconcilerActor)
			if e.Detail["owner"] != "agent:a-1" {
				t.Errorf("orphaned detail = %+v", e.Detail)
			}
		}
		page, _ = st.ListLiveOwners(ctx, nil, 1)
		if page[0].Marked != 3 || page[0].Unmarked != 0 {
			t.Errorf("counts after marking = %+v", page[0])
		}
		// A listed candidate carries the mark too.
		cands, err := st.ListCandidates(ctx, CandidateQuery{PrincipalKind: PrincipalKindAgent, PrincipalRef: "a-1", OwnedOnly: true, Limit: 10, Now: time.Now()})
		if err != nil || len(cands) != 3 || cands[0].OrphanedAt == nil {
			t.Errorf("candidates = %+v, %v", cands, err)
		}

		if ids, err := st.SetOwnerOrphaned(ctx, owner, false, now, 10); err != nil || len(ids) != 3 {
			t.Fatalf("clearing = %d, %v; want 3", len(ids), err)
		}
		if ids, err := st.SetOwnerOrphaned(ctx, owner, false, now, 10); err != nil || len(ids) != 0 {
			t.Fatalf("clearing again = %d, %v; want 0", len(ids), err)
		}
		for _, a := range gone {
			if got, _ := st.GetArtifact(ctx, a.ID); got.OrphanedAt != nil {
				t.Errorf("artifact %s still marked", a.ID)
			}
			onlyEvent(t, st, a.ID, EventUnorphaned, &reconcilerActor)
		}
		// A deleted artifact is never marked.
		if ids, err := st.SetOwnerOrphaned(ctx, Owner{Kind: PrincipalKindUser, Ref: "u-dead"}, true, now, 10); err != nil || len(ids) != 0 {
			t.Errorf("marking a deleted artifact's owner = %d, %v", len(ids), err)
		}
		if _, err := st.SetOwnerOrphaned(ctx, owner, true, now, 0); err == nil {
			t.Error("SetOwnerOrphaned with no limit accepted")
		}
	})
}

// TestStoreChangeAndEventCommitTogether: a change and its event are one
// transaction. With the event table gone, every insert of an event fails,
// and each change must roll back with it: the artifact stays live with its
// grants, links, expiry, home and orphan mark unchanged.
func TestStoreChangeAndEventCommitTogether(t *testing.T) {
	forEachBackend(t, func(t *testing.T, db *sql.DB, st Store, reopen func() *sql.DB) {
		ctx := context.Background()
		a := seedOwned(t, st, PrincipalKindAgent, "agent-rb")
		g := &Grant{ID: uuid.NewString(), ArtifactID: a.ID, SubjectKind: SubjectPrincipal, SubjectRef: "user:x",
			Permission: GrantRead, CreatedAt: time.Now()}
		if _, err := st.PutGrant(ctx, g, 10, true, testActor); err != nil {
			t.Fatal(err)
		}
		link := linkGrant(a.ID, LinkTokenHash("rb"), time.Now().Add(time.Hour))
		if err := st.CreateLink(ctx, link, 5, time.Now(), testActor); err != nil {
			t.Fatal(err)
		}
		expired := seedOwned(t, st, PrincipalKindUser, "user-rb")
		past := time.Now().Add(-time.Minute)
		if _, err := st.SetExpiry(ctx, expired.ID, &past, testActor); err != nil {
			t.Fatal(err)
		}
		// An artifact already marked orphaned (for the clear direction) and
		// one with an expiry (for expiry_cleared).
		marked := seedOwned(t, st, PrincipalKindAgent, "agent-rb-marked")
		markedAt := time.Now()
		if ids, err := st.SetOwnerOrphaned(ctx, Owner{Kind: PrincipalKindAgent, Ref: "agent-rb-marked"}, true, markedAt, 10); err != nil || len(ids) != 1 {
			t.Fatalf("mark: %d, %v", len(ids), err)
		}
		expiring := seedOwned(t, st, PrincipalKindUser, "user-rb-exp")
		keep := time.Now().Add(48 * time.Hour)
		if _, err := st.SetExpiry(ctx, expiring.ID, &keep, testActor); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("DROP TABLE artifact_event"); err != nil {
			t.Fatal(err)
		}

		unchanged := func(step string) {
			t.Helper()
			got, err := st.GetArtifact(ctx, a.ID)
			if err != nil {
				t.Fatalf("%s: artifact not live: %v", step, err)
			}
			if got.OrphanedAt != nil || got.ExpiresAt != nil || got.ScopeRef != "project-1" {
				t.Errorf("%s: artifact changed: %+v", step, got)
			}
			if gs, err := st.ListGrants(ctx, a.ID); err != nil || len(gs) != 3 {
				t.Errorf("%s: grants = %d, %v; want 3", step, len(gs), err)
			}
			if _, _, err := st.ResolveLink(ctx, LinkTokenHash("rb"), time.Now()); err != nil {
				t.Errorf("%s: link no longer resolves: %v", step, err)
			}
		}
		failed := func(step string, err error) {
			t.Helper()
			if err == nil || errors.Is(err, ErrNotFound) {
				t.Errorf("%s with the event insert failing: %v; want an error", step, err)
			}
			unchanged(step)
		}

		_, err := st.DeleteArtifact(ctx, a.ID, DeleteOptions{Actor: testActor})
		failed("DeleteArtifact", err)
		_, err = st.SetOwnerOrphaned(ctx, Owner{Kind: PrincipalKindAgent, Ref: "agent-rb"}, true, time.Now(), 10)
		failed("SetOwnerOrphaned", err)
		exp := time.Now().Add(time.Hour)
		_, err = st.SetExpiry(ctx, a.ID, &exp, testActor)
		failed("SetExpiry", err)
		_, err = st.UpdateArtifact(ctx, a.ID, ArtifactUpdate{HomeGrant: scopeGrant(a.ID, "project-2", GrantRead), MaxGrants: 10, Actor: testActor})
		failed("move", err)
		failed("DeleteGrant", st.DeleteGrant(ctx, a.ID, g.ID, testActor))
		failed("RevokeLink", st.RevokeLink(ctx, a.ID, link.ID, testActor))

		// Clearing the orphan mark rolls back with its event: still marked.
		if _, err := st.SetOwnerOrphaned(ctx, Owner{Kind: PrincipalKindAgent, Ref: "agent-rb-marked"}, false, time.Now(), 10); err == nil {
			t.Error("clearing the orphan mark with the event insert failing: no error")
		}
		if got, err := st.GetArtifact(ctx, marked.ID); err != nil || got.OrphanedAt == nil || !got.OrphanedAt.Equal(dbRounded(markedAt)) {
			t.Errorf("marked artifact after a failed clear = %+v, %v; want orphaned_at kept", got, err)
		}
		// Clearing an expiry rolls back with its event: the expiry stays.
		if _, err := st.SetExpiry(ctx, expiring.ID, nil, testActor); err == nil {
			t.Error("clearing the expiry with the event insert failing: no error")
		}
		if got, err := st.GetArtifact(ctx, expiring.ID); err != nil || got.ExpiresAt == nil || !got.ExpiresAt.Equal(dbRounded(keep)) {
			t.Errorf("expiring artifact after a failed clear = %+v, %v; want the expiry kept", got, err)
		}

		// The expiry sweep goes through DeleteArtifact: the expired
		// artifact stays (it is unreadable because expired, but not
		// deleted), and its grant stays with it.
		if _, err := st.SweepExpired(ctx, time.Now(), 10); err == nil {
			t.Error("SweepExpired with the event insert failing: no error")
		}
		var deleted int
		if err := db.QueryRow(st.(*sqlStore).rebind("SELECT COUNT(*) FROM artifact WHERE id = ? AND deleted_at IS NOT NULL"), expired.ID).Scan(&deleted); err != nil || deleted != 0 {
			t.Errorf("swept artifact deleted = %d, %v; want 0", deleted, err)
		}
		if gs, err := st.ListGrants(ctx, expired.ID); err != nil || len(gs) != 1 {
			t.Errorf("swept artifact grants = %d, %v; want 1", len(gs), err)
		}
	})
}

// TestStoreDeleteArtifactScopeGuard: with ScopeRef set, DeleteArtifact
// deletes only an artifact still homed in that scope; otherwise it returns
// ErrNotFound and changes nothing (no deletion, grants kept, no event).
func TestStoreDeleteArtifactScopeGuard(t *testing.T) {
	forEachBackend(t, func(t *testing.T, db *sql.DB, st Store, reopen func() *sql.DB) {
		ctx := context.Background()
		a := seedOwned(t, st, PrincipalKindAgent, "agent-sg")
		if _, err := st.DeleteArtifact(ctx, a.ID, DeleteOptions{Actor: testActor, ScopeRef: "project-2"}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("delete with a stale home: %v; want ErrNotFound", err)
		}
		if _, err := st.GetArtifact(ctx, a.ID); err != nil {
			t.Fatalf("artifact gone after a refused delete: %v", err)
		}
		if gs, err := st.ListGrants(ctx, a.ID); err != nil || len(gs) != 1 {
			t.Errorf("grants after a refused delete = %d, %v; want 1", len(gs), err)
		}
		if evs := eventsOf(t, st, a.ID); len(evs) != 0 {
			t.Errorf("events after a refused delete: %+v", evs)
		}
		if res, err := st.DeleteArtifact(ctx, a.ID, DeleteOptions{Actor: testActor, ScopeRef: "project-1"}); err != nil || res.Grants != 1 {
			t.Fatalf("delete with the current home = %+v, %v", res, err)
		}
		onlyEvent(t, st, a.ID, EventDeleted, testActor)
	})
}

// TestSetOwnerOrphanedWaitsForConcurrentWriter verifies that SetOwnerOrphaned
// waits for a concurrent writer rather than failing immediately with
// SQLITE_BUSY from a DEFERRED read-to-write lock upgrade (ptone/scion#9942).
func TestSetOwnerOrphanedWaitsForConcurrentWriter(t *testing.T) {
	forEachBackend(t, func(t *testing.T, db *sql.DB, st Store, reopen func() *sql.DB) {
		ctx := context.Background()
		a := seedOwned(t, st, PrincipalKindAgent, "agent-busy")

		other := reopen()
		tx, err := other.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin concurrent writer: %v", err)
		}
		if _, err := tx.ExecContext(ctx, st.(*sqlStore).rebind(`UPDATE artifact SET id = id WHERE id = ?`), a.ID); err != nil {
			_ = tx.Rollback()
			t.Fatalf("acquire write lock: %v", err)
		}

		now := time.Now().UTC().Truncate(time.Microsecond)
		done := make(chan error, 1)
		var changed []ArtifactRef
		go func() {
			var err error
			changed, err = st.SetOwnerOrphaned(ctx, Owner{Kind: PrincipalKindAgent, Ref: "agent-busy"}, true, now, 10)
			done <- err
		}()

		// Hold the write lock briefly so SetOwnerOrphaned runs its candidate
		// SELECT and reaches the UPDATE while the lock is held.
		time.Sleep(50 * time.Millisecond)
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit concurrent writer: %v", err)
		}

		if err := <-done; err != nil {
			t.Fatalf("SetOwnerOrphaned under concurrent writer: %v", err)
		}
		if len(changed) != 1 || changed[0].ID != a.ID {
			t.Fatalf("changed = %v, want [%s]", changed, a.ID)
		}
		got, err := st.GetArtifact(ctx, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.OrphanedAt == nil {
			t.Fatalf("artifact %s was not marked orphaned", a.ID)
		}
	})
}

func TestStorePurgeArtifactEvents(t *testing.T) {
	forEachBackend(t, func(t *testing.T, db *sql.DB, st Store, reopen func() *sql.DB) {
		ctx := context.Background()
		ss := st.(*sqlStore)

		now := time.Now().UTC().Truncate(time.Microsecond)
		cutoff := now.Add(-90 * 24 * time.Hour)
		a := seedOwned(t, st, PrincipalKindAgent, "agent-ev-purge")

		insertAt := func(at time.Time, action string) {
			t.Helper()
			if _, err := db.ExecContext(ctx, ss.rebind(`INSERT INTO artifact_event
				(id, artifact_id, at, action, actor_kind, actor_ref, authority, detail)
				VALUES (?, ?, ?, ?, ?, ?, ?, NULL)`),
				uuid.NewString(), a.ID, ss.timeArg(at), action, testActor.Kind, testActor.Ref, testActor.Authority); err != nil {
				t.Fatalf("insert artifact_event: %v", err)
			}
		}

		insertAt(cutoff.Add(-3*time.Hour), EventOrphaned)
		insertAt(cutoff.Add(-2*time.Hour), EventUnorphaned)
		insertAt(cutoff.Add(-1*time.Hour), EventExpirySet)
		insertAt(cutoff, EventExpiryCleared)        // boundary: at == cutoff, preserved
		insertAt(cutoff.Add(time.Hour), EventMoved) // recent: preserved

		if _, err := st.PurgeArtifactEvents(ctx, cutoff, 0); err == nil {
			t.Fatal("PurgeArtifactEvents(limit=0): expected error, got nil")
		}

		// Bounded batch 1 deletes 2 oldest rows.
		n1, err := st.PurgeArtifactEvents(ctx, cutoff, 2)
		if err != nil || n1 != 2 {
			t.Fatalf("PurgeArtifactEvents batch 1 = (%d, %v), want (2, nil)", n1, err)
		}
		// Batch 2 deletes the remaining 1 old row.
		n2, err := st.PurgeArtifactEvents(ctx, cutoff, 2)
		if err != nil || n2 != 1 {
			t.Fatalf("PurgeArtifactEvents batch 2 = (%d, %v), want (1, nil)", n2, err)
		}
		// Batch 3 is a no-op.
		n3, err := st.PurgeArtifactEvents(ctx, cutoff, 2)
		if err != nil || n3 != 0 {
			t.Fatalf("PurgeArtifactEvents batch 3 = (%d, %v), want (0, nil)", n3, err)
		}

		remaining := eventsOf(t, st, a.ID)
		if len(remaining) != 2 {
			t.Fatalf("remaining artifact_event rows = %d, want 2 (%+v)", len(remaining), remaining)
		}
		if remaining[0].Action != EventExpiryCleared || remaining[1].Action != EventMoved {
			t.Fatalf("remaining actions = [%s, %s], want [%s, %s]",
				remaining[0].Action, remaining[1].Action, EventExpiryCleared, EventMoved)
		}
	})
}
