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

package clireleases

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
)

// Version and CLI hosting HTTP headers exchanged between CLI and Hub.
const (
	HeaderHubVersion = "X-Scion-Hub-Version"
	HeaderCLIHosting = "X-Scion-CLI-Hosting"
)

// VersionHeadersMiddleware attaches X-Scion-Hub-Version on successful (2xx-3xx)
// authenticated API responses (/api/*), plus X-Scion-CLI-Hosting: enabled when
// both the hub.cli_releases experiment and CLI hosting config are enabled.
// Error/refusal responses (4xx/5xx) are left untouched so uniform-refusal and
// fixed-500 response headers stay identical across all failure paths.
func VersionHeadersMiddleware(
	isAuthenticated func(*http.Request) bool,
	hubVersion func() string,
	isHostingEnabled func(context.Context) bool,
) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.URL.Path, "/api/") || isAuthenticated == nil || !isAuthenticated(r) {
				next.ServeHTTP(w, r)
				return
			}
			vw := &versionHeaderWriter{
				ResponseWriter:   w,
				ctx:              r.Context(),
				hubVersion:       hubVersion,
				isHostingEnabled: isHostingEnabled,
			}
			next.ServeHTTP(vw, r)
		})
	}
}

type versionHeaderWriter struct {
	http.ResponseWriter
	ctx              context.Context
	hubVersion       func() string
	isHostingEnabled func(context.Context) bool
	wroteHeader      bool
}

func (w *versionHeaderWriter) attachHeaders() {
	if w.hubVersion != nil {
		if v := strings.TrimSpace(w.hubVersion()); v != "" {
			w.Header().Set(HeaderHubVersion, v)
		}
	}
	if w.isHostingEnabled != nil && w.isHostingEnabled(w.ctx) {
		w.Header().Set(HeaderCLIHosting, "enabled")
	}
}

func (w *versionHeaderWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.wroteHeader = true
		if code >= 200 && code < 400 {
			w.attachHeaders()
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *versionHeaderWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.wroteHeader = true
		w.attachHeaders()
	}
	return w.ResponseWriter.Write(b)
}

func (w *versionHeaderWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *versionHeaderWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := w.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, errors.New("http.Hijacker not supported")
}

func (w *versionHeaderWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
