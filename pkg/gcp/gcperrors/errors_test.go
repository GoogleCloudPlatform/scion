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
			name:       "GCS 403 JSON accessDenied",
			statusCode: http.StatusForbidden,
			body: `{
				"error": {
					"code": 403,
					"message": "Access denied.",
					"errors": [{"message": "Access denied.", "domain": "global", "reason": "accessDenied"}]
				}
			}`,
			want: true,
		},
		{
			name:       "GCS 403 JSON insufficientPermissions",
			statusCode: http.StatusForbidden,
			body: `{
				"error": {
					"code": 403,
					"message": "Insufficient Permission",
					"errors": [{"message": "Insufficient Permission", "domain": "global", "reason": "insufficientPermissions"}]
				}
			}`,
			want: true,
		},
		{
			name:       "GCS 403 JSON rateLimitExceeded",
			statusCode: http.StatusForbidden,
			body: `{
				"error": {
					"code": 403,
					"message": "Rate Limit Exceeded",
					"errors": [{"message": "Rate Limit Exceeded", "domain": "usageLimits", "reason": "rateLimitExceeded"}]
				}
			}`,
			want: false,
		},
		{
			name:       "GCS 403 JSON userRateLimitExceeded",
			statusCode: http.StatusForbidden,
			body: `{
				"error": {
					"code": 403,
					"message": "User Rate Limit Exceeded",
					"errors": [{"message": "User Rate Limit Exceeded", "domain": "usageLimits", "reason": "userRateLimitExceeded"}]
				}
			}`,
			want: false,
		},
		{
			name:       "GCS 403 JSON quotaExceeded",
			statusCode: http.StatusForbidden,
			body: `{
				"error": {
					"code": 403,
					"message": "Quota exceeded",
					"errors": [{"message": "Quota exceeded", "domain": "usageLimits", "reason": "quotaExceeded"}]
				}
			}`,
			want: false,
		},
		{
			name:       "GCS 403 JSON dailyLimitExceeded",
			statusCode: http.StatusForbidden,
			body: `{
				"error": {
					"code": 403,
					"message": "Daily Limit Exceeded",
					"errors": [{"message": "Daily Limit Exceeded", "domain": "usageLimits", "reason": "dailyLimitExceeded"}]
				}
			}`,
			want: false,
		},
		{
			name:       "GCS 403 JSON accessNotConfigured",
			statusCode: http.StatusForbidden,
			body: `{
				"error": {
					"code": 403,
					"message": "Cloud Storage JSON API has not been used in project 12345 before or it is disabled.",
					"errors": [{"message": "Access Not Configured", "domain": "usageLimits", "reason": "accessNotConfigured"}]
				}
			}`,
			want: false,
		},
		{
			name:       "GCS 403 JSON accountDisabled",
			statusCode: http.StatusForbidden,
			body: `{
				"error": {
					"code": 403,
					"message": "The account for bucket has been disabled.",
					"errors": [{"message": "Account disabled", "domain": "global", "reason": "accountDisabled"}]
				}
			}`,
			want: false,
		},
		{
			name:       "GCS 403 JSON retentionPolicyNotMet",
			statusCode: http.StatusForbidden,
			body: `{
				"error": {
					"code": 403,
					"message": "Object is subject to bucket's retention policy and cannot be deleted or overwritten.",
					"errors": [{"message": "Retention policy not met", "domain": "global", "reason": "retentionPolicyNotMet"}]
				}
			}`,
			want: false,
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
		{
			name: "googleapi 403 reason forbidden",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "caller does not have storage.objects.get access",
				Errors:  []googleapi.ErrorItem{{Reason: "forbidden"}},
			},
			want: true,
		},
		{
			name: "googleapi 403 reason accessDenied",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "Access denied",
				Errors:  []googleapi.ErrorItem{{Reason: "accessDenied"}},
			},
			want: true,
		},
		{
			name: "googleapi 403 reason insufficientPermissions",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "Insufficient Permission",
				Errors:  []googleapi.ErrorItem{{Reason: "insufficientPermissions"}},
			},
			want: true,
		},
		{
			name: "googleapi 403 reason permissionDenied",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "Permission denied",
				Errors:  []googleapi.ErrorItem{{Reason: "permissionDenied"}},
			},
			want: true,
		},
		{
			name: "wrapped googleapi 403 reason forbidden",
			err: fmt.Errorf("download: %w", &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "Permission 'storage.objects.get' denied",
				Errors:  []googleapi.ErrorItem{{Reason: "forbidden"}},
			}),
			want: true,
		},
		{
			name: "bare googleapi 403 with standard permission-denied message",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "sa@proj.iam.gserviceaccount.com does not have storage.objects.get access to the Google Cloud Storage object.",
			},
			want: true,
		},
		{
			name: "bare googleapi 403 with Permission denied message",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "Permission 'storage.buckets.get' denied on resource",
			},
			want: true,
		},
		{
			name: "bare googleapi 403 with empty message",
			err:  &googleapi.Error{Code: http.StatusForbidden},
			want: false,
		},
		{
			name: "bare googleapi 403 with generic Forbidden message only",
			err:  &googleapi.Error{Code: http.StatusForbidden, Message: "Forbidden"},
			want: false,
		},
		{
			name: "bare googleapi 403 with rate limit message",
			err:  &googleapi.Error{Code: http.StatusForbidden, Message: "Rate Limit Exceeded"},
			want: false,
		},
		{
			name: "bare googleapi 403 with rateLimitExceeded in Body",
			err:  &googleapi.Error{Code: http.StatusForbidden, Message: "Permission denied", Body: `{"reason":"rateLimitExceeded"}`},
			want: false,
		},
		{
			name: "googleapi 403 rateLimitExceeded",
			err:  &googleapi.Error{Code: http.StatusForbidden, Message: "Rate Limit Exceeded", Errors: []googleapi.ErrorItem{{Reason: "rateLimitExceeded"}}},
			want: false,
		},
		{
			name: "googleapi 403 userRateLimitExceeded",
			err:  &googleapi.Error{Code: http.StatusForbidden, Message: "User Rate Limit Exceeded", Errors: []googleapi.ErrorItem{{Reason: "userRateLimitExceeded"}}},
			want: false,
		},
		{
			name: "googleapi 403 quotaExceeded",
			err:  &googleapi.Error{Code: http.StatusForbidden, Message: "Quota exceeded", Errors: []googleapi.ErrorItem{{Reason: "quotaExceeded"}}},
			want: false,
		},
		{
			name: "googleapi 403 dailyLimitExceeded",
			err:  &googleapi.Error{Code: http.StatusForbidden, Message: "Daily Limit Exceeded", Errors: []googleapi.ErrorItem{{Reason: "dailyLimitExceeded"}}},
			want: false,
		},
		{
			name: "googleapi 403 accessNotConfigured",
			err:  &googleapi.Error{Code: http.StatusForbidden, Message: "API disabled", Errors: []googleapi.ErrorItem{{Reason: "accessNotConfigured"}}},
			want: false,
		},
		{
			name: "googleapi 403 serviceDisabled",
			err:  &googleapi.Error{Code: http.StatusForbidden, Message: "Service disabled", Errors: []googleapi.ErrorItem{{Reason: "serviceDisabled"}}},
			want: false,
		},
		{
			name: "googleapi 403 accountDisabled",
			err:  &googleapi.Error{Code: http.StatusForbidden, Message: "Account disabled", Errors: []googleapi.ErrorItem{{Reason: "accountDisabled"}}},
			want: false,
		},
		{
			name: "googleapi 403 retentionPolicyNotMet",
			err:  &googleapi.Error{Code: http.StatusForbidden, Message: "Retention policy not met", Errors: []googleapi.ErrorItem{{Reason: "retentionPolicyNotMet"}}},
			want: false,
		},
		{
			name: "wrapped googleapi 403 quotaExceeded",
			err:  fmt.Errorf("upload: %w", &googleapi.Error{Code: http.StatusForbidden, Message: "Quota exceeded", Errors: []googleapi.ErrorItem{{Reason: "quotaExceeded"}}}),
			want: false,
		},
		{
			name: "googleapi 403 mixed forbidden and rateLimitExceeded",
			err: &googleapi.Error{
				Code: http.StatusForbidden,
				Errors: []googleapi.ErrorItem{
					{Reason: "forbidden"},
					{Reason: "rateLimitExceeded"},
				},
			},
			want: false,
		},
		{
			name: "googleapi 403 unknown non-permission reason",
			err:  &googleapi.Error{Code: http.StatusForbidden, Message: "Unknown policy", Errors: []googleapi.ErrorItem{{Reason: "billingNotEnabled"}}},
			want: false,
		},
		{name: "googleapi 404 even with PERMISSION_DENIED text", err: &googleapi.Error{Code: http.StatusNotFound, Message: "PERMISSION_DENIED"}, want: false},
		{name: "googleapi 401", err: &googleapi.Error{Code: http.StatusUnauthorized, Message: "unauthorized"}, want: false},
		{name: "grpc PermissionDenied", err: status.Error(codes.PermissionDenied, "caller lacks permission"), want: true},
		{name: "wrapped grpc PermissionDenied", err: fmt.Errorf("iam call: %w", status.Error(codes.PermissionDenied, "denied")), want: true},
		{name: "grpc Unauthenticated", err: status.Error(codes.Unauthenticated, "invalid token"), want: false},
		{name: "grpc NotFound with PERMISSION_DENIED text", err: status.Error(codes.NotFound, "PERMISSION_DENIED"), want: false},
		{name: "rclone googleapi Error 403 forbidden", err: errors.New("rclone sync failed: googleapi: Error 403: caller does not have storage.objects.list access, forbidden"), want: true},
		{name: "rclone got HTTP response code 403 AccessDenied", err: errors.New("failed to create source fs: googleapi: got HTTP response code 403 with body: AccessDenied"), want: true},
		{name: "rclone googleapi Error 403 rateLimitExceeded", err: errors.New("rclone sync failed: googleapi: Error 403: Rate Limit Exceeded, rateLimitExceeded"), want: false},
		{name: "rclone googleapi Error 403 userRateLimitExceeded", err: errors.New("rclone sync failed: googleapi: Error 403: User Rate Limit Exceeded, userRateLimitExceeded"), want: false},
		{name: "rclone googleapi Error 403 quotaExceeded", err: errors.New("rclone sync failed: googleapi: Error 403: Quota exceeded, quotaExceeded"), want: false},
		{name: "rclone googleapi Error 403 dailyLimitExceeded", err: errors.New("rclone sync failed: googleapi: Error 403: Daily Limit Exceeded, dailyLimitExceeded"), want: false},
		{name: "rclone googleapi Error 403 accessNotConfigured", err: errors.New("rclone sync failed: googleapi: Error 403: Cloud Storage JSON API has not been used in project 123 before or it is disabled, accessNotConfigured"), want: false},
		{name: "rclone googleapi Error 403 accountDisabled", err: errors.New("rclone sync failed: googleapi: Error 403: The account for bucket has been disabled, accountDisabled"), want: false},
		{name: "rclone googleapi Error 403 retentionPolicyNotMet", err: errors.New("rclone sync failed: googleapi: Error 403: Object is subject to bucket's retention policy, retentionPolicyNotMet"), want: false},
		{name: "rclone googleapi Error 403 retentionPolicyNotMet mentioning storage.objects.", err: errors.New("rclone sync failed: googleapi: Error 403: storage.objects.delete blocked by retention policy, retentionPolicyNotMet"), want: false},
		{name: "PERMISSION_DENIED string with accessNotConfigured", err: errors.New("rpc failed: PERMISSION_DENIED: Cloud Storage API has not been used in project 123 (accessNotConfigured)"), want: false},
		{name: "rclone googleapi Error 403 bare without permission marker", err: errors.New("rclone sync failed: googleapi: Error 403: unknown upstream error"), want: false},
		{name: "rclone got HTTP response code 403 bare without permission marker", err: errors.New("googleapi: got HTTP response code 403 with body: upstream rejected"), want: false},
		{name: "canonical PERMISSION_DENIED string", err: errors.New("rpc failed: PERMISSION_DENIED on resource"), want: true},
		{name: "Error 403 with storage.objects marker", err: errors.New("Error 403: storage.objects.get denied"), want: true},
		{name: "Error 403 with AccessDenied marker", err: errors.New("Error 403: AccessDenied"), want: true},
		{name: "Error 403 with googleapis.com only (no permission marker)", err: errors.New("Error 403: storage.googleapis.com rejected request"), want: false},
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

func TestWrapHubPermissionDenied(t *testing.T) {
	if got := WrapHubPermissionDenied("download object", nil); got != nil {
		t.Fatalf("expected nil, got %v", got)
	}
	g403 := &googleapi.Error{
		Code:    http.StatusForbidden,
		Message: "Permission 'storage.objects.get' denied",
		Errors:  []googleapi.ErrorItem{{Reason: "forbidden"}},
	}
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
