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

//go:build linux

package guestwatch

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Fixed safe sentinel errors for supervisor lifecycle and containment.
// Their messages deliberately contain zero raw paths, PIDs, UIDs, inodes, or
// OS error text so callers may log them without leaking guest internals.
var (
	ErrSupervisorInvalidConfig      = errors.New("guestwatch: invalid supervisor configuration")
	ErrSupervisorContainmentBlocked = errors.New("guestwatch: capture listener containment blocked")
	ErrSupervisorContainmentUnknown = errors.New("guestwatch: capture listener containment unknown")
	ErrSupervisorShutdownTimeout    = errors.New("guestwatch: supervisor shutdown timed out")
	ErrSupervisorStartupFailed      = errors.New("guestwatch: capture child startup failed")
	ErrSupervisorActiveGeneration   = errors.New("guestwatch: capture generation already active")
	ErrSupervisorNoActiveGeneration = errors.New("guestwatch: no active capture generation")
	ErrSupervisorRecoveryRequired   = errors.New("guestwatch: explicit supervisor recovery required")
)

// ContainmentState reports the supervisor's current listener containment state.
type ContainmentState uint8

const (
	// ContainmentClear indicates no unresolved listener containment block.
	ContainmentClear ContainmentState = iota
	// ContainmentBlocked indicates a known listener inode was retained or a
	// bounded shutdown timed out; successor publication is blocked until
	// Recover positively verifies clearance.
	ContainmentBlocked
	// ContainmentUnknown indicates /proc inventory was unavailable, partial,
	// unreadable, or ambiguous, or a spawned child exited before both listener
	// identities were recorded, or an unaccounted listener replacement was
	// detected. Successor publication is blocked until explicit recovery.
	ContainmentUnknown
)

// ChildLaunchSpec describes the unique per-attempt 0700 directory and distinct
// Unix socket paths reserved by the supervisor before spawning a child.
type ChildLaunchSpec struct {
	AttemptID         uint64
	AttemptDir        string
	CaptureSocketPath string
	ControlSocketPath string
}

// SpawnedChild represents a live capture child process handed to the
// supervisor. The supervisor is the single reap owner and calls Wait strictly
// once through any timeout.
type SpawnedChild struct {
	PID       int
	Terminate func() error
	Kill      func() error
	Wait      func() error
	Ready     func(ctx context.Context) error
}

// ChildSpawner creates and starts a capture child process for spec.
// Implementations must pass zero inherited listener FDs (ExtraFiles empty and
// close-on-exec) so Linux SO_PEERCRED reports the exact child PID. The passed
// ctx bounds the spawn call only; implementations must not bind the spawned
// child process's lifetime to ctx (for example, do not use exec.CommandContext).
// If spawning fails before any OS process is created, ChildSpawner returns
// (nil, err).
type ChildSpawner func(ctx context.Context, spec ChildLaunchSpec) (*SpawnedChild, error)

// SupervisorConfig configures a Linux guest capture Supervisor.
type SupervisorConfig struct {
	// Registry is the CaptureRegistry exclusively published to by this
	// supervisor. Required.
	Registry *CaptureRegistry
	// RootDir is the absolute physical 0700 root directory under which
	// per-attempt 0700 directories are created. Symlink ancestors (such as
	// /var/run) and group/world-writable ancestors are rejected. Required.
	RootDir string
	// ChildExitRetireTimeout is the positive finite timeout configured on
	// Registry.ChildExitRetireTimeout. Must be > 0.
	ChildExitRetireTimeout time.Duration
	// ShutdownTimeout bounds Retire, child termination/reap, and positive
	// listener containment. Must be >= 0 (0 defaults to ChildExitRetireTimeout).
	ShutdownTimeout time.Duration
	// StartupTimeout bounds child readiness and pre-Publish verification.
	// Must be >= 0 (0 defaults to ChildExitRetireTimeout).
	StartupTimeout time.Duration
	// Spawn launches a child process for a reserved attempt directory. Required.
	Spawn ChildSpawner
	// PeerUID overrides the expected Unix peer UID (defaults to os.Geteuid()).
	PeerUID *uint32
}

// GenerationRecord is an immutable snapshot of one generation or startup
// attempt's ownership and kernel-listener evidence.
type GenerationRecord struct {
	AttemptID         uint64
	PublishedID       uint64
	Published         bool
	ChildPID          int
	PeerUID           uint32
	AttemptDir        string
	CaptureSocketPath string
	ControlSocketPath string
	CaptureInode      uint64
	ControlInode      uint64
}

// RecoveryAttestation records an independently established external recovery
// required to clear an UNKNOWN containment state where one or both listener
// identities were never recorded before child loss.
type RecoveryAttestation struct {
	IndependentContainmentVerified bool
	Reason                         string
}

type childHandle struct {
	child  *SpawnedChild
	exitCh chan struct{}
}

func (h *childHandle) exited() bool {
	select {
	case <-h.exitCh:
		return true
	default:
		return false
	}
}

