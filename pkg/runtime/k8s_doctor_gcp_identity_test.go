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
	"testing"
	"time"
	"unicode"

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
			_, _ = w.Write([]byte("agent-runner@my-gcp-project.iam.gserviceaccount.com\n"))
		case "/computeMetadata/v1/project/project-id":
			_, _ = w.Write([]byte("my-gcp-project"))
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
				k8s.WorkloadIdentityGSAAnnotation: "agent-runner@my-gcp-project.iam.gserviceaccount.com",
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
		"agent-runner@my-gcp-project.iam.gserviceaccount.com",
		"my-gcp-project",
		"workload identity binding=present",
	} {
		if !strings.Contains(c.Message, want) {
			t.Errorf("message %q missing %q", c.Message, want)
		}
	}
	assertNoControlChars(t, c.Message)
	assertNoControlChars(t, c.Remediation)

	// Verify no token or credential paths were ever requested.
	mu.Lock()
	defer mu.Unlock()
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
		"123456-compute@developer.gserviceaccount.com",
		"node-project-1",
		"workload identity binding=absent",
	} {
		if !strings.Contains(c.Message, want) {
			t.Errorf("message %q missing %q", c.Message, want)
		}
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
