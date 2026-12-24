package imagecheck

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

type mockLocalChecker struct {
	exists bool
	err    error
}

func (m *mockLocalChecker) ImageExists(_ context.Context, _ string) (bool, error) {
	return m.exists, m.err
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newMockHTTPClient(statusCode int, err error) HTTPClient {
	if err != nil {
		return &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, err
			}),
		}
	}
	return &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: statusCode,
				Body:       http.NoBody,
			}, nil
		}),
	}
}

func TestChecker_ValidLocal(t *testing.T) {
	c := NewChecker(
		WithLocalChecker(&mockLocalChecker{exists: true}),
	)
	result := c.Check(context.Background(), "scion-claude:latest")
	if result.Status != "valid" {
		t.Errorf("expected status valid, got %s", result.Status)
	}
	if result.Source != "local" {
		t.Errorf("expected source local, got %s", result.Source)
	}
}

func TestChecker_ValidRemote(t *testing.T) {
	c := NewChecker(
		WithLocalChecker(&mockLocalChecker{exists: false}),
		WithHTTPClient(newMockHTTPClient(http.StatusOK, nil)),
	)
	result := c.Check(context.Background(), "ghcr.io/myorg/scion-claude:latest")
	if result.Status != "valid" {
		t.Errorf("expected status valid, got %s", result.Status)
	}
	if result.Source != "registry" {
		t.Errorf("expected source registry, got %s", result.Source)
	}
}

// parseImageRef rejects only the empty reference, and CheckRemoteOnly treats
// that as a bare name, so its parse-error branch is not reached. A malformed
// registry-qualified reference parses and maps to invalid through the
// registry's 404.
func TestCheckRemoteOnly_MalformedReference(t *testing.T) {
	c := NewChecker(WithHTTPClient(newMockHTTPClient(http.StatusNotFound, nil)))

	if res := c.CheckRemoteOnly(context.Background(), "registry.example.com/Team/Agent:dev"); res.Status != "invalid" {
		t.Errorf("malformed qualified reference: status %q, want invalid", res.Status)
	}
	if res := c.CheckRemoteOnly(context.Background(), ""); res.Status != "unknown" {
		t.Errorf("empty reference: status %q, want unknown", res.Status)
	}
}

func TestChecker_Invalid404(t *testing.T) {
	c := NewChecker(
		WithLocalChecker(&mockLocalChecker{exists: false}),
		WithHTTPClient(newMockHTTPClient(http.StatusNotFound, nil)),
	)
	result := c.Check(context.Background(), "ghcr.io/myorg/nonexistent:latest")
	if result.Status != "invalid" {
		t.Errorf("expected status invalid, got %s", result.Status)
	}
}

func TestChecker_ErrorNetwork(t *testing.T) {
	c := NewChecker(
		WithLocalChecker(&mockLocalChecker{exists: false}),
		WithHTTPClient(newMockHTTPClient(0, fmt.Errorf("connection refused"))),
	)
	result := c.Check(context.Background(), "ghcr.io/myorg/scion-claude:latest")
	if result.Status != "error" {
		t.Errorf("expected status error, got %s", result.Status)
	}
	if !strings.Contains(result.Error, "connection refused") {
		t.Errorf("expected error to contain 'connection refused', got %s", result.Error)
	}
}

func TestChecker_ErrorUnauthorized(t *testing.T) {
	c := NewChecker(
		WithLocalChecker(&mockLocalChecker{exists: false}),
		WithHTTPClient(newMockHTTPClient(http.StatusUnauthorized, nil)),
	)
	result := c.Check(context.Background(), "ghcr.io/myorg/scion-claude:latest")
	if result.Status != "error" {
		t.Errorf("expected status error, got %s", result.Status)
	}
	if !strings.Contains(result.Error, "auth") {
		t.Errorf("expected auth-related error message, got %s", result.Error)
	}
}

