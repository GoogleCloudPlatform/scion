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

package gcperrors

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestIsPermissionDenied_RealGCSClientHTTPStatuses(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		want       bool
	}{
		{
			name:       "GCS 403 JSON forbidden",
			statusCode: http.StatusForbidden,
			body: `{
				"error": {
					"code": 403,
					"message": "broker-sa@my-proj.iam.gserviceaccount.com does not have storage.objects.get access to the Google Cloud Storage object. Permission 'storage.objects.get' denied on resource (or it may not exist).",
					"errors": [{"message": "Permission 'storage.objects.get' denied", "domain": "global", "reason": "forbidden"}]
				}
			}`,
			want: true,
		},
		{
			name:       "GCS 401 unauthorized",
			statusCode: http.StatusUnauthorized,
			body: `{
				"error": {
					"code": 401,
					"message": "Invalid Credentials",
					"errors": [{"message": "Invalid Credentials", "domain": "global", "reason": "authError"}]
				}
			}`,
			want: false,
		},
		{
			name:       "GCS 404 not found",
			statusCode: http.StatusNotFound,
			body: `{
				"error": {
					"code": 404,
					"message": "No such object: exchange-bucket/workspaces/a1",
					"errors": [{"message": "No such object", "domain": "global", "reason": "notFound"}]
				}
			}`,
			want: false,
		},
		{
			name:       "GCS 500 internal error",
			statusCode: http.StatusInternalServerError,
			body: `{
				"error": {
					"code": 500,
					"message": "Backend Error",
					"errors": [{"message": "Backend Error", "domain": "global", "reason": "backendError"}]
				}
			}`,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.statusCode)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			ctx := context.Background()
			client, err := storage.NewClient(ctx,
				option.WithEndpoint(srv.URL+"/storage/v1/"),
				option.WithoutAuthentication(),
				option.WithHTTPClient(srv.Client()),
			)
			if err != nil {
				t.Fatalf("storage.NewClient: %v", err)
			}
			defer func() { _ = client.Close() }()

			_, opErr := client.Bucket("exchange-bucket").Object("workspaces/a1").Retryer(storage.WithPolicy(storage.RetryNever)).Attrs(ctx)
			if opErr == nil {
				t.Fatalf("expected error for HTTP %d, got nil", tt.statusCode)
			}

			got := IsPermissionDenied(opErr)
			if got != tt.want {
				t.Errorf("IsPermissionDenied(%v) = %v, want %v", opErr, got, tt.want)
			}
		})
	}
}

