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

package cmd

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// quickstartProbeRecorder records what printWorkstationQuickstart asked of
// its stubbed seams.
type quickstartProbeRecorder struct {
	statusCalls    int
	statusSleeps   []time.Duration
	statusTimeouts []time.Duration
	statusToken    string
	statusURL      string
	opened         []string
	signInCalls    int
}

// stubQuickstartProbes replaces the readiness wait, the onboarding status
// call and the browser seams so printWorkstationQuickstart never waits on,
// talks to, or opens a real server. The browser rule defaults to "not
// allowed"; tests that check opening set quickstartBrowserAllowed.
func stubQuickstartProbes(t *testing.T, ready bool, status onboardingStatusResult, statusErr error) *quickstartProbeRecorder {
	t.Helper()
	// printWorkstationQuickstart registers the local hub in
	// ~/.scion/context.yaml: keep it out of the real HOME.
	t.Setenv("HOME", t.TempDir())
	rec := &quickstartProbeRecorder{}
	origWait, origTimeout, origStatus := quickstartWaitReady, quickstartReadyTimeout, quickstartOnboardingStatus
	origAllowed, origOpen, origSignIn, origTTY := quickstartBrowserAllowed, quickstartOpenBrowser, quickstartDevSignIn, quickstartStdoutIsTerminal
	origNow, origSleep := quickstartStatusNow, quickstartStatusSleep
	t.Cleanup(func() {
		quickstartWaitReady, quickstartReadyTimeout, quickstartOnboardingStatus = origWait, origTimeout, origStatus
		quickstartBrowserAllowed, quickstartOpenBrowser, quickstartDevSignIn, quickstartStdoutIsTerminal = origAllowed, origOpen, origSignIn, origTTY
		quickstartStatusNow, quickstartStatusSleep = origNow, origSleep
	})
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	quickstartStatusNow = func() time.Time { return now }
	quickstartStatusSleep = func(d time.Duration) {
		rec.statusSleeps = append(rec.statusSleeps, d)
		now = now.Add(d)
	}
	// stdout counts as a terminal unless a test says otherwise.
	quickstartStdoutIsTerminal = func() bool { return true }
	quickstartReadyTimeout = time.Millisecond
	quickstartWaitReady = func(string, int, time.Duration) (bool, healthProbeResponse) {
		if ready {
			return true, healthProbeResponse{Status: probeStatusHealthy}
		}
		return false, healthProbeResponse{}
	}
	quickstartOnboardingStatus = func(baseURL, token string, timeout time.Duration) (onboardingStatusResult, error) {
		rec.statusCalls++
		rec.statusTimeouts = append(rec.statusTimeouts, timeout)
		rec.statusURL = baseURL
		rec.statusToken = token
		return status, statusErr
	}
	quickstartBrowserAllowed = func() bool { return false }
	quickstartOpenBrowser = func(url string) error {
		rec.opened = append(rec.opened, url)
		return nil
	}
	// No server answers for sign-in links unless a test sets one.
	quickstartDevSignIn = func(baseURL, token, next string) (devSignInLink, error) {
		rec.signInCalls++
		return devSignInLink{}, errDevSignInUnavailable
	}
	return rec
}

func TestFetchOnboardingStatus(t *testing.T) {
	var gotAuth, gotPath string
	body := `{"complete":false,"embeddedBrokerID":""}`
	code := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	client := srv.Client()

	t.Run("not complete", func(t *testing.T) {
		got, err := fetchOnboardingStatus(client, srv.URL, "tok")
		require.NoError(t, err)
		assert.False(t, got.Complete)
		assert.Empty(t, got.EmbeddedBrokerID)
		assert.Equal(t, "Bearer tok", gotAuth)
		assert.Equal(t, onboardingStatusPath, gotPath)
	})

	t.Run("complete, no token", func(t *testing.T) {
		body = `{"complete":true,"embeddedBrokerID":"b1"}`
		got, err := fetchOnboardingStatus(client, srv.URL, "")
		require.NoError(t, err)
		assert.True(t, got.Complete)
		assert.Equal(t, "b1", got.EmbeddedBrokerID)
		assert.Empty(t, gotAuth, "no Authorization header without a token")
	})

	t.Run("non-200 is an error", func(t *testing.T) {
		code = http.StatusNotFound
		defer func() { code = http.StatusOK }()
		_, err := fetchOnboardingStatus(client, srv.URL, "tok")
		assert.Error(t, err)
	})

	t.Run("bad body is an error", func(t *testing.T) {
		body = `not json`
		_, err := fetchOnboardingStatus(client, srv.URL, "tok")
		assert.Error(t, err)
	})

	t.Run("unreachable is an error", func(t *testing.T) {
		dead := httptest.NewServer(http.NotFoundHandler())
		url := dead.URL
		dead.Close()
		_, err := fetchOnboardingStatus(&http.Client{Timeout: time.Second}, url, "tok")
		assert.Error(t, err)
	})
}

