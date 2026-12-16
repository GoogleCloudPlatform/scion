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

package transfer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

// transferOriginNet maps logical host:port origins to local httptest servers so
// tests can exercise same-origin vs cross-origin transfer and redirect behavior.
type transferOriginNet struct {
	addrs map[string]string
}

func newTransferOriginNet(t *testing.T, routes map[string]http.HandlerFunc) *transferOriginNet {
	t.Helper()
	n := &transferOriginNet{addrs: make(map[string]string, len(routes))}
	for hostport, h := range routes {
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		n.addrs[hostport] = srv.Listener.Addr().String()
	}
	return n
}

func (n *transferOriginNet) httpClient() *http.Client {
	var d net.Dialer
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				target, ok := n.addrs[strings.ToLower(addr)]
				if !ok {
					return nil, fmt.Errorf("no test server for %s", addr)
				}
				return d.DialContext(ctx, network, target)
			},
		},
	}
}

type fakeHubOnlyTransport struct {
	base   http.RoundTripper
	header string
	value  string
}

func (f *fakeHubOnlyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set(f.header, f.value)
	return f.base.RoundTrip(clone)
}

func (f *fakeHubOnlyTransport) HubOnlyBase() http.RoundTripper {
	return f.base
}

func TestClient_TransportAuth_ProxyAuthorizationOnlyOnSameOrigin(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	record := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.Host+r.URL.Path+
			" proxy="+r.Header.Get("Proxy-Authorization")+
			" auth="+r.Header.Get("Authorization"))
		mu.Unlock()
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}

	netSim := newTransferOriginNet(t, map[string]http.HandlerFunc{
		"hub.example:80":                record,
		"hub.example:8080":              record,
		"storage.googleapis.com:80":     record,
		"s3.us-east-1.amazonaws.com:80": record,
	})

	client := NewClient(netSim.httpClient()).WithTransportAuth(&TransportAuth{
		Origin: "http://hub.example",
		Value:  "Bearer iap-oidc-token",
	})

	ctx := context.Background()
	// Same-origin upload & download carry Proxy-Authorization.
	if err := client.UploadFileWithMethod(ctx, "http://hub.example/api/v1/templates/t1/files/a.txt", http.MethodPut,
		map[string]string{"Content-Type": "application/octet-stream"}, bytes.NewReader([]byte("data"))); err != nil {
		t.Fatalf("same-origin upload failed: %v", err)
	}
	if _, err := client.DownloadFile(ctx, "http://HUB.EXAMPLE:80/api/v1/templates/t1/files/a.txt?raw=1"); err != nil {
		t.Fatalf("same-origin default-port download failed: %v", err)
	}

	// Third-party GCS / S3 signed URLs and other ports MUST NOT receive Proxy-Authorization.
	if err := client.UploadFileWithMethod(ctx, "http://storage.googleapis.com/bucket/obj?X-Goog-Signature=sig", http.MethodPut,
		nil, bytes.NewReader([]byte("data"))); err != nil {
		t.Fatalf("gcs upload failed: %v", err)
	}
	if _, err := client.DownloadFile(ctx, "http://s3.us-east-1.amazonaws.com/bucket/obj?X-Amz-Signature=sig"); err != nil {
		t.Fatalf("s3 download failed: %v", err)
	}
	if _, err := client.DownloadFile(ctx, "http://hub.example:8080/api/v1/templates/t1/files/a.txt"); err != nil {
		t.Fatalf("other-port download failed: %v", err)
	}

	want := strings.Join([]string{
		"PUT hub.example/api/v1/templates/t1/files/a.txt proxy=Bearer iap-oidc-token auth=",
		"GET HUB.EXAMPLE:80/api/v1/templates/t1/files/a.txt proxy=Bearer iap-oidc-token auth=",
		"PUT storage.googleapis.com/bucket/obj proxy= auth=",
		"GET s3.us-east-1.amazonaws.com/bucket/obj proxy= auth=",
		"GET hub.example:8080/api/v1/templates/t1/files/a.txt proxy= auth=",
	}, "\n")

	mu.Lock()
	got := strings.Join(seen, "\n")
	mu.Unlock()
	if got != want {
		t.Errorf("observed requests:\n%s\nwant:\n%s", got, want)
	}
}

