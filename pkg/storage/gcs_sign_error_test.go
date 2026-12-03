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

package storage

import (
	"errors"
	"strings"
	"testing"
)

func TestWrapGCSSignURLError(t *testing.T) {
	tests := []struct {
		name         string
		rawErr       string
		wantContains []string
		wantAbsent   []string
	}{
		{
			name:   "scope insufficient",
			rawErr: "storage: unable to sign bytes: googleapi: Error 403: Request had insufficient authentication scopes., ACCESS_TOKEN_SCOPE_INSUFFICIENT",
			wantContains: []string{
				"failed to generate signed URL",
				"cloud-platform",
				"https://www.googleapis.com/auth/iam",
				"ACCESS_TOKEN_SCOPE_INSUFFICIENT",
			},
		},
		{
			name:   "signBlob permission denied",
			rawErr: "storage: unable to sign bytes: rpc error: code = PermissionDenied desc = Permission 'iam.serviceAccounts.signBlob' denied on resource",
			wantContains: []string{
				"failed to generate signed URL",
				"iam.serviceAccounts.signBlob",
				"roles/iam.serviceAccountTokenCreator",
			},
		},
		{
			name:   "SignBlob PERMISSION_DENIED status",
			rawErr: "unable to sign bytes: SignBlob failed with PERMISSION_DENIED",
			wantContains: []string{
				"failed to generate signed URL",
				"iam.serviceAccounts.signBlob",
				"roles/iam.serviceAccountTokenCreator",
			},
		},
		{
			name:   "other signing error unchanged",
			rawErr: "storage: missing required GoogleAccessID",
			wantContains: []string{
				"failed to generate signed URL: storage: missing required GoogleAccessID",
			},
			wantAbsent: []string{
				"cloud-platform",
				"serviceAccountTokenCreator",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sentinel := errors.New(tc.rawErr)
			got := wrapGCSSignURLError(sentinel)
			if !errors.Is(got, sentinel) {
				t.Fatalf("wrapGCSSignURLError() did not wrap original error")
			}
			msg := got.Error()
			for _, sub := range tc.wantContains {
				if !strings.Contains(msg, sub) {
					t.Errorf("error %q missing expected substring %q", msg, sub)
				}
			}
			for _, sub := range tc.wantAbsent {
				if strings.Contains(msg, sub) {
					t.Errorf("error %q unexpectedly contains %q", msg, sub)
				}
			}
		})
	}
}
