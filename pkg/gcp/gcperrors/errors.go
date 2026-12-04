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
	"errors"
	"fmt"
	"net/http"
	"strings"

	"google.golang.org/api/googleapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// Kubernetes403DocsURL points operators to the Kubernetes bucket-access
	// and GCP 403 troubleshooting guide.
	Kubernetes403DocsURL = "https://googlecloudplatform.github.io/scion/hosted/ha/kubernetes/#bucket-access-and-diagnosing-403-errors"
)

// IsPermissionDenied reports whether err represents a GCP/GCS IAM/permission
// HTTP 403 or gRPC PermissionDenied response.
//
// Structured GCP errors (*googleapi.Error and non-Unknown gRPC status errors)
// are authoritative: a 404 or 401 *googleapi.Error returns false without
// falling through to string matching. HTTP 403 responses are classified by
// reason so non-permission 403s (rate limits, quotas, disabled APIs, disabled
// billing accounts, and bucket retention policies) return false rather than
// emitting an IAM grant hint. For wrapped third-party errors such as rclone's
// GCS backend, string matching rejects known non-permission 403 reasons and
// requires a GCP/GCS permission-denied marker alongside the 403 marker so
// unrelated errors (such as Kubernetes API Forbidden errors or bare "403"
// substrings) do not match.
func IsPermissionDenied(err error) bool {
	if err == nil {
		return false
	}

	var gerr *googleapi.Error
	if errors.As(err, &gerr) {
		return isGoogleAPIPermissionDenied(gerr)
	}

	if st, ok := status.FromError(err); ok && st.Code() != codes.OK && st.Code() != codes.Unknown {
		return st.Code() == codes.PermissionDenied
	}

	msg := err.Error()
	if hasNonPermission403Marker(msg) {
		return false
	}
	if strings.Contains(msg, "PERMISSION_DENIED") {
		return true
	}
	if strings.Contains(msg, "googleapi: Error 403") ||
		strings.Contains(msg, "googleapi: got HTTP response code 403") ||
		strings.Contains(msg, "Error 403") {
		return hasPermissionDeniedMessageMarker(msg) || hasForbiddenReasonToken(msg)
	}
	return false
}

func isGoogleAPIPermissionDenied(gerr *googleapi.Error) bool {
	if gerr == nil || gerr.Code != http.StatusForbidden {
		return false
	}

	if len(gerr.Errors) > 0 {
		hasAnyReason := false
		hasPermissionReason := false
		for _, item := range gerr.Errors {
			reason := strings.TrimSpace(item.Reason)
			if reason == "" {
				continue
			}
			hasAnyReason = true
			if isNonPermission403Reason(reason) {
				return false
			}
			if isPermission403Reason(reason) {
				hasPermissionReason = true
			}
		}
		if hasAnyReason {
			return hasPermissionReason
		}
	}

	// Bare HTTP 403 with no structured reason: reject non-permission markers
	// and require a standard permission-denied message form.
	if hasNonPermission403Marker(gerr.Message) || hasNonPermission403Marker(gerr.Body) {
		return false
	}
	return hasPermissionDeniedMessageMarker(gerr.Message) || hasPermissionDeniedMessageMarker(gerr.Body)
}

func isPermission403Reason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "forbidden", "accessdenied", "insufficientpermissions", "permissiondenied":
		return true
	default:
		return false
	}
}

func isNonPermission403Reason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "ratelimitexceeded",
		"userratelimitexceeded",
		"quotaexceeded",
		"dailylimitexceeded",
		"accessnotconfigured",
		"servicedisabled",
		"accountdisabled",
		"retentionpolicynotmet":
		return true
	default:
		return false
	}
}

func hasNonPermission403Marker(s string) bool {
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	for _, marker := range []string{
		"ratelimitexceeded",
		"userratelimitexceeded",
		"quotaexceeded",
		"dailylimitexceeded",
		"accessnotconfigured",
		"servicedisabled",
		"accountdisabled",
		"retentionpolicynotmet",
		"rate limit exceeded",
		"quota exceeded",
		"daily limit exceeded",
		"has not been used in project",
		"account has been disabled",
		"retention policy",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func hasPermissionDeniedMessageMarker(s string) bool {
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	for _, marker := range []string{
		"does not have",
		"storage.objects.",
		"storage.buckets.",
		"permission_denied",
		"permission denied",
		"accessdenied",
		"access denied",
		"insufficientpermissions",
		"insufficient permission",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return strings.Contains(lower, "permission") && strings.Contains(lower, "denied")
}

func hasForbiddenReasonToken(s string) bool {
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	return strings.Contains(lower, ", forbidden") || strings.Contains(lower, "reason: forbidden")
}

// BrokerPermissionDeniedHint returns a fixed operator-facing troubleshooting
// hint for Runtime Broker server logs when a broker-side GCP/GCS call fails
// with HTTP 403. It names only the broker's own identity (never conflating it
// with an agent pod's identity) and never suggests granting IAM roles to a
// different identity.
func BrokerPermissionDeniedHint() string {
	return "GCP returned HTTP 403 Permission Denied to the runtime broker. " +
		"Check the GCP identity that the runtime broker process runs as (not an agent pod's identity): " +
		"on GKE, verify the broker's Kubernetes ServiceAccount iam.gke.io/gcp-service-account annotation, " +
		"its roles/iam.workloadIdentityUser binding, and the IAM role on the target bucket or API. " +
		"Do not grant agent IAM roles to the broker's identity or vice versa. See " + Kubernetes403DocsURL
}

// HubPermissionDeniedHint returns a fixed operator-facing troubleshooting hint
// for Hub server logs when a Hub-side GCP/GCS call fails with HTTP 403.
func HubPermissionDeniedHint() string {
	return "GCP returned HTTP 403 Permission Denied to the Hub. " +
		"Check the GCP identity that the Hub process runs as (not an agent pod's or runtime broker's identity): " +
		"on GKE, verify the Hub's Kubernetes ServiceAccount iam.gke.io/gcp-service-account annotation, " +
		"its roles/iam.workloadIdentityUser binding, and the IAM role on the target bucket or API. " +
		"Do not grant agent IAM roles to the Hub's identity or vice versa. See " + Kubernetes403DocsURL
}

// BrokerPermissionDeniedClientHint returns a fixed, redacted, client-safe hint
// for Hub HTTP error envelopes when a runtime broker fails with
// api.BrokerRuntimeCauseGCPPermissionDenied. It contains no bucket, object,
// project, or service account details.
func BrokerPermissionDeniedClientHint() string {
	return "The runtime broker received HTTP 403 Permission Denied from a GCP API. " +
		"Ask a cluster operator to check the GCP identity the runtime broker runs as " +
		"(on GKE, its Kubernetes ServiceAccount's iam.gke.io/gcp-service-account annotation " +
		"and roles/iam.workloadIdentityUser binding) and ensure that identity has the required IAM role. " +
		"Do not grant agent IAM roles to a different identity. See " + Kubernetes403DocsURL
}

// WrapHubPermissionDenied wraps err with "failed to <op>: %w", appending
// HubPermissionDeniedHint when IsPermissionDenied(err) is true. The original
// error chain is preserved for errors.Is / errors.As.
func WrapHubPermissionDenied(op string, err error) error {
	if err == nil {
		return nil
	}
	if IsPermissionDenied(err) {
		return fmt.Errorf("failed to %s: %w (hint: %s)", op, err, HubPermissionDeniedHint())
	}
	return fmt.Errorf("failed to %s: %w", op, err)
}