func TestIsPermissionDenied_ClassificationBranches(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "googleapi 403", err: &googleapi.Error{Code: http.StatusForbidden, Message: "forbidden"}, want: true},
		{name: "wrapped googleapi 403", err: fmt.Errorf("download: %w", &googleapi.Error{Code: http.StatusForbidden, Message: "denied"}), want: true},
		{name: "googleapi 404 even with PERMISSION_DENIED text", err: &googleapi.Error{Code: http.StatusNotFound, Message: "PERMISSION_DENIED"}, want: false},
		{name: "googleapi 401", err: &googleapi.Error{Code: http.StatusUnauthorized, Message: "unauthorized"}, want: false},
		{name: "grpc PermissionDenied", err: status.Error(codes.PermissionDenied, "caller lacks permission"), want: true},
		{name: "wrapped grpc PermissionDenied", err: fmt.Errorf("iam call: %w", status.Error(codes.PermissionDenied, "denied")), want: true},
		{name: "grpc Unauthenticated", err: status.Error(codes.Unauthenticated, "invalid token"), want: false},
		{name: "grpc NotFound with PERMISSION_DENIED text", err: status.Error(codes.NotFound, "PERMISSION_DENIED"), want: false},
		{name: "rclone googleapi Error 403", err: errors.New("rclone sync failed: googleapi: Error 403: caller does not have storage.objects.list access, forbidden"), want: true},
		{name: "rclone got HTTP response code 403", err: errors.New("failed to create source fs: googleapi: got HTTP response code 403 with body: AccessDenied"), want: true},
		{name: "canonical PERMISSION_DENIED string", err: errors.New("rpc failed: PERMISSION_DENIED on resource"), want: true},
		{name: "Error 403 with storage.objects marker", err: errors.New("Error 403: storage.objects.get denied"), want: true},
		{name: "Error 403 with AccessDenied marker", err: errors.New("Error 403: AccessDenied"), want: true},
		{name: "unrelated error with bare 403", err: errors.New("failed to connect to port 4030"), want: false},
		{name: "unrelated k8s forbidden string", err: errors.New(`pods "agent-1" is forbidden: User "system:serviceaccount:default:broker" cannot create resource "pods"`), want: false},
		{name: "unrelated Error 403 without GCP marker", err: errors.New("Error 403: proxy refused connection"), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsPermissionDenied(tt.err); got != tt.want {
				t.Errorf("IsPermissionDenied(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestPermissionDeniedHints_SafetyInvariants(t *testing.T) {
	hints := map[string]string{
		"broker":        BrokerPermissionDeniedHint(),
		"hub":           HubPermissionDeniedHint(),
		"broker_client": BrokerPermissionDeniedClientHint(),
	}
	for name, hint := range hints {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(hint, Kubernetes403DocsURL) {
				t.Errorf("%s hint missing docs URL %q: %q", name, Kubernetes403DocsURL, hint)
			}
			if !strings.Contains(hint, "iam.gke.io/gcp-service-account") {
				t.Errorf("%s hint should mention iam.gke.io/gcp-service-account: %q", name, hint)
			}
			if !strings.Contains(hint, "roles/iam.workloadIdentityUser") {
				t.Errorf("%s hint should mention roles/iam.workloadIdentityUser: %q", name, hint)
			}
			if !strings.Contains(strings.ToLower(hint), "do not grant") {
				t.Errorf("%s hint must warn against granting IAM to a different identity: %q", name, hint)
			}
			if strings.ContainsAny(hint, "\r\n\x1b") {
				t.Errorf("%s hint must be single-line control-free text: %q", name, hint)
			}
		})
	}
}

func TestSanitizeErrorForHint(t *testing.T) {
	if got := SanitizeErrorForHint(nil); got != "" {
		t.Errorf("SanitizeErrorForHint(nil) = %q, want empty", got)
	}
	hostile := errors.New("Error 403\x1b[31m\r\ninjected\u202ebidi\x00tail")
	got := SanitizeErrorForHint(hostile)
	if strings.ContainsAny(got, "\x1b\r\n\x00\u202e") {
		t.Errorf("SanitizeErrorForHint did not strip hostile chars: %q", got)
	}
	if !strings.Contains(got, "Error 403") || !strings.Contains(got, "injected") {
		t.Errorf("SanitizeErrorForHint lost readable content: %q", got)
	}

	long := errors.New(strings.Repeat("a", 500))
	if gotLong := SanitizeErrorForHint(long); len([]rune(gotLong)) > maxSanitizedErrorRunes {
		t.Errorf("SanitizeErrorForHint length = %d, want <= %d", len([]rune(gotLong)), maxSanitizedErrorRunes)
	}
}

func TestWrapHubPermissionDenied(t *testing.T) {
	if got := WrapHubPermissionDenied("download object", nil); got != nil {
		t.Fatalf("expected nil, got %v", got)
	}
	g403 := &googleapi.Error{Code: http.StatusForbidden, Message: "denied"}
	wrapped := WrapHubPermissionDenied("download object", g403)
	if !errors.Is(wrapped, g403) {
		t.Errorf("WrapHubPermissionDenied broke errors.Is chain")
	}
	if !IsPermissionDenied(wrapped) {
		t.Errorf("WrapHubPermissionDenied broke IsPermissionDenied")
	}
	if !strings.Contains(wrapped.Error(), HubPermissionDeniedHint()) {
		t.Errorf("WrapHubPermissionDenied missing hub hint: %q", wrapped.Error())
	}

	g404 := &googleapi.Error{Code: http.StatusNotFound, Message: "missing"}
	wrapped404 := WrapHubPermissionDenied("download object", g404)
	if strings.Contains(wrapped404.Error(), HubPermissionDeniedHint()) {
		t.Errorf("WrapHubPermissionDenied must not attach 403 hint to 404: %q", wrapped404.Error())
	}
}
