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

package hubclient

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

type hubWireRequest struct {
	RequestLine string
	Headers     []string
	Body        []byte
}

func (w hubWireRequest) headerValues(name string) []string {
	var vals []string
	for _, line := range w.Headers {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), name) {
			vals = append(vals, strings.TrimSpace(v))
		}
	}
	return vals
}

func (w hubWireRequest) hasHeader(name string) bool {
	return len(w.headerValues(name)) > 0
}

type hubRawWireServer struct {
	url      string
	respBody string

	mu       sync.Mutex
	requests []hubWireRequest
}

func startHubRawWireServer(t *testing.T, respBody string) *hubRawWireServer {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	s := &hubRawWireServer{
		url:      "http://" + ln.Addr().String(),
		respBody: respBody,
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer func() { _ = c.Close() }()
				s.serveConn(c)
			}(conn)
		}
	}()

	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})

	return s
}

func (s *hubRawWireServer) serveConn(conn net.Conn) {
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(conn)

	reqLine, err := br.ReadString('\n')
	if err != nil {
		return
	}
	wr := hubWireRequest{
		RequestLine: strings.TrimRight(reqLine, "\r\n"),
	}

	var contentLength int64
	var isChunked bool
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			break
		}
		wr.Headers = append(wr.Headers, trimmed)
		if k, v, ok := strings.Cut(trimmed, ":"); ok {
			key := strings.TrimSpace(k)
			val := strings.TrimSpace(v)
			if strings.EqualFold(key, "Content-Length") {
				if n, perr := strconv.ParseInt(val, 10, 64); perr == nil {
					contentLength = n
				}
			}
			if strings.EqualFold(key, "Transfer-Encoding") && strings.Contains(strings.ToLower(val), "chunked") {
				isChunked = true
			}
		}
	}

	switch {
	case isChunked:
		body, _ := io.ReadAll(httputil.NewChunkedReader(br))
		wr.Body = body
	case contentLength > 0:
		body := make([]byte, contentLength)
		_, _ = io.ReadFull(br, body)
		wr.Body = body
	}

	s.mu.Lock()
	s.requests = append(s.requests, wr)
	respBody := s.respBody
	s.mu.Unlock()

	_, _ = fmt.Fprintf(conn,
		"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		len(respBody), respBody,
	)
}

func (s *hubRawWireServer) singleRequest(t *testing.T) hubWireRequest {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.requests) != 1 {
		t.Fatalf("captured %d requests, want 1", len(s.requests))
	}
	return s.requests[0]
}

func assertHubWireContentLengthZero(t *testing.T, wr hubWireRequest) {
	t.Helper()
	gotCL := wr.headerValues("Content-Length")
	if len(gotCL) != 1 || gotCL[0] != "0" {
		t.Errorf("%s: raw wire Content-Length = %v, want [0]; all headers: %v", wr.RequestLine, gotCL, wr.Headers)
	}
	if wr.hasHeader("Transfer-Encoding") {
		t.Errorf("%s: raw wire unexpectedly sent Transfer-Encoding = %v", wr.RequestLine, wr.headerValues("Transfer-Encoding"))
	}
}