func TestChecker_LocalFoundSkipsRemote(t *testing.T) {
	remoteChecked := false
	client := &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			remoteChecked = true
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		}),
	}
	c := NewChecker(
		WithLocalChecker(&mockLocalChecker{exists: true}),
		WithHTTPClient(client),
	)
	result := c.Check(context.Background(), "ghcr.io/myorg/scion-claude:latest")
	if result.Status != "valid" {
		t.Errorf("expected status valid, got %s", result.Status)
	}
	if result.Source != "local" {
		t.Errorf("expected source local, got %s", result.Source)
	}
	if remoteChecked {
		t.Error("remote check should not have been called when image found locally")
	}
}

func TestChecker_NoLocalFallsToRemote(t *testing.T) {
	c := NewChecker(
		WithHTTPClient(newMockHTTPClient(http.StatusOK, nil)),
	)
	result := c.Check(context.Background(), "ghcr.io/myorg/scion-claude:latest")
	if result.Status != "valid" {
		t.Errorf("expected status valid, got %s", result.Status)
	}
	if result.Source != "registry" {
		t.Errorf("expected source registry, got %s", result.Source)
	}
}

func TestChecker_BareImageNoLocal(t *testing.T) {
	remoteChecked := false
	client := &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			remoteChecked = true
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		}),
	}
	c := NewChecker(WithHTTPClient(client))
	result := c.Check(context.Background(), "cogo:latest")
	if result.Status != "unknown" {
		t.Errorf("expected status unknown for bare image without local checker, got %s", result.Status)
	}
	if remoteChecked {
		t.Error("remote check should not be called for bare image names")
	}
}

func TestChecker_BareImageLocalNotFound(t *testing.T) {
	remoteChecked := false
	client := &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			remoteChecked = true
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		}),
	}
	c := NewChecker(
		WithLocalChecker(&mockLocalChecker{exists: false}),
		WithHTTPClient(client),
	)
	result := c.Check(context.Background(), "cogo:latest")
	if result.Status != "unknown" {
		t.Errorf("expected status unknown for bare image not found locally, got %s", result.Status)
	}
	if remoteChecked {
		t.Error("remote check should not be called for bare image names")
	}
}

func TestChecker_BareImageLocalFound(t *testing.T) {
	c := NewChecker(
		WithLocalChecker(&mockLocalChecker{exists: true}),
	)
	result := c.Check(context.Background(), "cogo:latest")
	if result.Status != "valid" {
		t.Errorf("expected status valid, got %s", result.Status)
	}
	if result.Source != "local" {
		t.Errorf("expected source local, got %s", result.Source)
	}
}

func TestChecker_BareImageLocalError(t *testing.T) {
	c := NewChecker(
		WithLocalChecker(&mockLocalChecker{exists: false, err: fmt.Errorf("podman machine not running")}),
	)
	result := c.Check(context.Background(), "cogo:latest")
	if result.Status != "error" {
		t.Errorf("expected status error for bare image with local checker error, got %s", result.Status)
	}
	if !strings.Contains(result.Error, "podman machine not running") {
		t.Errorf("expected error to contain runtime failure details, got %s", result.Error)
	}
}

func TestIsBareImageName(t *testing.T) {
	tests := []struct {
		image string
		bare  bool
	}{
		{"cogo:latest", true},
		{"cogo", true},
		{"myorg/myimage:v2", true},
		{"ghcr.io/myorg/scion-claude:latest", false},
		{"us-docker.pkg.dev/proj/repo/img:v1", false},
		{"localhost:5000/myimage:latest", false},
	}
	for _, tt := range tests {
		t.Run(tt.image, func(t *testing.T) {
			if got := IsBareImageName(tt.image); got != tt.bare {
				t.Errorf("IsBareImageName(%q) = %v, want %v", tt.image, got, tt.bare)
			}
		})
	}
}