type ownedGeneration struct {
	record      GenerationRecord
	handle      *childHandle
	cleanupOnly bool
}

// procInventory abstracts /proc/<pid>/fd and /proc/net/unix reads so tests can
// inject unavailable, partial, or ambiguous inventory faults deterministically.
type procInventory interface {
	readChildSocketInodes(pid int) (map[uint64]struct{}, error)
	readUnixSockets() ([]unixSocketEntry, error)
}

type unixSocketEntry struct {
	Inode uint64
	Flags uint64
	Type  uint64
	State uint64
	Path  string
}

const (
	unixSockStream = 0x1
	unixStateUncon = 0x1
	unixAcceptCon  = 0x10000
)

func (e unixSocketEntry) isListeningStream() bool {
	return e.Inode > 0 &&
		e.Type == unixSockStream &&
		e.State == unixStateUncon &&
		(e.Flags&unixAcceptCon) != 0
}

type linuxProcInventory struct {
	procRoot string
}

func (p linuxProcInventory) root() string {
	if p.procRoot == "" {
		return "/proc"
	}
	return p.procRoot
}

func (p linuxProcInventory) readChildSocketInodes(pid int) (map[uint64]struct{}, error) {
	if pid <= 0 {
		return nil, ErrSupervisorContainmentUnknown
	}
	fdDir := filepath.Join(p.root(), strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return nil, ErrSupervisorContainmentUnknown
	}
	inodes := make(map[uint64]struct{})
	for _, entry := range entries {
		target, err := os.Readlink(filepath.Join(fdDir, entry.Name()))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, ErrSupervisorContainmentUnknown
		}
		if rest, ok := strings.CutPrefix(target, "socket:["); ok {
			if numStr, ok := strings.CutSuffix(rest, "]"); ok {
				ino, err := strconv.ParseUint(numStr, 10, 64)
				if err != nil || ino == 0 {
					return nil, ErrSupervisorContainmentUnknown
				}
				inodes[ino] = struct{}{}
			}
		}
	}
	return inodes, nil
}

func (p linuxProcInventory) readUnixSockets() ([]unixSocketEntry, error) {
	f, err := os.Open(filepath.Join(p.root(), "net", "unix"))
	if err != nil {
		return nil, ErrSupervisorContainmentUnknown
	}
	defer func() { _ = f.Close() }()
	return parseProcNetUnix(f)
}

func parseProcNetUnix(r io.Reader) ([]unixSocketEntry, error) {
	sc := bufio.NewScanner(r)
	// Allow long socket paths without silent truncation.
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	if !sc.Scan() {
		return nil, ErrSupervisorContainmentUnknown
	}
	header := strings.TrimSpace(sc.Text())
	if !strings.HasPrefix(header, "Num") || !strings.Contains(header, "Inode") {
		return nil, ErrSupervisorContainmentUnknown
	}

	var entries []unixSocketEntry
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r\n")
		if strings.TrimSpace(line) == "" {
			continue
		}
		entry, err := parseProcNetUnixLine(line)
		if err != nil {
			return nil, ErrSupervisorContainmentUnknown
		}
		entries = append(entries, entry)
	}
	if err := sc.Err(); err != nil {
		return nil, ErrSupervisorContainmentUnknown
	}
	return entries, nil
}

func parseProcNetUnixLine(line string) (unixSocketEntry, error) {
	// Format:
	// Num: RefCount Protocol Flags Type St Inode [Path]
	var fields [7]string
	idx := 0
	n := len(line)
	for f := 0; f < 7; f++ {
		for idx < n && (line[idx] == ' ' || line[idx] == '\t') {
			idx++
		}
		if idx >= n {
			return unixSocketEntry{}, ErrSupervisorContainmentUnknown
		}
		start := idx
		for idx < n && line[idx] != ' ' && line[idx] != '\t' {
			idx++
		}
		fields[f] = line[start:idx]
	}
	if !strings.HasSuffix(fields[0], ":") {
		return unixSocketEntry{}, ErrSupervisorContainmentUnknown
	}
	if _, err := strconv.ParseUint(fields[1], 16, 64); err != nil {
		return unixSocketEntry{}, ErrSupervisorContainmentUnknown
	}
	if _, err := strconv.ParseUint(fields[2], 16, 64); err != nil {
		return unixSocketEntry{}, ErrSupervisorContainmentUnknown
	}
	flags, err := strconv.ParseUint(fields[3], 16, 64)
	if err != nil {
		return unixSocketEntry{}, ErrSupervisorContainmentUnknown
	}
	sockType, err := strconv.ParseUint(fields[4], 16, 64)
	if err != nil {
		return unixSocketEntry{}, ErrSupervisorContainmentUnknown
	}
	state, err := strconv.ParseUint(fields[5], 16, 64)
	if err != nil {
		return unixSocketEntry{}, ErrSupervisorContainmentUnknown
	}
	inode, err := strconv.ParseUint(fields[6], 10, 64)
	if err != nil {
		return unixSocketEntry{}, ErrSupervisorContainmentUnknown
	}

	var path string
	for idx < n && (line[idx] == ' ' || line[idx] == '\t') {
		idx++
	}
	if idx < n {
		path = line[idx:]
	}

	return unixSocketEntry{
		Inode: inode,
		Flags: flags,
		Type:  sockType,
		State: state,
		Path:  path,
	}, nil
}

