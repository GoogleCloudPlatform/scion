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

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMaintenanceDBOverride(t *testing.T) {
	tests := []struct {
		name       string
		dsn        string
		wantDriver string
		wantURL    string
		wantErr    bool
	}{
		{
			name:       "empty leaves config unchanged",
			dsn:        "",
			wantDriver: "sqlite",
			wantURL:    "/tmp/default.db",
		},
		{
			name:       "postgres url",
			dsn:        "postgres://scion:secret@db.internal:5432/scion?sslmode=disable",
			wantDriver: "postgres",
			wantURL:    "postgres://scion:secret@db.internal:5432/scion?sslmode=disable",
		},
		{
			name:       "postgresql url",
			dsn:        "postgresql://scion:secret@db.internal:5432/scion",
			wantDriver: "postgres",
			wantURL:    "postgresql://scion:secret@db.internal:5432/scion",
		},
		{
			name:       "postgres keyword value",
			dsn:        "host=127.0.0.1 port=5432 user=scion dbname=scion sslmode=disable",
			wantDriver: "postgres",
			wantURL:    "host=127.0.0.1 port=5432 user=scion dbname=scion sslmode=disable",
		},
		{
			name:       "postgres keyword value without host",
			dsn:        "dbname=scion user=scion",
			wantDriver: "postgres",
			wantURL:    "dbname=scion user=scion",
		},
		{
			name:       "sqlite file path",
			dsn:        "/tmp/custom.db",
			wantDriver: "sqlite",
			wantURL:    "/tmp/custom.db",
		},
		{
			name:       "sqlite file uri",
			dsn:        "file:/tmp/custom.db?cache=shared",
			wantDriver: "sqlite",
			wantURL:    "file:/tmp/custom.db?cache=shared",
		},
		{
			name:       "unsupported scheme fails without mutating config",
			dsn:        "mysql://scion:secret@db.internal/scion",
			wantDriver: "sqlite",
			wantURL:    "/tmp/default.db",
			wantErr:    true,
		},
		{
			name:       "unrecognized kv fails without mutating config",
			dsn:        "foo=bar baz=qux",
			wantDriver: "sqlite",
			wantURL:    "/tmp/default.db",
			wantErr:    true,
		},
		{
			name:       "whitespace only fails without mutating config",
			dsn:        "   ",
			wantDriver: "sqlite",
			wantURL:    "/tmp/default.db",
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.GlobalConfig{}
			cfg.Database.Driver = "sqlite"
			cfg.Database.URL = "/tmp/default.db"

			err := maintenanceDBOverride(cfg, tt.dsn)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantDriver, cfg.Database.Driver)
			assert.Equal(t, tt.wantURL, cfg.Database.URL)
		})
	}
}

// TestMaintenanceStoreOpeners_PostgresAndInvalidDSNs verifies that both
// `scion server backfill` (openBackfillStore) and `scion server migrate-dm-keys`
// (openDMMigrationStore) recognize URL and keyword/value PostgreSQL DSNs
// without creating a local SQLite file, and reject invalid DSNs clearly.
func TestMaintenanceStoreOpeners_PostgresAndInvalidDSNs(t *testing.T) {
	const secret = "s3cr3t-pw-91"

	openers := []struct {
		name string
		db   *string
		open func(context.Context) (*entadapter.CompositeStore, error)
	}{
		{
			name: "server backfill",
			db:   &backfillDB,
			open: func(ctx context.Context) (*entadapter.CompositeStore, error) {
				return openBackfillStore(ctx)
			},
		},
		{
			name: "server migrate-dm-keys",
			db:   &dmMigrationDB,
			open: openDMMigrationStore,
		},
	}

	cases := []struct {
		name          string
		dsn           string
		wantErrSubstr string
	}{
		{
			name:          "postgres url form",
			dsn:           "postgres://scion:" + secret + "@127.0.0.1:1/scion?connect_timeout=1&sslmode=disable",
			wantErrSubstr: "running migrations",
		},
		{
			name:          "postgres keyword/value form",
			dsn:           "host=127.0.0.1 port=1 user=scion password=" + secret + " dbname=scion connect_timeout=1 sslmode=disable",
			wantErrSubstr: "running migrations",
		},
		{
			name:          "unsupported url scheme",
			dsn:           "mysql://scion:" + secret + "@127.0.0.1:3306/scion",
			wantErrSubstr: "invalid --db value",
		},
		{
			name:          "unrecognized keyword/value",
			dsn:           "foo=bar baz=" + secret,
			wantErrSubstr: "invalid --db value",
		},
		{
			name:          "malformed keyword/value",
			dsn:           "host=127.0.0.1 password='" + secret + " unterminated",
			wantErrSubstr: "invalid --db value",
		},
	}

	for _, o := range openers {
		t.Run(o.name, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					workDir := t.TempDir()
					t.Chdir(workDir)
					t.Setenv("HOME", workDir)

					origCfgPath := serverConfigPath
					origDB := *o.db
					t.Cleanup(func() {
						serverConfigPath = origCfgPath
						*o.db = origDB
					})
					serverConfigPath = ""
					*o.db = tc.dsn

					cs, err := o.open(context.Background())
					if cs != nil {
						_ = cs.Close()
					}
					require.Error(t, err)
					assert.Contains(t, err.Error(), tc.wantErrSubstr)
					assert.NotContains(t, err.Error(), secret)

					// Must never create a local SQLite file named after the DSN.
					entries, readErr := os.ReadDir(workDir)
					require.NoError(t, readErr)
					for _, e := range entries {
						assert.NotEqual(t, tc.dsn, e.Name(), "must not create a SQLite file from a non-SQLite DSN")
						assert.NotEqual(t, filepath.Base(tc.dsn), e.Name(), "must not create a SQLite file from a non-SQLite DSN")
					}
					assert.Empty(t, entries, "workDir should remain empty when opening postgres or invalid DSN")
				})
			}
		})
	}
}
