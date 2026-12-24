// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package auditevent

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func validUserIdentityEnvelopeFixture(t *testing.T, action string) EnvelopeV1 {
	t.Helper()
	input := UserIdentityEventInput{
		TargetUserID: "user-1",
		Principal:    IdentityRef{Kind: IdentityUser, ID: "user-1"},
	}
	var (
		evt EnvelopeV1
		err error
	)
	switch action {
	case UserIdentityActionLinked:
		evt, err = BuildUserIdentityLinkedEvent(context.Background(), input, UserIdentityLinkedPayload{
			TargetUserID:    "user-1",
			IdentityID:      "id-2",
			Provider:        "google",
			Email:           "alice@corp.example",
			HostedDomain:    "corp.example",
			LoginIdentityID: "id-1",
			LoginEmail:      "alice@gmail.com",
		})
	case UserIdentityActionUnlinked:
		evt, err = BuildUserIdentityUnlinkedEvent(context.Background(), input, UserIdentityUnlinkedPayload{
			TargetUserID:           "user-1",
			UnlinkedIdentityID:     "id-2",
			UnlinkedProvider:       "google",
			UnlinkedEmail:          "alice@corp.example",
			InvalidatedSessionMode: "unlinked_identity_only",
			LoginIdentityID:        "id-1",
			LoginEmail:             "alice@gmail.com",
		})
	case UserIdentityActionPrimaryChanged:
		evt, err = BuildUserIdentityPrimaryChangedEvent(context.Background(), input, UserIdentityPrimaryChangedPayload{
			TargetUserID:    "user-1",
			OldPrimaryID:    "id-1",
			NewPrimaryID:    "id-2",
			OldEmail:        "alice@gmail.com",
			NewEmail:        "alice@corp.example",
			LoginIdentityID: "id-1",
			LoginEmail:      "alice@gmail.com",
		})
	default:
		t.Fatalf("unexpected user_identity action %q", action)
	}
	require.NoError(t, err)
	return evt
}