// Supervisor is the sole CaptureRegistry.Publish authority for a Linux guest
// capture child lifecycle.
//
// Stable-pair assumption: the pinned child process is assumed to hold a stable
// pair of Unix stream listeners (capture and control) without rebinding them
// after readiness. Any unaccounted listener replacement or ambiguous /proc
// inventory causes the supervisor to stop and fail closed as UNKNOWN, blocking
// successor publication until explicit recovery.
type Supervisor struct {
	registry         *CaptureRegistry
	rootDir          string
	peerUID          uint32
	shutdownTimeout  time.Duration
	startupTimeout   time.Duration
	spawn            ChildSpawner
	inv              procInventory
	removeAttemptDir func(string) error

	// opMu serializes StartGeneration, RetireActive, Recover, and RecoverUnknown.
	opMu sync.Mutex

	// stateMu guards short-held status snapshots.
	stateMu           sync.Mutex
	nextAttemptID     uint64
	nextPublishedID   uint64
	active            *ownedGeneration
	containment       ContainmentState
	blocked           *ownedGeneration
	missingIdentities bool

	// Unexported test hooks (nil in production) for deterministic barrier tests.
	onAfterCaptureListenerRecorded func(attemptID uint64)
	onBeforePublish                func(rec GenerationRecord) error
	onBeforeCleanupAttempt         func(rec GenerationRecord)
}

// NewSupervisor validates cfg, configures Registry.ChildExitRetireTimeout, and
// returns a ready Linux Supervisor.
func NewSupervisor(cfg SupervisorConfig) (*Supervisor, error) {
	if cfg.Registry == nil || cfg.Spawn == nil {
		return nil, ErrSupervisorInvalidConfig
	}
	if cfg.ChildExitRetireTimeout <= 0 {
		return nil, ErrSupervisorInvalidConfig
	}
	if cfg.ShutdownTimeout < 0 || cfg.StartupTimeout < 0 {
		return nil, ErrSupervisorInvalidConfig
	}

	peerUID := uint32(os.Geteuid())
	if cfg.PeerUID != nil {
		peerUID = *cfg.PeerUID
	}

	if err := validatePhysicalRootDir(cfg.RootDir, peerUID); err != nil {
		return nil, ErrSupervisorInvalidConfig
	}

	shutdownTimeout := cfg.ShutdownTimeout
	if shutdownTimeout == 0 {
		shutdownTimeout = cfg.ChildExitRetireTimeout
	}
	startupTimeout := cfg.StartupTimeout
	if startupTimeout == 0 {
		startupTimeout = cfg.ChildExitRetireTimeout
	}

	cfg.Registry.ChildExitRetireTimeout = cfg.ChildExitRetireTimeout

	return &Supervisor{
		registry:         cfg.Registry,
		rootDir:          cfg.RootDir,
		peerUID:          peerUID,
		shutdownTimeout:  shutdownTimeout,
		startupTimeout:   startupTimeout,
		spawn:            cfg.Spawn,
		inv:              linuxProcInventory{},
		removeAttemptDir: os.RemoveAll,
	}, nil
}

func validatePhysicalRootDir(rootDir string, expectedUID uint32) error {
	if rootDir == "" || strings.ContainsRune(rootDir, 0) {
		return ErrSupervisorInvalidConfig
	}
	if !filepath.IsAbs(rootDir) || filepath.Clean(rootDir) != rootDir {
		return ErrSupervisorInvalidConfig
	}
	if rootDir == "/" || rootDir == "." {
		return ErrSupervisorInvalidConfig
	}
	euid := uint32(os.Geteuid())
	if err := validateAncestors(rootDir, euid, expectedUID); err != nil {
		return ErrSupervisorInvalidConfig
	}
	info, err := os.Lstat(rootDir)
	if err != nil {
		return ErrSupervisorInvalidConfig
	}
	mode := info.Mode()
	if mode&os.ModeSymlink != 0 || !mode.IsDir() || mode.Perm() != 0o700 {
		return ErrSupervisorInvalidConfig
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || (st.Uid != expectedUID && st.Uid != euid) {
		return ErrSupervisorInvalidConfig
	}
	return nil
}

// ContainmentState returns the supervisor's current containment state.
func (s *Supervisor) ContainmentState() ContainmentState {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.containment
}

// ActiveGeneration returns a copy of the currently active generation record.
func (s *Supervisor) ActiveGeneration() (GenerationRecord, bool) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.active == nil {
		return GenerationRecord{}, false
	}
	return s.active.record, true
}

