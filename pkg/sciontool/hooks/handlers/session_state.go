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

package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"
	"unicode"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/dirfd"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/telemetry"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"golang.org/x/sys/unix"
)

// SessionStateStore persists a TelemetryHandler's aggregator state between
// the short-lived `sciontool hook` processes of one agent.
type SessionStateStore interface {
	// Update loads the persisted state into agg, calls apply, and then
	// saves agg's state, or deletes it when apply reports that the session
	// ended. All of this happens under one lock. Update calls apply exactly
	// once, even when it returns an error, so the event is always counted
	// in memory. The one exception: when the persisted state marks the
	// event's session as already closed and reported (see
	// FileSessionState.CloseOpenSession), apply is not called and Update
	// returns nil, so the event can neither reopen nor report that session.
	//
	// apply returns the finalized summary and true when the event ended
	// the session. A store that keeps the summary as a pending report
	// (FileSessionState does) expects the caller to report it and then
	// confirm the attempt (see CompleteReport), unless Update returns
	// ErrSessionReportHeld: then the store sends it later.
	Update(agg *telemetry.Aggregator, event *hooks.Event, apply func() (summary telemetry.SessionSummary, ended bool)) error
}

const (
	// SessionStateFileName is the session metrics state file, kept in the
	// agent's ~/.scion directory next to the Hub token.
	SessionStateFileName = "session-metrics.json"

	// sessionStateVersion is the state file's format version. A file with
	// any other version is discarded.
	sessionStateVersion = 1

	// sessionStateMaxBytes bounds the read of the state file. Real state is
	// a few hundred bytes plus one entry per distinct tool name.
	sessionStateMaxBytes = 1 << 20

	// sessionStateLockTimeout bounds the wait for another hook process to
	// release the lock, so a stuck process cannot hang the harness's hooks.
	sessionStateLockTimeout = 2 * time.Second
	sessionStateLockPoll    = 10 * time.Millisecond
)

// sessionStateFile is the on-disk form of the state. The JSON names of its
// exported fields are the known top-level keys (sessionStateKnownKeys is
// derived from the tags); every other top-level key is kept in extra.
type sessionStateFile struct {
	Version    int                       `json:"version"`
	Aggregator telemetry.AggregatorState `json:"aggregator"`

	// Closed marks a tombstone: the session in Aggregator (only its ID and
	// start time are kept) was finalized and reported by the init daemon
	// at shutdown, because its session-end was never handled. Hook events
	// for that session that arrive afterwards are ignored, so a hook still
	// running during the shutdown (the harness can outlive the backstop)
	// cannot reopen or report it a second time. The init daemon removes a
	// leftover tombstone at its next start (ClearSessionTombstone).
	Closed bool `json:"closed,omitempty"`

	// Pending holds finalized session summaries whose send has not been
	// confirmed yet (see session_state_pending.go). It is kept across
	// every rewrite of the file.
	Pending []pendingReport `json:"pending,omitempty"`

	// extra holds the top-level keys this version does not know, as read,
	// so that every rewrite of the file keeps them (see encodeSessionState).
	// A newer tool may add a field that an older tool, still running in
	// the same container, would otherwise drop on its next write.
	extra map[string]json.RawMessage
}

// sessionStateKnownKeys are the JSON names of sessionStateFile's exported
// fields. Any other top-level key is kept in extra. It is derived from the
// struct, so a field added later is known without a second list to update.
var sessionStateKnownKeys = jsonFieldNames(reflect.TypeOf(sessionStateFile{}))

// jsonFieldNames returns the top-level JSON names that encoding/json uses
// for struct type t: for each exported field, the tag's name before the
// first comma, or the field name when the tag gives none. Fields tagged
// "-" are skipped, as are unexported ones.
//
// It panics where its answer could differ from encoding/json's, or where
// the names would be ambiguous, so a field added to sessionStateFile that
// hits one of these fails at package init (and so in every test) rather
// than quietly misclassifying keys:
//   - an embedded field, whose fields encoding/json promotes;
//   - a tag name encoding/json rejects (see isValidJSONTagName), for which
//     it would use the field name instead;
//   - two fields with the same name, or names equal under case folding
//     (strings.EqualFold), which encoding/json resolves by its own rules.
func jsonFieldNames(t reflect.Type) []string {
	var names []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.Anonymous {
			panic(fmt.Sprintf("jsonFieldNames: embedded field %s in %s is not supported", f.Name, t))
		}
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name != "" && !isValidJSONTagName(name) {
			panic(fmt.Sprintf("jsonFieldNames: field %s in %s has a json tag name %q that encoding/json rejects", f.Name, t, name))
		}
		if name == "" {
			name = f.Name
		}
		for _, prev := range names {
			if strings.EqualFold(prev, name) {
				panic(fmt.Sprintf("jsonFieldNames: field %s in %s has json name %q, which duplicates %q", f.Name, t, name, prev))
			}
		}
		names = append(names, name)
	}
	return names
}

