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

package apiclient

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type wireRequest struct {
	RequestLine string
	Headers     []string
	Body        []byte
}

func (w wireRequest) headerValues(name string) []string {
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

func (w wireRequest) hasHeader(name string) bool {
	return len(w.headerValues(name)) > 0
}

type rawWireServer struct {
	url string

	mu       sync.Mutex
	requests []wireRequest
	statuses []int
	respBody string
}

func startRawWireServer(t *testing.T, respBody string, statuses ...int) *rawWireServer {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	s := &rawWireServer{
		url:      "http://" + ln.Addr().String(),
		statuses: statuses,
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

func (s *rawWireServer) serveConn(conn net.Conn) {
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(conn)

	reqLine, err := br.ReadString('\n')
	if err != nil {
		return
	}
	wr := wireRequest{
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
	idx := len(s.requests)
	s.requests = append(s.requests, wr)
	status := http.StatusOK
	if idx < len(s.statuses) {
		status = s.statuses[idx]
	}
	respBody := s.respBody
	s.mu.Unlock()

	_, _ = fmt.Fprintf(conn,
		"HTTP/1.1 %d %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		status, http.StatusText(status), len(respBody), respBody,
	)
}

func (s *rawWireServer) allRequests() []wireRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]wireRequest, len(s.requests))
	copy(out, s.requests)
	return out
}

func assertWireContentLengthZero(t *testing.T, wr wireRequest) {
	t.Helper()
	gotCL := wr.headerValues("Content-Length")
	if len(gotCL) != 1 || gotCL[0] != "0" {
		t.Errorf("%s: raw wire Content-Length = %v, want [0]; all headers: %v", wr.RequestLine, gotCL, wr.Headers)
	}
	if wr.hasHeader("Transfer-Encoding") {
		t.Errorf("%s: raw wire unexpectedly sent Transfer-Encoding = %v", wr.RequestLine, wr.headerValues("Transfer-Encoding"))
	}
}

func TestTransport_WireContentLengthZero_JSONHelpers(t *testing.T) {
	tests := []struct {
		name   string
		method string
		call   func(*Transport) (*http.Response, error)
	}{
		{
			name:   "Post nil body",
			method: http.MethodPost,
			call:   func(tr *Transport) (*http.Response, error) { return tr.Post(context.Background(), "/empty", nil, nil) },
		},
		{
			name:   "PostNoRetry nil body",
			method: http.MethodPost,
			call: func(tr *Transport) (*http.Response, error) {
				return tr.PostNoRetry(context.Background(), "/empty", nil, nil)
			},
		},
		{
			name:   "Put nil body",
			method: http.MethodPut,
			call:   func(tr *Transport) (*http.Response, error) { return tr.Put(context.Background(), "/empty", nil, nil) },
		},
		{
			name:   "Patch nil body",
			method: http.MethodPatch,
			call:   func(tr *Transport) (*http.Response, error) { return tr.Patch(context.Background(), "/empty", nil, nil) },
		},
		{
			name:   "PatchNoRetry nil body",
			method: http.MethodPatch,
			call: func(tr *Transport) (*http.Response, error) {
				return tr.PatchNoRetry(context.Background(), "/empty", nil, nil)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := startRawWireServer(t, `{}`)
			tr := NewTransport(srv.url)
			resp, err := tt.call(tr)
			if err != nil {
				t.Fatalf("request failed: %v", err)
			}
			_ = resp.Body.Close()

			reqs := srv.allRequests()
			if len(reqs) != 1 {
				t.Fatalf("captured %d requests, want 1", len(reqs))
			}
			if !strings.HasPrefix(reqs[0].RequestLine, tt.method+" /empty ") {
				t.Errorf("request line = %q, want prefix %q", reqs[0].RequestLine, tt.method+" /empty ")
			}
			assertWireContentLengthZero(t, reqs[0])
		})
	}
}

func TestTransport_WireContentLengthZero_RawRequests(t *testing.T) {
	methods := []string{http.MethodPost, http.MethodPut, http.MethodPatch}
	senders := []struct {
		name string
		send func(*Transport, *http.Request) (*http.Response, error)
	}{
		{
			name: "Do",
			send: func(tr *Transport, req *http.Request) (*http.Response, error) {
				return tr.Do(context.Background(), req)
			},
		},
		{
			name: "DoNoRetry",
			send: func(tr *Transport, req *http.Request) (*http.Response, error) {
				return tr.DoNoRetry(context.Background(), req)
			},
		},
		{
			name: "AuthenticatedHTTPClient",
			send: func(tr *Transport, req *http.Request) (*http.Response, error) {
				return tr.AuthenticatedHTTPClient().Do(req)
			},
		},
	}
	builders := []struct {
		name  string
		build func(method, url string) (*http.Request, error)
	}{
		{
			name: "nil_body",
			build: func(method, url string) (*http.Request, error) {
				return http.NewRequestWithContext(context.Background(), method, url, nil)
			},
		},
		{
			name: "http_NoBody",
			build: func(method, url string) (*http.Request, error) {
				return http.NewRequestWithContext(context.Background(), method, url, http.NoBody)
			},
		},
		{
			name: "http_NoBody_with_chunked_TE",
			build: func(method, url string) (*http.Request, error) {
				req, err := http.NewRequestWithContext(context.Background(), method, url, http.NoBody)
				if err != nil {
					return nil, err
				}
				req.TransferEncoding = []string{"chunked"}
				return req, nil
			},
		},
		{
			name: "http_NoBody_with_negative_ContentLength",
			build: func(method, url string) (*http.Request, error) {
				req, err := http.NewRequestWithContext(context.Background(), method, url, http.NoBody)
				if err != nil {
					return nil, err
				}
				req.ContentLength = -1
				return req, nil
			},
		},
		{
			name: "empty_bytes_Reader",
			build: func(method, url string) (*http.Request, error) {
				return http.NewRequestWithContext(context.Background(), method, url, bytes.NewReader(nil))
			},
		},
		{
			name: "empty_strings_Reader",
			build: func(method, url string) (*http.Request, error) {
				return http.NewRequestWithContext(context.Background(), method, url, strings.NewReader(""))
			},
		},
		{
			name: "empty_bytes_Buffer",
			build: func(method, url string) (*http.Request, error) {
				return http.NewRequestWithContext(context.Background(), method, url, &bytes.Buffer{})
			},
		},
	}

	for _, sender := range senders {
		for _, method := range methods {
			for _, builder := range builders {
				t.Run(sender.name+"/"+method+"/"+builder.name, func(t *testing.T) {
					srv := startRawWireServer(t, `{}`)
					tr := NewTransport(srv.url)
					req, err := builder.build(method, srv.url+"/action")
					if err != nil {
						t.Fatalf("build request: %v", err)
					}
					resp, err := sender.send(tr, req)
					if err != nil {
						t.Fatalf("send failed: %v", err)
					}
					_ = resp.Body.Close()

					reqs := srv.allRequests()
					if len(reqs) != 1 {
						t.Fatalf("captured %d requests, want 1", len(reqs))
					}
					assertWireContentLengthZero(t, reqs[0])
				})
			}
		}
	}
}

func TestTransport_EmptyMutatingRequestNormalizedBeforeRoundTrip(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch} {
		for _, path := range []string{"Do", "DoNoRetry", "AuthenticatedHTTPClient", "JSONHelper"} {
			t.Run(path+"/"+method, func(t *testing.T) {
				var seenReq *http.Request
				base := requestBodyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					seenReq = req
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       http.NoBody,
						Header:     make(http.Header),
					}, nil
				})
				tr := NewTransport("https://hub.invalid", WithHTTPClient(&http.Client{Transport: base}))

				var (
					resp *http.Response
					err  error
				)
				switch path {
				case "Do":
					req, rerr := http.NewRequestWithContext(context.Background(), method, "https://hub.invalid/empty", nil)
					if rerr != nil {
						t.Fatal(rerr)
					}
					resp, err = tr.Do(context.Background(), req)
				case "DoNoRetry":
					req, rerr := http.NewRequestWithContext(context.Background(), method, "https://hub.invalid/empty", nil)
					if rerr != nil {
						t.Fatal(rerr)
					}
					resp, err = tr.DoNoRetry(context.Background(), req)
				case "AuthenticatedHTTPClient":
					req, rerr := http.NewRequestWithContext(context.Background(), method, "https://hub.invalid/empty", nil)
					if rerr != nil {
						t.Fatal(rerr)
					}
					req.TransferEncoding = []string{"chunked"}
					resp, err = tr.AuthenticatedHTTPClient().Do(req)
					if req.Body != nil {
						t.Errorf("caller req.Body mutated to %T (%v), want nil", req.Body, req.Body)
					}
					if req.ContentLength != 0 {
						t.Errorf("caller req.ContentLength mutated to %d, want 0", req.ContentLength)
					}
					if len(req.TransferEncoding) != 1 || req.TransferEncoding[0] != "chunked" {
						t.Errorf("caller req.TransferEncoding mutated to %v, want [chunked]", req.TransferEncoding)
					}
					if req.GetBody != nil {
						t.Errorf("caller req.GetBody mutated to non-nil, want nil")
					}
				case "JSONHelper":
					switch method {
					case http.MethodPost:
						resp, err = tr.Post(context.Background(), "/empty", nil, nil)
					case http.MethodPut:
						resp, err = tr.Put(context.Background(), "/empty", nil, nil)
					case http.MethodPatch:
						resp, err = tr.Patch(context.Background(), "/empty", nil, nil)
					}
				}
				if err != nil {
					t.Fatalf("request failed: %v", err)
				}
				_ = resp.Body.Close()

				if seenReq == nil {
					t.Fatal("RoundTrip was not called")
				}
				if seenReq.Body != http.NoBody {
					t.Errorf("req.Body = %T (%v), want http.NoBody", seenReq.Body, seenReq.Body)
				}
				if seenReq.ContentLength != 0 {
					t.Errorf("req.ContentLength = %d, want 0", seenReq.ContentLength)
				}
				if len(seenReq.TransferEncoding) != 0 {
					t.Errorf("req.TransferEncoding = %v, want empty", seenReq.TransferEncoding)
				}
				if seenReq.GetBody == nil {
					t.Errorf("req.GetBody = nil, want non-nil returning http.NoBody")
				}
			})
		}
	}
}

