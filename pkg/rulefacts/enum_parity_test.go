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

package rulefacts_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"entgo.io/ent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/conversation"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/messageaddressee"
	entschema "github.com/GoogleCloudPlatform/scion/pkg/ent/schema"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
)

func entEnumValues(t *testing.T, fields []ent.Field, fieldName string) []string {
	t.Helper()
	for _, f := range fields {
		desc := f.Descriptor()
		if desc.Name == fieldName {
			out := make([]string, 0, len(desc.Enums))
			for _, e := range desc.Enums {
				out = append(out, e.V)
			}
			slices.Sort(out)
			return out
		}
	}
	t.Fatalf("ent field %q not found", fieldName)
	return nil
}

func discoverStringConstsInDir(t *testing.T, dir, constPrefix string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	fset := token.NewFileSet()
	seen := map[string]bool{}
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".go") || strings.HasSuffix(ent.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, ent.Name()), nil, 0)
		require.NoError(t, err)
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range vs.Names {
					if !strings.HasPrefix(name.Name, constPrefix) || i >= len(vs.Values) {
						continue
					}
					lit, ok := vs.Values[i].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					val, err := strconv.Unquote(lit.Value)
					require.NoError(t, err)
					seen[val] = true
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	slices.Sort(out)
	return out
}

// TestEnumParity_MatchesHubDefinitions verifies that every closed-enum table
// inside leaf package pkg/rulefacts matches the hub's authoritative enum
// definitions (ent schemas, pkg/messages, pkg/messaging, pkg/store) 1:1,
// without hand-typed lists in the test.
func TestEnumParity_MatchesHubDefinitions(t *testing.T) {
	root := moduleRoot(t)

	t.Run("ConversationKind_matches_ent", func(t *testing.T) {
		want := entEnumValues(t, entschema.Conversation{}.Fields(), "kind")
		got := rulefacts.ExportValidConversationKinds()
		assert.Equal(t, want, got, "rulefacts validConversationKinds must match pkg/ent/schema/conversation.go kind enum")
		for _, v := range got {
			assert.NoError(t, conversation.KindValidator(conversation.Kind(v)))
		}
	})

	t.Run("ConversationSurface_matches_ent", func(t *testing.T) {
		want := entEnumValues(t, entschema.Conversation{}.Fields(), "surface")
		got := rulefacts.ExportValidConversationSurfaces()
		assert.Equal(t, want, got, "rulefacts validConversationSurfaces must match pkg/ent/schema/conversation.go surface enum")
		for _, v := range got {
			assert.NoError(t, conversation.SurfaceValidator(conversation.Surface(v)))
		}
	})

	t.Run("DeliveryVia_matches_ent", func(t *testing.T) {
		want := entEnumValues(t, entschema.MessageAddressee{}.Fields(), "via")
		got := rulefacts.ExportValidDeliveryVias()
		assert.Equal(t, want, got, "rulefacts validDeliveryVias must match pkg/ent/schema/message_addressee.go via enum")
		for _, v := range got {
			assert.NoError(t, messageaddressee.ViaValidator(messageaddressee.Via(v)))
		}
	})

	t.Run("DeliverySurface_matches_store_and_contract", func(t *testing.T) {
		storeSurfaces := discoverStringConstsInDir(t, filepath.Join(root, "pkg", "store"), "MessagePolicySurface")
		require.NotEmpty(t, storeSurfaces, "expected MessagePolicySurface* constants in pkg/store")
		// Contract v1 §3.1 adds inbound/broadcast surfaces outside message_policy hooks.
		want := append(slices.Clone(storeSurfaces), "web_chat", "broadcast")
		slices.Sort(want)
		got := rulefacts.ExportValidDeliverySurfaces()
		assert.Equal(t, want, got, "rulefacts validDeliverySurfaces must match store.MessagePolicySurface* + {web_chat, broadcast}")
	})

	t.Run("MessageType_matches_messages_validTypes", func(t *testing.T) {
		msgDir := filepath.Join(root, "pkg", "messages")
		discovered := discoverStringConstsInDir(t, msgDir, "Type")
		// Filter to those accepted by messages.StructuredMessage.Validate (excludes any non-message-type Type* const).
		var want []string
		for _, candidate := range discovered {
			m := &messages.StructuredMessage{
				Version:   messages.Version,
				Timestamp: "2026-01-01T00:00:00Z",
				Sender:    "user:alice",
				Recipient: "agent:dev",
				Msg:       "hi",
				Type:      candidate,
			}
			if m.Validate() == nil {
				want = append(want, candidate)
			}
		}
		slices.Sort(want)
		require.NotEmpty(t, want)
		got := rulefacts.ExportValidMessageTypes()
		assert.Equal(t, want, got, "rulefacts validMessageTypes must match pkg/messages.validTypes")
	})

	t.Run("SystemCategory_matches_messages_SystemCategory", func(t *testing.T) {
		want := discoverStringConstsInDir(t, filepath.Join(root, "pkg", "messages"), "SystemCategory")
		require.NotEmpty(t, want)
		got := rulefacts.ExportValidSystemCategories()
		assert.Equal(t, want, got, "rulefacts validSystemCategories must match pkg/messages SystemCategory* constants")
	})

	t.Run("MessageKind_matches_messaging", func(t *testing.T) {
		got := rulefacts.ExportValidMessageKinds()
		for _, v := range got {
			assert.NoError(t, messaging.ValidateMessageKind(messaging.MessageKind(v)))
		}
		want := discoverStringConstsInDir(t, filepath.Join(root, "pkg", "messaging"), "Kind")
		assert.Contains(t, want, string(messaging.KindReaction))
		assert.Equal(t, want, got, "rulefacts validMessageKinds must match pkg/messaging.MessageKind constants")
	})

	t.Run("TextIntent_matches_messaging", func(t *testing.T) {
		got := rulefacts.ExportValidTextIntents()
		for _, v := range got {
			assert.NoError(t, messaging.ValidateTextIntent(messaging.TextIntent(v)))
		}
		// Discover messaging.Intent* constants dynamically to prove no intent is missing.
		want := discoverStringConstsInDir(t, filepath.Join(root, "pkg", "messaging"), "Intent")
		assert.Equal(t, want, got, "rulefacts validTextIntents must match pkg/messaging.TextIntent constants")
	})

	t.Run("EventType_matches_messaging", func(t *testing.T) {
		got := rulefacts.ExportValidEventTypes()
		for _, v := range got {
			assert.NoError(t, messaging.ValidateEventType(messaging.EventType(v)))
		}
		// Discover messaging.Event* constants dynamically and keep those accepted by ValidateEventType.
		discovered := discoverStringConstsInDir(t, filepath.Join(root, "pkg", "messaging"), "Event")
		var want []string
		for _, c := range discovered {
			if messaging.ValidateEventType(messaging.EventType(c)) == nil {
				want = append(want, c)
			}
		}
		slices.Sort(want)
		assert.Equal(t, want, got, "rulefacts validEventTypes must match pkg/messaging.EventType constants")
	})

	t.Run("EndKind_matches_principal_prefixes_plus_conversation", func(t *testing.T) {
		got := rulefacts.ExportValidEndKinds()
		// Every non-conversation end kind must be a valid PrincipalRef prefix in pkg/messaging.
		for _, k := range got {
			if k == string(rulefacts.EndKindConversation) {
				continue
			}
			assert.NoError(t, messaging.ValidatePrincipalRef(messaging.PrincipalRef(k+":id-1")),
				"EndKind %q must be a valid messaging.PrincipalRef prefix", k)
		}
		assert.Contains(t, got, string(rulefacts.EndKindConversation))
		assert.Contains(t, got, string(rulefacts.EndKindAgent))
		assert.Contains(t, got, string(rulefacts.EndKindUser))
		assert.Contains(t, got, string(rulefacts.EndKindSystem))
	})
}