func TestClient_TransportAuth_RedirectsRefusedWithoutContactingTarget(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	record := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.Host+r.URL.Path+
			" proxy="+r.Header.Get("Proxy-Authorization")+
			" auth="+r.Header.Get("Authorization"))
		mu.Unlock()
		switch r.URL.Path {
		case "/redirect-same-302":
			w.Header().Set("Location", "http://hub.example/final-same?token=loc-secret")
			w.WriteHeader(http.StatusFound)
			return
		case "/redirect-gcs-307":
			w.Header().Set("Location", "http://storage.googleapis.com/bucket/obj?X-Goog-Signature=loc-sig")
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		case "/redirect-port-307":
			w.Header().Set("Location", "http://hub.example:8080/other-port?token=loc-secret")
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}

	netSim := newTransferOriginNet(t, map[string]http.HandlerFunc{
		"hub.example:80":            record,
		"hub.example:8080":          record,
		"storage.googleapis.com:80": record,
	})

	client := NewClient(netSim.httpClient()).WithTransportAuth(&TransportAuth{
		Origin: "http://hub.example",
		Value:  "Bearer iap-oidc-token",
	})

	ctx := context.Background()
	if _, err := client.DownloadFile(ctx, "http://hub.example/redirect-same-302?X-Goog-Signature=req-sig"); err == nil || !strings.Contains(err.Error(), "status 302") {
		t.Fatalf("same-origin 302 download: err = %v, want status 302", err)
	} else if strings.Contains(err.Error(), "req-sig") || strings.Contains(err.Error(), "loc-secret") {
		t.Errorf("same-origin 302 error leaked query string: %v", err)
	}
	if _, err := client.DownloadFile(ctx, "http://hub.example/redirect-gcs-307?X-Goog-Signature=req-sig"); err == nil || !strings.Contains(err.Error(), "status 307") {
		t.Fatalf("cross-origin 307 download: err = %v, want status 307", err)
	} else if strings.Contains(err.Error(), "req-sig") || strings.Contains(err.Error(), "loc-sig") {
		t.Errorf("cross-origin 307 error leaked query string: %v", err)
	}
	if err := client.UploadFileWithMethod(ctx, "http://hub.example/redirect-port-307?X-Goog-Signature=req-sig", http.MethodPut,
		map[string]string{
			"Authorization": "Bearer hub-token",
		}, bytes.NewReader([]byte("payload"))); err == nil || !strings.Contains(err.Error(), "status 307") {
		t.Fatalf("cross-port 307 upload: err = %v, want status 307", err)
	} else if strings.Contains(err.Error(), "req-sig") || strings.Contains(err.Error(), "loc-secret") {
		t.Errorf("cross-port 307 error leaked query string: %v", err)
	}

	want := strings.Join([]string{
		"GET hub.example/redirect-same-302 proxy=Bearer iap-oidc-token auth=",
		"GET hub.example/redirect-gcs-307 proxy=Bearer iap-oidc-token auth=",
		"PUT hub.example/redirect-port-307 proxy=Bearer iap-oidc-token auth=Bearer hub-token",
	}, "\n")

	mu.Lock()
	got := strings.Join(seen, "\n")
	mu.Unlock()
	if got != want {
		t.Errorf("observed requests (redirect targets must not be contacted):\n%s\nwant:\n%s", got, want)
	}
}

