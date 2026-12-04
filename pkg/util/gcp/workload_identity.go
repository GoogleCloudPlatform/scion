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

package gcp

import "strings"

// WorkloadIdentityPoolSuffix is the canonical suffix of a GKE Workload Identity
// Federation pool principal ("<project-id>.svc.id.goog").
const WorkloadIdentityPoolSuffix = ".svc.id.goog"

const maxWorkloadIdentityPoolPrincipalLen = 256

// IsWorkloadIdentityPoolPrincipal validates a GKE Workload Identity Federation
// pool principal of the form "<project-id>.svc.id.goog" (or domain-scoped
// "<project-id>.<domain>.svc.id.goog"), which GKE's metadata server may return
// when a pod's KSA has no GSA impersonation annotation.
//
// Validation enforces:
//   - total length in (0, 256]
//   - a single exact ".svc.id.goog" suffix (not embedded in the prefix or followed by extra text)
//   - prefix starts with a lowercase ASCII letter ('a'-'z')
//   - every dot-separated label in prefix is a non-empty lowercase ASCII DNS
//     label (1..63 chars of [a-z0-9-], starting and ending with [a-z0-9], so no
//     empty labels, no leading/trailing hyphens, and no hyphens adjacent to dots)
func IsWorkloadIdentityPoolPrincipal(s string) bool {
	if s == "" || len(s) > maxWorkloadIdentityPoolPrincipalLen {
		return false
	}
	prefix, ok := strings.CutSuffix(s, WorkloadIdentityPoolSuffix)
	if !ok || prefix == "" {
		return false
	}
	if strings.Contains(prefix, WorkloadIdentityPoolSuffix) || prefix == strings.TrimPrefix(WorkloadIdentityPoolSuffix, ".") {
		return false
	}
	if prefix[0] < 'a' || prefix[0] > 'z' {
		return false
	}
	for _, label := range strings.Split(prefix, ".") {
		if !isLowerDNSLabel(label) {
			return false
		}
	}
	return true
}

func isLowerDNSLabel(label string) bool {
	if len(label) == 0 || len(label) > 63 {
		return false
	}
	if !isLowerAlnum(label[0]) || !isLowerAlnum(label[len(label)-1]) {
		return false
	}
	for i := 0; i < len(label); i++ {
		c := label[i]
		if !isLowerAlnum(c) && c != '-' {
			return false
		}
	}
	return true
}

func isLowerAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}

// IsValidGCPServiceAccountEmail reports whether s is a bounded, ASCII-only
// GCP service account email (e.g. "sa@project.iam.gserviceaccount.com" or
// "123456-compute@developer.gserviceaccount.com"). Control characters,
// whitespace, slashes, HTML/punctuation injection, and values exceeding 256
// bytes are rejected.
func IsValidGCPServiceAccountEmail(s string) bool {
	if s == "" || len(s) > maxWorkloadIdentityPoolPrincipalLen {
		return false
	}
	local, domain, ok := strings.Cut(s, "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") || !strings.Contains(domain, ".") {
		return false
	}
	if domain[0] == '.' || domain[len(domain)-1] == '.' || domain[0] == '-' || domain[len(domain)-1] == '-' || strings.Contains(domain, "..") {
		return false
	}
	for i := 0; i < len(local); i++ {
		c := local[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		isAllowedPunct := c == '.' || c == '_' || c == '-'
		if !isAlpha && !isDigit && !isAllowedPunct {
			return false
		}
	}
	for i := 0; i < len(domain); i++ {
		c := domain[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		isAllowedPunct := c == '.' || c == '-'
		if !isAlpha && !isDigit && !isAllowedPunct {
			return false
		}
	}
	return true
}

// IsValidGCPIdentityValue reports whether s is either a valid GCP service
// account email or a valid GKE Workload Identity Federation pool principal.
func IsValidGCPIdentityValue(s string) bool {
	return IsValidGCPServiceAccountEmail(s) || IsWorkloadIdentityPoolPrincipal(s)
}