func TestParseImageRef(t *testing.T) {
	tests := []struct {
		input    string
		registry string
		repo     string
		tag      string
	}{
		{"scion-claude:latest", "docker.io", "library/scion-claude", "latest"},
		{"ghcr.io/myorg/scion-claude:latest", "ghcr.io", "myorg/scion-claude", "latest"},
		{"us-docker.pkg.dev/proj/repo/img:v1", "us-docker.pkg.dev", "proj/repo/img", "v1"},
		{"scion-claude", "docker.io", "library/scion-claude", "latest"},
		{"myorg/myimage:v2", "docker.io", "myorg/myimage", "v2"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			ref, err := parseImageRef(tt.input)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if ref.Registry != tt.registry {
				t.Errorf("registry: got %q, want %q", ref.Registry, tt.registry)
			}
			if ref.Repository != tt.repo {
				t.Errorf("repo: got %q, want %q", ref.Repository, tt.repo)
			}
			if ref.Tag != tt.tag {
				t.Errorf("tag: got %q, want %q", ref.Tag, tt.tag)
			}
		})
	}
}

func TestCheckRemoteOnly_DigestReference(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	tests := []struct {
		image  string
		url    string
		status string
	}{
		{"ghcr.io/myorg/scion-claude@" + digest, "https://ghcr.io/v2/myorg/scion-claude/manifests/" + digest, "valid"},
		{"ghcr.io/myorg/scion-claude:v1@" + digest, "https://ghcr.io/v2/myorg/scion-claude/manifests/" + digest, "valid"},
		{"localhost:5000/scion-claude@" + digest, "https://localhost:5000/v2/scion-claude/manifests/" + digest, "valid"},
		// Malformed: a tag after "@", an empty tag before the digest, an empty
		// path component, and an upper case letter in the repository.
		{"ghcr.io/myorg/scion-claude@v1", "https://ghcr.io/v2/myorg/scion-claude@v1/manifests/latest", "invalid"},
		{"ghcr.io/myorg/scion-claude:@" + digest, "https://ghcr.io/v2/myorg/scion-claude:@sha256/manifests/" + strings.Repeat("a", 64), "invalid"},
		{"registry.k8s.io//pause@" + digest, "https://registry.k8s.io/v2//pause@sha256/manifests/" + strings.Repeat("a", 64), "invalid"},
		{"ghcr.io/myorg/Scion-claude@" + digest, "https://ghcr.io/v2/myorg/Scion-claude@sha256/manifests/" + strings.Repeat("a", 64), "invalid"},
	}

	for _, tt := range tests {
		t.Run(tt.image, func(t *testing.T) {
			var gotURL string
			c := NewChecker(WithHTTPClient(&http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					gotURL = req.URL.String()
					// No registry has a repository with "@" in its name.
					status := http.StatusOK
					if strings.Contains(gotURL, "@") {
						status = http.StatusNotFound
					}
					return &http.Response{StatusCode: status, Body: http.NoBody}, nil
				}),
			}))

			result := c.CheckRemoteOnly(context.Background(), tt.image)
			if result.Status != tt.status {
				t.Errorf("status: got %q, want %q", result.Status, tt.status)
			}
			if gotURL != tt.url {
				t.Errorf("manifest URL: got %q, want %q", gotURL, tt.url)
			}
		})
	}
}

func TestParseImageRef_Empty(t *testing.T) {
	_, err := parseImageRef("")
	if err == nil {
		t.Error("expected error for empty image reference")
	}
}

func TestChecker_CheckAll_LocalError(t *testing.T) {
	runtimeErr := fmt.Errorf("daemon not running")
	c := NewChecker(
		WithLocalChecker(&mockLocalChecker{exists: false, err: runtimeErr}),
		WithHTTPClient(newMockHTTPClient(http.StatusOK, nil)),
	)
	result := c.CheckAll(context.Background(), "myimage:latest", "ghcr.io/myorg/myimage:latest")
	// When the local checker returns an error, neither local result should
	// report the image as existing.
	if result.LocalShort.Exists {
		t.Error("expected LocalShort.Exists=false when local checker errors")
	}
	if result.LocalLong.Exists {
		t.Error("expected LocalLong.Exists=false when local checker errors")
	}
}

