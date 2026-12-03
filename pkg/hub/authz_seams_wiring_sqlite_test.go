//go:build !no_sqlite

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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAuthzSeamsWiring_C3_Server verifies that both a real Server's
// authzService and NewAuthzService(srv.store, nil) have all four hub
// capability seams configured (sec-review-3 C3).
func TestAuthzSeamsWiring_C3_Server(t *testing.T) {
	srv, _ := testServer(t)
	require.NotNil(t, srv.authzService)
	assert.True(t, srv.authzService.SeamsConfigured(), "Server.authzService must have all seams configured")
	assert.True(t, NewAuthzService(srv.store, nil).SeamsConfigured(), "NewAuthzService(st, nil) must have all seams configured")
}
