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

package hubtestutil

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecodeAPIError_ValidBody(t *testing.T) {
	body := []byte(`{"error":{"code":"conflict","message":"delete in progress","details":{"deletionCode":"in_doubt","attempts":2}}}`)
	got := DecodeAPIError(t, body)

	assert.Equal(t, "conflict", got.Error.Code)
	assert.Equal(t, "delete in progress", got.Error.Message)
	require.NotNil(t, got.Error.Details)
	assert.Equal(t, "in_doubt", got.Error.Details["deletionCode"])
	assert.Equal(t, float64(2), got.Error.Details["attempts"])
}

func TestDecodeAPIError_WithoutDetails(t *testing.T) {
	body := []byte(`{"error":{"code":"not_found","message":"agent not found"}}`)
	got := DecodeAPIError(t, body)

	assert.Equal(t, "not_found", got.Error.Code)
	assert.Equal(t, "agent not found", got.Error.Message)
	assert.Nil(t, got.Error.Details)
}

func TestDecodeAPIError_MalformedBodyFailsTest(t *testing.T) {
	fakeT := &testing.T{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		DecodeAPIError(fakeT, []byte(`not valid json`))
	}()
	<-done

	assert.True(t, fakeT.Failed(), "DecodeAPIError should fail the test on malformed JSON")
}
