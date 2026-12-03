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
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/GoogleCloudPlatform/scion/pkg/k8s"
)

func gcpIdentityDoctorRuntime(t *testing.T, baseURL string, objs ...k8sruntime.Object) (*KubernetesRuntime, *k8sfake.Clientset) {
	t.Helper()
	objs = append(objs, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "agents"}})
	clientset := k8sfake.NewClientset(objs...)
	client := k8s.NewTestClient(fake.NewSimpleDynamicClient(k8sruntime.NewScheme()), clientset)
	client.Connection = k8s.ConnInCluster
	rt := NewKubernetesRuntime(client)
	rt.DefaultNamespace = "agents"
	rt.gcpMetadataBaseURL = baseURL
	rt.gcpMetadataTimeout = 500 * time.Millisecond
	return rt, clientset
}

func assertNoControlChars(t *testing.T, s string) {
	t.Helper()
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || unicode.Is(unicode.Cf, r) {
			t.Errorf("string %q contains disallowed control/format rune %U", s, r)
		}
	}
}

func TestDiagnosticsGCPIdentity_PresentWithWorkloadIdentityBinding(t *testing.T) {
	var (
		mu    sync.Mutex
		paths []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "missing Metadata-Flavor header", http.StatusForbidden)
			return
		}
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Metadata-Flavor", "Google")
		switch r.URL.Path {
		case "/computeMetadata/v1/instance/service-accounts/default/email":
			_, _ = w.Write([]byte("doctor-pod-sa@doctor-project.iam.gserviceaccount.com\n"))
		case "/computeMetadata/v1/project/project-id":
			_, _ = w.Write([]byte("doctor-gcp-project"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	sa := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default",
			Namespace: "agents",
			Annotations: map[string]string{
				k8s.WorkloadIdentityGSAAnnotation: "wi-bound-sa@wi-project.iam.gserviceaccount.com",
			},
		},
	}
	rt, _ := gcpIdentityDoctorRuntime(t, srv.URL, sa)
	report := rt.RunDiagnostics(DiagnosticOpts{Namespace: "agents"})
	c := mustCheck(t, report, gcpIdentityCheck)

	if c.Status != "info" {
		t.Fatalf("status = %q, want info: %+v", c.Status, c)
	}
	for _, want := range []string{
		"GCP identity of the doctor pod (not agent pods)",
		"service account=doctor-pod-sa@doctor-project.iam.gserviceaccount.com",
		"project=doctor-gcp-project",
		"workload identity binding=present (wi-bound-sa@wi-project.iam.gserviceaccount.com)",
		"assign-mode pods",
	} {
		if !strings.Contains(c.Message, want) {
			t.Errorf("message %q missing %q", c.Message, want)
		}
	}
	if strings.Contains(c.Message, "not reachable") {
		t.Errorf("message %q unexpectedly indicates metadata server not reachable", c.Message)
	}
	assertNoControlChars(t, c.Message)
	assertNoControlChars(t, c.Remediation)

	// Verify both metadata paths were requested and no token or credential paths were ever requested.
	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 2 {
		t.Errorf("requested %d metadata paths (%v), want 2", len(paths), paths)
	}
	for _, p := range paths {
		if strings.Contains(p, "token") || strings.Contains(p, "identity") {
			t.Errorf("must never request credential path %q", p)
		}
	}
}

