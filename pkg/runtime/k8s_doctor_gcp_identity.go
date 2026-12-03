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

package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/GoogleCloudPlatform/scion/pkg/k8s"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

const (
	// gcpIdentityCheck names the Kubernetes doctor preflight check that reports
	// the pod's GCP identity and Workload Identity binding status.
	gcpIdentityCheck = "gcp-identity"

	// defaultGCPMetadataBaseURL is the GCE/GKE link-local metadata server
	// address. Using the link-local IP directly avoids DNS lookups and never
	// honours environment proxies.
	defaultGCPMetadataBaseURL = "http://169.254.169.254"

	// Only identity-fact paths are queried; token and identity-token endpoints
	// are never requested so no credentials or key material are ever handled.
	gcpMetadataEmailPath     = "/computeMetadata/v1/instance/service-accounts/default/email"
	gcpMetadataProjectIDPath = "/computeMetadata/v1/project/project-id"

	gcpMetadataFlavorHeader = "Metadata-Flavor"
	gcpMetadataFlavorGoogle = "Google"

	gcpMetadataProbeTimeout     = 2 * time.Second
	gcpMetadataDialTimeout      = 1 * time.Second
	gcpMetadataMaxResponseBytes = 4096
	gcpIdentityMaxValueLen      = 256

	gcpIdentityDocsURL = "https://googlecloudplatform.github.io/scion/hosted/ha/kubernetes/#gcp-identity-modes-on-kubernetes"
)

type gcpMetaValueStatus int

const (
	gcpMetaStatusOK gcpMetaValueStatus = iota
	gcpMetaStatusNotFound
	gcpMetaStatusUnavailable
	gcpMetaStatusTimeout
	gcpMetaStatusMalformed
	gcpMetaStatusOversized
)

type gcpMetaFetchResult struct {
	value  string
	status gcpMetaValueStatus
}

type workloadIdentityBindingStatus int

const (
	wiBindingPresent workloadIdentityBindingStatus = iota
	wiBindingAbsent
	wiBindingUnknown
)

type workloadIdentityBinding struct {
	status   workloadIdentityBindingStatus
	gsaEmail string
	saName   string
}