func TestClient_AuthenticatedHTTPClient_RefusesRedirects(t *testing.T) {
	for _, operation := range []string{"upload", "download"} {
		for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
			t.Run(operation+"/"+strconv.Itoa(status), func(t *testing.T) {
				var targetHits atomic.Int32
				var hubAuthSeen string
				hubHandler := func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/redirect" {
						hubAuthSeen = r.Header.Get("Authorization")
						w.Header().Set("Location", "http://storage.googleapis.com/bucket/target?token=secret-loc")
						w.WriteHeader(status)
						_, _ = io.WriteString(w, "login redirect")
						return
					}
					targetHits.Add(1)
					w.WriteHeader(http.StatusOK)
				}
				targetHandler := func(w http.ResponseWriter, r *http.Request) {
					targetHits.Add(1)
					w.WriteHeader(http.StatusOK)
				}

				netSim := newTransferOriginNet(t, map[string]http.HandlerFunc{
					"hub.example:80":            hubHandler,
					"storage.googleapis.com:80": targetHandler,
				})

				transport := apiclient.NewTransport(
					"http://hub.example",
					apiclient.WithHTTPClient(netSim.httpClient()),
					apiclient.WithAuth(&apiclient.BearerAuth{Token: "hub-pat"}),
				)
				client := NewClient(transport.AuthenticatedHTTPClient())

				reqURL := "http://hub.example/redirect?X-Goog-Signature=secret-req-sig"
				var data []byte
				var err error
				if operation == "upload" {
					err = client.UploadFileWithMethod(t.Context(), reqURL, http.MethodPut, nil, strings.NewReader("payload"))
				} else {
					data, err = client.DownloadFile(t.Context(), reqURL)
				}
				if err == nil || !strings.Contains(err.Error(), "status "+strconv.Itoa(status)) {
					t.Fatalf("expected error with status %d, got %v", status, err)
				}
				if strings.Contains(err.Error(), "secret-req-sig") || strings.Contains(err.Error(), "secret-loc") {
					t.Errorf("error leaked query string: %v", err)
				}
				if data != nil {
					t.Errorf("returned response body as file content: %q", data)
				}
				if targetHits.Load() != 0 {
					t.Errorf("redirect target contacted %d times, want 0", targetHits.Load())
				}
				if hubAuthSeen != "Bearer hub-pat" {
					t.Errorf("initial hub request Authorization = %q, want %q", hubAuthSeen, "Bearer hub-pat")
				}
			})
		}
	}
}

