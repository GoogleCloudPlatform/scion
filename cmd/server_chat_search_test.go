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
	"go/ast"
	"go/parser"
	"go/token"
	"log"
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
	ensureChatSearchTrigramIndexFn = func(context.Context, *sql.DB, string, int64, *slog.Logger) (entc.TrigramIndexStatus, error) {
		called <- struct{}{}
		return entc.TrigramIndexCreated, nil
	}
	t.Cleanup(func() { ensureChatSearchTrigramIndexFn = orig })

	cfg := &config.GlobalConfig{}
	cfg.Database.Driver = "sqlite"
	startChatSearchTrigramIndexBuilder(context.Background(), cfg, new(sql.DB))

	select {
	case <-called:
		t.Fatal("trigram index builder must not run on SQLite")
	case <-time.After(30 * time.Millisecond):
	}
}

func TestStartChatSearchTrigramIndexBuilder_PostgresAcquiresLockAndRuns(t *testing.T) {
	type callArgs struct {
		dialect string
		lockKey int64
	}
	called := make(chan callArgs, 1)
	orig := ensureChatSearchTrigramIndexFn
	ensureChatSearchTrigramIndexFn = func(_ context.Context, _ *sql.DB, dialectName string, lockKey int64, _ *slog.Logger) (entc.TrigramIndexStatus, error) {
		called <- callArgs{dialect: dialectName, lockKey: lockKey}
		return entc.TrigramIndexCreated, nil
	}
	t.Cleanup(func() { ensureChatSearchTrigramIndexFn = orig })

	cfg := &config.GlobalConfig{}
	cfg.Database.Driver = "postgres"
	startChatSearchTrigramIndexBuilder(context.Background(), cfg, new(sql.DB))

	select {
	case got := <-called:
		assert.Equal(t, "postgres", got.dialect)
		require.Equal(t, int64(store.LockChatSearchTrigramIndex), got.lockKey)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for trigram index builder")
	}
}

func TestStartChatSearchTrigramIndexBuilder_NilConfigNoOp(t *testing.T) {
	called := make(chan struct{}, 1)
	orig := ensureChatSearchTrigramIndexFn
	ensureChatSearchTrigramIndexFn = func(context.Context, *sql.DB, string, int64, *slog.Logger) (entc.TrigramIndexStatus, error) {
		called <- struct{}{}
		return entc.TrigramIndexCreated, nil
	}
	t.Cleanup(func() { ensureChatSearchTrigramIndexFn = orig })

	require.NotPanics(t, func() {
		startChatSearchTrigramIndexBuilder(context.Background(), nil, new(sql.DB))
	})

	select {
	case <-called:
		t.Fatal("trigram index builder must not run when cfg is nil")
	case <-time.After(30 * time.Millisecond):
	}
}

type channelSlogHandler struct {
	records chan slog.Record
}

func (h *channelSlogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *channelSlogHandler) Handle(_ context.Context, r slog.Record) error {
	select {
	case h.records <- r.Clone():
	default:
	}
	return nil
}
func (h *channelSlogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *channelSlogHandler) WithGroup(string) slog.Handler      { return h }

// installChannelSlogHandler installs a non-blocking channelSlogHandler as the
// default slog logger and restores slog.Default() as well as the standard log
// package output and flags on cleanup. Go's slog.SetDefault redirects log's
// default output to a *slog.handlerWriter when a non-default handler is set,
// and does not revert log's output when restoring the initial *defaultHandler.
func installChannelSlogHandler(t *testing.T) *channelSlogHandler {
	t.Helper()
	handler := &channelSlogHandler{records: make(chan slog.Record, 16)}
	prevOut, prevFlags, origLogger := log.Writer(), log.Flags(), slog.Default()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() {
		slog.SetDefault(origLogger)
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})
	return handler
}