// isValidJSONTagName is a copy of encoding/json's isValidTag: the tag names
// it accepts. Backslash and quote characters are reserved, but any other
// punctuation is allowed.
func isValidJSONTagName(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		switch {
		case strings.ContainsRune("!#$%&()*+-./:;<=>?@[]^_{|}~ ", c):
		case !unicode.IsLetter(c) && !unicode.IsDigit(c):
			return false
		}
	}
	return true
}

// isKnownSessionStateKey reports whether k names one of sessionStateFile's
// exported fields. It uses the same case folding as encoding/json's field
// matching (strings.EqualFold, so "Pending", and even "cloſed" with a long
// s, match): such a key is decoded into the known field, so it must not also
// be kept in extra, or it would bring the field's old value back after the
// field is cleared.
func isKnownSessionStateKey(k string) bool {
	for _, known := range sessionStateKnownKeys {
		if strings.EqualFold(k, known) {
			return true
		}
	}
	return false
}

// FileSessionState is a SessionStateStore backed by a JSON file. A sibling
// ".lock" file serializes concurrent hook processes with flock, and writes
// go through a temp file and rename so a crash never leaves a partial file.
type FileSessionState struct {
	Path string

	// lockTimeout overrides sessionStateLockTimeout when positive. It is a
	// test seam: production code always uses the default.
	lockTimeout time.Duration

	// HoldReports makes Update keep the report of a session it ends as a
	// held report, for the init daemon to send once late native usage has
	// been added to it (see "Held reports" in session_state_pending.go),
	// and return ErrSessionReportHeld. Set it only for a harness whose
	// usage source is native and when the init daemon reports to the Hub.
	HoldReports bool
}

// NewFileSessionState returns a store for the state file under the given
// home directory.
func NewFileSessionState(home string) *FileSessionState {
	return &FileSessionState{Path: filepath.Join(home, ".scion", SessionStateFileName)}
}

// ErrSessionStateUnavailable reports that Update could not take the lock,
// so the persisted state was neither loaded nor saved. The event was applied
// to the in-memory aggregator only, which therefore does not hold the
// session's counts; a summary finalized from it must not be reported.
var ErrSessionStateUnavailable = errors.New("session metrics state unavailable")

// ErrSessionReportHeld reports that Update ended the session and kept its
// report as a held report (FileSessionState.HoldReports). It is not a
// failure: the caller must neither send the summary nor complete it, because
// the init daemon or a later hook process sends it once it is due.
var ErrSessionReportHeld = errors.New("session report held for late native usage")