// BlockedEvidence returns a copy of the preserved ownership/attempt record
// while containment is Blocked or Unknown.
func (s *Supervisor) BlockedEvidence() (GenerationRecord, bool) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.blocked == nil {
		return GenerationRecord{}, false
	}
	return s.blocked.record, true
}

// StartGeneration reserves a unique 0700 attempt directory, spawns a new child
// with zero inherited listener FDs, verifies readiness and exact peer identity,
// establishes a positive kernel-listener baseline for both capture and control
// sockets, and publishes the new generation to CaptureRegistry.
func (s *Supervisor) StartGeneration(ctx context.Context) (uint64, error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	if err := s.checkReadyToStart(); err != nil {
		return 0, err
	}
	if err := validatePhysicalRootDir(s.rootDir, s.peerUID); err != nil {
		return 0, ErrSupervisorInvalidConfig
	}

	s.stateMu.Lock()
	s.nextAttemptID++
	attemptID := s.nextAttemptID
	s.stateMu.Unlock()

	attemptDir := filepath.Join(s.rootDir, fmt.Sprintf("attempt-%d", attemptID))
	spec := ChildLaunchSpec{
		AttemptID:         attemptID,
		AttemptDir:        attemptDir,
		CaptureSocketPath: filepath.Join(attemptDir, "capture.sock"),
		ControlSocketPath: filepath.Join(attemptDir, "control.sock"),
	}

	preSpawnRec := GenerationRecord{
		AttemptID:         attemptID,
		PeerUID:           s.peerUID,
		AttemptDir:        attemptDir,
		CaptureSocketPath: spec.CaptureSocketPath,
		ControlSocketPath: spec.ControlSocketPath,
	}

	if err := os.Mkdir(attemptDir, 0o700); err != nil {
		return 0, ErrSupervisorStartupFailed
	}
	if err := os.Chmod(attemptDir, 0o700); err != nil {
		if cerr := s.cleanupOwnedAttempt(preSpawnRec); cerr != nil {
			s.markBlocked(&ownedGeneration{record: preSpawnRec, cleanupOnly: true})
			return 0, ErrSupervisorContainmentBlocked
		}
		return 0, ErrSupervisorStartupFailed
	}

	startupCtx, cancelStartup := boundedContext(ctx, s.startupTimeout)
	defer cancelStartup()

	// Branch 2a: Spawn fails before any OS process is created.
	child, err := s.spawn(startupCtx, spec)
	if err != nil || child == nil {
		if cerr := s.cleanupOwnedAttempt(preSpawnRec); cerr != nil {
			s.markBlocked(&ownedGeneration{record: preSpawnRec, cleanupOnly: true})
			return 0, ErrSupervisorContainmentBlocked
		}
		return 0, ErrSupervisorStartupFailed
	}
	if child.PID <= 0 || child.Wait == nil {
		rec := GenerationRecord{
			AttemptID:         attemptID,
			PeerUID:           s.peerUID,
			AttemptDir:        attemptDir,
			CaptureSocketPath: spec.CaptureSocketPath,
			ControlSocketPath: spec.ControlSocketPath,
		}
		s.markUnknown(&ownedGeneration{record: rec}, true)
		return 0, ErrSupervisorContainmentUnknown
	}

	// Single reap owner goroutine: owns Wait() through any timeout.
	handle := &childHandle{
		child:  child,
		exitCh: make(chan struct{}),
	}
	go func() {
		_ = child.Wait()
		close(handle.exitCh)
	}()

	peerUID := s.peerUID

	rec := GenerationRecord{
		AttemptID:         attemptID,
		ChildPID:          child.PID,
		PeerUID:           peerUID,
		AttemptDir:        attemptDir,
		CaptureSocketPath: spec.CaptureSocketPath,
		ControlSocketPath: spec.ControlSocketPath,
	}
	owned := &ownedGeneration{record: rec, handle: handle}

	// Wait for child readiness.
	if child.Ready != nil {
		if err := child.Ready(startupCtx); err != nil {
			// Branch 2c-zero: child spawned, failed before recording either identity.
			return 0, s.failStartupUnknown(ctx, owned)
		}
	}
	if handle.exited() {
		return 0, s.failStartupUnknown(ctx, owned)
	}

	// Establish positive kernel-listener baseline for capture socket first.
	capIno, err := s.verifyAndRecordListener(startupCtx, handle, spec.CaptureSocketPath, peerUID)
	if err != nil {
		// Branch 2c-zero: failed before recording either listener identity.
		return 0, s.failStartupUnknown(ctx, owned)
	}
	owned.record.CaptureInode = capIno

	if s.onAfterCaptureListenerRecorded != nil {
		s.onAfterCaptureListenerRecorded(attemptID)
	}

	// Establish positive kernel-listener baseline for distinct control socket.
	ctlIno, err := s.verifyAndRecordListener(startupCtx, handle, spec.ControlSocketPath, peerUID)
	if err != nil || ctlIno == capIno {
		// Branch 2c-one: only one listener identity recorded (or ambiguous/duplicate).
		return 0, s.failStartupUnknown(ctx, owned)
	}
	owned.record.ControlInode = ctlIno

	// Re-check child liveness and baseline stability before Publish.
	if handle.exited() {
		return 0, s.failStartupAfterBothInodes(ctx, owned)
	}

	// Both distinct listener identities are positively recorded. Attempt Publish.
	s.stateMu.Lock()
	genID := s.nextPublishedID + 1
	s.stateMu.Unlock()

	if s.onBeforePublish != nil {
		if err := s.onBeforePublish(owned.record); err != nil {
			// Branch 2b: both listener identities recorded before Publish failed.
			return 0, s.failStartupAfterBothInodes(ctx, owned)
		}
	}

	ep := CaptureEndpoint{
		SocketPath: spec.CaptureSocketPath,
		PeerUID:    peerUID,
		PeerPID:    child.PID,
		ExitCh:     handle.exitCh,
		ProcessAlive: func() bool {
			return !handle.exited()
		},
	}
	if err := s.registry.Publish(genID, ep); err != nil {
		// Branch 2b: both listener identities recorded before Publish failed.
		return 0, s.failStartupAfterBothInodes(ctx, owned)
	}

	owned.record.PublishedID = genID
	owned.record.Published = true

	s.stateMu.Lock()
	s.nextPublishedID = genID
	s.active = owned
	s.stateMu.Unlock()

	return genID, nil
}

