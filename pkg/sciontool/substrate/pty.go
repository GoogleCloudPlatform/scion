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

package substrate

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

const (
	defaultPTYCols    = 80
	defaultPTYRows    = 24
	maxPTYDim         = 4096
	ptyMaxDataSize    = 32 * 1024
	ptyAllowedSession = "scion"
)

// handlePTY serves GET /scion/v1/pty as an authenticated WebSocket interactive
// PTY endpoint attaching to the actor's "scion" tmux session as the "scion"
// user. Authentication and parameter validation run before the WebSocket
// upgrade so rejected callers receive clean HTTP status codes.
func (s *Server) handlePTY(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if !s.authorizeControlToken(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	execUser := r.URL.Query().Get("user")
	if execUser == "" {
		execUser = "scion"
	}
	if execUser != "scion" {
		http.Error(w, `user must be "scion"`, http.StatusBadRequest)
		return
	}

	session := r.URL.Query().Get("session")
	if session == "" {
		session = ptyAllowedSession
	}
	if session != ptyAllowedSession {
		http.Error(w, `session must be "scion"`, http.StatusBadRequest)
		return
	}

	cols, err := parsePTYDim(r.URL.Query().Get("cols"), defaultPTYCols)
	if err != nil {
		http.Error(w, "invalid cols parameter", http.StatusBadRequest)
		return
	}
	rows, err := parsePTYDim(r.URL.Query().Get("rows"), defaultPTYRows)
	if err != nil {
		http.Error(w, "invalid rows parameter", http.StatusBadRequest)
		return
	}

	if !isWebSocketUpgrade(r) {
		http.Error(w, "websocket upgrade required", http.StatusBadRequest)
		return
	}

	s.servePTY(w, r, execUser, session, cols, rows)
}

func parsePTYDim(raw string, def int) (int, error) {
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > maxPTYDim {
		return 0, fmt.Errorf("dimension %q out of range 1..%d", raw, maxPTYDim)
	}
	return n, nil
}

func isWebSocketUpgrade(r *http.Request) bool {
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		return false
	}
	for _, connVal := range r.Header.Values("Connection") {
		for _, token := range strings.Split(connVal, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}