func TestInstallChannelSlogHandler_RestoresLogOutput(t *testing.T) {
	origOut := log.Writer()
	origFlags := log.Flags()

	var retired *channelSlogHandler
	t.Run("install_and_cleanup", func(t *testing.T) {
		retired = installChannelSlogHandler(t)
	})

	require.Equal(t, origOut, log.Writer(), "cleanup must restore standard log output")
	require.Equal(t, origFlags, log.Flags(), "cleanup must restore standard log flags")

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 5 {
			slog.Info("post-cleanup slog check")
			log.Print("post-cleanup log check")
		}
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("logging after handler cleanup deadlocked")
	}
	require.Empty(t, retired.records, "post-cleanup logs must not reach the retired handler")

	overflowDone := make(chan struct{})
	go func() {
		defer close(overflowDone)
		for range 32 {
			_ = retired.Handle(context.Background(), slog.NewRecord(time.Now(), slog.LevelInfo, "overflow", 0))
		}
	}()

	select {
	case <-overflowDone:
	case <-time.After(2 * time.Second):
		t.Fatal("channelSlogHandler.Handle blocked when buffer was full")
	}
}

func TestStartChatSearchTrigramIndexBuilder_RecoversPanic(t *testing.T) {
	origFn := ensureChatSearchTrigramIndexFn
	ensureChatSearchTrigramIndexFn = func(context.Context, *sql.DB, string, int64, *slog.Logger) (entc.TrigramIndexStatus, error) {
		panic("secret-dsn-payload")
	}
	t.Cleanup(func() { ensureChatSearchTrigramIndexFn = origFn })

	handler := installChannelSlogHandler(t)

	cfg := &config.GlobalConfig{}
	cfg.Database.Driver = "postgres"
	startChatSearchTrigramIndexBuilder(context.Background(), cfg, new(sql.DB))

	deadline := time.After(2 * time.Second)
	for {
		select {
		case rec := <-handler.records:
			if rec.Level != slog.LevelError {
				continue
			}
			attrs := map[string]string{}
			rec.Attrs(func(a slog.Attr) bool {
				attrs[a.Key] = a.Value.String()
				return true
			})
			assert.Equal(t, "string", attrs["panic_type"])
			assert.NotContains(t, rec.Message, "secret-dsn-payload")
			for _, v := range attrs {
				assert.NotContains(t, v, "secret-dsn-payload")
			}
			return
		case <-deadline:
			t.Fatal("timed out waiting for recovered panic log")
		}
	}
}

// TestRunServerStart_WiresChatSearchTrigramIndexBuilder is a structural wiring
// guard ensuring runServerStart in server_foreground.go starts the trigram
// index builder after initializing the web chat store (SetWebChatStore).
func TestRunServerStart_WiresChatSearchTrigramIndexBuilder(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "server_foreground.go", nil, 0)
	require.NoError(t, err)

	var fn *ast.FuncDecl
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == "runServerStart" {
			fn = fd
			break
		}
	}
	require.NotNil(t, fn, "runServerStart not found in server_foreground.go")

	foundInWebChatBlock := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		block, ok := n.(*ast.BlockStmt)
		if !ok {
			return true
		}
		setWebChatIdx := -1
		builderIdx := -1
		for i, stmt := range block.List {
			exprStmt, ok := stmt.(*ast.ExprStmt)
			if !ok {
				continue
			}
			call, ok := exprStmt.X.(*ast.CallExpr)
			if !ok {
				continue
			}
			switch fun := call.Fun.(type) {
			case *ast.SelectorExpr:
				if fun.Sel.Name == "SetWebChatStore" {
					setWebChatIdx = i
				}
			case *ast.Ident:
				if fun.Name == "startChatSearchTrigramIndexBuilder" {
					builderIdx = i
				}
			}
		}
		if setWebChatIdx >= 0 && builderIdx > setWebChatIdx {
			foundInWebChatBlock = true
			return false
		}
		return true
	})
	require.True(t, foundInWebChatBlock,
		"runServerStart must call startChatSearchTrigramIndexBuilder after hubSrv.SetWebChatStore in the webchat init block")
}
