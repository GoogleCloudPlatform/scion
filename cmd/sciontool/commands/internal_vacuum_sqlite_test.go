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

package commands

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/shipper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

func TestInternalVacuumSQLiteCmd(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("internal vacuum-sqlite refuses to run as root by design")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.db")
	dst := filepath.Join(dir, "dst.db")

	db, err := sql.Open("sqlite", src)
	require.NoError(t, err)
	_, err = db.Exec(`PRAGMA journal_mode=WAL; CREATE TABLE t (v TEXT); INSERT INTO t VALUES ('ok');`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	cmd := newInternalVacuumSQLiteCmd()
	cmd.SetArgs([]string{"--src", src, "--dst", dst})
	require.NoError(t, cmd.Execute())

	outDB, err := sql.Open("sqlite", dst)
	require.NoError(t, err)
	defer func() { _ = outDB.Close() }()
	var got string
	require.NoError(t, outDB.QueryRow(`SELECT v FROM t`).Scan(&got))
	require.Equal(t, "ok", got)
}

func TestInternalVacuumSQLiteCmd_AllowTables(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("internal vacuum-sqlite refuses to run as root by design")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "opencode.db")
	dst := filepath.Join(dir, "filtered.db")

	const credCanary = "CANARY_INTERNAL_CMD_CRED_887766"
	db, err := sql.Open("sqlite", src)
	require.NoError(t, err)
	_, err = db.Exec(`
		PRAGMA journal_mode = WAL;
		CREATE TABLE project (id TEXT PRIMARY KEY, name TEXT);
		CREATE TABLE session_v2 (id TEXT PRIMARY KEY, title TEXT);
		CREATE TABLE credential (provider TEXT PRIMARY KEY, token TEXT);
		INSERT INTO project VALUES ('p1', 'scion');
		INSERT INTO session_v2 VALUES ('s1', 'hello');
		INSERT INTO credential VALUES ('anthropic', '` + credCanary + `');
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	// 1. --allow-tables copies only allowlisted tables with zero credential canary bytes.
	cmd := newInternalVacuumSQLiteCmd()
	cmd.SetArgs([]string{
		"--src", src,
		"--dst", dst,
		"--allow-tables", "project,session_v2,session_message,session_part",
	})
	require.NoError(t, cmd.Execute())

	outDB, err := sql.Open("sqlite", dst)
	require.NoError(t, err)
	var title string
	require.NoError(t, outDB.QueryRow(`SELECT title FROM session_v2 WHERE id = 's1'`).Scan(&title))
	assert.Equal(t, "hello", title)
	var credTbl int
	require.NoError(t, outDB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'credential'`).Scan(&credTbl))
	assert.Equal(t, 0, credTbl)
	require.NoError(t, outDB.Close())

	rawBytes, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.False(t, bytes.Contains(rawBytes, []byte(credCanary)), "credential canary leaked into --allow-tables output")

	// 2. Zero matching allowlisted tables returns ErrSnapshotNoAllowlistedTables and removes dst.
	emptySrc := filepath.Join(dir, "creds-only.db")
	emptyDst := filepath.Join(dir, "empty-dst.db")
	edb, err := sql.Open("sqlite", emptySrc)
	require.NoError(t, err)
	_, err = edb.Exec(`CREATE TABLE credential (provider TEXT PRIMARY KEY, token TEXT); INSERT INTO credential VALUES ('p', 'secret');`)
	require.NoError(t, err)
	require.NoError(t, edb.Close())

	emptyCmd := newInternalVacuumSQLiteCmd()
	emptyCmd.SetArgs([]string{
		"--src", emptySrc,
		"--dst", emptyDst,
		"--allow-tables", "project,session_v2",
	})
	err = emptyCmd.Execute()
	require.ErrorIs(t, err, shipper.ErrSnapshotNoAllowlistedTables)
	_, statErr := os.Lstat(emptyDst)
	assert.True(t, os.IsNotExist(statErr), "empty-match dst file must be cleaned up")

	// 3. Invalid table name in --allow-tables fails closed.
	badCmd := newInternalVacuumSQLiteCmd()
	badCmd.SetArgs([]string{
		"--src", src,
		"--dst", filepath.Join(dir, "bad-dst.db"),
		"--allow-tables", strings.Join([]string{"project", "sqlite_master"}, ","),
	})
	require.Error(t, badCmd.Execute())
}
