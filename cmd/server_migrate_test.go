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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/servermigrate"
)

func TestParseSQLiteSourceDSN(t *testing.T) {
	tests := []struct {
		name     string
		in       string
		wantDSN  string
		wantPath string
		wantErr  bool
	}{
		{
			name:     "absolute sqlite url",
			in:       "sqlite:///var/lib/scion/hub.db",
			wantDSN:  "file:/var/lib/scion/hub.db?cache=shared",
			wantPath: "/var/lib/scion/hub.db",
		},
		{
			name:     "relative sqlite url",
			in:       "sqlite://data/hub.db",
			wantDSN:  "file:data/hub.db?cache=shared",
			wantPath: "data/hub.db",
		},
		{
			name:     "sqlite single-colon form",
			in:       "sqlite:/tmp/hub.db",
			wantDSN:  "file:/tmp/hub.db?cache=shared",
			wantPath: "/tmp/hub.db",
		},
		{
			name:     "file url with query",
			in:       "file:/tmp/hub.db?cache=shared",
			wantDSN:  "file:/tmp/hub.db?cache=shared",
			wantPath: "/tmp/hub.db",
		},
		{
			name:     "file url with triple slashes",
			in:       "file:///tmp/hub.db",
			wantDSN:  "file:/tmp/hub.db?cache=shared",
			wantPath: "/tmp/hub.db",
		},
		{
			name:     "bare path",
			in:       "/tmp/hub.db",
			wantDSN:  "file:/tmp/hub.db?cache=shared",
			wantPath: "/tmp/hub.db",
		},
		{
			name:    "empty",
			in:      "",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dsn, path, err := parseSQLiteSourceDSN(tt.in)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got dsn=%q path=%q", dsn, path)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if dsn != tt.wantDSN {
				t.Errorf("dsn = %q, want %q", dsn, tt.wantDSN)
			}
			if path != tt.wantPath {
				t.Errorf("path = %q, want %q", path, tt.wantPath)
			}
		})
	}
}

func TestParsePostgresDestDSN(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		wantErr bool
	}{
		{name: "url form", in: "postgres://u:p@host:5432/db?sslmode=require"},
		{name: "postgresql scheme", in: "postgresql://u:p@host:5432/db"},
		{name: "keyword form", in: "host=h port=5432 user=u password=p dbname=db sslmode=require"},
		{name: "empty", in: "", wantErr: true},
		{name: "not postgres", in: "sqlite:///tmp/hub.db", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parsePostgresDestDSN(tt.in)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.in {
				t.Errorf("dsn = %q, want unchanged %q", got, tt.in)
			}
		})
	}
}

func TestServerMigrateCmdRegistered(t *testing.T) {
	for _, c := range serverCmd.Commands() {
		if c.Name() == "migrate" {
			for _, flagName := range []string{"from", "to", "source-running-ok", "ignore-source-table", "batch-size", "drop-source"} {
				if c.Flags().Lookup(flagName) == nil {
					t.Errorf("server migrate missing flag --%s", flagName)
				}
			}
			if c.InheritedFlags().Lookup("json") == nil {
				t.Errorf("server migrate missing inherited flag --json")
			}
			return
		}
	}
	t.Fatal("migrate subcommand not registered under server")
}

func TestParsePostgresDestDSN_RedactsPasswordInError(t *testing.T) {
	cases := []struct {
		raw    string
		secret string
	}{
		{"mysql://scion:mySecretPass@db:3306/scion", "mySecretPass"},
		{"mysql://scion@db:3306/scion?password=querySecretPass", "querySecretPass"},
		{"scion:p@ss@word@db:5432/scion", "p@ss@word"},
		{"scion:ab/cd@db/x", "ab/cd"},
		{"postgress://u:ab/cd@h", "ab/cd"},
		{"scion:pa ss@db/scion", "pa ss"},
		{"user=scion password=kvSecretPass dbname=scion", "kvSecretPass"},
		{"hostaddr=1.2.3.4 sslpassword=SSLKW password=PW", "SSLKW"},
		{"hostaddr=1.2.3.4 sslpassword=SSLKW password=PW", "PW"},
	}
	for _, tc := range cases {
		_, err := parsePostgresDestDSN(tc.raw)
		if err == nil {
			t.Errorf("parsePostgresDestDSN(%q): expected error, got nil", tc.raw)
			continue
		}
		if strings.Contains(err.Error(), tc.secret) {
			t.Errorf("parsePostgresDestDSN(%q) leaked secret %q in error: %v", tc.raw, tc.secret, err)
		}
	}
}