func TestDiagnosticsGCPIdentity_PresentWithoutWorkloadIdentityBinding(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Metadata-Flavor", "Google")
		switch r.URL.Path {
		case "/computeMetadata/v1/instance/service-accounts/default/email":
			_, _ = w.Write([]byte("123456-compute@developer.gserviceaccount.com"))
		case "/computeMetadata/v1/project/project-id":
			_, _ = w.Write([]byte("node-project-1"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	sa := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default",
			Namespace: "agents",
		},
	}
	rt, _ := gcpIdentityDoctorRuntime(t, srv.URL, sa)
	report := rt.RunDiagnostics(DiagnosticOpts{Namespace: "agents"})
	c := mustCheck(t, report, gcpIdentityCheck)

	if c.Status != "info" {
		t.Fatalf("status = %q, want info: %+v", c.Status, c)
	}
	for _, want := range []string{
		"GCP identity of the doctor pod (not agent pods)",
		"service account=123456-compute@developer.gserviceaccount.com",
		"project=node-project-1",
		"workload identity binding=absent",
		"assign-mode pods",
	} {
		if !strings.Contains(c.Message, want) {
			t.Errorf("message %q missing %q", c.Message, want)
		}
	}
	if strings.Contains(c.Remediation, "Grant required GCP IAM roles") {
		t.Errorf("remediation must not instruct granting IAM to doctor's printed identity: %q", c.Remediation)
	}
	if !strings.Contains(c.Remediation, "spec.serviceAccountName") || !strings.Contains(c.Remediation, "kubernetes_service_account_mappings") {
		t.Errorf("remediation should explain how to inspect agent pod ServiceAccount: %q", c.Remediation)
	}
}

func TestDiagnosticsGCPIdentity_AbsentServiceAccountOnMetadataServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Metadata-Flavor", "Google")
		switch r.URL.Path {
		case "/computeMetadata/v1/instance/service-accounts/default/email":
			http.NotFound(w, r)
		case "/computeMetadata/v1/project/project-id":
			_, _ = w.Write([]byte("my-gcp-project"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	rt, _ := gcpIdentityDoctorRuntime(t, srv.URL)
	report := rt.RunDiagnostics(DiagnosticOpts{Namespace: "agents"})
	c := mustCheck(t, report, gcpIdentityCheck)

	if c.Status != "info" {
		t.Fatalf("status = %q, want info: %+v", c.Status, c)
	}
	if !strings.Contains(c.Message, "no default GCP service account") || !strings.Contains(c.Message, "my-gcp-project") {
		t.Errorf("unexpected message: %q", c.Message)
	}
}

func TestDiagnosticsGCPIdentity_UnreachableMetadataFailsSoft(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	closedURL := srv.URL
	srv.Close()

	rt, _ := gcpIdentityDoctorRuntime(t, closedURL)
	report := rt.RunDiagnostics(DiagnosticOpts{Namespace: "agents"})
	c := mustCheck(t, report, gcpIdentityCheck)

	if c.Status != "info" {
		t.Fatalf("status = %q, want info (must fail soft): %+v", c.Status, c)
	}
	if !strings.Contains(c.Message, "not reachable") {
		t.Errorf("message %q should explain metadata server is not reachable", c.Message)
	}
}

func TestDiagnosticsGCPIdentity_NonGoogleMetadataFlavorFailsSoft(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// No Metadata-Flavor: Google header (e.g. non-GCP host or captive portal)
		_, _ = w.Write([]byte("fake@example.com"))
	}))
	defer srv.Close()

	rt, _ := gcpIdentityDoctorRuntime(t, srv.URL)
	report := rt.RunDiagnostics(DiagnosticOpts{Namespace: "agents"})
	c := mustCheck(t, report, gcpIdentityCheck)

	if c.Status != "info" {
		t.Fatalf("status = %q, want info: %+v", c.Status, c)
	}
	if strings.Contains(c.Message, "fake@example.com") {
		t.Errorf("must not trust response without Metadata-Flavor: Google: %q", c.Message)
	}
}

func TestDiagnosticsGCPIdentity_TimeoutBoundedAndFailsSoft(t *testing.T) {
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}))
	defer func() {
		close(done)
		srv.Close()
	}()

	rt, _ := gcpIdentityDoctorRuntime(t, srv.URL)
	rt.gcpMetadataTimeout = 100 * time.Millisecond

	start := time.Now()
	report := rt.RunDiagnostics(DiagnosticOpts{Namespace: "agents"})
	elapsed := time.Since(start)

	if elapsed > 2*time.Second {
		t.Fatalf("RunDiagnostics hung for %v; expected bounded timeout", elapsed)
	}
	c := mustCheck(t, report, gcpIdentityCheck)
	if c.Status != "warn" {
		t.Fatalf("status = %q, want warn on timeout: %+v", c.Status, c)
	}
	if !strings.Contains(c.Message, "timed out") {
		t.Errorf("message %q should mention timeout", c.Message)
	}
}

