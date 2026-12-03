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
	"database/sql"
	"log/slog"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStartChatSearchTrigramIndexBuilder_SQLiteNoOp(t *testing.T) {
	called := make(chan struct{}, 1)
	orig := ensureChatSearchTrigramIndexFn
	ensureChatSearchTrigramIndexFn = func(context.Context, *sql.DB, string, *slog.Logger) (entc.TrigramIndexStatus, error) {
		called <- struct{}{}
		return entc.TrigramIndexCreated, nil
	}
	t.Cleanup(func() { ensureChatSearchTrigramIndexFn = orig })

	cfg := &config.GlobalConfig{}
	cfg.Database.Driver = "sqlite"
	s := &fakeLockingStore{acquired: true}
	startChatSearchTrigramIndexBuilder(context.Background(), cfg, s, new(sql.DB))

	select {
	case <-called:
		t.Fatal("trigram index builder must not run on SQLite")
	case <-time.After(30 * time.Millisecond):
	}
	assert.Empty(t, s.keys)
}

func TestStartChatSearchTrigramIndexBuilder_PostgresAcquiresLockAndRuns(t *testing.T) {
	called := make(chan string, 1)
	orig := ensureChatSearchTrigramIndexFn
	ensureChatSearchTrigramIndexFn = func(_ context.Context, _ *sql.DB, dialectName string, _ *slog.Logger) (entc.TrigramIndexStatus, error) {
		called <- dialectName
		return entc.TrigramIndexCreated, nil
	}
	t.Cleanup(func() { ensureChatSearchTrigramIndexFn = orig })

	cfg := &config.GlobalConfig{}
	cfg.Database.Driver = "postgres"
	s := &fakeLockingStore{acquired: true}
	startChatSearchTrigramIndexBuilder(context.Background(), cfg, s, new(sql.DB))

	select {
	case gotDialect := <-called:
		assert.Equal(t, "postgres", gotDialect)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for trigram index builder")
	}
	require.Equal(t, []store.AdvisoryLockKey{store.LockChatSearchTrigramIndex}, s.keys)
}