// RetireActive retires the active generation under a single bounded shutdown
// deadline, enforcing all three independent barriers before allowing successor
// publication:
//  1. Explicit CaptureRegistry.Retire(ctx, publishedID) == nil (joining any
//     concurrent drain started by watchChildExit),
//  2. Confirmed child exit and OS Wait() reap by the single reap owner,
//  3. Positive disappearance of both recorded kernel listener inodes from
//     same-namespace /proc/net/unix and removal of the old attempt directory.
//
// Part of the deadline is reserved for child kill and reap, so a stalled drain
// still terminates the child. Barriers 2 and 3 are then not complete: the
// generation stays Blocked or Unknown until explicit recovery.
func (s *Supervisor) RetireActive(ctx context.Context) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.stateMu.Lock()
	owned := s.active
	s.stateMu.Unlock()
	if owned == nil {
		return ErrSupervisorNoActiveGeneration
	}

	shutdownCtx, cancel := boundedContext(ctx, s.shutdownTimeout)
	defer cancel()

	// Check for unaccounted listener replacement if the child is still alive.
	if !owned.handle.exited() {
		if replaced, invErr := s.detectUnaccountedReplacement(owned.record); invErr != nil {
			s.detachActiveToUnknown(owned, false)
			_ = s.retireReservingReap(shutdownCtx, owned.record.PublishedID)
			_ = s.terminateAndReap(shutdownCtx, owned.handle)
			return ErrSupervisorContainmentUnknown
		} else if replaced {
			s.detachActiveToUnknown(owned, true)
			_ = s.retireReservingReap(shutdownCtx, owned.record.PublishedID)
			_ = s.terminateAndReap(shutdownCtx, owned.handle)
			return ErrSupervisorContainmentUnknown
		}
	}

	// Barrier 1: explicitly call and observe Retire(shutdownCtx, publishedID),
	// joining any concurrent drain initiated by watchChildExit.
	if err := s.retireReservingReap(shutdownCtx, owned.record.PublishedID); err != nil {
		s.detachActiveToBlocked(owned)
		_ = s.terminateAndReap(shutdownCtx, owned.handle)
		if errors.Is(err, ErrCaptureDrainTimeout) {
			return ErrSupervisorShutdownTimeout
		}
		return ErrSupervisorContainmentBlocked
	}

	// Barrier 2: confirm child exit and OS Wait() reap via single reap owner.
	if err := s.terminateAndReap(shutdownCtx, owned.handle); err != nil {
		s.detachActiveToBlocked(owned)
		return ErrSupervisorShutdownTimeout
	}

	// Barrier 3: positive kernel-listener disappearance for both capture and
	// control inodes, then removal of the owned attempt directory.
	if missing, err := s.verifyListenersAbsent(owned.record); err != nil {
		if errors.Is(err, ErrSupervisorContainmentUnknown) {
			s.detachActiveToUnknown(owned, missing)
			return ErrSupervisorContainmentUnknown
		}
		s.detachActiveToBlocked(owned)
		return ErrSupervisorContainmentBlocked
	}

	if err := s.cleanupOwnedAttempt(owned.record); err != nil {
		s.detachActiveToBlocked(owned)
		return ErrSupervisorContainmentBlocked
	}

	s.stateMu.Lock()
	if s.active == owned {
		s.active = nil
	}
	s.stateMu.Unlock()

	return nil
}

// retireReservingReap retires genID using at most half of the time left on ctx,
// leaving the rest of the shutdown deadline for terminateAndReap.
func (s *Supervisor) retireReservingReap(ctx context.Context, genID uint64) error {
	if dl, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Until(dl)/2)
		defer cancel()
	}
	return s.registry.Retire(ctx, genID)
}