func TestChecker_CheckAll_NoError(t *testing.T) {
	c := NewChecker(
		WithLocalChecker(&mockLocalChecker{exists: true}),
		WithHTTPClient(newMockHTTPClient(http.StatusOK, nil)),
	)
	result := c.CheckAll(context.Background(), "myimage:latest", "ghcr.io/myorg/myimage:latest")
	if !result.LocalShort.Exists {
		t.Error("expected LocalShort.Exists=true")
	}
	if !result.LocalLong.Exists {
		t.Error("expected LocalLong.Exists=true")
	}
}

func TestChecker_Check_LocalErrorPropagation(t *testing.T) {
	runtimeErr := fmt.Errorf("permission denied")
	c := NewChecker(
		WithLocalChecker(&mockLocalChecker{exists: false, err: runtimeErr}),
		WithHTTPClient(newMockHTTPClient(http.StatusOK, nil)),
	)
	// For a registry-qualified image, the local error should be captured and
	// the check should fall through to the remote registry.
	result := c.Check(context.Background(), "ghcr.io/myorg/myimage:latest")
	if result.Status != "valid" {
		t.Errorf("expected remote fallback to produce status=valid, got %s", result.Status)
	}
}

func TestChecker_Check_BareImageLocalError(t *testing.T) {
	runtimeErr := fmt.Errorf("daemon unreachable")
	c := NewChecker(
		WithLocalChecker(&mockLocalChecker{exists: false, err: runtimeErr}),
	)
	result := c.Check(context.Background(), "myimage:latest")
	if result.Status != "error" {
		t.Errorf("expected status=error for bare image with local failure, got %s", result.Status)
	}
	if !strings.Contains(result.Error, "daemon unreachable") {
		t.Errorf("expected error to contain runtime failure detail, got %s", result.Error)
	}
}

// TestChecker_SetLocalConcurrentWithChecks swaps the local exister while
// Check and CheckAll run (the hub does this after it has started serving).
// Each call must use one exister throughout: with one exister that reports
// every image present and one that reports none, CheckAll's short and long
// results must agree. Under -race this also reports an unguarded read of the
// exister.
func TestChecker_SetLocalConcurrentWithChecks(t *testing.T) {
	present := &mockLocalChecker{exists: true}
	absent := &mockLocalChecker{exists: false}
	c := NewChecker(
		WithLocalChecker(present),
		WithHTTPClient(newMockHTTPClient(http.StatusNotFound, nil)),
	)

	const iterations = 500
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < iterations; i++ {
			switch i % 3 {
			case 0:
				c.SetLocal(absent)
			case 1:
				c.SetLocal(nil)
			default:
				c.SetLocal(present)
			}
		}
	}()

	ctx := context.Background()
	for i := 0; i < iterations; i++ {
		all := c.CheckAll(ctx, "myimage:latest", "ghcr.io/myorg/myimage:latest")
		if all.LocalShort.Exists != all.LocalLong.Exists {
			t.Fatalf("CheckAll mixed two local existers: short=%v long=%v", all.LocalShort.Exists, all.LocalLong.Exists)
		}
		res := c.Check(ctx, "scion-claude:latest")
		if res.Status != "valid" && res.Status != "unknown" {
			t.Fatalf("Check returned unexpected status %q", res.Status)
		}
	}
	<-done

	c.SetLocal(present)
	if res := c.Check(ctx, "scion-claude:latest"); res.Status != "valid" || res.Source != "local" {
		t.Fatalf("after SetLocal(present): status=%q source=%q, want valid/local", res.Status, res.Source)
	}
}
