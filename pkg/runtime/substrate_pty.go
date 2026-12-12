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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
)

const (
	substratePTYDefaultCols = 80
	substratePTYDefaultRows = 24
	substratePTYMaxDim      = 4096
	substratePTYChunkSize   = 32 * 1024
)

var (
	substratePTYKeepaliveConfig = wsprotocol.ConnectionConfig{
		PingInterval: wsprotocol.DefaultPingInterval,
		PongWait:     wsprotocol.DefaultPongWait,
		WriteWait:    wsprotocol.DefaultWriteWait,
	}
)

var _ PTYDialerRuntime = (*SubstrateRuntime)(nil)

// DialPTY opens an authenticated WebSocket PTY stream to the actor's
// `sciontool substrate-serve` control server (/scion/v1/pty) via atenet-router.
func (r *SubstrateRuntime) DialPTY(ctx context.Context, id string, cols, rows int) (PTYStream, error) {
	if r.router == nil {
		return nil, fmt.Errorf("substrate: router client is not configured")
	}
	atespace, actorName, err := splitSubstrateID(id)
	if err != nil {
		return nil, err
	}

	token, err := r.resolveControlToken(ctx, id)
	if err != nil {
		return nil, err
	}

	cols = clampSubstratePTYDim(cols, substratePTYDefaultCols)
	rows = clampSubstratePTYDim(rows, substratePTYDefaultRows)

	q := url.Values{}
	q.Set("cols", strconv.Itoa(cols))
	q.Set("rows", strconv.Itoa(rows))
	q.Set("session", "scion")
	q.Set("user", r.ExecUser())
	path := substratePTYPath + "?" + q.Encode()

	conn, resp, err := r.router.DialWebSocket(ctx, atespace, actorName, substrateServePort, path, http.Header{
		"Authorization": []string{"Bearer " + token},
	})
	if err != nil && resp != nil && resp.StatusCode == http.StatusUnauthorized {
		if refreshed, ok := r.refreshControlTokenAfterUnauthorized(ctx, id, token); ok {
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
			conn, resp, err = r.router.DialWebSocket(ctx, atespace, actorName, substrateServePort, path, http.Header{
				"Authorization": []string{"Bearer " + refreshed},
			})
		}
	}
	if err != nil {
		redactor := r.newExecCallRedactor(ctx, id)
		if resp != nil {
			var body string
			if resp.Body != nil {
				raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyReadBytes))
				_ = resp.Body.Close()
				body = truncateForError(redactor.redactString(string(raw)))
			}
			if resp.StatusCode == http.StatusNotFound {
				return nil, redactor.redactErr(fmt.Errorf("substrate: PTY attach on %s failed (status 404: %s): actor image may predate /scion/v1/pty; upgrade the actor's sciontool image: %w", id, body, ErrPTYUnsupported))
			}
			return nil, redactor.redactErr(fmt.Errorf("substrate: PTY attach on %s failed: status %d: %s", id, resp.StatusCode, body))
		}
		return nil, redactor.redactErr(fmt.Errorf("substrate: dial PTY on %s: %w", id, err))
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	return newSubstratePTYStream(ctx, conn)
}

func clampSubstratePTYDim(v, def int) int {
	if v <= 0 {
		return def
	}
	if v > substratePTYMaxDim {
		return substratePTYMaxDim
	}
	return v
}

type substratePTYStream struct {
	conn *websocket.Conn

	ctx    context.Context
	cancel context.CancelFunc

	pr *io.PipeReader
	pw *io.PipeWriter

	writeMu   sync.Mutex
	cleanExit atomic.Bool
	closeOnce sync.Once
	closed    chan struct{}
	readDone  chan struct{}
}

func newSubstratePTYStream(ctx context.Context, conn *websocket.Conn) (*substratePTYStream, error) {
	conn.SetReadLimit(wsprotocol.DefaultMaxMessageSize)
	streamCtx, cancel := context.WithCancel(ctx)
	pr, pw := io.Pipe()
	s := &substratePTYStream{
		conn:     conn,
		ctx:      streamCtx,
		cancel:   cancel,
		pr:       pr,
		pw:       pw,
		closed:   make(chan struct{}),
		readDone: make(chan struct{}),
	}
	if err := wsprotocol.StartKeepalive(streamCtx, conn, &s.writeMu, substratePTYKeepaliveConfig); err != nil {
		cancel()
		_ = conn.Close()
		_ = pw.Close()
		_ = pr.Close()
		return nil, fmt.Errorf("substrate: start PTY keepalive: %w", err)
	}
	go s.readLoop()
	if ctx.Done() != nil {
		go func() {
			select {
			case <-ctx.Done():
				_ = s.Close()
			case <-s.closed:
			}
		}()
	}
	return s, nil
}

func (s *substratePTYStream) readLoop() {
	defer func() {
		s.cancel()
		close(s.readDone)
	}()
	for {
		_, data, err := s.conn.ReadMessage()
		if err != nil {
			if websocket.IsCloseError(err, wsprotocol.ClosePTYNormal) {
				// Record cleanExit BEFORE closing pw so any caller whose Read
				// observes io.EOF is guaranteed to see CleanExit() == true.
				s.cleanExit.Store(true)
				_ = s.pw.Close()
				return
			}
			_ = s.pw.CloseWithError(err)
			return
		}
		env, err := wsprotocol.ParseEnvelope(data)
		if err != nil {
			continue
		}
		switch env.Type {
		case wsprotocol.TypeData:
			var msg wsprotocol.PTYDataMessage
			if err := json.Unmarshal(data, &msg); err != nil {
				continue
			}
			if len(msg.Data) > 0 {
				if _, werr := s.pw.Write(msg.Data); werr != nil {
					return
				}
			}
		case wsprotocol.TypePing:
			_ = s.writeJSON(wsprotocol.NewPongMessage())
		}
	}
}

func (s *substratePTYStream) Read(p []byte) (int, error) {
	return s.pr.Read(p)
}

func (s *substratePTYStream) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		chunk := p
		if len(chunk) > substratePTYChunkSize {
			chunk = p[:substratePTYChunkSize]
		}
		if err := s.writeJSON(wsprotocol.NewPTYDataMessage(chunk)); err != nil {
			return total, err
		}
		total += len(chunk)
		p = p[len(chunk):]
	}
	return total, nil
}

func (s *substratePTYStream) Resize(cols, rows int) error {
	if cols < 1 || rows < 1 || cols > substratePTYMaxDim || rows > substratePTYMaxDim {
		return nil
	}
	return s.writeJSON(wsprotocol.NewPTYResizeMessage(cols, rows))
}

func (s *substratePTYStream) CleanExit() bool {
	return s.cleanExit.Load()
}

func (s *substratePTYStream) writeJSON(v any) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.conn.SetWriteDeadline(time.Now().Add(substratePTYKeepaliveConfig.WriteWait)); err != nil {
		return err
	}
	return s.conn.WriteJSON(v)
}

func (s *substratePTYStream) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		close(s.closed)
		s.cancel()
		s.writeMu.Lock()
		_ = s.conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(wsprotocol.ClosePTYNormal, ""),
			time.Now().Add(min(substratePTYKeepaliveConfig.WriteWait, time.Second)),
		)
		s.writeMu.Unlock()
		closeErr = s.conn.Close()
		_ = s.pr.Close()
		_ = s.pw.Close()
		<-s.readDone
	})
	return closeErr
}
