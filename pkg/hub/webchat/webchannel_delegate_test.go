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

package webchat

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type spyWebChatDMStore struct {
	WebChatStore
	upserted []WebChatDM
}

func (s *spyWebChatDMStore) UpsertDM(_ context.Context, dm WebChatDM) error {
	s.upserted = append(s.upserted, dm)
	return nil
}

func TestRegisterDMParticipants_ExcludesDelegateDMs(t *testing.T) {
	spy := &spyWebChatDMStore{}
	agentID := uuid.NewString()
	delegateID := uuid.NewString()
	userID := uuid.NewString()

	// Delegate DM must NOT be coerced to "user" or inserted into webchat_dm.
	RegisterDMParticipants(context.Background(), spy, "dm:agent:"+agentID+":delegate:"+delegateID)
	assert.Empty(t, spy.upserted, "delegate DM must never register in ordinary Chat DM lists")

	// Ordinary user-agent DM continues to register normally.
	RegisterDMParticipants(context.Background(), spy, "dm:agent:"+agentID+":user:"+userID)
	require.Len(t, spy.upserted, 2)
}
