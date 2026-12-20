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

//go:build unix

package voiceclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// SystemAudioProvider is a pure-Go (CGO_ENABLED=0) Unix AudioProvider that
// delegates raw PCM16 capture and playback to standard OS audio utilities
// (sox rec/play, PulseAudio/PipeWire parec/paplay, or ALSA arecord/aplay)
// when present on PATH. When none are installed, it fails gracefully with
// ErrAudioUnavailable.
type SystemAudioProvider struct {
	lookPath func(file string) (string, error)
}

// NewSystemAudioProvider returns the default Unix AudioProvider.
func NewSystemAudioProvider() AudioProvider {
	return &SystemAudioProvider{lookPath: exec.LookPath}
}

func (p *SystemAudioProvider) lookup(name string) (string, bool) {
	lp := p.lookPath
	if lp == nil {
		lp = exec.LookPath
	}
	path, err := lp(name)
	return path, err == nil && path != ""
}

// OpenCapture starts a raw signed-16-bit little-endian PCM capture subprocess.
func (p *SystemAudioProvider) OpenCapture(ctx context.Context, format voiceproto.AudioFormat) (CaptureStream, error) {
	if err := format.Validate(); err != nil {
		return nil, fmt.Errorf("invalid capture audio format: %w", err)
	}
	bin, args, ok := p.captureCommand(format)
	if !ok {
		return nil, fmt.Errorf("%w: no supported capture tool found in PATH (tried rec, parec, arecord)", ErrAudioUnavailable)
	}
	s, err := startCmdCapture(ctx, bin, args, format.BytesPerFrame())
	if err != nil {
		return nil, err
	}
	return s, nil
}

// OpenPlayback starts a raw signed-16-bit little-endian PCM playback subprocess.
func (p *SystemAudioProvider) OpenPlayback(ctx context.Context, format voiceproto.AudioFormat) (PlaybackStream, error) {
	if err := format.Validate(); err != nil {
		return nil, fmt.Errorf("invalid playback audio format: %w", err)
	}
	bin, args, ok := p.playbackCommand(format)
	if !ok {
		return nil, fmt.Errorf("%w: no supported playback tool found in PATH (tried play, paplay, aplay)", ErrAudioUnavailable)
	}
	s, err := startCmdPlayback(ctx, bin, args)
	if err != nil {
		return nil, err
	}
	return s, nil
}

func (p *SystemAudioProvider) captureCommand(f voiceproto.AudioFormat) (string, []string, bool) {
	rate := strconv.Itoa(f.SampleRateHz)
	ch := strconv.Itoa(f.Channels)
	if bin, ok := p.lookup("rec"); ok {
		return bin, []string{"-q", "-t", "raw", "-b", "16", "-e", "signed-integer", "-L", "-r", rate, "-c", ch, "-"}, true
	}
	if bin, ok := p.lookup("parec"); ok {
		return bin, []string{"--raw", "--format=s16le", "--rate=" + rate, "--channels=" + ch}, true
	}
	if bin, ok := p.lookup("arecord"); ok {
		return bin, []string{"-q", "-t", "raw", "-f", "S16_LE", "-r", rate, "-c", ch}, true
	}
	return "", nil, false
}

func (p *SystemAudioProvider) playbackCommand(f voiceproto.AudioFormat) (string, []string, bool) {
	rate := strconv.Itoa(f.SampleRateHz)
	ch := strconv.Itoa(f.Channels)
	if bin, ok := p.lookup("play"); ok {
		return bin, []string{"-q", "-t", "raw", "-b", "16", "-e", "signed-integer", "-L", "-r", rate, "-c", ch, "-"}, true
	}
	if bin, ok := p.lookup("paplay"); ok {
		return bin, []string{"--raw", "--format=s16le", "--rate=" + rate, "--channels=" + ch}, true
	}
	if bin, ok := p.lookup("aplay"); ok {
		return bin, []string{"-q", "-t", "raw", "-f", "S16_LE", "-r", rate, "-c", ch}, true
	}
	return "", nil, false
}

