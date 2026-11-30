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

package githubfetch

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestClientDo_CooldownRecordedBetweenAttemptsFailsFast(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	cd := NewCooldown(func() time.Time { return now })
	cred := Credential{Token: "tok-secret-123", Scope: "env:scope-cooldown-test", Kind: CredEnv}

	var calls atomic.Int32
	c := New(Options{
		Doer: doerFunc(func(_ context.Context, _ Request) (*Response, error) {
			calls.Add(1)
			// Simulate another request recording a cooldown while this 503 was in flight.
			cd.Record(cred.EffectiveScope(), 45*time.Second)
			return &Response{
				Status: http.StatusServiceUnavailable,
				Header: http.Header{"Retry-After": {"10"}},
				Body:   io.NopCloser(strings.NewReader("unavailable")),
			}, nil
		}),
		Cooldown:   cd,
		Clock:      func() time.Time { return now },
		MaxRetries: 3,
	})

	start := time.Now()
	_, _, err := c.ResolveRef(context.Background(), Source{Owner: "acme", Repo: "repo", Ref: "main"}, cred)
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("expected immediate fail-fast without sleeping backoff, took %s", elapsed)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("calls = %d, want 1 (must not send second request during cooldown)", got)
	}
	var ghe *Error
	if !errors.As(err, &ghe) || ghe.Kind != KindRateLimited {
		t.Fatalf("err = %v, want *Error with Kind=%s", err, KindRateLimited)
	}
}

func TestClientDo_DeadlineShorterThanBackoffReturnsUpstreamError(t *testing.T) {
	var calls atomic.Int32
	c := New(Options{
		Doer: doerFunc(func(_ context.Context, _ Request) (*Response, error) {
			calls.Add(1)
			return &Response{
				Status: http.StatusServiceUnavailable,
				Header: http.Header{},
				Body:   io.NopCloser(strings.NewReader("unavailable")),
			}, nil
		}),
		Cooldown:   NewCooldown(nil),
		MaxRetries: 3,
	})

	// 50ms deadline is shorter than the 200ms first exponential backoff.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, _, err := c.ResolveRef(ctx, Source{Owner: "acme", Repo: "repo", Ref: "main"}, Credential{Token: "tok-test", Scope: "env:retry-test", Kind: CredEnv})
	if got := calls.Load(); got != 1 {
		t.Fatalf("calls = %d, want 1", got)
	}
	var ghe *Error
	if !errors.As(err, &ghe) || ghe.Kind != KindUpstream || ghe.Status != http.StatusServiceUnavailable {
		t.Fatalf("err = %v, want Kind=%s Status=503 (not KindTimeout)", err, KindUpstream)
	}
}

func TestClientDo_RetryAfterExceedingBudgetOrCapFailsFast(t *testing.T) {
	cases := []struct {
		name       string
		retryAfter string
		budget     time.Duration
	}{
		{name: "Retry-After exceeds remaining ctx budget", retryAfter: "20", budget: 2 * time.Second},
		{name: "Retry-After exceeds maxRetryBackoff cap", retryAfter: "60", budget: 2 * time.Minute},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			c := New(Options{
				Doer: doerFunc(func(_ context.Context, _ Request) (*Response, error) {
					calls.Add(1)
					return &Response{
						Status: http.StatusServiceUnavailable,
						Header: http.Header{"Retry-After": {tc.retryAfter}},
						Body:   io.NopCloser(strings.NewReader("unavailable")),
					}, nil
				}),
				Cooldown:   NewCooldown(nil),
				MaxRetries: 3,
			})

			ctx, cancel := context.WithTimeout(context.Background(), tc.budget)
			defer cancel()

			start := time.Now()
			_, _, err := c.ResolveRef(ctx, Source{Owner: "acme", Repo: "repo", Ref: "main"}, Credential{Token: "tok-test", Scope: "env:retry-test", Kind: CredEnv})
			if elapsed := time.Since(start); elapsed >= time.Second {
				t.Fatalf("expected immediate fail-fast, took %s", elapsed)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("calls = %d, want 1", got)
			}
			var ghe *Error
			if !errors.As(err, &ghe) || ghe.Kind != KindUpstream || ghe.Status != http.StatusServiceUnavailable {
				t.Fatalf("err = %v, want Kind=%s Status=503", err, KindUpstream)
			}
		})
	}
}

