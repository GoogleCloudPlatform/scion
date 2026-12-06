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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// seedAttachment writes an attachment artifact owned by kind:ref in scope
// (scopeKind, scopeRef), created at created, with one ready file.
func seedAttachment(t *testing.T, st Store, kind, ref, scopeKind, scopeRef string, created time.Time) *Artifact {
	t.Helper()
	a := &Artifact{ID: uuid.NewString(), ScopeKind: scopeKind, ScopeRef: scopeRef, OwnerKind: kind,
		OwnerRef: ref, Title: "shot.png", CreatedAt: created, UpdatedAt: created}
	v := &Version{ID: uuid.NewString(), ArtifactID: a.ID, Seq: 1, Kind: VersionKindAttachment, EntryPath: "shot.png",
		TotalBytes: 3, FileCount: 1, CreatedByKind: kind, CreatedByRef: ref, CreatedAt: created, State: VersionStateReady}
	f := File{VersionID: v.ID, Path: "shot.png", Size: 3, SHA256: sha([]byte(a.ID)), MediaType: "image/png"}
	if err := st.CreatePublished(context.Background(), a, v, []File{f}, nil); err != nil {
		t.Fatal(err)
	}
	return a
}

// seedUpload writes an unsent upload of user ref, created now.
func seedUpload(t *testing.T, st Store, ref string) *Artifact {
	t.Helper()
	return seedAttachment(t, st, PrincipalKindUser, ref, ScopeKindUpload, PrincipalRef(PrincipalKindUser, ref), time.Now())
}