// newGCPMetadataHTTPClient builds a bounded HTTP client for querying the GCE
// metadata server: no environment proxy, no redirect following, bounded dial
// and request timeouts.
func newGCPMetadataHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = gcpMetadataProbeTimeout
	}
	dialTimeout := min(gcpMetadataDialTimeout, timeout)
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:             nil,
			DialContext:       (&net.Dialer{Timeout: dialTimeout}).DialContext,
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// checkPodGCPIdentity reports the pod's effective GCP identity facts (service
// account email, GCP project ID, and whether the namespace's default
// ServiceAccount carries a GKE Workload Identity binding). It is read-only,
// bounded in time and response size, never requests tokens or key material,
// sanitizes output against control characters, and fails soft when not on GCP.
func (r *KubernetesRuntime) checkPodGCPIdentity(namespace string) CheckResult {
	ctx, cancel := r.diagnosticContext()
	defer cancel()

	wi := r.probeWorkloadIdentityBinding(ctx, namespace, "default")
	wiSummary := formatWorkloadIdentityBinding(wi, namespace)

	// Avoid dialing the link-local metadata IP in unit tests that construct a
	// fake k8s client (ConnUnknown) without injecting a fake metadata server.
	if r.gcpMetadataBaseURL == "" && r.gcpMetadataClient == nil &&
		r.Client != nil && r.Client.Connection == k8s.ConnUnknown {
		return CheckResult{
			Name:    gcpIdentityCheck,
			Status:  "info",
			Message: fmt.Sprintf("GCP metadata server not probed (test/unknown cluster connection); %s", wiSummary),
		}
	}

	timeout := r.gcpMetadataTimeout
	if timeout <= 0 {
		timeout = gcpMetadataProbeTimeout
	}
	client := r.gcpMetadataClient
	if client == nil {
		client = newGCPMetadataHTTPClient(timeout)
	}
	baseURL := strings.TrimRight(r.gcpMetadataBaseURL, "/")
	if baseURL == "" {
		baseURL = defaultGCPMetadataBaseURL
	}

	probeCtx, probeCancel := context.WithTimeout(ctx, timeout)
	defer probeCancel()

	emailRes := fetchGCPMetadataValue(probeCtx, client, baseURL, gcpMetadataEmailPath, isValidGCPServiceAccountEmail)
	if emailRes.status == gcpMetaStatusUnavailable {
		return CheckResult{
			Name:        gcpIdentityCheck,
			Status:      "info",
			Message:     fmt.Sprintf("GCP metadata server not reachable (not running on GCP or metadata unavailable); %s", wiSummary),
			Remediation: gcpIdentityRemediation(wi),
		}
	}
	if emailRes.status == gcpMetaStatusTimeout {
		return CheckResult{
			Name:        gcpIdentityCheck,
			Status:      "warn",
			Message:     fmt.Sprintf("GCP metadata server timed out after %s; %s", timeout, wiSummary),
			Remediation: gcpIdentityRemediation(wi),
		}
	}

	projRes := fetchGCPMetadataValue(probeCtx, client, baseURL, gcpMetadataProjectIDPath, isValidGCPProjectID)
	if projRes.status == gcpMetaStatusTimeout {
		return CheckResult{
			Name:        gcpIdentityCheck,
			Status:      "warn",
			Message:     fmt.Sprintf("GCP metadata server timed out after %s; %s", timeout, wiSummary),
			Remediation: gcpIdentityRemediation(wi),
		}
	}

	if emailRes.status == gcpMetaStatusOversized || projRes.status == gcpMetaStatusOversized {
		return CheckResult{
			Name:        gcpIdentityCheck,
			Status:      "warn",
			Message:     fmt.Sprintf("GCP metadata server returned an oversized response; %s", wiSummary),
			Remediation: gcpIdentityRemediation(wi),
		}
	}
	if emailRes.status == gcpMetaStatusMalformed || projRes.status == gcpMetaStatusMalformed {
		return CheckResult{
			Name:        gcpIdentityCheck,
			Status:      "warn",
			Message:     fmt.Sprintf("GCP metadata server returned a malformed response; %s", wiSummary),
			Remediation: gcpIdentityRemediation(wi),
		}
	}

	if emailRes.status == gcpMetaStatusOK {
		parts := []string{fmt.Sprintf("service account=%s", emailRes.value)}
		if projRes.status == gcpMetaStatusOK {
			parts = append(parts, fmt.Sprintf("project=%s", projRes.value))
		}
		parts = append(parts, wiSummary)
		return CheckResult{
			Name:        gcpIdentityCheck,
			Status:      "info",
			Message:     strings.Join(parts, ", "),
			Remediation: gcpIdentityRemediation(wi),
		}
	}

	if emailRes.status == gcpMetaStatusNotFound {
		msg := "no default GCP service account on metadata server"
		if projRes.status == gcpMetaStatusOK {
			msg = fmt.Sprintf("%s (project=%s)", msg, projRes.value)
		}
		return CheckResult{
			Name:        gcpIdentityCheck,
			Status:      "info",
			Message:     fmt.Sprintf("%s; %s", msg, wiSummary),
			Remediation: gcpIdentityRemediation(wi),
		}
	}

	return CheckResult{
		Name:        gcpIdentityCheck,
		Status:      "info",
		Message:     fmt.Sprintf("GCP metadata server not reachable (not running on GCP or metadata unavailable); %s", wiSummary),
		Remediation: gcpIdentityRemediation(wi),
	}
}