func TestQuickstartWebPath(t *testing.T) {
	statusErr := errors.New("boom")
	tests := []struct {
		name            string
		status          onboardingStatusResult
		err             error
		settingsMissing bool
		want            string
	}{
		{"complete", onboardingStatusResult{Complete: true}, nil, false, ""},
		{"complete ignores settings signal", onboardingStatusResult{Complete: true}, nil, true, ""},
		{"not complete", onboardingStatusResult{Complete: false}, nil, false, "/onboarding"},
		{"status failed, settings existed: web root", onboardingStatusResult{}, statusErr, false, ""},
		{"status failed, settings missing: onboarding", onboardingStatusResult{}, statusErr, true, "/onboarding"},
		{"not asked, settings missing: onboarding", onboardingStatusResult{}, errOnboardingStatusNotAsked, true, "/onboarding"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, quickstartWebPath(tt.status, tt.err, tt.settingsMissing))
		})
	}
}

func TestWorkstationBrokerRegistryCheck(t *testing.T) {
	regErr := errors.New("image_registry is not configured")
	missing := func() error { return regErr }
	present := func() error { return nil }
	notCalled := func() error {
		t.Fatal("registry check must not run when broker is disabled or co-located with hub/web")
		return nil
	}
	tests := []struct {
		name     string
		broker   bool
		hubOrWeb bool
		check    func() error
		wantErr  bool
	}{
		{"broker disabled", false, true, notCalled, false},
		{"co-located workstation, registry set", true, true, notCalled, false},
		{"co-located workstation, registry missing: broker still starts", true, true, notCalled, false},
		{"broker-only, registry missing: fail fast", true, false, missing, true},
		{"broker-only, registry set", true, false, present, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := workstationBrokerRegistryCheck(tt.broker, tt.hubOrWeb, tt.check)
			if tt.wantErr {
				assert.ErrorIs(t, err, regErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestBrowserAutoOpenAllowedFor(t *testing.T) {
	assert.True(t, browserAutoOpenAllowedFor("", true, false))
	assert.False(t, browserAutoOpenAllowedFor("1", true, false), "SCION_NO_BROWSER set")
	assert.False(t, browserAutoOpenAllowedFor("", false, false), "not a terminal")
	assert.False(t, browserAutoOpenAllowedFor("", true, true), "headless")
}

func TestPrintWorkstationQuickstart_OnboardingStatus(t *testing.T) {
	// The registry fallback (requireImageRegistryForBroker) must see a
	// registry so only the hub's answer drives the notice.
	t.Setenv("SCION_IMAGE_REGISTRY", "ghcr.io/test")
	statusErr := errors.New("boom")

	tests := []struct {
		name            string
		ready           bool
		status          onboardingStatusResult
		err             error
		settingsMissing bool
		hubEnabled      bool
		wantURL         string
		wantCalls       int
	}{
		{"complete: web root", true, onboardingStatusResult{Complete: true, EmbeddedBrokerID: "b1"}, nil, true, true, "Web UI:  http://127.0.0.1:8080\n", 1},
		{"not complete: onboarding", true, onboardingStatusResult{EmbeddedBrokerID: "b1"}, nil, false, true, "Web UI:  http://127.0.0.1:8080/onboarding\n", 1},
		{"status fails, settings existed: web root", true, onboardingStatusResult{}, statusErr, false, true, "Web UI:  http://127.0.0.1:8080\n", quickstartStatusMaxAttempts},
		{"status fails, settings missing: onboarding", true, onboardingStatusResult{}, statusErr, true, true, "Web UI:  http://127.0.0.1:8080/onboarding\n", quickstartStatusMaxAttempts},
		{"not ready: status not asked, fallback", false, onboardingStatusResult{Complete: true}, nil, true, true, "Web UI:  http://127.0.0.1:8080/onboarding\n", 0},
		{"hub disabled: status not asked, fallback", true, onboardingStatusResult{Complete: true}, nil, false, false, "Web UI:  http://127.0.0.1:8080\n", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "dev-token"), []byte("scion_dev_tok\n"), 0600))
			rec := stubQuickstartProbes(t, tt.ready, tt.status, tt.err)

			out := captureStdout(t, func() {
				printWorkstationQuickstart(tt.settingsMissing, dir, nil, "127.0.0.1", 8080, true, false, tt.hubEnabled, true)
			})

			assert.Contains(t, out, tt.wantURL)
			assert.Equal(t, tt.wantCalls, rec.statusCalls)
			if tt.wantCalls > 0 {
				assert.Equal(t, "http://127.0.0.1:8080", rec.statusURL)
				assert.Equal(t, "scion_dev_tok", rec.statusToken, "status call uses the dev token file")
			}
			assert.Empty(t, rec.opened, "browser not opened when the rule disallows it")
		})
	}
}

func TestPrintWorkstationQuickstart_BrowserRule(t *testing.T) {
	t.Setenv("SCION_IMAGE_REGISTRY", "ghcr.io/test")

	t.Run("allowed and ready: opens the onboarding URL", func(t *testing.T) {
		rec := stubQuickstartProbes(t, true, onboardingStatusResult{EmbeddedBrokerID: "b1"}, nil)
		quickstartBrowserAllowed = func() bool { return true }
		_ = captureStdout(t, func() {
			printWorkstationQuickstart(false, t.TempDir(), nil, "127.0.0.1", 8080, true, false, true, true)
		})
		assert.Equal(t, []string{"http://127.0.0.1:8080/onboarding"}, rec.opened)
	})

	t.Run("allowed but not ready: does not open", func(t *testing.T) {
		rec := stubQuickstartProbes(t, false, onboardingStatusResult{}, nil)
		quickstartBrowserAllowed = func() bool { return true }
		_ = captureStdout(t, func() {
			printWorkstationQuickstart(true, t.TempDir(), nil, "127.0.0.1", 8080, true, false, true, true)
		})
		assert.Empty(t, rec.opened)
	})

	t.Run("disallowed (e.g. SCION_NO_BROWSER): prints, does not open", func(t *testing.T) {
		rec := stubQuickstartProbes(t, true, onboardingStatusResult{EmbeddedBrokerID: "b1"}, nil)
		out := captureStdout(t, func() {
			printWorkstationQuickstart(false, t.TempDir(), nil, "127.0.0.1", 8080, true, false, true, true)
		})
		assert.Contains(t, out, "/onboarding")
		assert.Empty(t, rec.opened)
	})
}

// unsetImageRegistry makes requireImageRegistryForBroker fail: no registry
// env vars and an empty HOME and working directory.
func unsetImageRegistry(t *testing.T) {
	t.Helper()
	t.Setenv("SCION_IMAGE_REGISTRY", "")
	t.Setenv("SCION_MAINTENANCE_IMAGE_REGISTRY", "")
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Chdir(tmpHome)
}

func TestPrintWorkstationQuickstart_NoBrokerSkippedNoticeWithoutRegistry(t *testing.T) {
	unsetImageRegistry(t)
	stubQuickstartProbes(t, true, onboardingStatusResult{EmbeddedBrokerID: "b1"}, nil)
	out := captureStdout(t, func() {
		printWorkstationQuickstart(false, t.TempDir(), nil, "127.0.0.1", 8080, true, false, true, true)
	})
	assert.Contains(t, out, "/onboarding")
	assert.NotContains(t, out, "Runtime broker not started")
	assert.NotContains(t, out, "scion server restart")
}

func TestPrintWorkstationQuickstart_OnboardingStatusRetry(t *testing.T) {
	t.Setenv("SCION_IMAGE_REGISTRY", "ghcr.io/test")
	transientErr := errors.New("context deadline exceeded")

	t.Run("first attempt succeeds immediately without sleeping", func(t *testing.T) {
		rec := stubQuickstartProbes(t, true, onboardingStatusResult{Complete: false, EmbeddedBrokerID: "b1"}, nil)

		out := captureStdout(t, func() {
			printWorkstationQuickstart(false, t.TempDir(), nil, "127.0.0.1", 8080, true, false, true, true)
		})

		assert.Contains(t, out, "Web UI:  http://127.0.0.1:8080/onboarding\n")
		assert.Equal(t, 1, rec.statusCalls)
		assert.Empty(t, rec.statusSleeps)
	})

	t.Run("succeeds on second attempt after transient failure", func(t *testing.T) {
		rec := stubQuickstartProbes(t, true, onboardingStatusResult{}, nil)
		attempts := 0
		quickstartOnboardingStatus = func(baseURL, token string, _ time.Duration) (onboardingStatusResult, error) {
			attempts++
			if attempts == 1 {
				return onboardingStatusResult{}, transientErr
			}
			return onboardingStatusResult{Complete: false, EmbeddedBrokerID: "b1"}, nil
		}

		// settingsMissingBeforeStart=false matches the workstation smoke job:
		// if status is not retried, fallback prints the plain web root URL.
		out := captureStdout(t, func() {
			printWorkstationQuickstart(false, t.TempDir(), nil, "127.0.0.1", 8080, true, false, true, true)
		})

		assert.Contains(t, out, "Web UI:  http://127.0.0.1:8080/onboarding\n")
		assert.Equal(t, 2, attempts)
		assert.Equal(t, []time.Duration{quickstartStatusBackoffBase}, rec.statusSleeps)
	})

	t.Run("succeeds on third attempt with exponential backoff", func(t *testing.T) {
		rec := stubQuickstartProbes(t, true, onboardingStatusResult{}, nil)
		attempts := 0
		quickstartOnboardingStatus = func(baseURL, token string, _ time.Duration) (onboardingStatusResult, error) {
			attempts++
			if attempts < 3 {
				return onboardingStatusResult{}, transientErr
			}
			return onboardingStatusResult{Complete: false, EmbeddedBrokerID: "b1"}, nil
		}

		out := captureStdout(t, func() {
			printWorkstationQuickstart(false, t.TempDir(), nil, "127.0.0.1", 8080, true, false, true, true)
		})

		assert.Contains(t, out, "Web UI:  http://127.0.0.1:8080/onboarding\n")
		assert.Equal(t, 3, attempts)
		assert.Equal(t, []time.Duration{
			quickstartStatusBackoffBase,
			quickstartStatusBackoffBase * 2,
		}, rec.statusSleeps)
	})

	t.Run("all attempts fail within budget: falls back without trailing sleep", func(t *testing.T) {
		rec := stubQuickstartProbes(t, true, onboardingStatusResult{}, transientErr)

		out := captureStdout(t, func() {
			printWorkstationQuickstart(false, t.TempDir(), nil, "127.0.0.1", 8080, true, false, true, true)
		})

		assert.Contains(t, out, "Web UI:  http://127.0.0.1:8080\n")
		assert.Equal(t, quickstartStatusMaxAttempts, rec.statusCalls)
		assert.Equal(t, []time.Duration{
			quickstartStatusBackoffBase,
			quickstartStatusBackoffBase * 2,
		}, rec.statusSleeps)
	})

	t.Run("budget exhausted on first attempt: stops immediately without retrying", func(t *testing.T) {
		stubQuickstartProbes(t, true, onboardingStatusResult{}, nil)
		now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		var sleeps []time.Duration
		quickstartStatusNow = func() time.Time { return now }
		quickstartStatusSleep = func(d time.Duration) {
			sleeps = append(sleeps, d)
			now = now.Add(d)
		}
		attempts := 0
		quickstartOnboardingStatus = func(baseURL, token string, _ time.Duration) (onboardingStatusResult, error) {
			attempts++
			now = now.Add(quickstartStatusBudget)
			return onboardingStatusResult{}, transientErr
		}

		out := captureStdout(t, func() {
			printWorkstationQuickstart(false, t.TempDir(), nil, "127.0.0.1", 8080, true, false, true, true)
		})

		assert.Contains(t, out, "Web UI:  http://127.0.0.1:8080\n")
		assert.Equal(t, 1, attempts)
		assert.Empty(t, sleeps)
	})

	t.Run("remaining budget smaller than backoff: stops without sleeping", func(t *testing.T) {
		stubQuickstartProbes(t, true, onboardingStatusResult{}, nil)
		now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		var sleeps []time.Duration
		quickstartStatusNow = func() time.Time { return now }
		quickstartStatusSleep = func(d time.Duration) {
			sleeps = append(sleeps, d)
			now = now.Add(d)
		}
		attempts := 0
		quickstartOnboardingStatus = func(baseURL, token string, _ time.Duration) (onboardingStatusResult, error) {
			attempts++
			// Leave strictly less than quickstartStatusBackoffBase in the budget.
			now = now.Add(quickstartStatusBudget - quickstartStatusBackoffBase/2)
			return onboardingStatusResult{}, transientErr
		}

		out := captureStdout(t, func() {
			printWorkstationQuickstart(false, t.TempDir(), nil, "127.0.0.1", 8080, true, false, true, true)
		})

		assert.Contains(t, out, "Web UI:  http://127.0.0.1:8080\n")
		assert.Equal(t, 1, attempts)
		assert.Empty(t, sleeps)
	})

	t.Run("budget exhausted after second attempt: stops before third attempt", func(t *testing.T) {
		stubQuickstartProbes(t, true, onboardingStatusResult{}, nil)
		now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		var sleeps []time.Duration
		quickstartStatusNow = func() time.Time { return now }
		quickstartStatusSleep = func(d time.Duration) {
			sleeps = append(sleeps, d)
			now = now.Add(d)
		}
		attempts := 0
		quickstartOnboardingStatus = func(baseURL, token string, _ time.Duration) (onboardingStatusResult, error) {
			attempts++
			now = now.Add(quickstartStatusBudget / 2)
			return onboardingStatusResult{}, transientErr
		}

		out := captureStdout(t, func() {
			printWorkstationQuickstart(false, t.TempDir(), nil, "127.0.0.1", 8080, true, false, true, true)
		})

		assert.Contains(t, out, "Web UI:  http://127.0.0.1:8080\n")
		assert.Equal(t, 2, attempts)
		assert.Equal(t, []time.Duration{quickstartStatusBackoffBase}, sleeps)
	})

	t.Run("deterministic 4xx and auth errors fail fast without retrying", func(t *testing.T) {
		for _, statusCode := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
			t.Run(http.StatusText(statusCode), func(t *testing.T) {
				rec := stubQuickstartProbes(t, true, onboardingStatusResult{}, nil)
				var hits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hits.Add(1)
					w.WriteHeader(statusCode)
				}))
				defer srv.Close()

				quickstartOnboardingStatus = func(_, token string, timeout time.Duration) (onboardingStatusResult, error) {
					c := srv.Client()
					c.Timeout = timeout
					return fetchOnboardingStatus(c, srv.URL, token)
				}

				out := captureStdout(t, func() {
					printWorkstationQuickstart(false, t.TempDir(), nil, "127.0.0.1", 8080, true, false, true, true)
				})

				assert.Contains(t, out, "Web UI:  http://127.0.0.1:8080\n")
				assert.Equal(t, int32(1), hits.Load())
				assert.Empty(t, rec.statusSleeps)
			})
		}
	})

	t.Run("transient HTTP status codes are retried and recover", func(t *testing.T) {
		for _, statusCode := range []int{http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
			t.Run(http.StatusText(statusCode), func(t *testing.T) {
				rec := stubQuickstartProbes(t, true, onboardingStatusResult{}, nil)
				var hits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if hits.Add(1) == 1 {
						w.WriteHeader(statusCode)
						return
					}
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"complete":false,"embeddedBrokerID":"b1"}`))
				}))
				defer srv.Close()

				quickstartOnboardingStatus = func(_, token string, timeout time.Duration) (onboardingStatusResult, error) {
					c := srv.Client()
					c.Timeout = timeout
					return fetchOnboardingStatus(c, srv.URL, token)
				}

				out := captureStdout(t, func() {
					printWorkstationQuickstart(false, t.TempDir(), nil, "127.0.0.1", 8080, true, false, true, true)
				})

				assert.Contains(t, out, "Web UI:  http://127.0.0.1:8080/onboarding\n")
				assert.Equal(t, int32(2), hits.Load())
				assert.Equal(t, []time.Duration{quickstartStatusBackoffBase}, rec.statusSleeps)
			})
		}
	})

	t.Run("clamps each attempt timeout to the remaining overall budget", func(t *testing.T) {
		stubQuickstartProbes(t, true, onboardingStatusResult{}, nil)
		start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		now := start
		var sleeps, timeouts []time.Duration
		quickstartStatusNow = func() time.Time { return now }
		quickstartStatusSleep = func(d time.Duration) {
			sleeps = append(sleeps, d)
			now = now.Add(d)
		}
		quickstartOnboardingStatus = func(baseURL, token string, timeout time.Duration) (onboardingStatusResult, error) {
			timeouts = append(timeouts, timeout)
			// Simulate a hung call that consumes its entire clamped timeout.
			now = now.Add(timeout)
			return onboardingStatusResult{}, transientErr
		}

		out := captureStdout(t, func() {
			printWorkstationQuickstart(false, t.TempDir(), nil, "127.0.0.1", 8080, true, false, true, true)
		})

		wantThirdTimeout := quickstartStatusBudget -
			2*quickstartStatusAttemptTimeout -
			quickstartStatusBackoffBase -
			quickstartStatusBackoffBase*2
		assert.Contains(t, out, "Web UI:  http://127.0.0.1:8080\n")
		assert.Equal(t, []time.Duration{
			quickstartStatusAttemptTimeout,
			quickstartStatusAttemptTimeout,
			wantThirdTimeout,
		}, timeouts)
		assert.Equal(t, []time.Duration{
			quickstartStatusBackoffBase,
			quickstartStatusBackoffBase * 2,
		}, sleeps)
		assert.Equal(t, quickstartStatusBudget, now.Sub(start), "total elapsed time must not exceed the overall budget")
	})
}
