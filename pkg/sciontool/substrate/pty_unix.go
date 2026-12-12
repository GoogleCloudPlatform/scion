//go:build unix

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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/gorilla/websocket"
	"golang.org/x/sys/unix"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/procreap"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/rootexec"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
)

const (
	// ptyHangupGrace is how long Close waits for the tmux client to exit after
	// hanging up its PTY master before escalating to SIGKILL on its process group.
	ptyHangupGrace = 2 * time.Second
)

var (
	ptyUpgrader = websocket.Upgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 4096,
		CheckOrigin: func(*http.Request) bool {
			return true // Bearer token auth is verified before Upgrade.
		},
	}

	ptyKeepaliveConfig = wsprotocol.ConnectionConfig{
		PingInterval: wsprotocol.DefaultPingInterval,
		PongWait:     wsprotocol.DefaultPongWait,
		WriteWait:    wsprotocol.DefaultWriteWait,
	}

	// ptyLocaleEnvNames are the safe rendering/tmux-socket env vars copied from
	// the process environment into the dropped-privilege tmux client. PATH,
	// LD_*, and SCION_* credentials are deliberately excluded.
	ptyLocaleEnvNames = []string{"TMUX_TMPDIR", "LANG", "LC_ALL", "LC_CTYPE", "TZ"}

	errSubstratePTYClosed = errors.New("substrate pty: closed")
)