func TestClient_TransportAuth_SchemeMismatchDoesNotSendProxyAuthorization(t *testing.T) {
	var gotProxy string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotProxy = r.Header.Get("Proxy-Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Origin is https://..., target URL is plain http://... -> MUST NOT send Proxy-Authorization.
	httpsOrigin := "https://" + strings.TrimPrefix(srv.URL, "http://")
	client := NewClient(srv.Client()).WithTransportAuth(&TransportAuth{
		Origin: httpsOrigin,
		Value:  "Bearer secret-iap-token",
	})

	if _, err := client.DownloadFile(context.Background(), srv.URL+"/api/v1/templates/t1/files/a.txt"); err != nil {
		t.Fatalf("download failed: %v", err)
	}
	if gotProxy != "" {
		t.Errorf("Proxy-Authorization leaked on scheme mismatch: got %q, want empty", gotProxy)
	}
}

func TestClient_TransportAuth_DynamicHeaderValueAndHubOnlyUnwrap(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	record := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Host+r.URL.Path+" proxy="+r.Header.Get("Proxy-Authorization"))
		mu.Unlock()
		if r.URL.Path == "/redirect-to-gcs" {
			http.Redirect(w, r, "http://storage.googleapis.com/bucket/redirected", http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusOK)
	}

	netSim := newTransferOriginNet(t, map[string]http.HandlerFunc{
		"hub.example:80":            record,
		"storage.googleapis.com:80": record,
	})

	// Test dynamic HeaderValue provider: only invoked for same-origin requests.
	calls := 0
	client := NewClient(netSim.httpClient()).WithTransportAuth(&TransportAuth{
		Origin: "http://hub.example",
		HeaderValue: func(ctx context.Context) (string, error) {
			calls++
			return "Bearer dynamic-tok", nil
		},
	})
	if _, err := client.DownloadFile(context.Background(), "http://storage.googleapis.com/bucket/a"); err != nil {
		t.Fatalf("gcs download failed: %v", err)
	}
	if calls != 0 {
		t.Fatalf("HeaderValue called %d times for cross-origin URL, want 0", calls)
	}
	if _, err := client.DownloadFile(context.Background(), "http://hub.example/api/v1/files/a"); err != nil {
		t.Fatalf("hub download failed: %v", err)
	}
	if calls != 1 {
		t.Fatalf("HeaderValue called %d times, want 1", calls)
	}

	// Test HubOnlyRoundTripper unwrapping when Origin is configured.
	hc := netSim.httpClient()
	hc.Transport = &fakeHubOnlyTransport{
		base:   hc.Transport,
		header: "Proxy-Authorization",
		value:  "Bearer rt-iap-token",
	}
	rtClient := NewClient(hc).WithTransportAuth(&TransportAuth{
		Origin: "http://hub.example",
	})
	if _, err := rtClient.DownloadFile(context.Background(), "http://hub.example/api/v1/files/b"); err != nil {
		t.Fatalf("hub rt download failed: %v", err)
	}
	if _, err := rtClient.DownloadFile(context.Background(), "http://storage.googleapis.com/bucket/b"); err != nil {
		t.Fatalf("gcs rt download failed: %v", err)
	}
	if _, err := rtClient.DownloadFile(context.Background(), "http://hub.example/redirect-to-gcs"); err == nil || !strings.Contains(err.Error(), "status 307") {
		t.Fatalf("hub->gcs redirect rt download: err = %v, want status 307", err)
	}

	// Test HeaderValue error aborts same-origin request without dialing.
	wantErr := errors.New("token source failed")
	errClient := NewClient(netSim.httpClient()).WithTransportAuth(&TransportAuth{
		Origin: "http://hub.example",
		HeaderValue: func(ctx context.Context) (string, error) {
			return "", wantErr
		},
	})
	if _, err := errClient.DownloadFile(context.Background(), "http://hub.example/api/v1/files/c"); !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want wrapped %v", err, wantErr)
	}

	want := strings.Join([]string{
		"storage.googleapis.com/bucket/a proxy=",
		"hub.example/api/v1/files/a proxy=Bearer dynamic-tok",
		"hub.example/api/v1/files/b proxy=Bearer rt-iap-token",
		"storage.googleapis.com/bucket/b proxy=",
		"hub.example/redirect-to-gcs proxy=Bearer rt-iap-token",
	}, "\n")

	mu.Lock()
	got := strings.Join(seen, "\n")
	mu.Unlock()
	if got != want {
		t.Errorf("observed requests:\n%s\nwant:\n%s", got, want)
	}
}

func TestClient_TransportAuth_InvalidOriginFailsClosed(t *testing.T) {
	var gotProxy string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotProxy = r.Header.Get("Proxy-Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	for _, badOrigin := range []string{"", "not-a-url", "file:///tmp/x", "ftp://hub.example", "http://user:pass@hub.example"} {
		gotProxy = ""
		client := NewClient(srv.Client()).WithTransportAuth(&TransportAuth{
			Origin: badOrigin,
			Value:  "Bearer secret",
		})
		if _, err := client.DownloadFile(context.Background(), srv.URL+"/obj"); err != nil {
			t.Fatalf("origin %q: download failed: %v", badOrigin, err)
		}
		if gotProxy != "" {
			t.Errorf("origin %q leaked Proxy-Authorization=%q", badOrigin, gotProxy)
		}
	}

	// Target URL with embedded userinfo also fails closed against a valid Origin.
	gotProxy = ""
	client := NewClient(srv.Client()).WithTransportAuth(&TransportAuth{
		Origin: srv.URL,
		Value:  "Bearer secret",
	})
	urlWithUser := strings.Replace(srv.URL, "http://", "http://user:pass@", 1) + "/obj"
	if _, err := client.DownloadFile(context.Background(), urlWithUser); err != nil {
		t.Fatalf("userinfo target download failed: %v", err)
	}
	if gotProxy != "" {
		t.Errorf("userinfo target leaked Proxy-Authorization=%q", gotProxy)
	}
}

