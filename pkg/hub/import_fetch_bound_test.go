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

package hub

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func validImportFetchTarGz(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := "schema_version: \"1\"\ndefault_harness_config: claude\n"
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: "root/demo/scion-agent.yaml",
		Mode: 0o644,
		Size: int64(len(body)),
	}))
	_, err := tw.Write([]byte(body))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

func TestFetchRemoteForImport_ConcurrencyBoundEnforced(t *testing.T) {
	allow, err := config.NormalizeAllowedImportSources([]string{"https://artifacts.example.com/"})
	require.NoError(t, err)
	archive := validImportFetchTarGz(t)

	for _, tc := range []struct {
		name        string
		configured  int
		expectedMax int
	}{
		{name: "default limit", configured: 0, expectedMax: DefaultImportFetchMaxConcurrent},
		{name: "negative falls back to default", configured: -2, expectedMax: DefaultImportFetchMaxConcurrent},
		{name: "configured override", configured: 2, expectedMax: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const overLimit = 3
			total := tc.expectedMax + overLimit
			var inFlight atomic.Int32
			var maxSeen atomic.Int32
			entered := make(chan struct{}, total)
			release := make(chan struct{})

			prev := importDownloadOverride
			importDownloadOverride = func(ctx context.Context, rawURL, authorization string) ([]byte, error) {
				cur := inFlight.Add(1)
				for {
					old := maxSeen.Load()
					if cur <= old || maxSeen.CompareAndSwap(old, cur) {
						break
					}
				}
				defer inFlight.Add(-1)
				entered <- struct{}{}
				select {
				case <-release:
					return archive, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			t.Cleanup(func() { importDownloadOverride = prev })

			srv := &Server{
				config: ServerConfig{
					AllowedImportSources:     allow,
					ImportFetchMaxConcurrent: tc.configured,
				},
			}
			assert.Equal(t, tc.expectedMax, cap(srv.importFetchGateFor().slots))

			var holderWg sync.WaitGroup
			holderPaths := make([]string, tc.expectedMax)
			holderErrs := make([]error, tc.expectedMax)
			for i := range tc.expectedMax {
				holderWg.Add(1)
				go func(idx int) {
					defer holderWg.Done()
					holderPaths[idx], holderErrs[idx] = srv.fetchRemoteForImport(
						context.Background(),
						store.TemplateScopeGlobal,
						"",
						"https://artifacts.example.com/secret-path/holder.tar.gz",
					)
				}(i)
			}

			for range tc.expectedMax {
				select {
				case <-entered:
				case <-time.After(5 * time.Second):
					close(release)
					t.Fatal("timed out waiting for fetches to enter downloader")
				}
			}

			// With all slots deterministically held, spawn over-limit callers
			// and wait for them to fail fast before releasing the holders.
			var overWg sync.WaitGroup
			overPaths := make([]string, overLimit)
			overErrs := make([]error, overLimit)
			for i := range overLimit {
				overWg.Add(1)
				go func(idx int) {
					defer overWg.Done()
					overPaths[idx], overErrs[idx] = srv.fetchRemoteForImport(
						context.Background(),
						store.TemplateScopeGlobal,
						"",
						"https://artifacts.example.com/secret-path/over.tar.gz",
					)
				}(i)
			}

			overDone := make(chan struct{})
			go func() {
				overWg.Wait()
				close(overDone)
			}()
			select {
			case <-overDone:
			case <-entered:
				close(release)
				holderWg.Wait()
				t.Fatalf("over-limit caller entered downloader while %d slots were held (maxSeen=%d)", tc.expectedMax, maxSeen.Load())
			case <-time.After(5 * time.Second):
				close(release)
				holderWg.Wait()
				t.Fatal("timed out waiting for over-limit callers to fail fast")
			}
			assert.Equal(t, tc.expectedMax, int(maxSeen.Load()), "must not exceed configured concurrency bound")

			close(release)
			holderWg.Wait()

			for i := range tc.expectedMax {
				if holderPaths[i] != "" {
					_ = os.RemoveAll(holderPaths[i])
				}
				require.NoError(t, holderErrs[i], "holder %d must succeed", i)
			}
			for i := range overLimit {
				if overPaths[i] != "" {
					_ = os.RemoveAll(overPaths[i])
				}
				var ibe *importFetchBusyError
				require.ErrorAs(t, overErrs[i], &ibe, "over-limit caller %d must receive importFetchBusyError", i)
				assert.NotContains(t, ibe.Error(), "secret-path", "busy error must not leak source URL")
				assert.NotContains(t, ibe.Error(), fmt.Sprintf("%d", tc.expectedMax), "busy error must not leak internal cap")
			}

			// Verify all slots were released after completion.
			p, err := srv.fetchRemoteForImport(context.Background(), store.TemplateScopeGlobal, "", "https://artifacts.example.com/after.tar.gz")
			require.NoError(t, err)
			_ = os.RemoveAll(p)
		})
	}
}

func TestFetchRemoteForImport_SlotReleasedOnSuccessErrorCancelAndPanic(t *testing.T) {
	allow, err := config.NormalizeAllowedImportSources([]string{"https://artifacts.example.com/"})
	require.NoError(t, err)
	archive := validImportFetchTarGz(t)

	srv := &Server{
		config: ServerConfig{
			AllowedImportSources:     allow,
			ImportFetchMaxConcurrent: 1,
		},
	}

	prev := importDownloadOverride
	t.Cleanup(func() { importDownloadOverride = prev })

	// 1. Success path releases slot.
	importDownloadOverride = func(ctx context.Context, rawURL, authorization string) ([]byte, error) {
		return archive, nil
	}
	p, err := srv.fetchRemoteForImport(context.Background(), store.TemplateScopeGlobal, "", "https://artifacts.example.com/ok.tar.gz")
	require.NoError(t, err)
	_ = os.RemoveAll(p)

	// 2. Error path releases slot.
	importDownloadOverride = func(ctx context.Context, rawURL, authorization string) ([]byte, error) {
		return nil, errors.New("upstream 500")
	}
	_, err = srv.fetchRemoteForImport(context.Background(), store.TemplateScopeGlobal, "", "https://artifacts.example.com/err.tar.gz")
	require.Error(t, err)

	// 3. Pre-canceled context does not acquire or leak a slot.
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	_, err = srv.fetchRemoteForImport(canceledCtx, store.TemplateScopeGlobal, "", "https://artifacts.example.com/precancel.tar.gz")
	require.ErrorIs(t, err, context.Canceled)

	// 4. Mid-fetch cancellation releases slot.
	midEntered := make(chan struct{}, 1)
	importDownloadOverride = func(ctx context.Context, rawURL, authorization string) ([]byte, error) {
		midEntered <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	midCtx, midCancel := context.WithCancel(context.Background())
	midDone := make(chan error, 1)
	go func() {
		_, ferr := srv.fetchRemoteForImport(midCtx, store.TemplateScopeGlobal, "", "https://artifacts.example.com/midcancel.tar.gz")
		midDone <- ferr
	}()
	select {
	case <-midEntered:
	case ferr := <-midDone:
		midCancel()
		t.Fatalf("mid-fetch call returned early before entering downloader (slot leaked?): %v", ferr)
	case <-time.After(5 * time.Second):
		midCancel()
		t.Fatal("timed out waiting for mid-fetch call to enter downloader")
	}
	midCancel()
	select {
	case ferr := <-midDone:
		require.ErrorIs(t, ferr, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for mid-fetch call to return after cancel")
	}

	// 5. Panic inside fetch releases slot via defer.
	importDownloadOverride = func(ctx context.Context, rawURL, authorization string) ([]byte, error) {
		panic("simulated downloader panic")
	}
	var panicked bool
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
			}
		}()
		_, _ = srv.fetchRemoteForImport(context.Background(), store.TemplateScopeGlobal, "", "https://artifacts.example.com/panic.tar.gz")
	}()
	require.True(t, panicked, "expected downloader panic to propagate")

	// After all five paths, the single slot must still be free.
	importDownloadOverride = func(ctx context.Context, rawURL, authorization string) ([]byte, error) {
		return archive, nil
	}
	p, err = srv.fetchRemoteForImport(context.Background(), store.TemplateScopeGlobal, "", "https://artifacts.example.com/final.tar.gz")
	require.NoError(t, err, "slot must be free after success, error, cancel, and panic")
	_ = os.RemoveAll(p)
}