func fetchGCPMetadataValue(ctx context.Context, client *http.Client, baseURL, path string, validate func(string) bool) gcpMetaFetchResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+path, nil)
	if err != nil {
		return gcpMetaFetchResult{status: gcpMetaStatusUnavailable}
	}
	req.Header.Set(gcpMetadataFlavorHeader, gcpMetadataFlavorGoogle)

	resp, err := client.Do(req)
	if err != nil {
		if isTimeoutErr(ctx, err) {
			return gcpMetaFetchResult{status: gcpMetaStatusTimeout}
		}
		return gcpMetaFetchResult{status: gcpMetaStatusUnavailable}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, gcpMetadataMaxResponseBytes))
		_ = resp.Body.Close()
	}()

	if resp.Header.Get(gcpMetadataFlavorHeader) != gcpMetadataFlavorGoogle {
		return gcpMetaFetchResult{status: gcpMetaStatusUnavailable}
	}

	switch resp.StatusCode {
	case http.StatusNotFound:
		return gcpMetaFetchResult{status: gcpMetaStatusNotFound}
	case http.StatusOK:
		// continue
	default:
		return gcpMetaFetchResult{status: gcpMetaStatusMalformed}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, gcpMetadataMaxResponseBytes+1))
	if err != nil {
		if isTimeoutErr(ctx, err) {
			return gcpMetaFetchResult{status: gcpMetaStatusTimeout}
		}
		return gcpMetaFetchResult{status: gcpMetaStatusUnavailable}
	}
	if len(body) > gcpMetadataMaxResponseBytes {
		return gcpMetaFetchResult{status: gcpMetaStatusOversized}
	}

	// Reject multi-line responses before sanitization so line injection cannot
	// masquerade as a valid identity fact.
	trimmed := strings.TrimRight(string(body), "\r\n")
	if strings.ContainsAny(trimmed, "\r\n") {
		return gcpMetaFetchResult{status: gcpMetaStatusMalformed}
	}
	cleaned := strings.TrimSpace(util.StripControlChars(trimmed))
	if !validate(cleaned) {
		return gcpMetaFetchResult{status: gcpMetaStatusMalformed}
	}
	return gcpMetaFetchResult{value: cleaned, status: gcpMetaStatusOK}
}

func isTimeoutErr(ctx context.Context, err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func isValidGCPServiceAccountEmail(s string) bool {
	if s == "" || len(s) > gcpIdentityMaxValueLen {
		return false
	}
	local, domain, ok := strings.Cut(s, "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") || !strings.Contains(domain, ".") {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c >= 0x7f || c == '<' || c == '>' || c == '"' || c == '\'' || c == '[' || c == ']' {
			return false
		}
	}
	return true
}

func isValidGCPProjectID(s string) bool {
	if s == "" || len(s) > gcpIdentityMaxValueLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		isAllowedPunct := c == '-' || c == ':' || c == '.'
		if !isLower && !isDigit && !isAllowedPunct {
			return false
		}
	}
	return true
}

func (r *KubernetesRuntime) probeWorkloadIdentityBinding(ctx context.Context, namespace, saName string) workloadIdentityBinding {
	res := workloadIdentityBinding{status: wiBindingUnknown, saName: saName}
	if r.Client == nil || r.Client.Clientset == nil {
		return res
	}
	sa, err := r.Client.Clientset.CoreV1().ServiceAccounts(namespace).Get(ctx, saName, metav1.GetOptions{})
	if err != nil {
		if k8serrors.IsNotFound(err) {
			res.status = wiBindingAbsent
		}
		return res
	}
	raw := sa.Annotations[k8s.WorkloadIdentityGSAAnnotation]
	gsa := sanitizeSingleLineIdentity(raw)
	if gsa == "" {
		res.status = wiBindingAbsent
		return res
	}
	res.status = wiBindingPresent
	res.gsaEmail = gsa
	return res
}

func sanitizeSingleLineIdentity(s string) string {
	s = util.StripControlChars(s)
	s = strings.NewReplacer("\r", "", "\n", "").Replace(s)
	s = strings.TrimSpace(s)
	if len(s) > gcpIdentityMaxValueLen {
		s = s[:gcpIdentityMaxValueLen]
	}
	return s
}

func formatWorkloadIdentityBinding(wi workloadIdentityBinding, namespace string) string {
	ns := sanitizeSingleLineIdentity(namespace)
	switch wi.status {
	case wiBindingPresent:
		return fmt.Sprintf("workload identity binding=present (%s) on ServiceAccount %q in namespace %q", wi.gsaEmail, wi.saName, ns)
	case wiBindingAbsent:
		return fmt.Sprintf("workload identity binding=absent on ServiceAccount %q in namespace %q", wi.saName, ns)
	default:
		return fmt.Sprintf("workload identity binding=unknown (could not read ServiceAccount %q in namespace %q)", wi.saName, ns)
	}
}

func gcpIdentityRemediation(wi workloadIdentityBinding) string {
	if wi.status == wiBindingPresent {
		return ""
	}
	return "Grant required GCP IAM roles (for example GCS bucket access) to the pod's effective GCP identity " +
		"(assigned service account, profile default, or node identity), or configure Workload Identity. See " + gcpIdentityDocsURL
}