func TestTransport_NoBodyMismatchedContentLengthPreserved(t *testing.T) {
	for _, cl := range []int64{42, -2} {
		for _, path := range []string{"Do", "DoNoRetry", "AuthenticatedHTTPClient"} {
			t.Run(fmt.Sprintf("%s/cl_%d", path, cl), func(t *testing.T) {
				var seenCL int64
				base := requestBodyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					seenCL = req.ContentLength
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       http.NoBody,
						Header:     make(http.Header),
					}, nil
				})
				tr := NewTransport("https://hub.invalid", WithHTTPClient(&http.Client{Transport: base}))

				req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://hub.invalid/empty", http.NoBody)
				if err != nil {
					t.Fatal(err)
				}
				req.ContentLength = cl

				var resp *http.Response
				switch path {
				case "Do":
					resp, err = tr.Do(context.Background(), req)
				case "DoNoRetry":
					resp, err = tr.DoNoRetry(context.Background(), req)
				case "AuthenticatedHTTPClient":
					resp, err = tr.AuthenticatedHTTPClient().Do(req)
				}
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				_ = resp.Body.Close()

				if seenCL != cl {
					t.Errorf("req.ContentLength = %d, want %d (must not overwrite mismatched ContentLength)", seenCL, cl)
				}
			})
		}
	}
}