func newEmptyTempFile(t *testing.T) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "empty-*")
	if err != nil {
		t.Fatalf("create temp file: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func TestHubClient_WireContentLengthZero_EmptyArtifactsUploads(t *testing.T) {
	t.Run("Publish_empty_os_File", func(t *testing.T) {
		srv := startHubRawWireServer(t, `{"artifact":{"id":"art-1"}}`)
		c, err := New(srv.url, WithBearerToken("tok"))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		f := newEmptyTempFile(t)
		if _, err := c.Artifacts().Publish(context.Background(), &PublishArtifactRequest{
			Name:    "empty.txt",
			Content: f,
			Size:    0,
		}); err != nil {
			t.Fatalf("Publish: %v", err)
		}
		wr := srv.singleRequest(t)
		if !strings.HasPrefix(wr.RequestLine, "POST /api/v1/artifacts?") {
			t.Errorf("request line = %q", wr.RequestLine)
		}
		assertHubWireContentLengthZero(t, wr)
	})

	t.Run("Publish_empty_NopCloser", func(t *testing.T) {
		srv := startHubRawWireServer(t, `{"artifact":{"id":"art-1"}}`)
		c, err := New(srv.url, WithBearerToken("tok"))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := c.Artifacts().Publish(context.Background(), &PublishArtifactRequest{
			Name:    "empty.txt",
			Content: io.NopCloser(bytes.NewReader(nil)),
			Size:    0,
		}); err != nil {
			t.Fatalf("Publish: %v", err)
		}
		assertHubWireContentLengthZero(t, srv.singleRequest(t))
	})

	t.Run("Publish_nil_Content", func(t *testing.T) {
		srv := startHubRawWireServer(t, `{"artifact":{"id":"art-1"}}`)
		c, err := New(srv.url, WithBearerToken("tok"))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := c.Artifacts().Publish(context.Background(), &PublishArtifactRequest{
			Name:    "empty.txt",
			Content: nil,
			Size:    0,
		}); err != nil {
			t.Fatalf("Publish: %v", err)
		}
		assertHubWireContentLengthZero(t, srv.singleRequest(t))
	})

	t.Run("UploadFile_empty_os_File", func(t *testing.T) {
		srv := startHubRawWireServer(t, `{}`)
		c, err := New(srv.url, WithBearerToken("tok"))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		f := newEmptyTempFile(t)
		if err := c.Artifacts().UploadFile(context.Background(), "art-1", 1, "empty.txt", f, 0, ""); err != nil {
			t.Fatalf("UploadFile: %v", err)
		}
		wr := srv.singleRequest(t)
		if !strings.HasPrefix(wr.RequestLine, "PUT /api/v1/artifacts/art-1/versions/1/files/empty.txt ") {
			t.Errorf("request line = %q", wr.RequestLine)
		}
		assertHubWireContentLengthZero(t, wr)
	})

	t.Run("UploadFile_empty_NopCloser", func(t *testing.T) {
		srv := startHubRawWireServer(t, `{}`)
		c, err := New(srv.url, WithBearerToken("tok"))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := c.Artifacts().UploadFile(context.Background(), "art-1", 1, "empty.txt", io.NopCloser(bytes.NewReader(nil)), 0, ""); err != nil {
			t.Fatalf("UploadFile: %v", err)
		}
		assertHubWireContentLengthZero(t, srv.singleRequest(t))
	})

	t.Run("UploadFile_nil_Content", func(t *testing.T) {
		srv := startHubRawWireServer(t, `{}`)
		c, err := New(srv.url, WithBearerToken("tok"))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := c.Artifacts().UploadFile(context.Background(), "art-1", 1, "empty.txt", nil, 0, ""); err != nil {
			t.Fatalf("UploadFile: %v", err)
		}
		assertHubWireContentLengthZero(t, srv.singleRequest(t))
	})

	t.Run("Publish_non_empty_with_zero_Size_preserves_body", func(t *testing.T) {
		srv := startHubRawWireServer(t, `{"artifact":{"id":"art-1"}}`)
		c, err := New(srv.url, WithBearerToken("tok"))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := c.Artifacts().Publish(context.Background(), &PublishArtifactRequest{
			Name:    "nonempty.txt",
			Content: io.NopCloser(strings.NewReader("hello")),
			Size:    0,
		}); err != nil {
			t.Fatalf("Publish: %v", err)
		}
		wr := srv.singleRequest(t)
		if string(wr.Body) != "hello" {
			t.Errorf("body = %q, want %q", wr.Body, "hello")
		}
	})

	t.Run("UploadFile_non_empty_os_File_preserves_exact_ContentLength", func(t *testing.T) {
		srv := startHubRawWireServer(t, `{}`)
		c, err := New(srv.url, WithBearerToken("tok"))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		f := newEmptyTempFile(t)
		if _, err := f.WriteString("payload"); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		if err := c.Artifacts().UploadFile(context.Background(), "art-1", 1, "notes.txt", f, 7, ""); err != nil {
			t.Fatalf("UploadFile: %v", err)
		}
		wr := srv.singleRequest(t)
		gotCL := wr.headerValues("Content-Length")
		if len(gotCL) != 1 || gotCL[0] != "7" {
			t.Errorf("raw wire Content-Length = %v, want [7]", gotCL)
		}
		if string(wr.Body) != "payload" {
			t.Errorf("body = %q, want %q", wr.Body, "payload")
		}
	})
}

func TestHubClient_WireContentLengthZero_EmptyMutatingCalls(t *testing.T) {
	tests := []struct {
		name     string
		respBody string
		method   string
		call     func(Client, string) error
	}{
		{
			name:     "Auth_Logout_POST",
			respBody: `{}`,
			method:   http.MethodPost,
			call: func(c Client, _ string) error {
				return c.Auth().Logout(context.Background())
			},
		},
		{
			name:     "Notifications_Acknowledge_POST",
			respBody: `{}`,
			method:   http.MethodPost,
			call: func(c Client, _ string) error {
				return c.Notifications().Acknowledge(context.Background(), "notif-1")
			},
		},
		{
			name:     "Artifacts_FinalizeVersion_PostNoRetry",
			respBody: `{"artifact":{"id":"art-1"}}`,
			method:   http.MethodPost,
			call: func(c Client, _ string) error {
				_, err := c.Artifacts().FinalizeVersion(context.Background(), "art-1", 1)
				return err
			},
		},
		{
			name:     "Projects_Export_nil_POST",
			respBody: `{}`,
			method:   http.MethodPost,
			call: func(c Client, _ string) error {
				_, err := c.Projects().Export(context.Background(), "proj-1", nil)
				return err
			},
		},
		{
			name:     "Conversations_AddReaction_PUT",
			respBody: `{"changed":true}`,
			method:   http.MethodPut,
			call: func(c Client, _ string) error {
				_, err := c.Conversations().AddReaction(context.Background(), "conv-1", "msg-1", "thumbsup")
				return err
			},
		},
		{
			name:     "Pricing_ImportConfig_empty_POST",
			respBody: `{}`,
			method:   http.MethodPost,
			call: func(c Client, _ string) error {
				_, err := c.Pricing().ImportConfig(context.Background(), nil, PricingImportOptions{})
				return err
			},
		},
		{
			name:     "BrokerHarvest_empty_PUT_hub_proxied",
			respBody: `{}`,
			method:   http.MethodPut,
			call: func(c Client, baseURL string) error {
				bh, ok := c.(BrokerHarvestClient)
				if !ok {
					return fmt.Errorf("client does not implement BrokerHarvestClient")
				}
				_, err := bh.UploadBrokerTrajectorySegment(context.Background(), telemetrycontract.TrajectorySegmentUploadInstruction{
					URL:    baseURL + "/api/v1/broker/trajectory/upload",
					Method: http.MethodPut,
				}, nil)
				return err
			},
		},
		{
			name:     "Client_patch_nil_PATCH",
			respBody: `{}`,
			method:   http.MethodPatch,
			call: func(c Client, _ string) error {
				resp, err := c.(*client).patch(context.Background(), "/api/v1/empty-patch", nil, nil)
				if err != nil {
					return err
				}
				_ = resp.Body.Close()
				return nil
			},
		},
		{
			name:     "Client_patchNoRetry_nil_PATCH",
			respBody: `{}`,
			method:   http.MethodPatch,
			call: func(c Client, _ string) error {
				resp, err := c.(*client).patchNoRetry(context.Background(), "/api/v1/empty-patch-noretry", nil, nil)
				if err != nil {
					return err
				}
				_ = resp.Body.Close()
				return nil
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := startHubRawWireServer(t, tt.respBody)
			c, err := New(srv.url, WithBearerToken("tok"))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if err := tt.call(c, srv.url); err != nil {
				t.Fatalf("%s failed: %v", tt.name, err)
			}
			wr := srv.singleRequest(t)
			if !strings.HasPrefix(wr.RequestLine, tt.method+" ") {
				t.Errorf("request line = %q, want method %s", wr.RequestLine, tt.method)
			}
			assertHubWireContentLengthZero(t, wr)
		})
	}
}

func TestHubClient_WireContentLength_GetAndDeleteUnaffected(t *testing.T) {
	t.Run("GET_Health", func(t *testing.T) {
		srv := startHubRawWireServer(t, `{"status":"ok"}`)
		c, err := New(srv.url, WithBearerToken("tok"))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := c.Health(context.Background()); err != nil {
			t.Fatalf("Health: %v", err)
		}
		wr := srv.singleRequest(t)
		if wr.hasHeader("Content-Length") {
			t.Errorf("GET unexpectedly sent Content-Length = %v", wr.headerValues("Content-Length"))
		}
	})

	t.Run("DELETE_RemoveReaction", func(t *testing.T) {
		srv := startHubRawWireServer(t, `{"changed":true}`)
		c, err := New(srv.url, WithBearerToken("tok"))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := c.Conversations().RemoveReaction(context.Background(), "conv-1", "msg-1", "thumbsup"); err != nil {
			t.Fatalf("RemoveReaction: %v", err)
		}
		wr := srv.singleRequest(t)
		if wr.hasHeader("Content-Length") {
			t.Errorf("DELETE unexpectedly sent Content-Length = %v", wr.headerValues("Content-Length"))
		}
	})
}

type trackedArtifactBody struct {
	r       io.Reader
	readErr error
	closes  atomic.Int32
}

func (b *trackedArtifactBody) Read(p []byte) (int, error) {
	if b.readErr != nil {
		return 0, b.readErr
	}
	return b.r.Read(p)
}

func (b *trackedArtifactBody) Close() error {
	b.closes.Add(1)
	return nil
}

func TestHubClient_ApplyArtifactBodySize_EdgeCasesAndBodyClosing(t *testing.T) {
	t.Run("negative_Size_clamped_to_minus_one", func(t *testing.T) {
		for _, op := range []string{"Publish", "UploadFile"} {
			t.Run(op, func(t *testing.T) {
				srv := startHubRawWireServer(t, `{"artifact":{"id":"art-1"}}`)
				c, err := New(srv.url, WithBearerToken("tok"))
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				body := &trackedArtifactBody{r: strings.NewReader("streamed")}
				if op == "Publish" {
					_, err = c.Artifacts().Publish(context.Background(), &PublishArtifactRequest{
						Name:    "stream.bin",
						Content: body,
						Size:    -2,
					})
				} else {
					err = c.Artifacts().UploadFile(context.Background(), "art-1", 1, "stream.bin", body, -2, "")
				}
				if err != nil {
					t.Fatalf("%s with Size=-2 failed: %v", op, err)
				}
				wr := srv.singleRequest(t)
				if string(wr.Body) != "streamed" {
					t.Errorf("body = %q, want %q", wr.Body, "streamed")
				}
				if body.closes.Load() != 1 {
					t.Errorf("body closes = %d, want 1", body.closes.Load())
				}
			})
		}
	})

	t.Run("negative_Size_empty_regular_os_File_sends_ContentLength_0", func(t *testing.T) {
		for _, op := range []string{"Publish", "UploadFile"} {
			t.Run(op, func(t *testing.T) {
				srv := startHubRawWireServer(t, `{"artifact":{"id":"art-1"}}`)
				c, err := New(srv.url, WithBearerToken("tok"))
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				f := newEmptyTempFile(t)
				if op == "Publish" {
					_, err = c.Artifacts().Publish(context.Background(), &PublishArtifactRequest{
						Name:    "empty.txt",
						Content: f,
						Size:    -1,
					})
				} else {
					err = c.Artifacts().UploadFile(context.Background(), "art-1", 1, "empty.txt", f, -1, "")
				}
				if err != nil {
					t.Fatalf("%s with Size=-1 and empty file failed: %v", op, err)
				}
				assertHubWireContentLengthZero(t, srv.singleRequest(t))
				if _, rerr := f.Read(make([]byte, 1)); !errors.Is(rerr, os.ErrClosed) {
					t.Errorf("file read after %s: %v, want os.ErrClosed", op, rerr)
				}
			})
		}
	})

	t.Run("negative_Size_known_bytes_Reader_preserves_ContentLength", func(t *testing.T) {
		srv := startHubRawWireServer(t, `{"artifact":{"id":"art-1"}}`)
		c, err := New(srv.url, WithBearerToken("tok"))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := c.Artifacts().Publish(context.Background(), &PublishArtifactRequest{
			Name:    "known.txt",
			Content: bytes.NewReader([]byte("abc")),
			Size:    -1,
		}); err != nil {
			t.Fatalf("Publish: %v", err)
		}
		wr := srv.singleRequest(t)
		gotCL := wr.headerValues("Content-Length")
		if len(gotCL) != 1 || gotCL[0] != "3" {
			t.Errorf("raw wire Content-Length = %v, want [3]", gotCL)
		}
		if string(wr.Body) != "abc" {
			t.Errorf("body = %q, want %q", wr.Body, "abc")
		}
	})

	t.Run("zero_Size_empty_EOF_closes_body", func(t *testing.T) {
		for _, op := range []string{"Publish", "UploadFile"} {
			t.Run(op, func(t *testing.T) {
				srv := startHubRawWireServer(t, `{"artifact":{"id":"art-1"}}`)
				c, err := New(srv.url, WithBearerToken("tok"))
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				body := &trackedArtifactBody{r: strings.NewReader("")}
				if op == "Publish" {
					_, err = c.Artifacts().Publish(context.Background(), &PublishArtifactRequest{
						Name:    "empty.txt",
						Content: body,
						Size:    0,
					})
				} else {
					err = c.Artifacts().UploadFile(context.Background(), "art-1", 1, "empty.txt", body, 0, "")
				}
				if err != nil {
					t.Fatalf("%s failed: %v", op, err)
				}
				assertHubWireContentLengthZero(t, srv.singleRequest(t))
				if body.closes.Load() != 1 {
					t.Errorf("body closes = %d, want 1", body.closes.Load())
				}
			})
		}
	})

	t.Run("zero_Size_peek_read_error_closes_body", func(t *testing.T) {
		readBoom := errors.New("boom reading artifact")
		for _, op := range []string{"Publish", "UploadFile"} {
			t.Run(op, func(t *testing.T) {
				srv := startHubRawWireServer(t, `{"artifact":{"id":"art-1"}}`)
				c, err := New(srv.url, WithBearerToken("tok"))
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				body := &trackedArtifactBody{readErr: readBoom}
				if op == "Publish" {
					_, err = c.Artifacts().Publish(context.Background(), &PublishArtifactRequest{
						Name:    "broken.txt",
						Content: body,
						Size:    0,
					})
				} else {
					err = c.Artifacts().UploadFile(context.Background(), "art-1", 1, "broken.txt", body, 0, "")
				}
				if !errors.Is(err, readBoom) {
					t.Fatalf("%s error = %v, want %v", op, err, readBoom)
				}
				if body.closes.Load() != 1 {
					t.Errorf("body closes = %d, want 1", body.closes.Load())
				}
			})
		}
	})

	t.Run("zero_Size_non_empty_combinedReadCloser_preserves_body_and_closes", func(t *testing.T) {
		for _, op := range []string{"Publish", "UploadFile"} {
			t.Run(op, func(t *testing.T) {
				srv := startHubRawWireServer(t, `{"artifact":{"id":"art-1"}}`)
				c, err := New(srv.url, WithBearerToken("tok"))
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				body := &trackedArtifactBody{r: strings.NewReader("hello-world")}
				if op == "Publish" {
					_, err = c.Artifacts().Publish(context.Background(), &PublishArtifactRequest{
						Name:    "nonempty.txt",
						Content: body,
						Size:    0,
					})
				} else {
					err = c.Artifacts().UploadFile(context.Background(), "art-1", 1, "nonempty.txt", body, 0, "")
				}
				if err != nil {
					t.Fatalf("%s failed: %v", op, err)
				}
				wr := srv.singleRequest(t)
				if string(wr.Body) != "hello-world" {
					t.Errorf("body = %q, want %q", wr.Body, "hello-world")
				}
				if body.closes.Load() != 1 {
					t.Errorf("body closes = %d, want 1", body.closes.Load())
				}
			})
		}
	})
}