// Update implements SessionStateStore.
//
// Persisted state belongs to one harness session. If the event carries a
// session ID and the persisted state has a different one, the persisted
// session is over without having been reported (its session-end was never
// delivered, e.g. the harness was killed), so its state is discarded rather
// than merged into the new session. This holds for every event, not only
// session-start, because the new session's session-start may itself have
// been missed.
//
// When apply ends the session, the session's state is replaced, in the same
// atomic write, by a pending report of the summary claimed by this process.
// The caller reports the summary and then calls CompleteReport; if it dies
// in between, a later hook process or the init daemon sends the report (see
// session_state_pending.go). With HoldReports, the pending report is held
// instead, and Update returns ErrSessionReportHeld.
func (s *FileSessionState) Update(agg *telemetry.Aggregator, event *hooks.Event, apply func() (telemetry.SessionSummary, bool)) error {
	unlock, err := s.lock()
	if err != nil {
		apply()
		return fmt.Errorf("%w: event counted in memory only: %v", ErrSessionStateUnavailable, err)
	}
	defer unlock()

	file, ok := s.load()
	if ok {
		st := file.Aggregator
		if file.Closed {
			if closedSessionOwnsEvent(st.SessionID, event) {
				log.Info("Session metrics: ignoring %s event for session %s, already reported at shutdown",
					event.Name, st.SessionID)
				return nil
			}
			// A new session: the tombstone has done its job.
			st = telemetry.AggregatorState{}
		}
		if st.SessionID != "" && event.Data.SessionID != "" && st.SessionID != event.Data.SessionID {
			log.Info("Session metrics: %s event for session %s discards the unreported state of session %s",
				event.Name, event.Data.SessionID, st.SessionID)
			agg.RestoreState(telemetry.AggregatorState{})
		} else {
			agg.RestoreState(st)
		}
	}

	// Whatever the file held besides the session (pending reports and
	// unknown keys) is kept.
	next := sessionStateFile{Pending: file.Pending, extra: file.extra}
	summary, ended := apply()
	if !ended {
		next.Aggregator = agg.State()
		return s.save(next)
	}
	next.addPending(summary)
	if s.HoldReports {
		next.holdNewest()
	}
	if err := s.save(next); err != nil {
		// Without the pending report the summary is reported once, by this
		// process, as before; the open state must still go, or the init
		// daemon would report the session a second time at shutdown.
		if rerr := s.removeStateFile(); rerr != nil {
			return fmt.Errorf("saving pending report: %v; removing %s: %w", err, s.Path, rerr)
		}
		return fmt.Errorf("saving pending report, reporting without it: %w", err)
	}
	if s.HoldReports {
		return ErrSessionReportHeld
	}
	return nil
}

// closedSessionOwnsEvent reports whether event belongs to the session that a
// tombstone closed. A session-start always begins a new session. Any other
// event belongs to the closed session unless it carries a different session
// ID. An event without an ID belongs to it, including when the tombstone's
// ID is a fallback (telemetry.FallbackSessionID). Tombstones do not survive a restart (init
// clears them before the harness starts), so a resumed session that reuses
// the ID is counted again.
func closedSessionOwnsEvent(closedID string, event *hooks.Event) bool {
	if event.Name == hooks.EventSessionStart {
		return false
	}
	return event.Data.SessionID == "" || event.Data.SessionID == closedID
}

// lockWait returns how long lock waits for another holder to release it.
func (s *FileSessionState) lockWait() time.Duration {
	if s.lockTimeout > 0 {
		return s.lockTimeout
	}
	return sessionStateLockTimeout
}

func (s *FileSessionState) stateDirOptions() scionfs.Options {
	return scionfs.Options{
		Policy:       scionfs.PolicyPrivateState,
		MaxReadBytes: sessionStateMaxBytes,
		Protection:   privatefs.Private,
	}
}

func (s *FileSessionState) openStateDir(create bool) (*scionfs.Dir, string, error) {
	dirPath := filepath.Dir(s.Path)
	leaf := filepath.Base(s.Path)
	opts := s.stateDirOptions()
	if create {
		dir, err := scionfs.OpenCreate(filepath.Dir(dirPath), filepath.Base(dirPath), 0o700, opts)
		if err != nil {
			return nil, "", err
		}
		return dir, leaf, nil
	}
	dir, err := scionfs.Open(dirPath, opts)
	if err != nil {
		return nil, "", err
	}
	return dir, leaf, nil
}

func (s *FileSessionState) removeStateFile() error {
	dir, leaf, err := s.openStateDir(false)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = dir.Close() }()
	if err := dir.Remove(leaf); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// lock takes the exclusive lock, waiting up to lockWait.
func (s *FileSessionState) lock() (func(), error) {
	dir, leaf, err := s.openStateDir(true)
	if err != nil {
		return nil, fmt.Errorf("creating state directory: %w", err)
	}
	_ = dir.Close()

	dirFD, err := unix.Open(filepath.Dir(s.Path), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("opening state directory: %w", refusedIfLoop(err))
	}
	f, err := dirfd.OpenAt(dirFD, leaf+".lock", unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0o600)
	_ = unix.Close(dirFD)
	if err != nil {
		return nil, fmt.Errorf("opening lock file: %w", refusedIfLoop(err))
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat lock file: %w", err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %s is not a single-link regular file", ErrSessionStateRefused, leaf+".lock")
	}
	return flockWait(f, s.lockWait())
}

