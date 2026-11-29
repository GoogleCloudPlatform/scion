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

package main

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/extras/scion-discord/internal/discord"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunMigrateArgs_Validation(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "no flags", args: nil},
		{name: "missing to", args: []string{"--from", "/tmp/discord.db"}},
		{name: "missing from", args: []string{"--to", "postgres://user:pass@localhost/db"}},
		{name: "extra positional arg", args: []string{"--from", "/tmp/discord.db", "--to", "postgres://user:pass@localhost/db", "extra"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := runMigrateArgs(tc.args, &stdout, &stderr)
			require.Error(t, err)
			assert.Contains(t, stderr.String(), "Usage: scion-plugin-discord migrate")
		})
	}
}

func TestRunMigrateArgs_RedactsPostgresDSNInLogs(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.db")
	secretPassword := "super-secret-pg-password-12345"
	dsn := "postgres://scion:" + secretPassword + "@db.example.com:5432/scion?sslmode=require"

	var stdout, stderr bytes.Buffer
	err := runMigrateArgs([]string{"--from", missing, "--to", dsn}, &stdout, &stderr)
	require.Error(t, err)
	assert.Contains(t, stderr.String(), "to=(redacted)")
	assert.NotContains(t, stderr.String(), secretPassword)
	assert.NotContains(t, stdout.String(), secretPassword)
}

func TestPrintMigrationReport(t *testing.T) {
	var buf bytes.Buffer
	printMigrationReport(&buf, &discord.MigrationReport{
		Tables: []discord.TableMigrationCount{
			{SourceTable: "channel_links", TargetTable: "discord_channel_links", SourceCount: 3, TargetCount: 3},
		},
		Skipped: []discord.SkippedTable{
			{SourceTable: "user_project_agents", TargetTable: "discord_user_project_agents", Reason: "ephemeral cache"},
		},
	})
	out := buf.String()
	assert.Contains(t, out, "channel_links")
	assert.Contains(t, out, "discord_channel_links")
	assert.Contains(t, out, "3 -> 3")
	assert.Contains(t, out, "user_project_agents")
	assert.Contains(t, out, "ephemeral cache")
}
