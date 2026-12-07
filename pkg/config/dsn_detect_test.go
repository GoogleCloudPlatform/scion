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

package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDetectDatabaseDriver(t *testing.T) {
	tests := []struct {
		name       string
		dsn        string
		wantDriver string
		wantErr    bool
	}{
		// PostgreSQL URL forms.
		{
			name:       "postgres url",
			dsn:        "postgres://scion:secret@db.example.com:5432/scion?sslmode=require",
			wantDriver: "postgres",
		},
		{
			name:       "postgresql url",
			dsn:        "postgresql://scion:secret@db.example.com:5432/scion",
			wantDriver: "postgres",
		},
		{
			name:       "uppercase postgres scheme",
			dsn:        "POSTGRES://scion@localhost:5432/scion",
			wantDriver: "postgres",
		},
		{
			name:       "postgres unix socket url",
			dsn:        "postgres://scion:secret@/scion?host=/cloudsql/proj:region:inst&sslmode=disable",
			wantDriver: "postgres",
		},

		// PostgreSQL libpq keyword/value forms.
		{
			name:       "keyword value host and dbname",
			dsn:        "host=127.0.0.1 port=5432 user=scion password=secret dbname=scion sslmode=disable",
			wantDriver: "postgres",
		},
		{
			name:       "keyword value unix socket host",
			dsn:        "host=/cloudsql/proj:region:inst user=scion dbname=scion",
			wantDriver: "postgres",
		},
		{
			name:       "keyword value without host",
			dsn:        "dbname=scion user=postgres",
			wantDriver: "postgres",
		},
		{
			name:       "keyword value service only",
			dsn:        "service=scion-prod",
			wantDriver: "postgres",
		},
		{
			name:       "keyword value spaces around equals",
			dsn:        "host = localhost port = 5432 dbname = scion",
			wantDriver: "postgres",
		},
		{
			name:       "keyword value form-feed and vertical-tab whitespace",
			dsn:        "host\f=localhost\vport=5432 dbname=scion",
			wantDriver: "postgres",
		},
		{
			name:       "keyword value single-quoted password with spaces and escape",
			dsn:        `host=db.internal user=scion password='my \'quoted\' pass' dbname=scion`,
			wantDriver: "postgres",
		},
		{
			name:       "keyword value double-quoted value",
			dsn:        `host=db.internal user=scion password="my secret" dbname=scion`,
			wantDriver: "postgres",
		},
		{
			name:       "keyword value with search_path and custom guc",
			dsn:        "host=localhost dbname=scion search_path=s1,s2 custom_guc=on",
			wantDriver: "postgres",
		},

		// SQLite paths and URIs.
		{
			name:       "sqlite absolute path",
			dsn:        "/var/lib/scion/hub.db",
			wantDriver: "sqlite",
		},
		{
			name:       "sqlite relative dot path",
			dsn:        "./hub.db",
			wantDriver: "sqlite",
		},
		{
			name:       "sqlite bare filename",
			dsn:        "hub.db",
			wantDriver: "sqlite",
		},
		{
			name:       "sqlite windows path",
			dsn:        `C:\Users\alice\scion\hub.db`,
			wantDriver: "sqlite",
		},
		{
			name:       "sqlite file uri with query params",
			dsn:        "file:/var/lib/scion/hub.db?cache=shared&mode=ro",
			wantDriver: "sqlite",
		},
		{
			name:       "sqlite file triple slash uri",
			dsn:        "file:///var/lib/scion/hub.db",
			wantDriver: "sqlite",
		},
		{
			name:       "sqlite file memory uri",
			dsn:        "file::memory:?cache=shared",
			wantDriver: "sqlite",
		},
		{
			name:       "sqlite bare memory",
			dsn:        ":memory:",
			wantDriver: "sqlite",
		},
		{
			name:       "sqlite absolute path containing equals",
			dsn:        "/tmp/run=1/hub.db",
			wantDriver: "sqlite",
		},
		{
			name:       "sqlite relative dot path containing equals",
			dsn:        "./a=b.db",
			wantDriver: "sqlite",
		},
		{
			name:       "sqlite relative subdir containing equals",
			dsn:        "dir=1/hub.db",
			wantDriver: "sqlite",
		},

		// Invalid / neither PostgreSQL nor SQLite.
		{
			name:    "empty string",
			dsn:     "",
			wantErr: true,
		},
		{
			name:    "whitespace only",
			dsn:     "   \t\n ",
			wantErr: true,
		},
		{
			name:    "unsupported mysql scheme",
			dsn:     "mysql://user:secret@host:3306/db",
			wantErr: true,
		},
		{
			name:    "unsupported http scheme",
			dsn:     "http://example.com/db",
			wantErr: true,
		},
		{
			name:    "typo scheme postgress",
			dsn:     "postgress://user:secret@host/db",
			wantErr: true,
		},
		{
			name:    "unsupported sqlite scheme",
			dsn:     "sqlite:///tmp/hub.db",
			wantErr: true,
		},
		{
			name:    "malformed postgres url missing slashes",
			dsn:     "postgres:localhost:5432/scion",
			wantErr: true,
		},
		{
			name:    "malformed postgresql url missing slashes",
			dsn:     "postgresql:localhost/scion",
			wantErr: true,
		},
		{
			name:    "unterminated single quote in kv",
			dsn:     "host=localhost password='unterminated dbname=scion",
			wantErr: true,
		},
		{
			name:    "unterminated double quote in kv",
			dsn:     `host=localhost password="unterminated`,
			wantErr: true,
		},
		{
			name:    "trailing characters after quoted value",
			dsn:     `host="localhost"extra dbname=scion`,
			wantErr: true,
		},
		{
			name:    "kv missing equals on second token",
			dsn:     "host=localhost trailing_token",
			wantErr: true,
		},
		{
			name:    "kv missing value at eof",
			dsn:     "host=localhost dbname=",
			wantErr: true,
		},
		{
			name:    "unrecognized single kv pair",
			dsn:     "foo=bar",
			wantErr: true,
		},
		{
			name:    "unrecognized multiple kv pairs",
			dsn:     "foo=bar baz=qux",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := DetectDatabaseDriver(tt.dsn)
			if tt.wantErr {
				require.Error(t, err)
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantDriver, got)
		})
	}
}

func TestDetectDatabaseDriver_ErrorsNeverLeakSecrets(t *testing.T) {
	const secret = "s3cr3t-pw-91"
	cases := []string{
		"mysql://scion:" + secret + "@db.internal:3306/scion",
		"postgress://scion:" + secret + "@db.internal/scion",
		"postgres:scion:" + secret + "@db.internal/scion",
		"host=db.internal password='" + secret + " unterminated",
		"host=db.internal password=foo " + secret,
		"foo=" + secret + " bar=baz",
	}

	for _, dsn := range cases {
		_, err := DetectDatabaseDriver(dsn)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), secret)
	}
}