func TestClientDo_BackoffLogsWarnWithoutSecrets(t *testing.T) {
	const sha = "1234567890abcdef1234567890abcdef12345678"
	const secretTok = "ghp_superSecretTokenValueMustNotLog"
	var calls atomic.Int32
	c := New(Options{
		Doer: doerFunc(func(_ context.Context, _ Request) (*Response, error) {
			if calls.Add(1) == 1 {
				return &Response{
					Status: http.StatusServiceUnavailable,
					Header: http.Header{"Retry-After": {"0"}},
					Body:   io.NopCloser(strings.NewReader("try again")),
				}, nil
			}
			return &Response{
				Status: http.StatusOK,
				Header: http.Header{},
				Body:   io.NopCloser(strings.NewReader(sha + "\n")),
			}, nil
		}),
		Cooldown:   NewCooldown(nil),
		MaxRetries: 2,
	})

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	cred := Credential{Token: secretTok, Scope: "env:scope-log-test", Kind: CredEnv}
	res, _, err := c.ResolveRef(context.Background(), Source{Owner: "acme", Repo: "repo", Ref: "main"}, cred)
	if err != nil || res.CommitSHA != sha {
		t.Fatalf("ResolveRef: res=%+v err=%v", res, err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("calls = %d, want 2", got)
	}
	out := buf.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "status=503") || !strings.Contains(out, "retry_after=0") {
		t.Fatalf("expected WARN backoff log with status=503 and retry_after=0, got: %s", out)
	}
	if strings.Contains(out, secretTok) || strings.Contains(out, cred.Scope) {
		t.Fatalf("backoff log must not contain secret token or scope, got: %s", out)
	}
}

// hideDeadlineCtx wraps a context with a real timeout while hiding Deadline()
// from Client.do's pre-check so the test deterministically exercises the
// select{case <-ctx.Done():} branch during backoff sleep.
type hideDeadlineCtx struct {
	context.Context
}

func (hideDeadlineCtx) Deadline() (time.Time, bool) { return time.Time{}, false }

func TestClientDo_DeadlineAndCancelDuringBackoff(t *testing.T) {
	t.Run("deadline exceeded during backoff returns lastErr", func(t *testing.T) {
		var calls atomic.Int32
		c := New(Options{
			Doer: doerFunc(func(_ context.Context, _ Request) (*Response, error) {
				calls.Add(1)
				return &Response{
					Status: http.StatusServiceUnavailable,
					Header: http.Header{"Retry-After": {"5"}},
					Body:   io.NopCloser(strings.NewReader("unavailable")),
				}, nil
			}),
			Cooldown:   NewCooldown(nil),
			MaxRetries: 2,
		})

		baseCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, _, err := c.ResolveRef(hideDeadlineCtx{baseCtx}, Source{Owner: "acme", Repo: "repo", Ref: "main"}, Credential{Token: "tok-test", Scope: "env:retry-test", Kind: CredEnv})
		if elapsed := time.Since(start); elapsed >= time.Second {
			t.Fatalf("expected deadline to abort 5s backoff promptly, took %s", elapsed)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("calls = %d, want 1", got)
		}
		var ghe *Error
		if !errors.As(err, &ghe) || ghe.Kind != KindUpstream || ghe.Status != http.StatusServiceUnavailable {
			t.Fatalf("err = %v, want Kind=%s Status=503", err, KindUpstream)
		}
	})

	t.Run("canceled during backoff returns KindTimeout", func(t *testing.T) {
		var calls atomic.Int32
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		c := New(Options{
			Doer: doerFunc(func(_ context.Context, _ Request) (*Response, error) {
				calls.Add(1)
				go func() {
					time.Sleep(30 * time.Millisecond)
					cancel()
				}()
				return &Response{
					Status: http.StatusServiceUnavailable,
					Header: http.Header{"Retry-After": {"5"}},
					Body:   io.NopCloser(strings.NewReader("unavailable")),
				}, nil
			}),
			Cooldown:   NewCooldown(nil),
			MaxRetries: 2,
		})

		start := time.Now()
		_, _, err := c.ResolveRef(ctx, Source{Owner: "acme", Repo: "repo", Ref: "main"}, Credential{Token: "tok-test", Scope: "env:retry-test", Kind: CredEnv})
		if elapsed := time.Since(start); elapsed >= time.Second {
			t.Fatalf("expected cancel to abort 5s backoff promptly, took %s", elapsed)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("calls = %d, want 1", got)
		}
		var ghe *Error
		if !errors.As(err, &ghe) || ghe.Kind != KindTimeout {
			t.Fatalf("err = %v, want Kind=%s", err, KindTimeout)
		}
	})
}

func TestClientResolveRef_RejectsColonInRef(t *testing.T) {
	var calls atomic.Int32
	c := New(Options{
		Doer: doerFunc(func(_ context.Context, _ Request) (*Response, error) {
			calls.Add(1)
			return nil, errors.New("unexpected network call")
		}),
		Cooldown: NewCooldown(nil),
	})

	src := Source{Owner: "acme", Repo: "repo", Ref: "main:skills/a"}
	_, _, err := c.ResolveRef(context.Background(), src, Credential{Scope: AnonScope})
	var ghe *Error
	if !errors.As(err, &ghe) || ghe.Kind != KindInvalidSource {
		t.Fatalf("ResolveRef err = %v, want KindInvalidSource", err)
	}
	_, _, _, err = c.ResolveRefConditional(context.Background(), src, Credential{Scope: AnonScope}, `"etag"`)
	if !errors.As(err, &ghe) || ghe.Kind != KindInvalidSource {
		t.Fatalf("ResolveRefConditional err = %v, want KindInvalidSource", err)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("calls = %d, want 0", got)
	}
}
