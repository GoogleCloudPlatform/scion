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

package shipper

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"

	_ "modernc.org/sqlite" // Pure-Go SQLite driver ("sqlite")
)

const sqliteSnapshotBusyTimeoutMS = 5000

// VacuumSQLiteSnapshot opens srcPath read-only with modernc.org/sqlite
// (mode=ro, busy_timeout) and executes VACUUM INTO dstPath to produce a
// consistent, standalone point-in-time SQLite database file.
//
// Security invariant: root (euid == 0) must never parse agent-writable SQLite
// databases in-process. When invoked as root, VacuumSQLiteSnapshot fails closed
// with ErrRootSQLiteRefused; root callers must inject a privilege-dropped
// SnapshotProducer (for example via sciontool's dropped-UID internal subcommand).
func VacuumSQLiteSnapshot(ctx context.Context, srcPath, dstPath string) error {
	if isRootUser() {
		return ErrRootSQLiteRefused
	}
	return vacuumSQLiteSnapshotUnchecked(ctx, srcPath, dstPath)
}

// VacuumSQLiteSnapshotInCurrentProcess opens srcPath read-only and executes
// VACUUM INTO dstPath in the current process without an euid == 0 check.
// Intended ONLY for the already-privilege-dropped child process (such as
// `sciontool internal vacuum-sqlite`) or non-root callers.
func VacuumSQLiteSnapshotInCurrentProcess(ctx context.Context, srcPath, dstPath string) error {
	return vacuumSQLiteSnapshotUnchecked(ctx, srcPath, dstPath)
}

func vacuumSQLiteSnapshotUnchecked(ctx context.Context, srcPath, dstPath string) error {
	if strings.TrimSpace(srcPath) == "" || strings.TrimSpace(dstPath) == "" {
		return errors.New("shipper: srcPath and dstPath are required for SQLite snapshot")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	dsn := sqliteReadOnlyDSN(srcPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open sqlite source %s: %w", srcPath, err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)

	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", dstPath); err != nil {
		_ = os.Remove(dstPath)
		return fmt.Errorf("sqlite VACUUM INTO: %w", err)
	}
	return nil
}

func sqliteReadOnlyDSN(srcPath string) string {
	escaped := strings.NewReplacer(
		"%", "%25",
		"?", "%3F",
		"#", "%23",
	).Replace(srcPath)
	return fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(%d)",
		escaped, sqliteSnapshotBusyTimeoutMS)
}
