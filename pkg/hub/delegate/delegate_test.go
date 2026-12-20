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

package delegate

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

func TestPrincipal_DoesNotAliasUserOrAgentIdentity(t *testing.T) {
	var p any = Principal{
		DelegateID:  "11111111-1111-1111-1111-111111111111",
		OwnerUserID: "22222222-2222-2222-2222-222222222222",
		Kind:        "live_agent",
	}
	_, isUser := p.(principal.UserIdentity)
	_, isAgent := p.(principal.AgentIdentity)
	assert.False(t, isUser, "delegate Principal must never implement UserIdentity")
	assert.False(t, isAgent, "delegate Principal must never implement AgentIdentity")
	assert.Equal(t, "delegate:11111111-1111-1111-1111-111111111111", Principal{DelegateID: "11111111-1111-1111-1111-111111111111"}.Address())
}

func TestSanitizeDelegateOutboundMetadata_StripsReservedKeys(t *testing.T) {
	cleaned := sanitizeDelegateOutboundMetadata(map[string]string{
		messages.MetadataSenderKind:    "forged",
		messages.MetadataSenderVisitor: "true",
		"RE-to":                        "msg-42",
		"arbitrary_key":                "drop-me",
	})
	assert.Empty(t, cleaned[messages.MetadataSenderKind])
	assert.Empty(t, cleaned[messages.MetadataSenderVisitor])
	assert.Empty(t, cleaned["arbitrary_key"])
	assert.Equal(t, "msg-42", cleaned["RE-to"])
}