func TestDiagnosticsGCPIdentity_MalformedResponsesFailSoft(t *testing.T) {
	cases := []struct {
		name      string
		emailBody string
		projBody  string
		status    int
	}{
		{
			name:      "html body",
			emailBody: "<html><body>error</body></html>",
			projBody:  "<html><body>error</body></html>",
			status:    http.StatusOK,
		},
		{
			name:      "multiline injection",
			emailBody: "sa@proj.iam.gserviceaccount.com\nFAKE LINE",
			projBody:  "my-proj",
			status:    http.StatusOK,
		},
		{
			name:      "server 500",
			emailBody: "internal error secret-blob",
			projBody:  "internal error secret-blob",
			status:    http.StatusInternalServerError,
		},
		{
			name:      "invalid email without at-sign",
			emailBody: "not-an-email-value",
			projBody:  "my-proj",
			status:    http.StatusOK,
		},
		{
			name:      "empty body",
			emailBody: "",
			projBody:  "",
			status:    http.StatusOK,
		},
		{
			name:      "email spoofing comma and equals",
			emailBody: "a@b.c,project=evil",
			projBody:  "my-proj",
			status:    http.StatusOK,
		},
		{
			name:      "email spoofing parens and semicolon",
			emailBody: "a@b.c(evil);x",
			projBody:  "my-proj",
			status:    http.StatusOK,
		},
		{
			name:      "email with space",
			emailBody: "a@b.c evil",
			projBody:  "my-proj",
			status:    http.StatusOK,
		},
		{
			name:      "email domain leading dot",
			emailBody: "a@.b.c",
			projBody:  "my-proj",
			status:    http.StatusOK,
		},
		{
			name:      "email domain trailing dot",
			emailBody: "a@b.c.",
			projBody:  "my-proj",
			status:    http.StatusOK,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Metadata-Flavor", "Google")
				w.WriteHeader(tc.status)
				switch r.URL.Path {
				case "/computeMetadata/v1/instance/service-accounts/default/email":
					_, _ = w.Write([]byte(tc.emailBody))
				case "/computeMetadata/v1/project/project-id":
					_, _ = w.Write([]byte(tc.projBody))
				}
			}))
			defer srv.Close()

			rt, _ := gcpIdentityDoctorRuntime(t, srv.URL)
			report := rt.RunDiagnostics(DiagnosticOpts{Namespace: "agents"})
			c := mustCheck(t, report, gcpIdentityCheck)

			if c.Status != "warn" {
				t.Fatalf("status = %q, want warn: %+v", c.Status, c)
			}
			if strings.Contains(c.Message, "<html>") || strings.Contains(c.Message, "FAKE LINE") || strings.Contains(c.Message, "secret-blob") {
				t.Errorf("malformed raw body leaked into message: %q", c.Message)
			}
			assertNoControlChars(t, c.Message)
		})
	}
}

func TestDiagnosticsGCPIdentity_HugeResponseBoundedAndFailsSoft(t *testing.T) {
	huge := strings.Repeat("a", 1024*1024) + "@proj.iam.gserviceaccount.com"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Metadata-Flavor", "Google")
		_, _ = w.Write([]byte(huge))
	}))
	defer srv.Close()

	rt, _ := gcpIdentityDoctorRuntime(t, srv.URL)
	report := rt.RunDiagnostics(DiagnosticOpts{Namespace: "agents"})
	c := mustCheck(t, report, gcpIdentityCheck)

	if c.Status != "warn" {
		t.Fatalf("status = %q, want warn on oversized response: %+v", c.Status, c)
	}
	if len(c.Message) > 512 {
		t.Errorf("message length %d unexpectedly large: %q", len(c.Message), c.Message[:200])
	}
	if !strings.Contains(c.Message, "oversized") {
		t.Errorf("message %q should indicate oversized response", c.Message)
	}
}