// TestStoreMigratesAttachments: a database at 0008 is upgraded by Init to
// the attachment columns; legacy_attachment_id is unique where set, the
// version source columns accept values, existing rows keep theirs, and
// Init stays idempotent.
func TestStoreMigratesAttachments(t *testing.T) {
	if i := migrationIndex(migrationAttachments); i < 1 || migrations[i-1].name != migrationVersionFailReason {
		t.Fatalf("migration %q is not right after %q", migrationAttachments, migrationVersionFailReason)
	}
	if got := migrationAttachments; got != "0009_attachments" {
		t.Fatalf("migrationAttachments = %q, want 0009_attachments", got)
	}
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
				if m.name == migrationAttachments {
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
			ctx := context.Background()
			// Seed a pre-0009 row directly using the 0008 schema (before
			// source_attachment_id and source_message_id existed on artifact_version).
			existingID := uuid.NewString()
			nowArg := st.timeArg(time.Now().UTC())
			if _, err := db.Exec(st.rebind(`INSERT INTO artifact (id, scope_kind, scope_ref, owner_kind, owner_ref, title, current_seq, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, 1, ?, ?)`),
				existingID, ScopeKindProject, "project-1", PrincipalKindUser, "user-old", "old.md", nowArg, nowArg); err != nil {
				t.Fatalf("seed pre-0009 artifact: %v", err)
			}
			if _, err := db.Exec(st.rebind(`INSERT INTO artifact_version (id, artifact_id, seq, kind, entry_path, total_bytes, file_count, created_at, state)
				VALUES (?, ?, 1, ?, ?, 1, 1, ?, ?)`),
				uuid.NewString(), existingID, VersionKindPublish, "old.md", nowArg, VersionStateReady); err != nil {
				t.Fatalf("seed pre-0009 version: %v", err)
			}
			if err := st.Init(ctx); err != nil {
				t.Fatalf("Init over 0008: %v", err)
			}
			got, err := st.GetArtifact(ctx, existingID)
			if err != nil || got.ScopeKind != ScopeKindProject || got.OwnerRef != "user-old" {
				t.Fatalf("existing row after migration = %+v, %v", got, err)
			}
			a1 := seedUpload(t, st, "user-1")
			a2 := seedUpload(t, st, "user-1")
			if _, err := db.Exec(st.rebind(`UPDATE artifact SET legacy_attachment_id = ? WHERE id = ?`), "legacy-1", a1.ID); err != nil {
				t.Fatalf("set legacy id: %v", err)
			}
			if _, err := db.Exec(st.rebind(`UPDATE artifact SET legacy_attachment_id = ? WHERE id = ?`), "legacy-1", a2.ID); err == nil {
				t.Error("a second row took the same legacy_attachment_id")
			}
			if _, err := db.Exec(st.rebind(`UPDATE artifact_version SET source_attachment_id = ?, source_message_id = ? WHERE artifact_id = ?`),
				a1.ID, "msg-1", a1.ID); err != nil {
				t.Errorf("version source columns: %v", err)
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

// TestStoreBindAttachment: an upload binds to a message for its uploader
// only, once; the row then is in the message scope.
func TestStoreBindAttachment(t *testing.T) {
	forEachBackend(t, func(t *testing.T, _ *sql.DB, st Store, _ func() *sql.DB) {
		ctx := context.Background()
		up := seedUpload(t, st, "user-1")

		if err := st.BindAttachment(ctx, up.ID, PrincipalKindUser, "user-2", "msg-1", "", time.Now()); !errors.Is(err, ErrAttachmentNotOwned) {
			t.Errorf("bind by another user = %v, want ErrAttachmentNotOwned", err)
		}
		if err := st.BindAttachment(ctx, up.ID, PrincipalKindAgent, "user-1", "msg-1", "", time.Now()); !errors.Is(err, ErrAttachmentNotOwned) {
			t.Errorf("bind by a principal of another kind = %v, want ErrAttachmentNotOwned", err)
		}
		got, err := st.GetAttachment(ctx, up.ID)
		if err != nil || got.ScopeKind != ScopeKindUpload {
			t.Fatalf("after refused binds: %+v, %v; want still an upload", got, err)
		}

		if err := st.BindAttachment(ctx, up.ID, PrincipalKindUser, "user-1", "msg-1", "", time.Now()); err != nil {
			t.Fatalf("bind by the uploader: %v", err)
		}
		got, err = st.GetAttachment(ctx, up.ID)
		if err != nil || got.ScopeKind != ScopeKindMessage || got.ScopeRef != "msg-1" || got.OwnerRef != "user-1" {
			t.Fatalf("bound row = %+v, %v; want message:msg-1 owned by user-1", got, err)
		}

		if err := st.BindAttachment(ctx, up.ID, PrincipalKindUser, "user-1", "msg-2", "", time.Now()); !errors.Is(err, ErrAttachmentBound) {
			t.Errorf("second bind = %v, want ErrAttachmentBound", err)
		}
		if got, _ := st.GetAttachment(ctx, up.ID); got == nil || got.ScopeRef != "msg-1" {
			t.Errorf("after the second bind the row is %+v; want still message msg-1", got)
		}

		if err := st.BindAttachment(ctx, uuid.NewString(), PrincipalKindUser, "user-1", "msg-1", "", time.Now()); !errors.Is(err, ErrNotFound) {
			t.Errorf("bind of an unknown id = %v, want ErrNotFound", err)
		}
		project := seedOwned(t, st, PrincipalKindUser, "user-1")
		if err := st.BindAttachment(ctx, project.ID, PrincipalKindUser, "user-1", "msg-1", "", time.Now()); !errors.Is(err, ErrNotFound) {
			t.Errorf("bind of a project artifact = %v, want ErrNotFound", err)
		}
		if got, err := st.GetArtifact(ctx, project.ID); err != nil || got.ScopeKind != ScopeKindProject {
			t.Errorf("project artifact after a bind attempt = %+v, %v", got, err)
		}
	})
}

// TestStoreBindAttachmentConcurrent: two sends of one upload, on separate
// connections, bind it exactly once.
func TestStoreBindAttachmentConcurrent(t *testing.T) {
	forEachBackend(t, func(t *testing.T, db *sql.DB, st Store, reopen func() *sql.DB) {
		ctx := context.Background()
		up := seedUpload(t, st, "user-1")
		driver := "sqlite"
		if st.(*sqlStore).dialect == dialectPostgres {
			driver = "postgres"
		}
		stores := []Store{st, NewStore(reopen(), driver)}
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i := range stores {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				errs[i] = stores[i].BindAttachment(ctx, up.ID, PrincipalKindUser, "user-1", []string{"msg-a", "msg-b"}[i], "", time.Now())
			}(i)
		}
		wg.Wait()
		won := 0
		for _, err := range errs {
			switch {
			case err == nil:
				won++
			case !errors.Is(err, ErrAttachmentBound):
				t.Errorf("losing bind = %v, want ErrAttachmentBound", err)
			}
		}
		if won != 1 {
			t.Fatalf("binds that succeeded = %d (%v), want 1", won, errs)
		}
		got, err := st.GetAttachment(ctx, up.ID)
		if err != nil || got.ScopeKind != ScopeKindMessage || (got.ScopeRef != "msg-a" && got.ScopeRef != "msg-b") {
			t.Errorf("bound row = %+v, %v", got, err)
		}
	})
}

// TestStoreAttachmentRowsHidden: attachment rows are found only by
// GetAttachment (by id or legacy id); GetArtifact, the list candidates and
// share-link resolution never return them.
func TestStoreAttachmentRowsHidden(t *testing.T) {
	forEachBackend(t, func(t *testing.T, db *sql.DB, st Store, _ func() *sql.DB) {
		ctx := context.Background()
		s := st.(*sqlStore)
		up := seedUpload(t, st, "user-1")
		sent := seedAttachment(t, st, PrincipalKindUser, "user-1", ScopeKindMessage, "msg-1", time.Now())
		visible := seedOwned(t, st, PrincipalKindUser, "user-1")

		for _, a := range []*Artifact{up, sent} {
			if _, err := st.GetArtifact(ctx, a.ID); !errors.Is(err, ErrNotFound) {
				t.Errorf("GetArtifact(%s %s) = %v, want ErrNotFound", a.ScopeKind, a.ID, err)
			}
			if got, err := st.GetAttachment(ctx, a.ID); err != nil || got.ID != a.ID {
				t.Errorf("GetAttachment(%s) = %+v, %v", a.ID, got, err)
			}
		}
		if _, err := st.GetAttachment(ctx, visible.ID); !errors.Is(err, ErrNotFound) {
			t.Errorf("GetAttachment of a project artifact = %v, want ErrNotFound", err)
		}
		if _, err := db.Exec(s.rebind(`UPDATE artifact SET legacy_attachment_id = ? WHERE id = ?`), "legacy-7", sent.ID); err != nil {
			t.Fatal(err)
		}
		if got, err := st.GetAttachment(ctx, "legacy-7"); err != nil || got.ID != sent.ID {
			t.Errorf("GetAttachment by legacy id = %+v, %v; want %s", got, err, sent.ID)
		}
		// A legacy id equal to another row's artifact id never shadows that
		// row: the artifact id wins.
		if _, err := db.Exec(s.rebind(`UPDATE artifact SET legacy_attachment_id = ? WHERE id = ?`), up.ID, sent.ID); err != nil {
			t.Fatal(err)
		}
		if got, err := st.GetAttachment(ctx, up.ID); err != nil || got.ID != up.ID {
			t.Errorf("GetAttachment(%s) = %+v, %v; want the row whose artifact id it is", up.ID, got, err)
		}

		rows, err := st.ListCandidates(ctx, CandidateQuery{PrincipalKind: PrincipalKindUser, PrincipalRef: "user-1",
			Limit: 50, Now: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].ID != visible.ID {
			ids := []string{}
			for _, r := range rows {
				ids = append(ids, r.ScopeKind+":"+r.ID)
			}
			t.Errorf("ListCandidates = %v; want only the project artifact %s", ids, visible.ID)
		}

		// A link row written behind the store's back still resolves to
		// nothing.
		exp := time.Now().Add(time.Hour)
		if _, err := db.Exec(s.rebind(`INSERT INTO artifact_grant
			(id, artifact_id, subject_kind, subject_ref, permission, expires_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`),
			uuid.NewString(), sent.ID, SubjectLink, "hash-1", GrantRead, s.timeArg(exp), s.timeArg(time.Now())); err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.ResolveLink(ctx, "hash-1", time.Now()); !errors.Is(err, ErrNotFound) {
			t.Errorf("ResolveLink to an attachment = %v, want ErrNotFound", err)
		}
	})
}

// TestStoreAttachmentRefusals: every store write that would share, version
// or change an attachment refuses with ErrAttachmentNotShareable under the
// lock, and writes nothing.
func TestStoreAttachmentRefusals(t *testing.T) {
	forEachBackend(t, func(t *testing.T, db *sql.DB, st Store, _ func() *sql.DB) {
		ctx := context.Background()
		now := time.Now()
		for _, a := range []*Artifact{
			seedUpload(t, st, "user-1"),
			seedAttachment(t, st, PrincipalKindUser, "user-1", ScopeKindMessage, "msg-1", now),
		} {
			principalGrant := &Grant{ID: uuid.NewString(), ArtifactID: a.ID, SubjectKind: SubjectPrincipal,
				SubjectRef: "user:user-2", Permission: GrantRead, CreatedAt: now}
			if _, err := st.PutGrant(ctx, principalGrant, 10, true, testActor); !errors.Is(err, ErrAttachmentNotShareable) {
				t.Errorf("%s: PutGrant = %v, want ErrAttachmentNotShareable", a.ScopeKind, err)
			}
			review := &Grant{ID: uuid.NewString(), ArtifactID: a.ID, SubjectKind: SubjectPrincipal,
				SubjectRef: "user:user-2", Permission: GrantReview, CreatedAt: now}
			if _, err := st.PutGrant(ctx, review, 10, true, testActor); !errors.Is(err, ErrAttachmentNotShareable) {
				t.Errorf("%s: PutGrant(review) = %v, want ErrAttachmentNotShareable", a.ScopeKind, err)
			}
			exp := now.Add(time.Hour)
			link := &Grant{ID: uuid.NewString(), ArtifactID: a.ID, SubjectKind: SubjectLink, SubjectRef: "hash-" + a.ID,
				Permission: GrantRead, ExpiresAt: &exp, CreatedAt: now}
			if err := st.CreateLink(ctx, link, 10, now, testActor); !errors.Is(err, ErrAttachmentNotShareable) {
				t.Errorf("%s: CreateLink = %v, want ErrAttachmentNotShareable", a.ScopeKind, err)
			}
			v := &Version{ID: uuid.NewString(), ArtifactID: a.ID, Kind: VersionKindPublish, EntryPath: "x.md",
				TotalBytes: 1, FileCount: 1, CreatedAt: now, State: VersionStatePending}
			if err := st.CreateVersion(ctx, v, []File{{VersionID: v.ID, Path: "x.md", Size: 1, SHA256: sha([]byte("x")),
				MediaType: "text/markdown", Pending: true}}, 5); !errors.Is(err, ErrAttachmentNotShareable) {
				t.Errorf("%s: CreateVersion = %v, want ErrAttachmentNotShareable", a.ScopeKind, err)
			}
			if _, err := st.SetExpiry(ctx, a.ID, &exp, testActor); !errors.Is(err, ErrAttachmentNotShareable) {
				t.Errorf("%s: SetExpiry = %v, want ErrAttachmentNotShareable", a.ScopeKind, err)
			}
			home := &Grant{ID: uuid.NewString(), ArtifactID: a.ID, SubjectKind: SubjectScope, SubjectRef: "project-9",
				Permission: GrantRead, CreatedAt: now}
			if _, err := st.UpdateArtifact(ctx, a.ID, ArtifactUpdate{HomeGrant: home, MaxGrants: 10, Actor: testActor}); !errors.Is(err, ErrAttachmentNotShareable) {
				t.Errorf("%s: move = %v, want ErrAttachmentNotShareable", a.ScopeKind, err)
			}
			grants, err := st.ListGrants(ctx, a.ID)
			if err != nil || len(grants) != 0 {
				t.Errorf("%s: grants after refusals = %+v, %v; want none", a.ScopeKind, grants, err)
			}
			if _, err := st.GetVersion(ctx, a.ID, 2); !errors.Is(err, ErrNotFound) {
				t.Errorf("%s: a second version was written (%v)", a.ScopeKind, err)
			}
			got, err := st.GetAttachment(ctx, a.ID)
			if err != nil || got.ExpiresAt != nil || got.ScopeKind != a.ScopeKind || got.ScopeRef != a.ScopeRef {
				t.Errorf("%s: row after refusals = %+v, %v; want unchanged", a.ScopeKind, got, err)
			}
		}
	})
}

// TestStoreRetireAttachments: RetireScope retires the attachments of one
// message, RetireStaleUploads only uploads created before the cutoff, and
// ListLiveScopeRefs pages the live message refs; retired rows count as
// deleted, with their event.
func TestStoreRetireAttachments(t *testing.T) {
	forEachBackend(t, func(t *testing.T, _ *sql.DB, st Store, _ func() *sql.DB) {
		ctx := context.Background()
		now := time.Now()
		m1a := seedAttachment(t, st, PrincipalKindUser, "user-1", ScopeKindMessage, "msg-1", now)
		m1b := seedAttachment(t, st, PrincipalKindUser, "user-1", ScopeKindMessage, "msg-1", now)
		m2 := seedAttachment(t, st, PrincipalKindUser, "user-1", ScopeKindMessage, "msg-2", now.Add(-48*time.Hour))
		oldUpload := seedAttachment(t, st, PrincipalKindUser, "user-1", ScopeKindUpload, "user:user-1", now.Add(-25*time.Hour))
		freshUpload := seedAttachment(t, st, PrincipalKindUser, "user-1", ScopeKindUpload, "user:user-1", now.Add(-time.Hour))
		project := seedOwned(t, st, PrincipalKindUser, "user-1")

		refs, err := st.ListLiveScopeRefs(ctx, ScopeKindMessage, "", 1)
		if err != nil || len(refs) != 1 || refs[0] != "msg-1" {
			t.Fatalf("first page = %v, %v; want [msg-1]", refs, err)
		}
		refs, err = st.ListLiveScopeRefs(ctx, ScopeKindMessage, "msg-1", 10)
		if err != nil || len(refs) != 1 || refs[0] != "msg-2" {
			t.Fatalf("second page = %v, %v; want [msg-2]", refs, err)
		}

		n, err := st.RetireScope(ctx, ScopeKindMessage, "msg-1", &messageGoneActor, 10)
		if err != nil || n != 2 {
			t.Fatalf("RetireScope(msg-1) = %d, %v; want 2", n, err)
		}
		for _, a := range []*Artifact{m1a, m1b} {
			if _, err := st.GetAttachment(ctx, a.ID); !errors.Is(err, ErrNotFound) {
				t.Errorf("retired attachment %s still found (%v)", a.ID, err)
			}
			onlyEvent(t, st, a.ID, EventDeleted, &messageGoneActor)
		}
		if _, err := st.GetAttachment(ctx, m2.ID); err != nil {
			t.Errorf("the attachment of another message was retired: %v", err)
		}
		if n, err := st.RetireScope(ctx, ScopeKindMessage, "msg-1", &messageGoneActor, 10); err != nil || n != 0 {
			t.Errorf("RetireScope again = %d, %v; want 0", n, err)
		}

		n, err = st.RetireStaleUploads(ctx, now.Add(-UploadTTL), 10)
		if err != nil || n != 1 {
			t.Fatalf("RetireStaleUploads = %d, %v; want 1", n, err)
		}
		if _, err := st.GetAttachment(ctx, oldUpload.ID); !errors.Is(err, ErrNotFound) {
			t.Errorf("the old upload was not retired (%v)", err)
		}
		onlyEvent(t, st, oldUpload.ID, EventDeleted, &unsentActor)
		for _, a := range []*Artifact{freshUpload, m2} {
			if _, err := st.GetAttachment(ctx, a.ID); err != nil {
				t.Errorf("%s %s was retired by the upload sweep: %v", a.ScopeKind, a.ID, err)
			}
		}
		if _, err := st.GetArtifact(ctx, project.ID); err != nil {
			t.Errorf("the project artifact was retired: %v", err)
		}
	})
}

// TestStoreListMessageAttachments: the live attachments of each message,
// with their one file; retired ones and uploads are absent.
func TestStoreListMessageAttachments(t *testing.T) {
	forEachBackend(t, func(t *testing.T, _ *sql.DB, st Store, _ func() *sql.DB) {
		ctx := context.Background()
		now := time.Now()
		a := seedAttachment(t, st, PrincipalKindUser, "user-1", ScopeKindMessage, "msg-1", now)
		gone := seedAttachment(t, st, PrincipalKindUser, "user-1", ScopeKindMessage, "msg-2", now)
		seedUpload(t, st, "user-1")
		if _, err := st.RetireScope(ctx, ScopeKindMessage, "msg-2", &messageGoneActor, 10); err != nil {
			t.Fatal(err)
		}
		got, err := st.ListMessageAttachments(ctx, []string{"msg-1", "msg-2", "msg-3"})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || len(got["msg-1"]) != 1 {
			t.Fatalf("ListMessageAttachments = %+v; want one attachment of msg-1 (retired %s)", got, gone.ID)
		}
		row := got["msg-1"][0]
		if row.Artifact.ID != a.ID || row.File.Path != "shot.png" || row.File.MediaType != "image/png" || row.File.Size != 3 ||
			row.File.SHA256 != sha([]byte(a.ID)) {
			t.Errorf("row = %+v", row)
		}
	})
}

// TestStoreReconcilerSkipsAttachments: the owner liveness reconciler never
// counts or marks attachment rows: their message is their custodian.
func TestStoreReconcilerSkipsAttachments(t *testing.T) {
	forEachBackend(t, func(t *testing.T, _ *sql.DB, st Store, _ func() *sql.DB) {
		ctx := context.Background()
		up := seedUpload(t, st, "user-gone")
		sent := seedAttachment(t, st, PrincipalKindUser, "user-gone", ScopeKindMessage, "msg-1", time.Now())
		owners, err := st.ListLiveOwners(ctx, nil, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(owners) != 0 {
			t.Errorf("ListLiveOwners = %+v; want none (attachments only)", owners)
		}
		if n, err := st.CountLiveOwners(ctx, nil); err != nil || n != 0 {
			t.Errorf("CountLiveOwners = %d, %v; want 0", n, err)
		}
		owned := seedOwned(t, st, PrincipalKindUser, "user-gone")
		ids, err := st.SetOwnerOrphaned(ctx, Owner{Kind: PrincipalKindUser, Ref: "user-gone"}, true, time.Now(), 10)
		if err != nil || len(ids) != 1 {
			t.Fatalf("SetOwnerOrphaned = %d, %v; want 1 (the project artifact only)", len(ids), err)
		}
		for _, a := range []*Artifact{up, sent} {
			got, err := st.GetAttachment(ctx, a.ID)
			if err != nil || got.OrphanedAt != nil {
				t.Errorf("attachment %s = %+v, %v; want unmarked", a.ID, got, err)
			}
		}
		if got, err := st.GetArtifact(ctx, owned.ID); err != nil || got.OrphanedAt == nil {
			t.Errorf("project artifact = %+v, %v; want marked", got, err)
		}
	})
}

// migrateTo brings a fresh database to just before the migration named
// stop, recording each applied step in the ledger, as an older binary
// would have left it.
func migrateTo(t *testing.T, db *sql.DB, st *sqlStore, stop string) {
	t.Helper()
	ledger := ledgerSQLite
	if st.dialect == dialectPostgres {
		ledger = ledgerPostgres
	}
	if _, err := db.Exec(ledger); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if m.name == stop {
			return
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
	t.Fatalf("migration %q not found", stop)
}

// TestMigration0010_AddsNullableMessageProject: a database at 0009 migrates
// to message_project_id; rows bound before read NULL, the ledger records
// 0010_attachment_project once, and a second Init changes nothing.
func TestMigration0010_AddsNullableMessageProject(t *testing.T) {
	if i := migrationIndex(migrationAttachmentProject); i < 1 || migrations[i-1].name != migrationAttachments {
		t.Fatalf("migration %q is not right after %q", migrationAttachmentProject, migrationAttachments)
	}
	if got := migrationAttachmentProject; got != "0010_attachment_project" {
		t.Fatalf("migrationAttachmentProject = %q", got)
	}
	for _, b := range testBackends() {
		t.Run(b.name, func(t *testing.T) {
			db, _ := b.open(t)
			st := NewStore(db, b.driver).(*sqlStore)
			migrateTo(t, db, st, migrationAttachmentProject)
			ctx := context.Background()
			// A row bound under 0009: the column does not exist yet.
			old := seedAttachment(t, st, PrincipalKindUser, "user-1", ScopeKindMessage, "msg-old", time.Now())
			if err := st.Init(ctx); err != nil {
				t.Fatalf("Init over 0009: %v", err)
			}
			got, err := st.GetAttachment(ctx, old.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.MessageProjectID != nil {
				t.Errorf("a row bound before 0010 reads %q, want NULL", *got.MessageProjectID)
			}
			rows, err := st.ListMessageAttachments(ctx, []string{"msg-old"})
			if err != nil || len(rows["msg-old"]) != 1 || rows["msg-old"][0].Artifact.MessageProjectID != nil {
				t.Errorf("listed row = %+v, %v; want one row with NULL project", rows, err)
			}
			count := func() int {
				var n int
				if err := db.QueryRow(st.rebind("SELECT COUNT(*) FROM artifact_migrations WHERE name = ?"), migrationAttachmentProject).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			if n := count(); n != 1 {
				t.Errorf("ledger rows for 0010 = %d, want 1", n)
			}
			if err := st.Init(ctx); err != nil {
				t.Errorf("Init again: %v", err)
			}
			if n := count(); n != 1 {
				t.Errorf("ledger rows for 0010 after a second Init = %d, want 1", n)
			}
		})
	}
}

// TestBindAttachment_WritesMessageProject: "" and a project id both round
// trip through the bind, on the single and the list lookup; an unbound
// upload stays NULL.
func TestBindAttachment_WritesMessageProject(t *testing.T) {
	forEachBackend(t, func(t *testing.T, _ *sql.DB, st Store, _ func() *sql.DB) {
		ctx := context.Background()
		for _, project := range []string{"", "project-1"} {
			up := seedUpload(t, st, "user-1")
			msgID := "msg-" + uuid.NewString()
			if err := st.BindAttachment(ctx, up.ID, PrincipalKindUser, "user-1", msgID, project, time.Now()); err != nil {
				t.Fatal(err)
			}
			got, err := st.GetAttachment(ctx, up.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.MessageProjectID == nil || *got.MessageProjectID != project {
				t.Errorf("bound with %q: GetAttachment project = %v", project, got.MessageProjectID)
			}
			rows, err := st.ListMessageAttachments(ctx, []string{msgID})
			if err != nil || len(rows[msgID]) != 1 {
				t.Fatalf("list = %+v, %v", rows, err)
			}
			if p := rows[msgID][0].Artifact.MessageProjectID; p == nil || *p != project {
				t.Errorf("bound with %q: listed project = %v", project, p)
			}
		}
		unbound := seedUpload(t, st, "user-1")
		got, err := st.GetAttachment(ctx, unbound.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.MessageProjectID != nil {
			t.Errorf("an unbound upload reads %q, want NULL", *got.MessageProjectID)
		}
	})
}

// TestBindAttachment_ProjectNotWrittenWithoutBind: a refused bind (not
// owned, already bound) leaves message_project_id as it was.
func TestBindAttachment_ProjectNotWrittenWithoutBind(t *testing.T) {
	forEachBackend(t, func(t *testing.T, _ *sql.DB, st Store, _ func() *sql.DB) {
		ctx := context.Background()
		up := seedUpload(t, st, "user-1")
		if err := st.BindAttachment(ctx, up.ID, PrincipalKindUser, "user-2", "msg-1", "project-x", time.Now()); !errors.Is(err, ErrAttachmentNotOwned) {
			t.Fatalf("bind by another user: %v", err)
		}
		got, err := st.GetAttachment(ctx, up.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.MessageProjectID != nil {
			t.Errorf("a refused bind wrote project %q", *got.MessageProjectID)
		}
		if err := st.BindAttachment(ctx, up.ID, PrincipalKindUser, "user-1", "msg-1", "project-1", time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := st.BindAttachment(ctx, up.ID, PrincipalKindUser, "user-1", "msg-2", "project-2", time.Now()); !errors.Is(err, ErrAttachmentBound) {
			t.Fatalf("second bind: %v", err)
		}
		got, err = st.GetAttachment(ctx, up.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.MessageProjectID == nil || *got.MessageProjectID != "project-1" || got.ScopeRef != "msg-1" {
			t.Errorf("after a refused second bind: scope %q project %v", got.ScopeRef, got.MessageProjectID)
		}
	})
}

// TestMigration0011_DeliveryRedemptions: a database at 0010 migrates to
// the redemption table; a nonce is recorded once, a second record reports
// a repeated use, the sweep deletes old rows, and a second Init is a no-op.
func TestMigration0011_DeliveryRedemptions(t *testing.T) {
	if i := migrationIndex(migrationDeliveryRedemptions); i < 1 || migrations[i-1].name != migrationAttachmentProject {
		t.Fatalf("migration %q is not right after %q", migrationDeliveryRedemptions, migrationAttachmentProject)
	}
	if got := migrationDeliveryRedemptions; got != "0011_delivery_redemptions" {
		t.Fatalf("migrationDeliveryRedemptions = %q", got)
	}
	for _, b := range testBackends() {
		t.Run(b.name, func(t *testing.T) {
			db, _ := b.open(t)
			st := NewStore(db, b.driver).(*sqlStore)
			migrateTo(t, db, st, migrationDeliveryRedemptions)
			ctx := context.Background()
			if err := st.Init(ctx); err != nil {
				t.Fatalf("Init over 0010: %v", err)
			}
			old := time.Now().Add(-48 * time.Hour)
			if first, err := st.RecordDeliveryRedemption(ctx, "nonce-old", old); err != nil || !first {
				t.Fatalf("first record = %v, %v", first, err)
			}
			if first, err := st.RecordDeliveryRedemption(ctx, "nonce-new", time.Now()); err != nil || !first {
				t.Fatalf("first record = %v, %v", first, err)
			}
			if again, err := st.RecordDeliveryRedemption(ctx, "nonce-new", time.Now()); err != nil || again {
				t.Fatalf("second record of one nonce = %v, %v; want false", again, err)
			}
			n, err := st.SweepDeliveryRedemptions(ctx, time.Now().Add(-24*time.Hour))
			if err != nil || n != 1 {
				t.Fatalf("sweep = %d, %v; want 1", n, err)
			}
			if first, err := st.RecordDeliveryRedemption(ctx, "nonce-old", time.Now()); err != nil || !first {
				t.Errorf("a swept nonce records again: %v, %v", first, err)
			}
			if err := st.Init(ctx); err != nil {
				t.Errorf("Init again: %v", err)
			}
		})
	}
}

// TestRecordDeliveryRedemption_HeldRedeemerLoses (K31): one redeemer is
// held immediately before its nonce insert while a second records the same
// nonce; when released, the held one is answered "not first" with no error.
// The conflict is answered by the insert itself, so a check made before the
// insert cannot decide it.
func TestRecordDeliveryRedemption_HeldRedeemerLoses(t *testing.T) {
	type heldKey struct{}
	forEachBackend(t, func(t *testing.T, _ *sql.DB, st Store, _ func() *sql.DB) {
		reached := make(chan struct{})
		release := make(chan struct{})
		redemptionInsertHook = func(ctx context.Context) {
			if ctx.Value(heldKey{}) != nil {
				close(reached)
				<-release
			}
		}
		t.Cleanup(func() { redemptionInsertHook = nil })
		type result struct {
			first bool
			err   error
		}
		held := make(chan result, 1)
		go func() {
			ctx := context.WithValue(context.Background(), heldKey{}, true)
			first, err := st.RecordDeliveryRedemption(ctx, "held-nonce", time.Now())
			held <- result{first, err}
		}()
		<-reached
		first, err := st.RecordDeliveryRedemption(context.Background(), "held-nonce", time.Now())
		if err != nil || !first {
			close(release)
			t.Fatalf("second redeemer: first=%v err=%v, want the first use", first, err)
		}
		close(release)
		got := <-held
		if got.err != nil {
			t.Fatalf("held redeemer: %v (a repeated nonce is a normal answer, never an error)", got.err)
		}
		if got.first {
			t.Fatal("held redeemer was answered as the first use after the nonce was recorded")
		}
	})
}

// TestRecordDeliveryRedemption_Concurrent: concurrent records of one
// nonce, released together: exactly one is a first use, and none is an
// error (the conflict is answered by the insert itself).
func TestRecordDeliveryRedemption_Concurrent(t *testing.T) {
	forEachBackend(t, func(t *testing.T, _ *sql.DB, st Store, _ func() *sql.DB) {
		ctx := context.Background()
		var wg sync.WaitGroup
		results := make([]bool, 8)
		errs := make([]error, 8)
		start := make(chan struct{})
		for i := range results {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				results[i], errs[i] = st.RecordDeliveryRedemption(ctx, "shared-nonce", time.Now())
			}(i)
		}
		close(start)
		wg.Wait()
		firsts := 0
		for i := range results {
			if errs[i] != nil {
				t.Fatalf("record %d: %v (a repeated nonce is a normal answer, never an error)", i, errs[i])
			}
			if results[i] {
				firsts++
			}
		}
		if firsts != 1 {
			t.Fatalf("first uses = %d, want exactly 1", firsts)
		}
	})
}

// TestMigration0017_SourceAttachmentIndex: a database at 0016 migrates to
// 0017_source_attachment_index, creates idx_artifact_version_source_attachment,
// records the ledger row once, and a second Init is a no-op.
func TestMigration0017_SourceAttachmentIndex(t *testing.T) {
	if i := migrationIndex(migrationSourceAttachmentIndex); i < 1 || migrations[i-1].name != migrationReviewRequests {
		t.Fatalf("migration %q is not right after %q", migrationSourceAttachmentIndex, migrationReviewRequests)
	}
	if got := migrationSourceAttachmentIndex; got != "0017_source_attachment_index" {
		t.Fatalf("migrationSourceAttachmentIndex = %q", got)
	}
	for _, b := range testBackends() {
		t.Run(b.name, func(t *testing.T) {
			db, _ := b.open(t)
			st := NewStore(db, b.driver).(*sqlStore)
			migrateTo(t, db, st, migrationSourceAttachmentIndex)
			ctx := context.Background()
			if err := st.Init(ctx); err != nil {
				t.Fatalf("Init over 0016: %v", err)
			}
			var idxCount int
			if st.dialect == dialectPostgres {
				if err := db.QueryRow(`SELECT COUNT(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'idx_artifact_version_source_attachment'`).Scan(&idxCount); err != nil {
					t.Fatalf("check pg_indexes: %v", err)
				}
			} else {
				if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_artifact_version_source_attachment'`).Scan(&idxCount); err != nil {
					t.Fatalf("check sqlite_master: %v", err)
				}
			}
			if idxCount != 1 {
				t.Fatalf("idx_artifact_version_source_attachment count = %d, want 1", idxCount)
			}
			count := func() int {
				var n int
				if err := db.QueryRow(st.rebind("SELECT COUNT(*) FROM artifact_migrations WHERE name = ?"), migrationSourceAttachmentIndex).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			if n := count(); n != 1 {
				t.Errorf("ledger rows for 0017 = %d, want 1", n)
			}
			if err := st.Init(ctx); err != nil {
				t.Errorf("Init again: %v", err)
			}
			if n := count(); n != 1 {
				t.Errorf("ledger rows for 0017 after a second Init = %d, want 1", n)
			}
		})
	}
}

// TestStoreListArtifactsBySourceAttachments verifies reverse lookup across
// both SQLite and Postgres: distinct live artifacts ordered by created_at DESC,
// deleted artifacts excluded, multiple versions referencing the same attachment
// deduplicated, and batch lookup across multiple attachment IDs.
func TestStoreListArtifactsBySourceAttachments(t *testing.T) {
	forEachBackend(t, func(t *testing.T, _ *sql.DB, st Store, _ func() *sql.DB) {
		ctx := context.Background()
		att1 := uuid.NewString()
		att2 := uuid.NewString()
		attUnused := uuid.NewString()
		t0 := time.Now().UTC().Truncate(time.Microsecond)

		seedPublishedFrom := func(srcAttID string, createdAt time.Time, title string) *Artifact {
			t.Helper()
			artID := uuid.NewString()
			verID := uuid.NewString()
			a := &Artifact{
				ID:         artID,
				ScopeKind:  ScopeKindProject,
				ScopeRef:   "proj-1",
				OwnerKind:  PrincipalKindUser,
				OwnerRef:   "user-1",
				Title:      title,
				CurrentSeq: 1,
				CreatedAt:  createdAt,
				UpdatedAt:  createdAt,
			}
			v := &Version{
				ID:                 verID,
				ArtifactID:         artID,
				Seq:                1,
				Kind:               VersionKindPublish,
				EntryPath:          "file.txt",
				TotalBytes:         4,
				FileCount:          1,
				CreatedByKind:      PrincipalKindUser,
				CreatedByRef:       "user-1",
				CreatedAt:          createdAt,
				State:              VersionStateReady,
				SourceAttachmentID: srcAttID,
			}
			files := []File{{VersionID: verID, Path: "file.txt", Size: 4, SHA256: strings.Repeat("a", 64), MediaType: "text/plain"}}
			if err := st.CreatePublished(ctx, a, v, files, nil); err != nil {
				t.Fatalf("CreatePublished %s: %v", title, err)
			}
			return a
		}

		// Empty input returns empty map without error.
		empty, err := st.ListArtifactsBySourceAttachments(ctx, nil)
		if err != nil || len(empty) != 0 {
			t.Fatalf("empty input = %+v, %v; want empty map", empty, err)
		}

		older := seedPublishedFrom(att1, t0.Add(-2*time.Minute), "older")
		newer := seedPublishedFrom(att1, t0.Add(-1*time.Minute), "newer")
		deleted := seedPublishedFrom(att1, t0, "deleted")
		otherAtt := seedPublishedFrom(att2, t0.Add(-30*time.Second), "other")

		// Append a second version of `older` referencing the same att1: `older`
		// must still appear only once (distinct).
		v2ID := uuid.NewString()
		v2 := &Version{
			ID:                 v2ID,
			ArtifactID:         older.ID,
			Seq:                2,
			Kind:               VersionKindPublish,
			EntryPath:          "file.txt",
			TotalBytes:         4,
			FileCount:          1,
			CreatedByKind:      PrincipalKindUser,
			CreatedByRef:       "user-1",
			CreatedAt:          t0.Add(time.Minute),
			State:              VersionStateReady,
			SourceAttachmentID: att1,
		}
		if _, err := st.AppendPublishedVersion(ctx, v2, []File{{VersionID: v2ID, Path: "file.txt", Size: 4, SHA256: strings.Repeat("b", 64), MediaType: "text/plain"}}); err != nil {
			t.Fatalf("AppendPublishedVersion: %v", err)
		}

		// Soft-delete `deleted`: must not appear in results.
		actor := Actor{Kind: PrincipalKindUser, Ref: "user-1", Authority: AuthorityOwner}
		if _, err := st.DeleteArtifact(ctx, deleted.ID, DeleteOptions{Actor: &actor}); err != nil {
			t.Fatalf("DeleteArtifact: %v", err)
		}

		// Batch query with duplicate att1 and unused attUnused.
		got, err := st.ListArtifactsBySourceAttachments(ctx, []string{att1, att1, att2, attUnused, ""})
		if err != nil {
			t.Fatalf("ListArtifactsBySourceAttachments: %v", err)
		}
		if _, hasUnused := got[attUnused]; hasUnused {
			t.Errorf("unused attachment should be absent from result map")
		}
		got1 := got[att1]
		if len(got1) != 2 {
			t.Fatalf("att1 artifacts = %d, want 2 (newer, older)", len(got1))
		}
		if got1[0].ID != newer.ID || got1[1].ID != older.ID {
			t.Errorf("att1 order = [%s, %s], want [%s, %s] (created_at DESC)", got1[0].ID, got1[1].ID, newer.ID, older.ID)
		}
		got2 := got[att2]
		if len(got2) != 1 || got2[0].ID != otherAtt.ID {
			t.Errorf("att2 artifacts = %+v, want [%s]", got2, otherAtt.ID)
		}
	})
}

func TestStoreBackfillMessageAttachment(t *testing.T) {
	forEachBackend(t, func(t *testing.T, _ *sql.DB, st Store, _ func() *sql.DB) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Microsecond)
		legacyID := uuid.NewString()
		msg1 := "msg-backfill-1"
		msg2 := "msg-backfill-2"
		proj := "proj-1"
		digest := strings.Repeat("a", 64)

		art1ID := BackfillAttachmentArtifactID(legacyID, msg1)
		art2ID := BackfillAttachmentArtifactID(legacyID, msg2)

		exists, err := st.HasBackfilledAttachment(ctx, art1ID)
		if err != nil || exists {
			t.Fatalf("before backfill: exists=%v, err=%v; want false, nil", exists, err)
		}

		makeRow := func(artID, msgID, legacyCol string) (*Artifact, *Version, File) {
			vID := uuid.NewString()
			p := proj
			return &Artifact{
					ID: artID, ScopeKind: ScopeKindMessage, ScopeRef: msgID,
					OwnerKind: PrincipalKindUser, OwnerRef: "user-1", Title: "doc.txt",
					CurrentSeq: 1, CreatedAt: now, UpdatedAt: now,
					MessageProjectID: &p, LegacyAttachmentID: legacyCol,
				}, &Version{
					ID: vID, ArtifactID: artID, Seq: 1, Kind: VersionKindAttachment,
					EntryPath: "doc.txt", TotalBytes: 5, FileCount: 1,
					CreatedByKind: PrincipalKindUser, CreatedByRef: "user-1",
					CreatedAt: now, State: VersionStateReady,
				}, File{
					VersionID: vID, Path: "doc.txt", Size: 5, SHA256: digest, MediaType: "text/plain",
				}
		}

		a1, v1, f1 := makeRow(art1ID, msg1, legacyID)
		created, err := st.BackfillMessageAttachment(ctx, a1, v1, f1)
		if err != nil || !created {
			t.Fatalf("first backfill = (%v, %v); want (true, nil)", created, err)
		}

		// Idempotent second call creates nothing.
		a1Dup, v1Dup, f1Dup := makeRow(art1ID, msg1, legacyID)
		created, err = st.BackfillMessageAttachment(ctx, a1Dup, v1Dup, f1Dup)
		if err != nil || created {
			t.Fatalf("second backfill = (%v, %v); want (false, nil)", created, err)
		}

		// Resolves by both artifact ID and legacy_attachment_id.
		byArtID, err := st.GetAttachment(ctx, art1ID)
		if err != nil || byArtID.ID != art1ID || byArtID.ScopeRef != msg1 {
			t.Fatalf("GetAttachment(art1ID) = %+v, %v", byArtID, err)
		}
		if byArtID.MessageProjectID == nil || *byArtID.MessageProjectID != proj {
			t.Fatalf("MessageProjectID = %v, want %q", byArtID.MessageProjectID, proj)
		}
		byLegacy, err := st.GetAttachment(ctx, legacyID)
		if err != nil || byLegacy.ID != art1ID {
			t.Fatalf("GetAttachment(legacyID) = %+v, %v; want %s", byLegacy, err, art1ID)
		}

		// Multi-linked second message (legacyCol = "") succeeds with its own deterministic ID.
		a2, v2, f2 := makeRow(art2ID, msg2, "")
		created, err = st.BackfillMessageAttachment(ctx, a2, v2, f2)
		if err != nil || !created {
			t.Fatalf("second linked message backfill = (%v, %v); want (true, nil)", created, err)
		}
		listed, err := st.ListMessageAttachments(ctx, []string{msg1, msg2})
		if err != nil {
			t.Fatalf("ListMessageAttachments: %v", err)
		}
		if len(listed[msg1]) != 1 || listed[msg1][0].Artifact.LegacyAttachmentID != legacyID {
			t.Fatalf("msg1 attachments = %+v", listed[msg1])
		}
		if len(listed[msg2]) != 1 || listed[msg2][0].Artifact.ID != art2ID {
			t.Fatalf("msg2 attachments = %+v", listed[msg2])
		}

		// Soft-deleting art1 must still count as already backfilled (no resurrection).
		if _, err := st.RetireScope(ctx, ScopeKindMessage, msg1, &messageGoneActor, 10); err != nil {
			t.Fatalf("RetireScope: %v", err)
		}
		exists, err = st.HasBackfilledAttachment(ctx, art1ID)
		if err != nil || !exists {
			t.Fatalf("after soft-delete: exists=%v, err=%v; want true, nil", exists, err)
		}
		a1Resurrect, v1Resurrect, f1Resurrect := makeRow(art1ID, msg1, legacyID)
		created, err = st.BackfillMessageAttachment(ctx, a1Resurrect, v1Resurrect, f1Resurrect)
		if err != nil || created {
			t.Fatalf("backfill after soft-delete = (%v, %v); want (false, nil)", created, err)
		}
	})
}

func TestStoreBackfillMessageAttachment_LegacyIDClaimedByRetiredRow(t *testing.T) {
	forEachBackend(t, func(t *testing.T, _ *sql.DB, st Store, _ func() *sql.DB) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Microsecond)
		legacyID := uuid.NewString()
		msg1 := "msg-multi-1"
		msg2 := "msg-multi-2"
		proj := "proj-1"
		digest := strings.Repeat("b", 64)

		art1ID := BackfillAttachmentArtifactID(legacyID, msg1)
		art2ID := BackfillAttachmentArtifactID(legacyID, msg2)

		makeRow := func(artID, msgID, legacyCol string) (*Artifact, *Version, File) {
			vID := uuid.NewString()
			p := proj
			return &Artifact{
					ID: artID, ScopeKind: ScopeKindMessage, ScopeRef: msgID,
					OwnerKind: PrincipalKindUser, OwnerRef: "user-1", Title: "doc.txt",
					CurrentSeq: 1, CreatedAt: now, UpdatedAt: now,
					MessageProjectID: &p, LegacyAttachmentID: legacyCol,
				}, &Version{
					ID: vID, ArtifactID: artID, Seq: 1, Kind: VersionKindAttachment,
					EntryPath: "doc.txt", TotalBytes: 5, FileCount: 1,
					CreatedByKind: PrincipalKindUser, CreatedByRef: "user-1",
					CreatedAt: now, State: VersionStateReady,
				}, File{
					VersionID: vID, Path: "doc.txt", Size: 5, SHA256: digest, MediaType: "text/plain",
				}
		}

		// Pass 1 backfills msg1 with legacy_attachment_id = legacyID, then stops before msg2.
		a1, v1, f1 := makeRow(art1ID, msg1, legacyID)
		created, err := st.BackfillMessageAttachment(ctx, a1, v1, f1)
		if err != nil || !created {
			t.Fatalf("backfill msg1 = (%v, %v); want (true, nil)", created, err)
		}

		// Before resume, msg1 is soft-deleted and retired (retaining legacy_attachment_id on the soft-deleted row).
		if _, err := st.RetireScope(ctx, ScopeKindMessage, msg1, &messageGoneActor, 10); err != nil {
			t.Fatalf("RetireScope(msg1): %v", err)
		}

		// On resume, msg2 is promoted to first live message and requests legacy_attachment_id = legacyID.
		// HasBackfilledAttachment(art2ID) must report false even though retired art1 holds legacyID,
		// and BackfillMessageAttachment must still insert art2ID (with legacy_attachment_id = NULL).
		exists, err := st.HasBackfilledAttachment(ctx, art2ID)
		if err != nil || exists {
			t.Fatalf("HasBackfilledAttachment(art2ID) = (%v, %v); want (false, nil)", exists, err)
		}
		a2, v2, f2 := makeRow(art2ID, msg2, legacyID)
		created, err = st.BackfillMessageAttachment(ctx, a2, v2, f2)
		if err != nil || !created {
			t.Fatalf("backfill msg2 after msg1 retired = (%v, %v); want (true, nil)", created, err)
		}
		if a2.LegacyAttachmentID != "" {
			t.Errorf("a2.LegacyAttachmentID = %q, want empty (claimed by retired art1)", a2.LegacyAttachmentID)
		}
		got2, err := st.GetAttachment(ctx, art2ID)
		if err != nil || got2.ID != art2ID || got2.ScopeRef != msg2 {
			t.Fatalf("GetAttachment(art2ID) = %+v, %v", got2, err)
		}
		// Subsequent backfill of art2ID is a no-op.
		a2Dup, v2Dup, f2Dup := makeRow(art2ID, msg2, legacyID)
		created, err = st.BackfillMessageAttachment(ctx, a2Dup, v2Dup, f2Dup)
		if err != nil || created {
			t.Fatalf("second backfill msg2 = (%v, %v); want (false, nil)", created, err)
		}
	})
}

func TestNormalizeBackfillAttachmentName(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: "report.txt", want: "report.txt"},
		{in: ".gitignore", want: "gitignore"},
		{in: "..hidden", want: "hidden"},
		{in: "../etc/passwd", want: "passwd"},
		{in: `..\..\secret.txt`, want: "secret.txt"},
		{in: "..", want: defaultBackfillAttachmentName},
		{in: ".", want: defaultBackfillAttachmentName},
		{in: "", want: defaultBackfillAttachmentName},
		{in: "_remote", want: defaultBackfillAttachmentName},
		{in: "bad\x00name.txt", want: "badname.txt"},
	}
	for _, tc := range cases {
		got := NormalizeBackfillAttachmentName(tc.in)
		if got != tc.want {
			t.Errorf("NormalizeBackfillAttachmentName(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if clean, err := cleanFilePath(got); err != nil || clean != got || strings.Contains(clean, "/") || isReservedPath(clean) {
			t.Errorf("NormalizeBackfillAttachmentName(%q) = %q failed cleanFilePath check: %v", tc.in, got, err)
		}
	}
}