// Recover attempts explicit recovery from a Blocked or inventory-Unknown state
// where both kernel listener identities were positively recorded. It re-verifies
// registry drain (if published), child reap, and positive disappearance of both
// recorded inodes from same-namespace /proc/net/unix, then cleans up the
// preserved attempt directory and unlocks successor publication.
//
// Recover NEVER clears an UNKNOWN state caused by missing listener identities
// (failed startup before recording both inodes); a clean later /proc/net/unix
// inventory alone cannot prove disappearance of unrecorded inodes. Use
// RecoverUnknown with an independent containment attestation for that case.
func (s *Supervisor) Recover(ctx context.Context) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.stateMu.Lock()
	state := s.containment
	owned := s.blocked
	missing := s.missingIdentities
	s.stateMu.Unlock()

	if state == ContainmentClear {
		return nil
	}
	if owned == nil {
		return ErrSupervisorContainmentUnknown
	}
	if owned.cleanupOnly {
		if state != ContainmentBlocked {
			return ErrSupervisorContainmentUnknown
		}
		if err := s.cleanupOwnedAttempt(owned.record); err != nil {
			return ErrSupervisorContainmentBlocked
		}
		s.stateMu.Lock()
		s.containment = ContainmentClear
		s.blocked = nil
		s.missingIdentities = false
		s.stateMu.Unlock()
		return nil
	}
	if missing || owned.record.CaptureInode == 0 || owned.record.ControlInode == 0 {
		return ErrSupervisorContainmentUnknown
	}

	shutdownCtx, cancel := boundedContext(ctx, s.shutdownTimeout)
	defer cancel()

	if owned.record.Published {
		if err := s.registry.Retire(shutdownCtx, owned.record.PublishedID); err != nil {
			if errors.Is(err, ErrCaptureDrainTimeout) {
				return ErrSupervisorShutdownTimeout
			}
			return ErrSupervisorContainmentBlocked
		}
	}

	if owned.handle != nil {
		if err := s.terminateAndReap(shutdownCtx, owned.handle); err != nil {
			return ErrSupervisorShutdownTimeout
		}
	}

	if missing, err := s.verifyListenersAbsent(owned.record); err != nil {
		if errors.Is(err, ErrSupervisorContainmentUnknown) {
			s.stateMu.Lock()
			s.containment = ContainmentUnknown
			if missing {
				s.missingIdentities = true
			}
			s.stateMu.Unlock()
			return ErrSupervisorContainmentUnknown
		}
		s.stateMu.Lock()
		s.containment = ContainmentBlocked
		s.stateMu.Unlock()
		return ErrSupervisorContainmentBlocked
	}

	if err := s.cleanupOwnedAttempt(owned.record); err != nil {
		s.stateMu.Lock()
		s.containment = ContainmentBlocked
		s.stateMu.Unlock()
		return ErrSupervisorContainmentBlocked
	}

	s.stateMu.Lock()
	s.containment = ContainmentClear
	s.blocked = nil
	s.missingIdentities = false
	s.stateMu.Unlock()

	return nil
}

// RecoverUnknown performs explicit independently-established recovery from an
// UNKNOWN containment state (such as a child lost before recording zero or one
// listener identity, or unaccounted listener replacement). It still requires
// the child to be reaped, any published generation to be retired, and any
// partially recorded listener inode to be absent if inventory is readable.
func (s *Supervisor) RecoverUnknown(ctx context.Context, attestation RecoveryAttestation) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	if !attestation.IndependentContainmentVerified || strings.TrimSpace(attestation.Reason) == "" {
		return ErrSupervisorRecoveryRequired
	}

	s.stateMu.Lock()
	state := s.containment
	owned := s.blocked
	s.stateMu.Unlock()

	if state == ContainmentClear {
		return nil
	}
	if state != ContainmentUnknown {
		return ErrSupervisorContainmentBlocked
	}

	shutdownCtx, cancel := boundedContext(ctx, s.shutdownTimeout)
	defer cancel()

	if owned != nil {
		if owned.record.Published {
			if err := s.registry.Retire(shutdownCtx, owned.record.PublishedID); err != nil {
				if errors.Is(err, ErrCaptureDrainTimeout) {
					return ErrSupervisorShutdownTimeout
				}
				return ErrSupervisorContainmentUnknown
			}
		}
		if owned.handle != nil {
			if err := s.terminateAndReap(shutdownCtx, owned.handle); err != nil {
				return ErrSupervisorShutdownTimeout
			}
		}
		// When /proc/net/unix is readable, refuse clearance if any recorded
		// listener inode or any listening stream bound at the attempt's socket
		// paths is still live. Preserve ContainmentUnknown and missingIdentities.
		if entries, err := s.inv.readUnixSockets(); err == nil {
			for _, e := range entries {
				if (owned.record.CaptureInode != 0 && e.Inode == owned.record.CaptureInode) ||
					(owned.record.ControlInode != 0 && e.Inode == owned.record.ControlInode) ||
					(e.isListeningStream() && (e.Path == owned.record.CaptureSocketPath || e.Path == owned.record.ControlSocketPath)) {
					return ErrSupervisorContainmentBlocked
				}
			}
		}
		if err := s.cleanupOwnedAttempt(owned.record); err != nil {
			return ErrSupervisorContainmentUnknown
		}
	}

	s.stateMu.Lock()
	s.containment = ContainmentClear
	s.blocked = nil
	s.missingIdentities = false
	s.stateMu.Unlock()

	return nil
}