func TestDiagnosticsGCPIdentity_ControlCharsSanitized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Metadata-Flavor", "Google")
		switch r.URL.Path {
		case "/computeMetadata/v1/instance/service-accounts/default/email":
			_, _ = w.Write([]byte("agent\x1b[31m@my-proj.iam.gserviceaccount.com"))
		case "/computeMetadata/v1/project/project-id":
			_, _ = w.Write([]byte("my-proj\u202e"))
		}
	}))
	defer srv.Close()

	sa := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default",
			Namespace: "agents",
			Annotations: map[string]string{
				k8s.WorkloadIdentityGSAAnnotation: "bound\x1b[31m@my-proj.iam.gserviceaccount.com\r\ninjected",
			},
		},
	}
	rt, _ := gcpIdentityDoctorRuntime(t, srv.URL, sa)
	report := rt.RunDiagnostics(DiagnosticOpts{Namespace: "agents"})
	c := mustCheck(t, report, gcpIdentityCheck)

	assertNoControlChars(t, c.Message)
	assertNoControlChars(t, c.Remediation)
	if strings.Contains(c.Message, "\x1b") || strings.Contains(c.Message, "\u202e") || strings.Contains(c.Message, "\n") {
		t.Errorf("control/bidi/newline characters survived in message: %q", c.Message)
	}
}

func TestDiagnosticsGCPIdentity_KSAForbiddenFailsSoft(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Metadata-Flavor", "Google")
		switch r.URL.Path {
		case "/computeMetadata/v1/instance/service-accounts/default/email":
			_, _ = w.Write([]byte("agent@my-proj.iam.gserviceaccount.com"))
		case "/computeMetadata/v1/project/project-id":
			_, _ = w.Write([]byte("my-proj"))
		}
	}))
	defer srv.Close()

	rt, cs := gcpIdentityDoctorRuntime(t, srv.URL)
	cs.PrependReactor("get", "serviceaccounts", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		return true, nil, k8serrors.NewForbidden(schema.GroupResource{Resource: "serviceaccounts"}, "default", errors.New("forbidden"))
	})

	report := rt.RunDiagnostics(DiagnosticOpts{Namespace: "agents"})
	c := mustCheck(t, report, gcpIdentityCheck)
	if c.Status != "info" {
		t.Fatalf("status = %q, want info when KSA get is forbidden: %+v", c.Status, c)
	}
	if !strings.Contains(c.Message, "agent@my-proj.iam.gserviceaccount.com") || !strings.Contains(c.Message, "workload identity binding=unknown") {
		t.Errorf("unexpected message: %q", c.Message)
	}
}

func TestNewGCPMetadataHTTPClient_NoProxyNoRedirectsBoundedTimeout(t *testing.T) {
	client := newGCPMetadataHTTPClient(2 * time.Second)
	if client.Timeout != 2*time.Second {
		t.Fatalf("Timeout = %v, want 2s", client.Timeout)
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport = %T, want *http.Transport", client.Transport)
	}
	if tr.Proxy != nil {
		t.Fatal("metadata HTTP transport must set Proxy = nil (no env proxy)")
	}
	if client.CheckRedirect == nil {
		t.Fatal("metadata HTTP client must disable redirects")
	}
	if err := client.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("CheckRedirect returned %v, want http.ErrUseLastResponse", err)
	}
}

