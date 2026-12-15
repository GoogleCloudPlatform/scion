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
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestInitServerLogging_BridgeInstalledBeforeFirstStdLog guards the startup
// logging order in initServerLogging: logging.SetupWithOTel (which installs
// the slog default and std-log -> slog bridge) must execute before the first
// standard-library log.Print* call so early startup logs reach structured
// logging.
func TestInitServerLogging_BridgeInstalledBeforeFirstStdLog(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "server_foreground.go", nil, 0)
	require.NoError(t, err)

	var fn *ast.FuncDecl
	for _, decl := range file.Decls {
		if fd, ok := decl.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == "initServerLogging" {
			fn = fd
			break
		}
	}
	require.NotNil(t, fn, "initServerLogging not found in server_foreground.go")

	var setupPos token.Pos
	var earlyLogLines []int
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkgIdent, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		if pkgIdent.Name == "logging" && sel.Sel.Name == "SetupWithOTel" {
			if !setupPos.IsValid() {
				setupPos = call.Pos()
			}
			return true
		}
		if pkgIdent.Name == "log" && strings.HasPrefix(sel.Sel.Name, "Print") {
			if !setupPos.IsValid() || call.Pos() < setupPos {
				earlyLogLines = append(earlyLogLines, fset.Position(call.Pos()).Line)
			}
		}
		return true
	})

	require.True(t, setupPos.IsValid(), "initServerLogging must call logging.SetupWithOTel")
	assert.Empty(t, earlyLogLines, "initServerLogging must not call log.Print* before logging.SetupWithOTel (lines: %v)", earlyLogLines)
}

// TestInitServerLogging_StdLogProducesStructuredRecord verifies that after
// initServerLogging runs, standard-library log.Printf output is emitted as a
// structured JSON record through slog.
func TestInitServerLogging_StdLogProducesStructuredRecord(t *testing.T) {
	t.Setenv("SCION_CLOUD_LOGGING", "false")
	t.Setenv("SCION_OTEL_LOG_ENABLED", "false")
	t.Setenv("SCION_LOG_GCP", "false")
	t.Setenv("K_SERVICE", "")

	stdoutFile, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	require.NoError(t, err)
	prevStdout := os.Stdout
	prevSlog, prevOut, prevFlags := slog.Default(), log.Writer(), log.Flags()
	prevDebug, prevHosted, prevHub, prevBroker := enableDebug, hostedMode, enableHub, enableRuntimeBroker
	t.Cleanup(func() {
		os.Stdout = prevStdout
		slog.SetDefault(prevSlog)
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
		enableDebug, hostedMode, enableHub, enableRuntimeBroker = prevDebug, prevHosted, prevHub, prevBroker
		_ = stdoutFile.Close()
	})

	enableDebug = false
	hostedMode = false
	enableHub = true
	enableRuntimeBroker = false

	os.Stdout = stdoutFile
	cleanups, _, _, _, err := initServerLogging(&cobra.Command{})
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, fn := range cleanups {
			fn()
		}
	})

	const marker = "startup std-log storage backend check"
	log.Printf("%s", marker)
	os.Stdout = prevStdout

	out, err := os.ReadFile(stdoutFile.Name())
	require.NoError(t, err)
	var found bool
	for _, line := range bytes.Split(bytes.TrimSpace(out), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var rec map[string]any
		require.NoError(t, json.Unmarshal(line, &rec), "log line is not valid JSON: %s", line)
		if msg, _ := rec["msg"].(string); msg == marker {
			found = true
			assert.Equal(t, "INFO", rec["level"])
		}
	}
	assert.True(t, found, "expected structured JSON record for %q; got:\n%s", marker, out)
}