func (s *Supervisor) checkReadyToStart() error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	switch s.containment {
	case ContainmentUnknown:
		return ErrSupervisorContainmentUnknown
	case ContainmentBlocked:
		return ErrSupervisorContainmentBlocked
	}
	if s.active != nil {
		return ErrSupervisorActiveGeneration
	}
	return nil
}

func (s *Supervisor) verifyAndRecordListener(ctx context.Context, handle *childHandle, socketPath string, peerUID uint32) (uint64, error) {
	if handle.exited() {
		return 0, ErrSupervisorContainmentUnknown
	}
	if err := validateCaptureSocketPath(socketPath, peerUID); err != nil {
		return 0, ErrSupervisorContainmentUnknown
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", socketPath)
	if err != nil {
		return 0, ErrSupervisorContainmentUnknown
	}
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		_ = conn.Close()
		return 0, ErrSupervisorContainmentUnknown
	}
	peerErr := verifyUnixPeerCred(unixConn, peerUID, handle.child.PID)
	_ = unixConn.Close()
	if peerErr != nil {
		return 0, ErrSupervisorContainmentUnknown
	}
	if handle.exited() {
		return 0, ErrSupervisorContainmentUnknown
	}

	fdInodes, err := s.inv.readChildSocketInodes(handle.child.PID)
	if err != nil {
		return 0, ErrSupervisorContainmentUnknown
	}
	unixEntries, err := s.inv.readUnixSockets()
	if err != nil {
		return 0, ErrSupervisorContainmentUnknown
	}

	var matchedInode uint64
	matchCount := 0
	for _, entry := range unixEntries {
		if !entry.isListeningStream() {
			continue
		}
		if entry.Path != socketPath {
			continue
		}
		if _, owned := fdInodes[entry.Inode]; !owned {
			continue
		}
		matchedInode = entry.Inode
		matchCount++
	}
	if matchCount != 1 || matchedInode == 0 {
		return 0, ErrSupervisorContainmentUnknown
	}
	return matchedInode, nil
}

func (s *Supervisor) detectUnaccountedReplacement(rec GenerationRecord) (bool, error) {
	unixEntries, err := s.inv.readUnixSockets()
	if err != nil {
		return false, ErrSupervisorContainmentUnknown
	}
	for _, entry := range unixEntries {
		if !entry.isListeningStream() {
			continue
		}
		if entry.Path == rec.CaptureSocketPath && entry.Inode != rec.CaptureInode {
			return true, nil
		}
		if entry.Path == rec.ControlSocketPath && entry.Inode != rec.ControlInode {
			return true, nil
		}
	}
	return false, nil
}

func (s *Supervisor) verifyListenersAbsent(rec GenerationRecord) (missingIdentities bool, err error) {
	if rec.CaptureInode == 0 || rec.ControlInode == 0 || rec.CaptureInode == rec.ControlInode {
		return true, ErrSupervisorContainmentUnknown
	}
	entries, err := s.inv.readUnixSockets()
	if err != nil {
		return false, ErrSupervisorContainmentUnknown
	}
	hasRecorded := false
	for _, entry := range entries {
		if entry.Inode == rec.CaptureInode || entry.Inode == rec.ControlInode {
			hasRecorded = true
			continue
		}
		if entry.isListeningStream() && (entry.Path == rec.CaptureSocketPath || entry.Path == rec.ControlSocketPath) {
			return true, ErrSupervisorContainmentUnknown
		}
	}
	if hasRecorded {
		return false, ErrSupervisorContainmentBlocked
	}
	return false, nil
}

// failStartupUnknown handles Proof 2c (zero or one listener identity recorded):
// reaps the child, preserves the attempt/ownership evidence record, does NOT
// call Retire on an unpublished ID, does NOT auto-retry, marks containment
// UNKNOWN, and blocks further publication until explicit recovery.
func (s *Supervisor) failStartupUnknown(ctx context.Context, owned *ownedGeneration) error {
	shutdownCtx, cancel := boundedTeardownContext(ctx, s.shutdownTimeout)
	defer cancel()

	_ = s.terminateAndReap(shutdownCtx, owned.handle)
	s.markUnknown(owned, true)
	return ErrSupervisorContainmentUnknown
}