func (s *Server) servePTY(w http.ResponseWriter, r *http.Request, execUser, session string, cols, rows int) {
	tmuxPath, err := execResolve("tmux")
	if err != nil {
		log.Error("substrate-serve pty: resolve tmux: %v", redactErr(err))
		http.Error(w, "tmux is not available", http.StatusInternalServerError)
		return
	}
	shPath, err := execResolve("sh")
	if err != nil {
		log.Error("substrate-serve pty: resolve sh: %v", redactErr(err))
		http.Error(w, "shell is not available", http.StatusInternalServerError)
		return
	}
	envPairs, homeDir, cred, err := execUserCredential(execUser, shPath)
	if err != nil {
		log.Error("substrate-serve pty: resolve user %q: %v", execUser, redactErr(err))
		http.Error(w, "failed to resolve exec user", http.StatusInternalServerError)
		return
	}
	if err := checkExecHomeDir(execUser, homeDir); err != nil {
		log.Error("substrate-serve pty: home directory for %q: %v", execUser, redactErr(err))
		http.Error(w, "exec user home directory unavailable", http.StatusInternalServerError)
		return
	}

	conn, err := ptyUpgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Error("substrate-serve pty: websocket upgrade failed: %v", redactErr(err))
		return
	}
	defer func() { _ = conn.Close() }()

	// Clear any residual ReadTimeout/WriteTimeout deadlines inherited from
	// http.Server on the hijacked connection before arming WebSocket keepalive.
	_ = conn.SetReadDeadline(time.Time{})
	_ = conn.SetWriteDeadline(time.Time{})
	conn.SetReadLimit(wsprotocol.DefaultMaxMessageSize)

	sessionCtx, sessionCancel := context.WithCancel(r.Context())
	defer sessionCancel()

	var writeMu sync.Mutex
	writeJSON := func(v any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		if err := conn.SetWriteDeadline(time.Now().Add(ptyKeepaliveConfig.WriteWait)); err != nil {
			return err
		}
		return conn.WriteJSON(v)
	}
	writeClose := func(code int, reason string) {
		if !wsprotocol.IsSendableCloseCode(code) {
			code = wsprotocol.ClosePTYInternalError
		}
		reason = wsprotocol.TruncateCloseReason(reason)
		writeMu.Lock()
		_ = conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(code, reason),
			time.Now().Add(ptyKeepaliveConfig.WriteWait),
		)
		writeMu.Unlock()
	}

	if err := wsprotocol.StartKeepalive(sessionCtx, conn, &writeMu, ptyKeepaliveConfig); err != nil {
		log.Error("substrate-serve pty: start keepalive: %v", redactErr(err))
		return
	}

	proc, err := startSubstratePTY(tmuxPath, session, homeDir, envPairs, cred, uint16(cols), uint16(rows))
	if err != nil {
		log.Error("substrate-serve pty: start tmux attach: %v", redactErr(err))
		writeClose(wsprotocol.ClosePTYInternalError, "pty_start_failed")
		return
	}
	defer func() { _ = proc.Close() }()

	ptyReadDone := make(chan struct{})
	wsWriteErr := make(chan struct{}, 1)
	wsReadDone := make(chan struct{}, 1)
	ptyGoroutineDone := make(chan struct{})
	wsGoroutineDone := make(chan struct{})

	// Pump PTY master -> WebSocket data frames.
	go func() {
		defer close(ptyGoroutineDone)
		buf := make([]byte, ptyMaxDataSize)
		for {
			n, readErr := proc.Read(buf)
			if n > 0 {
				if err := writeJSON(wsprotocol.NewPTYDataMessage(buf[:n])); err != nil {
					wsWriteErr <- struct{}{}
					return
				}
			}
			if readErr != nil {
				close(ptyReadDone)
				return
			}
		}
	}()

	// Pump WebSocket data/resize/ping frames -> PTY master.
	go func() {
		defer close(wsGoroutineDone)
		ptyWriteClosed := false
		for {
			_, data, readErr := conn.ReadMessage()
			if readErr != nil {
				wsReadDone <- struct{}{}
				return
			}
			env, parseErr := wsprotocol.ParseEnvelope(data)
			if parseErr != nil {
				continue
			}
			switch env.Type {
			case wsprotocol.TypeData:
				var msg wsprotocol.PTYDataMessage
				if err := json.Unmarshal(data, &msg); err != nil {
					continue
				}
				if len(msg.Data) > 0 && !ptyWriteClosed {
					if _, writeErr := proc.Write(msg.Data); writeErr != nil {
						// PTY slave likely just closed (e.g. tmux detached);
						// stop writing to the PTY without tearing down conn so
						// ptyReadDone can drain trailing output and emit the
						// accurate 1000/4410 close frame.
						ptyWriteClosed = true
					}
				}
			case wsprotocol.TypeResize:
				var msg wsprotocol.PTYResizeMessage
				if err := json.Unmarshal(data, &msg); err != nil {
					continue
				}
				if !ptyWriteClosed && msg.Cols >= 1 && msg.Cols <= maxPTYDim && msg.Rows >= 1 && msg.Rows <= maxPTYDim {
					_ = proc.Resize(uint16(msg.Cols), uint16(msg.Rows))
				}
			case wsprotocol.TypePing:
				_ = writeJSON(wsprotocol.NewPongMessage())
			}
		}
	}()

	select {
	case <-ptyReadDone:
		// All output before PTY EOF has been flushed to the WebSocket.
		// Wait for the child to be reaped so we know whether tmux exited 0
		// (clean detach) or non-zero (session gone / attach failure).
		sessionCancel()
		exitErr, reaped := proc.closeAndWait()
		if reaped && exitErr == nil {
			writeClose(wsprotocol.ClosePTYNormal, "")
		} else {
			writeClose(wsprotocol.ClosePTYSessionGone, wsprotocol.CloseReasonSessionEnded)
		}
		_ = conn.Close()
		<-ptyGoroutineDone
		<-wsGoroutineDone
	case <-wsWriteErr:
		// WebSocket write failed while the PTY was still alive: hang up the
		// attach client and close without sending a misleading 1000/4410 frame.
		sessionCancel()
		_ = proc.Close()
		_ = conn.Close()
		<-ptyGoroutineDone
		<-wsGoroutineDone
	case <-wsReadDone:
		sessionCancel()
		_ = proc.Close()
		_ = conn.Close()
		<-ptyGoroutineDone
		<-wsGoroutineDone
	case <-sessionCtx.Done():
		sessionCancel()
		_ = proc.Close()
		_ = conn.Close()
		<-ptyGoroutineDone
		<-wsGoroutineDone
	}
}

type substratePTY struct {
	cmd    *exec.Cmd
	master *os.File
	exited chan struct{}

	exitErr error // written before exited is closed

	mu     sync.Mutex
	closed bool
	once   sync.Once
}

