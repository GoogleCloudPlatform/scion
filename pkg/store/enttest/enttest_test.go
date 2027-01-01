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

package enttest

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/google/uuid"
)

func TestNewClient_ForwardsEntOptions(t *testing.T) {
	var captured []string
	client := NewClient(t,
		ent.Log(func(args ...any) { captured = append(captured, fmt.Sprint(args...)) }),
		ent.Debug(),
	)

	// Reset anything logged during schema migration so the assertion proves
	// query-time SQL capture works with forwarded ent.Log/ent.Debug options.
	captured = nil

	if _, err := client.User.Query().Count(context.Background()); err != nil {
		t.Fatalf("count users: %v", err)
	}

	var sawSelect bool
	for _, line := range captured {
		if strings.Contains(line, "SELECT") && strings.Contains(line, "users") {
			sawSelect = true
			break
		}
	}
	if !sawSelect {
		t.Fatalf("expected ent.Debug/ent.Log options to capture SELECT on users; got %d log lines: %v", len(captured), captured)
	}
}

func TestNewClient_SameTIsolatesSimultaneousClients(t *testing.T) {
	ctx := context.Background()

	clientA := NewClient(t)
	clientB := NewClient(t)

	sentinelID := uuid.New()
	const sharedSlug = "enttest-same-t-shared-slug"

	if _, err := clientA.Project.Create().
		SetID(sentinelID).
		SetName("sentinel-A").
		SetSlug(sharedSlug).
		Save(ctx); err != nil {
		t.Fatalf("clientA create sentinel project: %v", err)
	}

	if _, err := clientB.Project.Get(ctx, sentinelID); !ent.IsNotFound(err) {
		t.Fatalf("expected clientB not to see clientA sentinel project, got err=%v", err)
	}

	if _, err := clientB.Project.Create().
		SetID(uuid.New()).
		SetName("sentinel-B").
		SetSlug(sharedSlug).
		Save(ctx); err != nil {
		t.Fatalf("clientB create project with identical unique slug %q: %v", sharedSlug, err)
	}
}

func TestNewSQLiteClientWithRawDB_PairedVisibilityAndSiblingIsolation(t *testing.T) {
	ctx := context.Background()

	clientA, rawA := NewSQLiteClientWithRawDB(t)
	clientB := NewClient(t)

	if entSQLDB := entc.SQLDB(clientA.Driver()); entSQLDB == nil {
		t.Fatalf("expected non-nil entc.SQLDB(clientA.Driver())")
	} else if rawA == entSQLDB {
		t.Fatalf("expected paired raw *sql.DB to be a distinct handle from clientA's entc.SQLDB")
	}

	const sharedSlug = "enttest-paired-shared-slug"
	idA := uuid.New()
	idB := uuid.New()

	if _, err := clientA.Project.Create().
		SetID(idA).
		SetName("before-A").
		SetSlug(sharedSlug).
		Save(ctx); err != nil {
		t.Fatalf("clientA create project: %v", err)
	}
	if _, err := clientB.Project.Create().
		SetID(idB).
		SetName("before-B").
		SetSlug(sharedSlug).
		Save(ctx); err != nil {
		t.Fatalf("clientB create project: %v", err)
	}

	res, err := rawA.ExecContext(ctx, "UPDATE projects SET name = ? WHERE slug = ?", "after-raw-A", sharedSlug)
	if err != nil {
		t.Fatalf("rawA update project: %v", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		t.Fatalf("rawA rows affected: %v", err)
	}
	if affected != 1 {
		t.Fatalf("rawA update affected %d rows, want 1", affected)
	}

	gotA, err := clientA.Project.Get(ctx, idA)
	if err != nil {
		t.Fatalf("clientA get updated project: %v", err)
	}
	if gotA.Name != "after-raw-A" {
		t.Fatalf("clientA name = %q, want %q", gotA.Name, "after-raw-A")
	}

	gotB, err := clientB.Project.Get(ctx, idB)
	if err != nil {
		t.Fatalf("clientB get sibling project: %v", err)
	}
	if gotB.Name != "before-B" {
		t.Fatalf("sibling clientB name = %q, want untouched %q", gotB.Name, "before-B")
	}
}
