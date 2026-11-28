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
	"database/sql"
	"os"
	"path/filepath"
	"testing"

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