func startSubstratePTY(tmuxPath, session, homeDir string, envPairs []string, cred *syscall.Credential, cols, rows uint16) (*substratePTY, error) {
	m, tty, err := pty.Open()
	if err != nil {
		return nil, fmt.Errorf("open pty: %w", err)
	}
	defer func() { _ = tty.Close() }()

	if err := pty.Setsize(m, &pty.Winsize{Cols: cols, Rows: rows}); err != nil {
		_ = m.Close()
		return nil, fmt.Errorf("set pty size: %w", err)
	}

	master, err := pollablePTYMaster(m)
	if err != nil {
		return nil, err
	}

	if cred != nil {
		if err := tty.Chown(int(cred.Uid), int(cred.Gid)); err != nil {
			_ = master.Close()
			return nil, fmt.Errorf("chown tty to %d:%d: %w", cred.Uid, cred.Gid, err)
		}
	}

	cmd := exec.Command(tmuxPath, "attach-session", "-t", session)
	cmd.Dir = homeDir
	cmd.Env = rootexec.Env(ptyChildEnv(envPairs, execCandidateEnv())...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:     true,
		Setctty:    true,
		Credential: cred,
	}

	var tok *procreap.Token
	err = procreap.Gated(func() error {
		if err := cmd.Start(); err != nil {
			return err
		}
		tok = procreap.RegisterManagedPID(cmd.Process.Pid)
		return nil
	})
	if err != nil {
		_ = master.Close()
		return nil, fmt.Errorf("start tmux attach: %w", err)
	}

	p := &substratePTY{
		cmd:    cmd,
		master: master,
		exited: make(chan struct{}),
	}
	go func() {
		p.exitErr = cmd.Wait()
		procreap.UnregisterManagedPID(cmd.Process.Pid, tok)
		close(p.exited)
	}()
	return p, nil
}

// pollablePTYMaster duplicates m into a non-blocking, close-on-exec *os.File
// registered with Go's runtime poller so Close reliably unblocks a pending Read.
func pollablePTYMaster(m *os.File) (*os.File, error) {
	fd, err := unix.FcntlInt(m.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	_ = m.Close()
	if err != nil {
		return nil, fmt.Errorf("dup pty master: %w", err)
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("set pty master non-blocking: %w", err)
	}
	return os.NewFile(uintptr(fd), "/dev/ptmx"), nil
}

func ptyChildEnv(envPairs, candidateEnv []string) []string {
	out := make([]string, 0, len(envPairs)+len(ptyLocaleEnvNames)+6)
	out = append(out, "TERM=xterm-256color")
	out = append(out, envPairs...)

	set := make(map[string]string, len(candidateEnv))
	for _, kv := range candidateEnv {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			set[k] = v
		}
	}
	for _, name := range ptyLocaleEnvNames {
		if v := set[name]; v != "" {
			out = append(out, name+"="+v)
		}
	}
	out = append(out, trustBundleEnvPairs(candidateEnv)...)
	return out
}

func (p *substratePTY) Read(b []byte) (int, error)  { return p.master.Read(b) }
func (p *substratePTY) Write(b []byte) (int, error) { return p.master.Write(b) }

func (p *substratePTY) Resize(cols, rows uint16) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return errSubstratePTYClosed
	}
	sc, err := p.master.SyscallConn()
	if err != nil {
		return err
	}
	var opErr error
	if err := sc.Control(func(fd uintptr) {
		opErr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Col: cols, Row: rows})
	}); err != nil {
		return err
	}
	return opErr
}

func (p *substratePTY) Close() error {
	_, _ = p.closeAndWait()
	return nil
}

func (p *substratePTY) closeAndWait() (error, bool) {
	p.once.Do(func() {
		p.mu.Lock()
		p.closed = true
		_ = p.master.Close()
		p.mu.Unlock()

		t := time.NewTimer(ptyHangupGrace)
		defer t.Stop()
		select {
		case <-p.exited:
			return
		case <-t.C:
		}
		if p.cmd.Process != nil {
			_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		}
		<-p.exited
	})
	<-p.exited
	return p.exitErr, true
}
