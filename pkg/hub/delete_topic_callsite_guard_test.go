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

package hub

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDeleteTopicCallSitesGoThroughLifecycle pins triggers-arch H2 ruling:
// every production call to DeleteTopic or DeleteTopicWithOptions in pkg/hub
// must go through (*conversationLifecycle).deleteTopic so chat trigger data
// cleanup (deleteChatTriggerDataOfConversation) and other post-commit topic
// deletion finalizers cannot be bypassed.
func TestDeleteTopicCallSitesGoThroughLifecycle(t *testing.T) {
	// pkgmove:scan-covers guardScanSubdirs
	// Scans pkg/hub and every guard-scanned area subpackage so DeleteTopic /
	// DeleteTopicWithOptions callers cannot bypass conversationLifecycle.deleteTopic.
	entries, err := readGuardScanDirs(".")
	require.NoError(t, err)

	fset := token.NewFileSet()
	var violations []string
	foundLifecycleCall := false

	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		// pkg/hub/webchat implements the WebChatStore DeleteTopic/DeleteTopicWithOptions
		// methods themselves (where DeleteTopic delegates to DeleteTopicWithOptions).
		if strings.HasPrefix(name, "webchat/") {
			continue
		}
		file, parseErr := parser.ParseFile(fset, filepath.FromSlash(name), nil, 0)
		require.NoError(t, parseErr, "parse %s", name)

		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			isAllowedLifecycleDeleteTopic := name == "conversation_lifecycle.go" && fn.Name.Name == "deleteTopic"
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				method := sel.Sel.Name
				if method != "DeleteTopic" && method != "DeleteTopicWithOptions" {
					return true
				}
				pos := fset.Position(call.Pos())
				if isAllowedLifecycleDeleteTopic && method == "DeleteTopicWithOptions" {
					foundLifecycleCall = true
					return true
				}
				violations = append(violations, pos.String()+": "+fn.Name.Name+" calls "+method+" directly instead of conversationLifecycle.deleteTopic")
				return true
			})
		}
	}

	require.True(t, foundLifecycleCall, "expected conversationLifecycle.deleteTopic in conversation_lifecycle.go to call DeleteTopicWithOptions")
	require.Empty(t, violations, "direct DeleteTopic/DeleteTopicWithOptions call(s) bypass conversationLifecycle.deleteTopic:\n%s", strings.Join(violations, "\n"))
}