func TestDiagnosticsGCPIdentity_NonInClusterDoesNotProbeMetadata(t *testing.T) {
	for _, tc := range []struct {
		name    string
		conn    k8s.ConnectionMode
		baseURL bool
	}{
		{name: "kubeconfig", conn: k8s.ConnKubeconfig, baseURL: true},
		{name: "unknown with stub URL", conn: k8s.ConnUnknown, baseURL: true},
		{name: "unknown default URL", conn: k8s.ConnUnknown, baseURL: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Metadata-Flavor", "Google")
				_, _ = w.Write([]byte("workstation-sa@dev-proj.iam.gserviceaccount.com"))
			}))
			defer srv.Close()

			sa := &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "default",
					Namespace: "agents",
					Annotations: map[string]string{
						k8s.WorkloadIdentityGSAAnnotation: "wi-sa@prod-proj.iam.gserviceaccount.com",
					},
				},
			}
			stubURL := ""
			if tc.baseURL {
				stubURL = srv.URL
			}
			rt, _ := gcpIdentityDoctorRuntime(t, stubURL, sa)
			rt.Client.Connection = tc.conn

			report := rt.RunDiagnostics(DiagnosticOpts{Namespace: "agents"})
			c := mustCheck(t, report, gcpIdentityCheck)

			if hits.Load() != 0 {
				t.Fatalf("metadata server received %d requests for %s connection; must only probe when ConnInCluster", hits.Load(), tc.name)
			}
			if c.Status != "info" {
				t.Fatalf("status = %q, want info: %+v", c.Status, c)
			}
			if strings.Contains(strings.ToLower(c.Message), "test") {
				t.Errorf("production message must not mention test: %q", c.Message)
			}
			if !strings.Contains(c.Message, "not running in-cluster") {
				t.Errorf("message %q should explain doctor is not running in-cluster", c.Message)
			}
			if !strings.Contains(c.Message, "wi-sa@prod-proj.iam.gserviceaccount.com") {
				t.Errorf("message %q should still report namespace default KSA Workload Identity binding", c.Message)
			}
			if strings.Contains(c.Message, "workstation-sa@dev-proj.iam.gserviceaccount.com") {
				t.Errorf("message %q must not report workstation metadata identity", c.Message)
			}
		})
	}
}

func TestDiagnosticsGCPIdentity_InvalidAnnotationRejected(t *testing.T) {
	cases := []struct {
		name  string
		value string
		leak  string
	}{
		{name: "comma equals spoof", value: "a@b.c,project=evil", leak: "project=evil"},
		{name: "parens spoof", value: "a@b.c (spoofed)", leak: "spoofed"},
		{name: "multiline injection", value: "sa@proj.iam.gserviceaccount.com\ninjected", leak: "injected"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Metadata-Flavor", "Google")
				switch r.URL.Path {
				case "/computeMetadata/v1/instance/service-accounts/default/email":
					_, _ = w.Write([]byte("doctor-sa@doctor-proj.iam.gserviceaccount.com"))
				case "/computeMetadata/v1/project/project-id":
					_, _ = w.Write([]byte("doctor-proj"))
				}
			}))
			defer srv.Close()

			sa := &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "default",
					Namespace: "agents",
					Annotations: map[string]string{
						k8s.WorkloadIdentityGSAAnnotation: tc.value,
					},
				},
			}
			rt, _ := gcpIdentityDoctorRuntime(t, srv.URL, sa)
			report := rt.RunDiagnostics(DiagnosticOpts{Namespace: "agents"})
			c := mustCheck(t, report, gcpIdentityCheck)

			if !strings.Contains(c.Message, "workload identity binding=invalid") {
				t.Errorf("message %q should report invalid workload identity binding", c.Message)
			}
			if strings.Contains(c.Message, tc.leak) {
				t.Errorf("invalid annotation value leaked %q into message: %q", tc.leak, c.Message)
			}
			assertNoControlChars(t, c.Message)
		})
	}
}

func TestSanitizeSingleLineIdentity_RuneSafeAndStripsControlChars(t *testing.T) {
	// Control, bidi, and newline stripping.
	got := sanitizeSingleLineIdentity("  agent\x1b[31m\u202e\r\nline2  ")
	if got != "agent[31mline2" {
		t.Errorf("sanitizeSingleLineIdentity control strip = %q, want %q", got, "agent[31mline2")
	}

	// Multibyte UTF-8 truncation must not split a rune.
	longMultibyte := strings.Repeat("a", gcpIdentityMaxValueLen-1) + "éé"
	truncated := sanitizeSingleLineIdentity(longMultibyte)
	if !utf8.ValidString(truncated) {
		t.Errorf("truncated string is not valid UTF-8: %q", truncated)
	}
	if utf8.RuneCountInString(truncated) != gcpIdentityMaxValueLen {
		t.Errorf("truncated rune count = %d, want %d", utf8.RuneCountInString(truncated), gcpIdentityMaxValueLen)
	}
}