// flockWait takes an exclusive flock on f, polling for up to wait. On
// success it returns a func that releases the lock and closes f; on failure
// f is already closed.
func flockWait(f *os.File, wait time.Duration) (func(), error) {
	deadline := time.Now().Add(wait)
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			_ = f.Close()
			return nil, fmt.Errorf("locking %s: %w", f.Name(), err)
		}
		if time.Now().After(deadline) {
			_ = f.Close()
			return nil, fmt.Errorf("timed out after %s waiting for lock %s", wait, f.Name())
		}
		time.Sleep(sessionStateLockPoll)
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}, nil
}

// load reads the persisted state. A missing file yields ok=false silently;
// an unreadable, oversized, corrupt or wrong-version file is logged and also
// yields ok=false, so the caller starts fresh.
func (s *FileSessionState) load() (file sessionStateFile, ok bool) {
	dir, leaf, err := s.openStateDir(false)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Error("Session metrics: cannot open state dir for %s, starting fresh: %v", s.Path, err)
		}
		return sessionStateFile{}, false
	}
	defer func() { _ = dir.Close() }()

	data, err := dir.ReadFile(leaf)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Error("Session metrics: cannot read %s, starting fresh: %v", s.Path, err)
		}
		return sessionStateFile{}, false
	}
	file, err = decodeSessionState(data)
	if err != nil {
		log.Error("Session metrics: %s %v, starting fresh", s.Path, err)
		return sessionStateFile{}, false
	}
	return file, true
}

// decodeSessionState parses a state file read with a limit of
// sessionStateMaxBytes+1 bytes. Its errors read as a predicate of the file
// ("is corrupt: ...").
func decodeSessionState(data []byte) (sessionStateFile, error) {
	if len(data) > sessionStateMaxBytes {
		return sessionStateFile{}, fmt.Errorf("is larger than %d bytes", sessionStateMaxBytes)
	}
	var file sessionStateFile
	if err := json.Unmarshal(data, &file); err != nil {
		return sessionStateFile{}, fmt.Errorf("is corrupt: %v", err)
	}
	if file.Version != sessionStateVersion {
		return sessionStateFile{}, fmt.Errorf("has version %d, want %d", file.Version, sessionStateVersion)
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		return sessionStateFile{}, fmt.Errorf("is corrupt: %v", err)
	}
	for k, v := range all {
		if isKnownSessionStateKey(k) {
			continue
		}
		if file.extra == nil {
			file.extra = make(map[string]json.RawMessage)
		}
		file.extra[k] = v
	}
	return file, nil
}

// encodeSessionState encodes file at the current version, with the unknown
// top-level keys it was read with merged back in. A known field always wins
// over an unknown key of the same name. Without unknown keys the result is
// exactly the struct's encoding. Both writers (save and
// writeStateFileInPlace) encode through it.
//
// With unknown keys, the top-level object is re-encoded without HTML
// escaping, so an unknown value comes back as it was read (apart from
// whitespace) rather than growing six bytes per <, > or &, which could push
// a file near sessionStateMaxBytes over the limit. Known fields were
// already encoded, with escaping, by the struct encoding.
func encodeSessionState(file sessionStateFile) ([]byte, error) {
	file.Version = sessionStateVersion
	data, err := json.Marshal(file)
	if err != nil || len(file.extra) == 0 {
		return data, err
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, err
	}
	for k, v := range file.extra {
		if isKnownSessionStateKey(k) {
			continue
		}
		if _, ok := all[k]; !ok {
			all[k] = v
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(all); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// save writes file to a 0600 temp file in the same directory and renames it
// over the state file via scionfs.WriteFileAtomic.
func (s *FileSessionState) save(file sessionStateFile) error {
	data, err := encodeSessionState(file)
	if err != nil {
		return fmt.Errorf("encoding state: %w", err)
	}
	dir, leaf, err := s.openStateDir(true)
	if err != nil {
		return fmt.Errorf("opening state dir: %w", err)
	}
	defer func() { _ = dir.Close() }()

	if err := dir.WriteFileAtomic(leaf, data, 0o600); err != nil {
		return fmt.Errorf("replacing %s: %w", s.Path, err)
	}
	return nil
}