// failStartupAfterBothInodes handles Proof 2b (both listener identities
// recorded before Publish failed): does NOT call Retire on an unpublished ID,
// terminates & reaps child, runs positive listener containment, removes attempt
// dir only after clean disappearance, or blocks replacement on retained inode.
func (s *Supervisor) failStartupAfterBothInodes(ctx context.Context, owned *ownedGeneration) error {
	shutdownCtx, cancel := boundedTeardownContext(ctx, s.shutdownTimeout)
	defer cancel()

	if err := s.terminateAndReap(shutdownCtx, owned.handle); err != nil {
		s.markBlocked(owned)
		return ErrSupervisorShutdownTimeout
	}
	if missing, err := s.verifyListenersAbsent(owned.record); err != nil {
		if errors.Is(err, ErrSupervisorContainmentUnknown) {
			s.markUnknown(owned, missing)
			return ErrSupervisorContainmentUnknown
		}
		s.markBlocked(owned)
		return ErrSupervisorContainmentBlocked
	}
	if err := s.cleanupOwnedAttempt(owned.record); err != nil {
		s.markBlocked(owned)
		return ErrSupervisorContainmentBlocked
	}
	return ErrSupervisorStartupFailed
}

func (s *Supervisor) terminateAndReap(ctx context.Context, handle *childHandle) error {
	if handle == nil {
		return nil
	}
	if handle.exited() {
		return nil
	}
	if handle.child.Terminate != nil {
		_ = handle.child.Terminate()
	}

	// Wait briefly for graceful exit, then escalate to Kill if available,
	// all within the single bounded shutdown context.
	grace := time.Duration(0)
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem > 0 {
			grace = rem / 2
		}
	}
	killed := false
	if grace > 0 && handle.child.Kill != nil {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-handle.exitCh:
			return nil
		case <-timer.C:
			killed = true
			_ = handle.child.Kill()
		case <-ctx.Done():
			_ = handle.child.Kill()
			return ErrSupervisorShutdownTimeout
		}
	} else if handle.child.Kill != nil && (handle.child.Terminate == nil || grace == 0) {
		killed = true
		_ = handle.child.Kill()
	}

	select {
	case <-handle.exitCh:
		return nil
	case <-ctx.Done():
		if !killed && handle.child.Kill != nil {
			_ = handle.child.Kill()
		}
		return ErrSupervisorShutdownTimeout
	}
}

func (s *Supervisor) detachActiveToBlocked(owned *ownedGeneration) {
	s.stateMu.Lock()
	if s.active == owned {
		s.active = nil
	}
	s.containment = ContainmentBlocked
	s.blocked = owned
	s.missingIdentities = false
	s.stateMu.Unlock()
}

func (s *Supervisor) detachActiveToUnknown(owned *ownedGeneration, missing bool) {
	s.stateMu.Lock()
	if s.active == owned {
		s.active = nil
	}
	s.containment = ContainmentUnknown
	s.blocked = owned
	s.missingIdentities = missing
	s.stateMu.Unlock()
}

func (s *Supervisor) markBlocked(owned *ownedGeneration) {
	s.stateMu.Lock()
	s.containment = ContainmentBlocked
	s.blocked = owned
	s.missingIdentities = false
	s.stateMu.Unlock()
}

func (s *Supervisor) markUnknown(owned *ownedGeneration, missing bool) {
	s.stateMu.Lock()
	s.containment = ContainmentUnknown
	s.blocked = owned
	s.missingIdentities = missing
	s.stateMu.Unlock()
}

func (s *Supervisor) cleanupOwnedAttempt(rec GenerationRecord) error {
	if s.onBeforeCleanupAttempt != nil {
		s.onBeforeCleanupAttempt(rec)
	}
	if err := s.cleanupAttemptDir(rec.AttemptDir); err != nil {
		return ErrSupervisorContainmentBlocked
	}
	return nil
}

// cleanupAttemptDir removes strictly a direct child attempt directory under
// s.rootDir and confirms its absence so delayed duplicate cleanup of gen-k can
// never disturb gen-(k+1) and failed removal never silently clears ownership.
func (s *Supervisor) cleanupAttemptDir(attemptDir string) error {
	if attemptDir == "" || !filepath.IsAbs(attemptDir) || filepath.Clean(attemptDir) != attemptDir {
		return ErrSupervisorInvalidConfig
	}
	if filepath.Dir(attemptDir) != s.rootDir {
		return ErrSupervisorInvalidConfig
	}
	base := filepath.Base(attemptDir)
	if !strings.HasPrefix(base, "attempt-") {
		return ErrSupervisorInvalidConfig
	}
	removeFn := s.removeAttemptDir
	if removeFn == nil {
		removeFn = os.RemoveAll
	}
	if err := removeFn(attemptDir); err != nil {
		return ErrSupervisorContainmentBlocked
	}
	if _, err := os.Lstat(attemptDir); err == nil || !os.IsNotExist(err) {
		return ErrSupervisorContainmentBlocked
	}
	return nil
}

func boundedContext(parent context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(parent, limit)
}

func boundedTeardownContext(parent context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	} else {
		parent = context.WithoutCancel(parent)
	}
	return context.WithTimeout(parent, limit)
}