func TestClient_RawHubOnlyRoundTripperWithoutTransportAuthFailsClosed(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	record := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Host+r.URL.Path+" proxy="+r.Header.Get("Proxy-Authorization"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}

	netSim := newTransferOriginNet(t, map[string]http.HandlerFunc{
		"hub.example:80":            record,
		"storage.googleapis.com:80": record,
	})

	hc := netSim.httpClient()
	hc.Transport = &fakeHubOnlyTransport{
		base:   hc.Transport,
		header: "Proxy-Authorization",
		value:  "Bearer leaked-if-not-unwrapped",
	}
	// No WithTransportAuth -> raw hub-only layer must be unwrapped fail-closed.
	client := NewClient(hc)
	if _, err := client.DownloadFile(context.Background(), "http://storage.googleapis.com/bucket/obj"); err != nil {
		t.Fatalf("gcs download failed: %v", err)
	}
	if _, err := client.DownloadFile(context.Background(), "http://hub.example/api/v1/files/a"); err != nil {
		t.Fatalf("hub download failed: %v", err)
	}

	want := strings.Join([]string{
		"storage.googleapis.com/bucket/obj proxy=",
		"hub.example/api/v1/files/a proxy=",
	}, "\n")
	mu.Lock()
	got := strings.Join(seen, "\n")
	mu.Unlock()
	if got != want {
		t.Errorf("raw hub-only transport without Origin:\n%s\nwant:\n%s", got, want)
	}
}

func TestClient_PreScopedAuthenticatedTransportPassesThroughUntouched(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	record := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Host+r.URL.Path+" proxy="+r.Header.Get("Proxy-Authorization")+" auth="+r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}

	netSim := newTransferOriginNet(t, map[string]http.HandlerFunc{
		"hub.example:80":            record,
		"storage.googleapis.com:80": record,
	})

	// Models apiclient.AuthenticatedHTTPClient's authRoundTripper: does not
	// implement HubOnlyBase and scopes credentials to hub.example itself.
	base := netSim.httpClient().Transport
	preScoped := transferTestRoundTripper(func(req *http.Request) (*http.Response, error) {
		clone := req.Clone(req.Context())
		if clone.URL.Hostname() == "hub.example" {
			clone.Header.Set("Authorization", "Bearer hub-pat")
			clone.Header.Set("Proxy-Authorization", "Bearer iap-oidc")
		}
		return base.RoundTrip(clone)
	})

	client := NewClient(&http.Client{Transport: preScoped})
	if _, err := client.DownloadFile(context.Background(), "http://hub.example/api/v1/templates/t1/files/a.txt"); err != nil {
		t.Fatalf("hub download failed: %v", err)
	}
	if _, err := client.DownloadFile(context.Background(), "http://storage.googleapis.com/bucket/obj"); err != nil {
		t.Fatalf("gcs download failed: %v", err)
	}

	want := strings.Join([]string{
		"hub.example/api/v1/templates/t1/files/a.txt proxy=Bearer iap-oidc auth=Bearer hub-pat",
		"storage.googleapis.com/bucket/obj proxy= auth=",
	}, "\n")
	mu.Lock()
	got := strings.Join(seen, "\n")
	mu.Unlock()
	if got != want {
		t.Errorf("pre-scoped client:\n%s\nwant:\n%s", got, want)
	}
}

func TestClient_TransportAuth_UncomparableRoundTripperDoesNotPanic(t *testing.T) {
	var gotProxy string
	hc := &http.Client{
		Transport: transferTestRoundTripper(func(req *http.Request) (*http.Response, error) {
			gotProxy = req.Header.Get("Proxy-Authorization")
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("ok")),
				Request:    req,
			}, nil
		}),
	}
	client := NewClient(hc).WithTransportAuth(&TransportAuth{
		Origin: "https://hub.example.com",
		Value:  "Bearer iap-tok",
	})
	got, err := client.DownloadFile(context.Background(), "https://hub.example.com/api/v1/templates/t1/files/a.txt?raw=1")
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}
	if string(got) != "ok" {
		t.Errorf("body = %q, want ok", got)
	}
	if gotProxy != "Bearer iap-tok" {
		t.Errorf("Proxy-Authorization = %q, want %q", gotProxy, "Bearer iap-tok")
	}
}
