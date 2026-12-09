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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestApplyResourceMetadataPatch(t *testing.T) {
	tests := []struct {
		name        string
		initialSlug string
		body        string
		wantOK      bool
		wantStatus  int
		wantName    string
		wantSlug    string
		wantDisplay string
		wantDesc    string
	}{
		{
			name:        "updates fields and derives slug",
			body:        `{"name":"New Name","displayName":"New Display","description":"New description"}`,
			wantOK:      true,
			wantName:    "New Name",
			wantSlug:    "new-name",
			wantDisplay: "New Display",
			wantDesc:    "New description",
		},
		{
			name:        "explicit slug wins",
			body:        `{"name":"New Name","slug":"custom-slug"}`,
			wantOK:      true,
			wantName:    "New Name",
			wantSlug:    "custom-slug",
			wantDisplay: "Old Display",
			wantDesc:    "Old description",
		},
		{
			name:        "explicit non-canonical slug is normalized",
			body:        `{"name":"New Name","slug":"My Custom_Slug!"}`,
			wantOK:      true,
			wantName:    "New Name",
			wantSlug:    "my-custom-slug",
			wantDisplay: "Old Display",
			wantDesc:    "Old description",
		},
		{
			name:        "slug-only patch normalizes slug",
			body:        `{"slug":"../Path Traversal"}`,
			wantOK:      true,
			wantName:    "Old Name",
			wantSlug:    "path-traversal",
			wantDisplay: "Old Display",
			wantDesc:    "Old description",
		},
		{
			name:        "echoing non-canonical stored slug keeps it unchanged",
			initialSlug: "Legacy_Slug",
			body:        `{"slug":"Legacy_Slug","description":"Updated desc"}`,
			wantOK:      true,
			wantName:    "Old Name",
			wantSlug:    "Legacy_Slug",
			wantDisplay: "Old Display",
			wantDesc:    "Updated desc",
		},
		{
			name:        "echoing unchanged name without slug preserves existing slug",
			initialSlug: "Legacy_Slug",
			body:        `{"name":"Old Name","description":"Updated desc"}`,
			wantOK:      true,
			wantName:    "Old Name",
			wantSlug:    "Legacy_Slug",
			wantDisplay: "Old Display",
			wantDesc:    "Updated desc",
		},
		{
			name:        "slug normalizing to empty fails before applying",
			body:        `{"name":"New Name","slug":"!!!","description":"Should not apply"}`,
			wantOK:      false,
			wantStatus:  http.StatusBadRequest,
			wantName:    "Old Name",
			wantSlug:    "old-slug",
			wantDisplay: "Old Display",
			wantDesc:    "Old description",
		},
		{
			name:        "name normalizing to empty without slug fails before applying",
			body:        `{"name":"!!!","description":"Should not apply"}`,
			wantOK:      false,
			wantStatus:  http.StatusBadRequest,
			wantName:    "Old Name",
			wantSlug:    "old-slug",
			wantDisplay: "Old Display",
			wantDesc:    "Old description",
		},
		{
			name:        "empty null and unrelated fields are ignored",
			body:        `{"name":"","slug":null,"displayName":"","description":null,"unrelated":123}`,
			wantOK:      true,
			wantName:    "Old Name",
			wantSlug:    "old-slug",
			wantDisplay: "Old Display",
			wantDesc:    "Old description",
		},
		{
			name:        "duplicate fields use last value",
			body:        `{"name":"First","name":"Second"}`,
			wantOK:      true,
			wantName:    "Second",
			wantSlug:    "second",
			wantDisplay: "Old Display",
			wantDesc:    "Old description",
		},
		{
			name:        "wrong selected type fails before applying",
			body:        `{"name":"New Name","slug":123}`,
			wantOK:      false,
			wantStatus:  http.StatusBadRequest,
			wantName:    "Old Name",
			wantSlug:    "old-slug",
			wantDisplay: "Old Display",
			wantDesc:    "Old description",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := "Old Name"
			slug := tt.initialSlug
			if slug == "" {
				slug = "old-slug"
			}
			displayName := "Old Display"
			description := "Old description"
			req := httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(tt.body))
			rec := httptest.NewRecorder()

			ok := applyResourceMetadataPatch(rec, req, resourceMetadataFields{
				Name:        &name,
				Slug:        &slug,
				DisplayName: &displayName,
				Description: &description,
			})

			assert.Equal(t, tt.wantOK, ok)
			if tt.wantStatus != 0 {
				assert.Equal(t, tt.wantStatus, rec.Code)
			}
			assert.Equal(t, tt.wantName, name)
			assert.Equal(t, tt.wantSlug, slug)
			assert.Equal(t, tt.wantDisplay, displayName)
			assert.Equal(t, tt.wantDesc, description)
		})
	}
}

func TestNormalizeUpdatedResourceSlug(t *testing.T) {
	tests := []struct {
		name         string
		existingSlug string
		reqSlug      string
		reqName      string
		wantSlug     string
		wantOK       bool
	}{
		{
			name:         "normalizes explicit non-canonical slug",
			existingSlug: "old-slug",
			reqSlug:      "My Custom_Slug!",
			reqName:      "Some Name",
			wantSlug:     "my-custom-slug",
			wantOK:       true,
		},
		{
			name:         "sanitizes path traversal in explicit slug",
			existingSlug: "old-slug",
			reqSlug:      "../escape",
			reqName:      "Some Name",
			wantSlug:     "escape",
			wantOK:       true,
		},
		{
			name:         "derives slug from name when empty",
			existingSlug: "old-slug",
			reqSlug:      "",
			reqName:      "My New Name",
			wantSlug:     "my-new-name",
			wantOK:       true,
		},
		{
			name:         "preserves echoed non-canonical stored slug",
			existingSlug: "Legacy_Slug",
			reqSlug:      "Legacy_Slug",
			reqName:      "Legacy Name",
			wantSlug:     "Legacy_Slug",
			wantOK:       true,
		},
		{
			name:         "rejects explicit slug normalizing to empty",
			existingSlug: "old-slug",
			reqSlug:      "!!!",
			reqName:      "Valid Name",
			wantSlug:     "",
			wantOK:       false,
		},
		{
			name:         "rejects empty slug when name normalizes to empty",
			existingSlug: "old-slug",
			reqSlug:      "",
			reqName:      "!!!",
			wantSlug:     "",
			wantOK:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			got, ok := normalizeUpdatedResourceSlug(rec, tt.existingSlug, tt.reqSlug, tt.reqName)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantSlug, got)
			if !tt.wantOK {
				assert.Equal(t, http.StatusBadRequest, rec.Code)
			}
		})
	}
}