type cmdCaptureStream struct {
	cancel    context.CancelFunc
	cmd       *exec.Cmd
	stdout    io.ReadCloser
	frameSize int

	closeOnce sync.Once
	closeErr  error
}

func startCmdCapture(ctx context.Context, bin string, args []string, frameSize int) (*cmdCaptureStream, error) {
	runCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(runCtx, bin, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("%w: capture stdout pipe: %v", ErrAudioUnavailable, err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("%w: start capture %s: %v", ErrAudioUnavailable, bin, err)
	}
	return &cmdCaptureStream{
		cancel:    cancel,
		cmd:       cmd,
		stdout:    stdout,
		frameSize: frameSize,
	}, nil
}

func (s *cmdCaptureStream) ReadFrame(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	buf := make([]byte, s.frameSize)
	_, err := io.ReadFull(s.stdout, buf)
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, io.EOF
		}
		return nil, err
	}
	return buf, nil
}

func (s *cmdCaptureStream) Close() error {
	s.closeOnce.Do(func() {
		s.cancel()
		_ = s.stdout.Close()
		if s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
		err := s.cmd.Wait()
		// A killed subprocess exits non-zero; treat expected termination as clean close.
		if err != nil && !errors.Is(err, context.Canceled) {
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				s.closeErr = err
			}
		}
	})
	return s.closeErr
}

type cmdPlaybackStream struct {
	mu          sync.Mutex
	cancel      context.CancelFunc
	cmd         *exec.Cmd
	stdin       io.WriteCloser
	draining    bool
	closed      bool
	interrupted bool

	waitDone  chan struct{}
	waitErr   error
	closeOnce sync.Once
	closeErr  error
}

func startCmdPlayback(ctx context.Context, bin string, args []string) (*cmdPlaybackStream, error) {
	runCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(runCtx, bin, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("%w: playback stdin pipe: %v", ErrAudioUnavailable, err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("%w: start playback %s: %v", ErrAudioUnavailable, bin, err)
	}
	s := &cmdPlaybackStream{
		cancel:   cancel,
		cmd:      cmd,
		stdin:    stdin,
		waitDone: make(chan struct{}),
	}
	go func() {
		s.waitErr = cmd.Wait()
		close(s.waitDone)
	}()
	return s, nil
}

func (s *cmdPlaybackStream) WriteFrame(ctx context.Context, pcm []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	if s.closed || s.draining {
		s.mu.Unlock()
		return io.ErrClosedPipe
	}
	stdin := s.stdin
	s.mu.Unlock()

	// Perform the pipe write without holding s.mu so Flush/Close can kill the
	// subprocess and close stdin immediately if the player stops draining.
	_, err := stdin.Write(pcm)
	return err
}

// Drain closes stdin to signal end-of-stream and waits (bounded by ctx) for
// the player subprocess to finish rendering buffered audio and exit cleanly.
// If ctx expires before the player exits, Drain falls back to killing the
// subprocess via Close. If Flush/Close interrupts Drain, it returns
// io.ErrClosedPipe.
func (s *cmdPlaybackStream) Drain(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return io.ErrClosedPipe
	}
	s.draining = true
	stdin := s.stdin
	s.mu.Unlock()

	_ = stdin.Close()

	select {
	case <-s.waitDone:
		s.mu.Lock()
		interrupted := s.interrupted
		s.closed = true
		s.mu.Unlock()
		s.cancel()
		if interrupted {
			return io.ErrClosedPipe
		}
		return s.waitErr
	case <-ctx.Done():
		_ = s.Close()
		return ctx.Err()
	}
}

// Flush terminates the playback subprocess immediately to silence any buffered
// audio in the OS audio pipeline.
func (s *cmdPlaybackStream) Flush() error {
	return s.Close()
}

func (s *cmdPlaybackStream) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		wasClosed := s.closed
		s.closed = true
		if !wasClosed {
			s.interrupted = true
		}
		stdin := s.stdin
		s.mu.Unlock()

		s.cancel()
		if s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
		_ = stdin.Close()

		<-s.waitDone
		err := s.waitErr
		if err != nil && !errors.Is(err, context.Canceled) {
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				s.closeErr = err
			}
		}
	})
	return s.closeErr
}