func TestFetchRemoteForImport_RefusedSourceDoesNotConsumeSlot(t *testing.T) {
	srv := &Server{
		config: ServerConfig{
			ImportFetchMaxConcurrent: 1,
		},
	}

	// Hold the only slot.
	release, err := srv.importFetchGateFor().tryAcquire(context.Background())
	require.NoError(t, err)
	defer release()

	// Disallowed source is refused before touching the gate.
	_, err = srv.fetchRemoteForImport(context.Background(), store.TemplateScopeGlobal, "", ":local:/etc")
	require.ErrorIs(t, err, config.ErrImportSourceNotAllowed)
}

func TestImportFetchBusyResponseShape(t *testing.T) {
	t.Run("writeImportBusyError direct and wrapped", func(t *testing.T) {
		wrapped := fmt.Errorf("failed to fetch remote templates: %w", &importFetchBusyError{RetryAfter: 5 * time.Second})
		rec := httptest.NewRecorder()
		handled := writeImportBusyError(rec, wrapped)
		require.True(t, handled)
		assert.Equal(t, http.StatusTooManyRequests, rec.Code)
		assert.Equal(t, "5", rec.Header().Get("Retry-After"))

		var resp struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, ErrCodeImportFetchBusy, resp.Error.Code)
		assert.Equal(t, "too many remote imports are currently in progress; retry later", resp.Error.Message)
	})

	t.Run("writeImportBusyError zero RetryAfter falls back to default", func(t *testing.T) {
		rec := httptest.NewRecorder()
		require.True(t, writeImportBusyError(rec, &importFetchBusyError{}))
		assert.Equal(t, http.StatusTooManyRequests, rec.Code)
		assert.Equal(t, fmt.Sprintf("%d", importFetchBusyRetryAfterSeconds), rec.Header().Get("Retry-After"))
	})

	t.Run("writeImportBusyError ignores unrelated errors", func(t *testing.T) {
		rec := httptest.NewRecorder()
		assert.False(t, writeImportBusyError(rec, errors.New("other")))
		assert.Empty(t, rec.Header().Get("Retry-After"))
		assert.Empty(t, rec.Body.String())
	})

	t.Run("importErrorEvent emits structured busy NDJSON event", func(t *testing.T) {
		wrapped := fmt.Errorf("failed to fetch remote templates: %w", &importFetchBusyError{RetryAfter: 5 * time.Second})
		ev := importErrorEvent(wrapped)
		assert.Equal(t, ImportEventError, ev.Type)
		assert.Equal(t, ErrCodeImportFetchBusy, ev.Code)
		assert.Equal(t, "too many remote imports are currently in progress; retry later", ev.Reason)
		assert.Equal(t, int64(5), ev.RetryAfterSeconds)
	})

	t.Run("importFetchErrorMessage unwraps busy error cleanly", func(t *testing.T) {
		wrapped := fmt.Errorf("failed to fetch remote templates: %w", &importFetchBusyError{RetryAfter: 5 * time.Second})
		assert.Equal(t, "too many remote imports are currently in progress; retry later", importFetchErrorMessage(wrapped))
	})

	t.Run("DefaultServerConfig sets default cap", func(t *testing.T) {
		assert.Equal(t, DefaultImportFetchMaxConcurrent, DefaultServerConfig().ImportFetchMaxConcurrent)
	})

	t.Run("newImportFetchGate clamps invalid and excessive capacities", func(t *testing.T) {
		assert.Equal(t, DefaultImportFetchMaxConcurrent, cap(newImportFetchGate(0).slots))
		assert.Equal(t, DefaultImportFetchMaxConcurrent, cap(newImportFetchGate(-5).slots))
		assert.Equal(t, 1, cap(newImportFetchGate(1).slots))
		assert.Equal(t, MaxImportFetchMaxConcurrent, cap(newImportFetchGate(MaxImportFetchMaxConcurrent).slots))
		assert.Equal(t, MaxImportFetchMaxConcurrent, cap(newImportFetchGate(MaxImportFetchMaxConcurrent+1).slots))
		assert.Equal(t, MaxImportFetchMaxConcurrent, cap(newImportFetchGate(1_000_000_000).slots))
	})
}
