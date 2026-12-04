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

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/k8s"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

const (
	// gcpIdentityCheck names the Kubernetes doctor preflight check that reports
	// the doctor pod's GCP identity (when running in-cluster) and the namespace
	// default ServiceAccount's Workload Identity binding status.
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
	gcpMetaStatusHTTPError
	gcpMetaStatusMalformed
	gcpMetaStatusOversized
	gcpMetaStatusUnrecognised
)

type gcpMetaFetchResult struct {
	value      string
	status     gcpMetaValueStatus
	httpStatus int
}

type workloadIdentityBindingStatus int

const (
	wiBindingPresent workloadIdentityBindingStatus = iota
	wiBindingAbsent
	wiBindingInvalid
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

// checkDoctorGCPIdentity reports the doctor pod's own GCP identity facts when
// running in-cluster (service account email and GCP project ID) and whether the
// namespace's default ServiceAccount carries a GKE Workload Identity binding.
// It never probes the metadata server from outside the cluster (where it would
// observe the operator's host rather than a cluster pod). It is read-only,
// bounded in time and response size, never requests tokens or key material,
// sanitizes output against control characters, and fails soft when not on GCP.
func (r *KubernetesRuntime) checkDoctorGCPIdentity(namespace string) CheckResult {
	ctx, cancel := r.diagnosticContext()
	defer cancel()

	wi := r.probeWorkloadIdentityBinding(ctx, namespace, "default")
	wiSummary := formatWorkloadIdentityBinding(wi, namespace)

	// Only probe the GCE metadata server when doctor itself runs in-cluster.
	// Outside the cluster (kubeconfig or unknown connection), the link-local
	// metadata server belongs to the operator's host (for example a GCE VM or
	// Cloud Shell), not to any pod in the target cluster.
	if r.Client == nil || r.Client.Connection != k8s.ConnInCluster {
		return CheckResult{
			Name:        gcpIdentityCheck,
			Status:      "info",
			Message:     fmt.Sprintf("GCP metadata server not probed (doctor is not running in-cluster; agent pod GCP identity cannot be observed from outside the cluster); %s", wiSummary),
			Remediation: gcpIdentityRemediation(),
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
	if r.gcpMetadataClientObserver != nil {
		r.gcpMetadataClientObserver(client)
	}
	baseURL := strings.TrimRight(r.gcpMetadataBaseURL, "/")
	if baseURL == "" {
		baseURL = defaultGCPMetadataBaseURL
	}

	probeCtx, probeCancel := context.WithTimeout(ctx, timeout)
	defer probeCancel()

	emailRes := fetchGCPMetadataValue(probeCtx, client, baseURL, gcpMetadataEmailPath, isValidGCPIdentityValue, gcpMetaStatusUnrecognised)
	if emailRes.status == gcpMetaStatusUnavailable {
		return CheckResult{
			Name:        gcpIdentityCheck,
			Status:      "info",
			Message:     fmt.Sprintf("GCP metadata server not reachable from the doctor pod (not running on GCP or metadata unavailable); %s", wiSummary),
			Remediation: gcpIdentityRemediation(),
		}
	}
	if emailRes.status == gcpMetaStatusTimeout {
		return CheckResult{
			Name:        gcpIdentityCheck,
			Status:      "warn",
			Message:     fmt.Sprintf("GCP metadata server timed out from the doctor pod after %s; %s", timeout, wiSummary),
			Remediation: gcpIdentityRemediation(),
		}
	}
	if emailRes.status == gcpMetaStatusHTTPError {
		return CheckResult{
			Name:        gcpIdentityCheck,
			Status:      "warn",
			Message:     fmt.Sprintf("GCP metadata server error (HTTP %d) from the doctor pod; %s", emailRes.httpStatus, wiSummary),
			Remediation: gcpIdentityRemediation(),
		}
	}

	projRes := fetchGCPMetadataValue(probeCtx, client, baseURL, gcpMetadataProjectIDPath, isValidGCPProjectID, gcpMetaStatusMalformed)
	if projRes.status == gcpMetaStatusTimeout {
		return CheckResult{
			Name:        gcpIdentityCheck,
			Status:      "warn",
			Message:     fmt.Sprintf("GCP metadata server timed out from the doctor pod after %s; %s", timeout, wiSummary),
			Remediation: gcpIdentityRemediation(),
		}
	}
	if projRes.status == gcpMetaStatusHTTPError {
		return CheckResult{
			Name:        gcpIdentityCheck,
			Status:      "warn",
			Message:     fmt.Sprintf("GCP metadata server error (HTTP %d) from the doctor pod; %s", projRes.httpStatus, wiSummary),
			Remediation: gcpIdentityRemediation(),
		}
	}

	if emailRes.status == gcpMetaStatusOversized || projRes.status == gcpMetaStatusOversized {
		return CheckResult{
			Name:        gcpIdentityCheck,
			Status:      "warn",
			Message:     fmt.Sprintf("GCP metadata server returned an oversized response to the doctor pod; %s", wiSummary),
			Remediation: gcpIdentityRemediation(),
		}
	}
	if emailRes.status == gcpMetaStatusMalformed || projRes.status == gcpMetaStatusMalformed {
		return CheckResult{
			Name:        gcpIdentityCheck,
			Status:      "warn",
			Message:     fmt.Sprintf("GCP metadata server returned a malformed response to the doctor pod; %s", wiSummary),
			Remediation: gcpIdentityRemediation(),
		}
	}

	if emailRes.status == gcpMetaStatusOK {
		var identityPart string
		if isWorkloadIdentityPoolPrincipal(emailRes.value) {
			identityPart = fmt.Sprintf("GCP identity of the doctor pod (not agent pods): Workload Identity Federation principal of its KSA (pool=%s, no GSA impersonation)", emailRes.value)
		} else {
			identityPart = fmt.Sprintf("GCP identity of the doctor pod (not agent pods): service account=%s", emailRes.value)
		}
		parts := []string{identityPart}
		if projRes.status == gcpMetaStatusOK {
			parts = append(parts, fmt.Sprintf("project=%s", projRes.value))
		}
		return CheckResult{
			Name:        gcpIdentityCheck,
			Status:      "info",
			Message:     fmt.Sprintf("%s; %s", strings.Join(parts, ", "), wiSummary),
			Remediation: gcpIdentityRemediation(),
		}
	}

	if emailRes.status == gcpMetaStatusUnrecognised {
		msg := "GCP identity of the doctor pod (not agent pods): unrecognised identity format"
		if projRes.status == gcpMetaStatusOK {
			msg = fmt.Sprintf("%s (project=%s)", msg, projRes.value)
		}
		return CheckResult{
			Name:        gcpIdentityCheck,
			Status:      "info",
			Message:     fmt.Sprintf("%s; %s", msg, wiSummary),
			Remediation: gcpIdentityRemediation(),
		}
	}

	if emailRes.status == gcpMetaStatusNotFound {
		msg := "GCP identity of the doctor pod (not agent pods): no default GCP service account on metadata server"
		if projRes.status == gcpMetaStatusOK {
			msg = fmt.Sprintf("%s (project=%s)", msg, projRes.value)
		}
		return CheckResult{
			Name:        gcpIdentityCheck,
			Status:      "info",
			Message:     fmt.Sprintf("%s; %s", msg, wiSummary),
			Remediation: gcpIdentityRemediation(),
		}
	}

	return CheckResult{
		Name:        gcpIdentityCheck,
		Status:      "info",
		Message:     fmt.Sprintf("GCP metadata server not reachable from the doctor pod (not running on GCP or metadata unavailable); %s", wiSummary),
		Remediation: gcpIdentityRemediation(),
	}
}

func fetchGCPMetadataValue(ctx context.Context, client *http.Client, baseURL, path string, validate func(string) bool, invalidStatus gcpMetaValueStatus) gcpMetaFetchResult {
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
		return gcpMetaFetchResult{status: gcpMetaStatusHTTPError, httpStatus: resp.StatusCode}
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

	// Reject multi-line responses and values containing control or bidi
	// characters rather than sanitising them into a valid-looking value.
	trimmed := strings.TrimRight(string(body), "\r\n")
	if strings.ContainsAny(trimmed, "\r\n") || util.StripControlChars(trimmed) != trimmed {
		return gcpMetaFetchResult{status: gcpMetaStatusMalformed}
	}
	cleaned := strings.TrimSpace(trimmed)
	if cleaned == "" {
		return gcpMetaFetchResult{status: gcpMetaStatusMalformed}
	}
	if !validate(cleaned) {
		return gcpMetaFetchResult{status: invalidStatus}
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

func isValidGCPIdentityValue(s string) bool {
	return isValidGCPServiceAccountEmail(s) || isWorkloadIdentityPoolPrincipal(s)
}

// isWorkloadIdentityPoolPrincipal validates a GKE Workload Identity Federation
// pool principal of the form "<project-id>.svc.id.goog" (or domain-scoped
// "<project-id>.<domain>.svc.id.goog"), which GKE's metadata server may return
// when a pod's KSA has no GSA impersonation annotation.
func isWorkloadIdentityPoolPrincipal(s string) bool {
	if s == "" || len(s) > gcpIdentityMaxValueLen {
		return false
	}
	prefix, ok := strings.CutSuffix(s, config.WorkloadIdentityPoolSuffix)
	if !ok || prefix == "" {
		return false
	}
	if prefix[0] < 'a' || prefix[0] > 'z' {
		return false
	}
	last := prefix[len(prefix)-1]
	isLastLower := last >= 'a' && last <= 'z'
	isLastDigit := last >= '0' && last <= '9'
	if !isLastLower && !isLastDigit {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		c := prefix[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		isAllowedPunct := c == '-' || c == '.'
		if !isLower && !isDigit && !isAllowedPunct {
			return false
		}
		if c == '.' && i > 0 && prefix[i-1] == '.' {
			return false
		}
	}
	return true
}

func isValidGCPServiceAccountEmail(s string) bool {
	if s == "" || len(s) > gcpIdentityMaxValueLen {
		return false
	}
	local, domain, ok := strings.Cut(s, "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") || !strings.Contains(domain, ".") {
		return false
	}
	if domain[0] == '.' || domain[len(domain)-1] == '.' || domain[0] == '-' || domain[len(domain)-1] == '-' {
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
	if strings.TrimSpace(raw) == "" {
		res.status = wiBindingAbsent
		return res
	}
	if strings.ContainsAny(raw, "\r\n") || util.StripControlChars(raw) != raw {
		res.status = wiBindingInvalid
		return res
	}
	gsa := strings.TrimSpace(raw)
	if !isValidGCPServiceAccountEmail(gsa) {
		res.status = wiBindingInvalid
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
		count := 0
		for i := range s {
			if count == gcpIdentityMaxValueLen {
				s = s[:i]
				break
			}
			count++
		}
	}
	return s
}

func formatWorkloadIdentityBinding(wi workloadIdentityBinding, namespace string) string {
	ns := sanitizeSingleLineIdentity(namespace)
	const scopeNote = "used by passthrough/block pods without a configured KSA; assign-mode pods use mapped or discovered KSAs, which this check cannot determine"
	const presentBlockCaution = "caution: block-mode pods without kubernetes_block_service_account run as this KSA and receive this GSA; block mode's zero-privilege precondition requires the default KSA to have no iam.gke.io/gcp-service-account annotation"
	switch wi.status {
	case wiBindingPresent:
		return fmt.Sprintf("namespace %q ServiceAccount %q workload identity binding=present (%s) (%s; %s)", ns, wi.saName, wi.gsaEmail, scopeNote, presentBlockCaution)
	case wiBindingInvalid:
		return fmt.Sprintf("namespace %q ServiceAccount %q workload identity binding=invalid (%s)", ns, wi.saName, scopeNote)
	case wiBindingAbsent:
		return fmt.Sprintf("namespace %q ServiceAccount %q workload identity binding=absent (%s)", ns, wi.saName, scopeNote)
	default:
		return fmt.Sprintf("namespace %q ServiceAccount %q workload identity binding=unknown (could not read ServiceAccount; %s)", ns, wi.saName, scopeNote)
	}
}

func gcpIdentityRemediation() string {
	return "Do not grant agent IAM roles to the doctor process's identity. " +
		"To inspect an agent pod's effective GCP identity, check the pod's spec.serviceAccountName " +
		"(or kubernetes_service_account_mappings in broker settings for assign-mode pods) and that ServiceAccount's " +
		"iam.gke.io/gcp-service-account annotation. See " + gcpIdentityDocsURL
}