func TestServerMigrate_FlagWiringAndOutput(t *testing.T) {
	// Save and restore package-level flag vars so tests stay isolated.
	origBatch := migrateBatchSize
	origIgnore := migrateIgnoreSourceTables
	origJSON := outputJSONFlag
	origRunningOK := migrateSourceRunningOK
	t.Cleanup(func() {
		migrateBatchSize = origBatch
		migrateIgnoreSourceTables = origIgnore
		outputJSONFlag = origJSON
		migrateSourceRunningOK = origRunningOK
	})

	// Parse repeatable --ignore-source-table, --source-running-ok, --json, and --batch-size.
	migrateIgnoreSourceTables = nil
	outputJSONFlag = false
	migrateSourceRunningOK = false
	migrateBatchSize = 0
	if err := serverMigrateCmd.ParseFlags([]string{
		"--json",
		"--source-running-ok",
		"--batch-size", "250",
		"--ignore-source-table", "legacy_one",
		"--ignore-source-table=legacy_two",
	}); err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}

	var statusBuf bytes.Buffer
	opts := buildServerMigrateOptions(&statusBuf)
	if opts.BatchSize != 250 {
		t.Errorf("opts.BatchSize = %d, want 250", opts.BatchSize)
	}
	if !opts.SourceRunningOK {
		t.Error("opts.SourceRunningOK = false, want true")
	}
	wantIgnored := []string{"legacy_one", "legacy_two"}
	if !reflect.DeepEqual(opts.IgnoreSourceTables, wantIgnored) {
		t.Errorf("opts.IgnoreSourceTables = %v, want %v", opts.IgnoreSourceTables, wantIgnored)
	}
	if !outputJSONFlag {
		t.Error("outputJSONFlag = false, want true")
	}

	sampleReport := &servermigrate.Report{
		Tables: []servermigrate.TableReport{
			{Table: "users", Strategy: servermigrate.StrategyEntCopy, Source: 2, Target: 2, Status: servermigrate.StatusOK},
		},
		Sequences: []servermigrate.SequenceReport{
			{Table: "hub_encryption_policy", Column: "id", Sequence: "hub_encryption_policy_id_seq", Value: 1, IsCalled: true},
		},
		Committed: true,
	}

	t.Run("json_mode_routes_notice_to_stderr_and_json_to_stdout", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		var gotOpts servermigrate.Options
		o := buildServerMigrateOptions(&stderr)
		err := executeServerMigrate(context.Background(), &stdout, &stderr, true, o, func(_ context.Context, ro servermigrate.Options) (*servermigrate.Report, error) {
			gotOpts = ro
			ro.Logf("copied users rows=2")
			return sampleReport, nil
		})
		if err != nil {
			t.Fatalf("executeServerMigrate(json): %v", err)
		}
		if !gotOpts.SourceRunningOK || !reflect.DeepEqual(gotOpts.IgnoreSourceTables, wantIgnored) {
			t.Errorf("runner received unexpected options: %+v", gotOpts)
		}
		// stdout must be pure valid JSON decoding to Report.
		var decoded servermigrate.Report
		if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
			t.Fatalf("stdout is not valid JSON (%v):\n%s", err, stdout.String())
		}
		if !decoded.Committed || len(decoded.Tables) != 1 || len(decoded.Sequences) != 1 {
			t.Errorf("decoded JSON report mismatch: %+v", decoded)
		}
		// OperatorNotice must appear twice on stderr (before copy + on success) and never on stdout.
		if strings.Contains(stdout.String(), servermigrate.OperatorNotice) {
			t.Errorf("OperatorNotice leaked onto JSON stdout")
		}
		if got := strings.Count(stderr.String(), servermigrate.OperatorNotice); got != 2 {
			t.Errorf("stderr OperatorNotice count = %d, want 2:\n%s", got, stderr.String())
		}
	})

	t.Run("text_mode_prints_table_and_both_notices", func(t *testing.T) {
		var stdout bytes.Buffer
		o := buildServerMigrateOptions(&stdout)
		err := executeServerMigrate(context.Background(), &stdout, &stdout, false, o, func(_ context.Context, _ servermigrate.Options) (*servermigrate.Report, error) {
			return sampleReport, nil
		})
		if err != nil {
			t.Fatalf("executeServerMigrate(text): %v", err)
		}
		out := stdout.String()
		if got := strings.Count(out, servermigrate.OperatorNotice); got != 2 {
			t.Errorf("text stdout OperatorNotice count = %d, want 2:\n%s", got, out)
		}
		for _, want := range []string{"users", "sequence hub_encryption_policy.id → 1", "committed"} {
			if !strings.Contains(out, want) {
				t.Errorf("text stdout missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("failure_does_not_repeat_success_notice", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		o := buildServerMigrateOptions(&stderr)
		err := executeServerMigrate(context.Background(), &stdout, &stderr, true, o, func(_ context.Context, _ servermigrate.Options) (*servermigrate.Report, error) {
			return nil, errors.New("boom")
		})
		if err == nil || !strings.Contains(err.Error(), "boom") {
			t.Fatalf("expected boom error, got %v", err)
		}
		if got := strings.Count(stderr.String(), servermigrate.OperatorNotice); got != 1 {
			t.Errorf("failed run OperatorNotice count = %d, want 1", got)
		}
	})
}
