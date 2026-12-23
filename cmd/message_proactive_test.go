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
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestParseRecipientArg_VoiceDelegate(t *testing.T) {
	recip := "voice-delegate:" + uuid.NewString()
	parsed, err := parseRecipientArg(recip)
	require.NoError(t, err)
	require.Equal(t, recip, parsed.userRecipient)
	require.Empty(t, parsed.agentName)
	require.Nil(t, parsed.convRef)
	require.Empty(t, parsed.group)
}