func TestTransport_WireContentLengthZero_PutRetry(t *testing.T) {
	srv := startRawWireServer(t, `{}`, http.StatusServiceUnavailable, http.StatusOK)
	tr := NewTransport(srv.url, WithRetry(1, 0))
	resp, err := tr.Put(context.Background(), "/retry-empty", nil, nil)
	if err != nil {
		t.Fatalf("Put failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	reqs := srv.allRequests()
	if len(reqs) != 2 {
		t.Fatalf("captured %d requests, want 2", len(reqs))
	}
	for i, wr := range reqs {
		t.Run(fmt.Sprintf("attempt_%d", i+1), func(t *testing.T) {
			assertWireContentLengthZero(t, wr)
		})
	}
}

func TestTransport_WireContentLength_NonEmptyAndNonMutatingUnaffected(t *testing.T) {
	t.Run("non-empty JSON POST", func(t *testing.T) {
		srv := startRawWireServer(t, `{}`)
		tr := NewTransport(srv.url)
		resp, err := tr.Post(context.Background(), "/items", map[string]string{"k": "v"}, nil)
		if err != nil {
			t.Fatalf("Post failed: %v", err)
		}
		_ = resp.Body.Close()

		reqs := srv.allRequests()
		if len(reqs) != 1 {
			t.Fatalf("captured %d requests, want 1", len(reqs))
		}
		gotCL := reqs[0].headerValues("Content-Length")
		if len(gotCL) != 1 || gotCL[0] != "9" {
			t.Errorf("raw wire Content-Length = %v, want [9]", gotCL)
		}
		if string(reqs[0].Body) != `{"k":"v"}` {
			t.Errorf("body = %q, want %q", reqs[0].Body, `{"k":"v"}`)
		}
	})

	for _, tc := range []struct {
		name   string
		method string
		call   func(*Transport, string) (*http.Response, error)
	}{
		{
			name:   "GET",
			method: http.MethodGet,
			call:   func(tr *Transport, _ string) (*http.Response, error) { return tr.Get(context.Background(), "/r", nil) },
		},
		{
			name:   "HEAD",
			method: http.MethodHead,
			call: func(tr *Transport, base string) (*http.Response, error) {
				req, err := http.NewRequestWithContext(context.Background(), http.MethodHead, base+"/r", nil)
				if err != nil {
					return nil, err
				}
				return tr.Do(context.Background(), req)
			},
		},
		{
			name:   "DELETE",
			method: http.MethodDelete,
			call: func(tr *Transport, _ string) (*http.Response, error) {
				return tr.Delete(context.Background(), "/r", nil)
			},
		},
		{
			name:   "DELETE_JSON_nil",
			method: http.MethodDelete,
			call: func(tr *Transport, _ string) (*http.Response, error) {
				return tr.DeleteJSON(context.Background(), "/r", nil, nil)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := startRawWireServer(t, ``)
			tr := NewTransport(srv.url)
			resp, err := tc.call(tr, srv.url)
			if err != nil {
				t.Fatalf("%s failed: %v", tc.name, err)
			}
			_ = resp.Body.Close()

			reqs := srv.allRequests()
			if len(reqs) != 1 {
				t.Fatalf("captured %d requests, want 1", len(reqs))
			}
			if reqs[0].hasHeader("Content-Length") {
				t.Errorf("%s unexpectedly sent Content-Length = %v on the wire", tc.name, reqs[0].headerValues("Content-Length"))
			}
		})
	}
}
