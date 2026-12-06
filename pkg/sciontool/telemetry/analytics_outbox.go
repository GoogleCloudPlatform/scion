/*
Copyright 2026 The Scion Authors.
*/

package telemetry

// analytics_outbox.go is the durable accepted-observation ledger for
// agent.usage analytics events (WP2 design note
// telemetry/design/wp2-design.md, sections 2 and 4). It is the dedicated
// analytics path: producers (the native UsageDeriver in the pipeline
// process, and short-lived hook processes) append final event bytes here,
// and the pipeline's drainer finalizes and ships them to Cloud Logging. It
// never touches the OTLP receiver, the UsageDeriver or the agent log.
//
// Layout of the outbox directory:
//
//	lock            flock target serializing every mutation
//	epoch           random ID, created once with the outbox
//	seq             last assigned producer_seq
//	hub_id          pinned hub ID (written once, never overwritten)
//	overflow        persisted count of events refused because the outbox was full
//	staging.jsonl   appended by producers; lines may lack hub_id
//	finalizing-N.jsonl  staging rotated by finalize, being streamed to ready
//	intent.corrupt-*    unreadable intents, kept for inspection
//	dead_letters    persisted count of dead-lettered lines
//	sync_uncertain, commit_deferred  one byte per append that needed recovery
//	ready-N.jsonl   final bytes written by finalize; never modified
//	cursor          "N offset" of the next ready line to send
//	index/<hash>    persisted occurrence count for one source identity
//
//	intent          the in-flight append (see below)
//	append_failed   one byte per event lost to a lock timeout or I/O error
//	oversize        persisted count of events refused for exceeding the line cap
//	dead_letter.jsonl  lines Cloud Logging rejected permanently (kept, counted)
//	quarantine-N.jsonl  a ready file whose tail was found truncated; kept
//	                    byte-for-byte for explicit recovery, never sent
//	relocated/<hub_id>/  parked pending files (staging, finalizing, ready,
//	                cursor, hub_id, event_count) from prior hubs after a
//	                confirmed hub relocation; delivered only on relink to <hub_id>
//	relocate_intent crash-recovery WAL for atomic parking and re-pinning
//	relocated_undelivered  persisted count of events parked under relocated/
//	hub_mismatch    persisted count of confirmed relocations
//	relocated_refused  persisted count of appends refused while legacy relocated
//	relocation_history.jsonl  append-only operator recovery record (written
//	                by the documented recovery procedure, not by this code)
//
// Crash semantics per append (all under the lock): (1) write intent
// {event_id, seq, index entry}; (2) append and fsync the event line;
// (3) persist seq and the index entry; (4) remove intent. Every locked
// mutation first recovers a leftover intent: if the staging file's last
// complete line is the intent's event, steps 3-4 are completed; otherwise
// the event never became durable and the intent is discarded, so a source
// retry is accepted as a first sighting again. The index therefore never
// claims an event that is not durable, and a durable event is never missing
// from the index.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// Outbox bounds (design section 2).
const (
	analyticsOutboxMaxPending = 64 << 20
	analyticsIndexTTL         = 24 * time.Hour
	analyticsIndexMaxEntries  = 100_000
	analyticsLockWait         = 2 * time.Second
	// analyticsMaxLineBytes caps one event line well below Cloud Logging's
	// per-entry limit (256 KB), so a line can never be rejected for size.
	analyticsMaxLineBytes = 64 << 10
)

// analyticsTmpSweepAge: leftover .ready.tmp-* files older than this are
// removed at finalize (a commit never takes this long).
const analyticsTmpSweepAge = time.Hour

// AnalyticsOutboxDirName is the GCP analytics outbox directory under the agent
// home's .scion directory.
const AnalyticsOutboxDirName = "analytics-outbox"

// HubAnalyticsOutboxDirName is the sibling outbox directory under the agent
// home's .scion directory used by the Scion Hub usage ingest sink. Keeping a
// separate WAL directory per sink isolates caps, cursors, dead-letter files,
// and health counters during dual-run.
const HubAnalyticsOutboxDirName = "analytics-outbox-hub"

// hubOutboxActiveMarker is a small marker file inside the Hub outbox directory
// written while the Hub usage sink is active and removed on 404 revocation or
// when a run starts with a negative capability probe. Short-lived hook
// subprocesses stat this marker to discover whether to tee events to the Hub
// outbox without relying on a frozen process environment.
const hubOutboxActiveMarker = "active"

// AnalyticsOutboxDirFor returns the GCP outbox directory for the AGENT home
// (<home>/.scion/analytics-outbox), or "" if home is empty. Both producers
// must pass the agent home: sciontool init (which runs as root with
// HOME=/root) passes its resolved agent home, and hook processes (which run
// as the agent user) pass $HOME -- the same pair that already locates
// agent-info.json.
func AnalyticsOutboxDirFor(home string) string {
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".scion", AnalyticsOutboxDirName)
}

// HubAnalyticsOutboxDirFor returns the Hub usage outbox directory for the
// AGENT home (<home>/.scion/analytics-outbox-hub), or "" if home is empty.
func HubAnalyticsOutboxDirFor(home string) string {
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".scion", HubAnalyticsOutboxDirName)
}

// IsHubOutboxActive reports whether the Hub usage outbox for home is currently
// marked active on disk.
func IsHubOutboxActive(home string) bool {
	return isHubOutboxActiveDir(HubAnalyticsOutboxDirFor(home))
}

const hubOutboxSuppressMarker = "suppress.hub"

func isHubOutboxActiveDir(hubDir string) bool {
	if hubDir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(hubDir, hubOutboxActiveMarker))
	return err == nil
}

func isHubOutboxSuppressDir(hubDir string) bool {
	if hubDir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(hubDir, hubOutboxSuppressMarker))
	return err == nil
}

// ClearHubOutboxActive removes the Hub outbox active and suppression markers
// in hubDir if present, without creating hubDir.
func ClearHubOutboxActive(hubDir string) {
	if hubDir == "" {
		return
	}
	removed := false
	if err := os.Remove(filepath.Join(hubDir, hubOutboxActiveMarker)); err == nil {
		removed = true
	}
	if err := os.Remove(filepath.Join(hubDir, hubOutboxSuppressMarker)); err == nil {
		removed = true
	}
	if removed {
		_ = syncDir(hubDir)
	}
}

func (o *AnalyticsOutbox) setHubSuppress(suppress bool) {
	if o == nil {
		return
	}
	if suppress {
		_ = o.writeFileAtomic(hubOutboxSuppressMarker, []byte("1\n"))
		return
	}
	if err := os.Remove(filepath.Join(o.dir, hubOutboxSuppressMarker)); err == nil {
		_ = syncDir(o.dir)
	}
}

func (o *AnalyticsOutbox) markHubActive() {
	if o == nil {
		return
	}
	_ = o.writeFileAtomic(hubOutboxActiveMarker, []byte("1\n"))
}

func (o *AnalyticsOutbox) clearHubActive() {
	if o == nil {
		return
	}
	ClearHubOutboxActive(o.dir)
}

// OutboxOwner is the agent user that must own every outbox file. When the
// creating process runs as root (sciontool init), each created directory
// and file is chowned to it so agent-user hook processes can lock and
// append.
type OutboxOwner struct{ UID, GID int }

// AppendOutcome is what AppendUsage did with an event.
type AppendOutcome int

const (
	// AppendWritten means the event line is durable in staging.
	AppendWritten AppendOutcome = iota
	// AppendCertainDuplicate means a verified request ID was already
	// recorded; nothing was written.
	AppendCertainDuplicate
	// AppendOverflow means the outbox was full; the event was refused and
	// its producer_seq was consumed, leaving a visible gap.
	AppendOverflow
	// AppendOversize means the event line exceeded analyticsMaxLineBytes;
	// it was refused like an overflow (seq consumed, persisted count).
	AppendOversize
	// AppendRefusedRelocated means the outbox recorded a hub ID mismatch
	// (the home now runs under a different hub than the pinned one): new
	// observations are refused rather than attributed to the old hub (seq
	// consumed, persisted relocated_refused count). Lines already appended
	// keep their bytes and still finalize and drain with the pinned hub.
	AppendRefusedRelocated
	// AppendDisabled means the analytics producer is nil, detached, or has no
	// active outbox sink; when err == nil, nothing was written and no
	// producer_seq was consumed. UsageAnalytics.record also returns
	// AppendDisabled as the default outcome alongside a non-nil build/open
	// error (callers check err != nil first).
	AppendDisabled
)

// ErrAnalyticsOutboxRelocated is returned by finalize once the outbox has
// recorded a hub ID mismatch: provisional lines stay held, never finalized
// under the old pin.
var ErrAnalyticsOutboxRelocated = errors.New("analytics outbox: relocated to a different hub; provisional lines held")

// ErrAnalyticsHubNotVerified is returned by finalize when verifiedHub is
// empty or is not the pinned hub ID.
var ErrAnalyticsHubNotVerified = errors.New("analytics outbox: hub ID not verified by this process")

// ErrAnalyticsOutboxLocked is returned when the outbox lock could not be
// taken within analyticsLockWait.
var ErrAnalyticsOutboxLocked = errors.New("analytics outbox: lock wait timed out")

// AnalyticsOutboxStats are the outbox's fixed-cardinality counters, for WP3
// diagnostics. PendingBytes, RetainedBytes, OldestPendingAge, HeldIntent,
// Relocated and the Persisted* fields are read from disk (shared by all
// processes and kept across restarts; scoped per outbox directory, i.e.
// per producer_epoch); the rest are per process.
type AnalyticsOutboxStats struct {
	Appended, CertainDuplicates, Overflow, AppendFailed int64
	Finalized, Delivered, SendFailures, Torn            int64
	// InvalidLines counts complete lines the current build rejected
	// (dead-lettered); Torn counts only fragments without a newline.
	InvalidLines                                       int64
	HubIDMismatch, Conflicts, Quarantined, DeadLetters int64
	// RelocatedRefused counts this process's appends refused because
	// relocated; CommitLinkFallbacks counts ready commits that used the
	// locked rename fallback because hard links failed; FinalizeFailures
	// counts drainer finalize attempts (rotation or commit) that failed
	// unexpectedly (not "not verified" or "relocated").
	RelocatedRefused, CommitLinkFallbacks, FinalizeFailures int64
	SyncUncertain, CorruptIntents, Unresolved               int64
	CommitDeferred                                          int64
	PersistedSyncUncertain, PersistedCommitDeferred         int64
	// HeldIntent is true while an unresolved append holds the outbox.
	HeldIntent                                  bool
	PersistedOverflow, PersistedOversize        int64
	PersistedAppendFailed, PersistedDeadLetters int64
	// PersistedHubMismatch and PersistedRelocatedRefused are the durable
	// hub ID mismatch and refused-append counts; Relocated is true when a
	// legacy sticky relocated marker file is present.
	// PersistedRelocatedUndelivered is the durable count of events currently
	// parked under relocated/<hub>/; RelocatedHubCount is the number of
	// distinct parked hub directories with undelivered events.
	PersistedHubMismatch, PersistedRelocatedRefused int64
	PersistedRelocatedUndelivered                   int64
	RelocatedHubCount                               int64
	Relocated                                       bool
	PendingBytes, RetainedBytes                     int64
	OldestPendingAge                                time.Duration
}

// AnalyticsOutbox is a handle on one outbox directory. It is safe for use
// by one goroutine for finalize/Drain and any number of goroutines and
// processes for AppendUsage.
//
// Hostile-home contract: AnalyticsOutbox path-based operations assume they run
// inside the agent container's own mount namespace. Host-side Runtime Broker
// harvest MUST use DrainOutboxOnce, which pins <home> -> .scion ->
// analytics-outbox-hub with openat(O_DIRECTORY|O_NOFOLLOW), validates file
// ownership and link count, and never follows symlinks or appends to host
// dead-letter files.
type AnalyticsOutbox struct {
	dir        string
	maxPending int64
	indexTTL   time.Duration
	indexMax   int
	now        func() time.Time

	appended, certainDup, overflow, appendFailed atomic.Int64
	finalized, delivered, sendFailures, torn     atomic.Int64
	hubIDMismatch, conflicts, quarantined        atomic.Int64
	relocatedRefused                             atomic.Int64
	commitLinkFallbacks, finalizeFailures        atomic.Int64

	// link creates a ready file from its synced temp file without
	// replacing (os.Link; a test seam). sweepAge is how old a leftover
	// .ready.tmp-* must be before finalize removes it.
	link     func(oldname, newname string) error
	sweepAge time.Duration

	// owner, when set and the process runs as root, receives ownership of
	// every created file and directory.
	owner   *OutboxOwner
	geteuid func() int
	chown   func(path string, uid, gid int) error

	deadLetters, syncUncertain, corruptIntents, unresolved, commitDeferred atomic.Int64
	invalidLines                                                           atomic.Int64

	// lockWait overrides analyticsLockWait, lockTimer overrides time.NewTimer
	// for the lock deadline, and lockAcquiredHook runs in the lock goroutine
	// right after the flock is acquired (test seams).
	lockWait          time.Duration
	lockTimer         func(time.Duration) (<-chan time.Time, func())
	lockAcquiredHook  func()
	lockDeliveredHook func() // after the handoff to the caller, before the send
	lockTimeoutHook   func() // when the wait times out, before the handoff check

	// expireBatch is ExpireIndex's per-lock batch size and beforeExpireBatch
	// runs before each batch (test seams).
	expireBatch       int
	beforeExpireBatch func()

	// fsyncFile and fsyncDir are the file and directory sync calls (test
	// seams for sync faults).
	fsyncFile func(*os.File) error
	fsyncDir  func(dir string) error

	// openFile opens a ready file for Drain (test seam for read faults).
	openFile func(name string) (readyFile, error)
	// truncateHook, when set, replaces the truncate step (tests).
	truncateHook func() error
	// crashAt, when set, makes appendUsage stop right after the named step
	// ("intent" or "line") without cleaning up, simulating a crash (tests).
	crashAt string
	// relocateCrashAt, when set, makes relocateToHubLocked stop right after
	// the named step ("intent", "after_first_file", "after_move",
	// "after_repin", "after_count") without cleaning up, simulating a crash
	// mid-park (tests).
	relocateCrashAt string
	// parkedMergeHook, when set, is called before merging each classified
	// parked-unit file into the parent outbox (test seam for failure injection).
	parkedMergeHook func(name string) error
	// renameFile replaces os.Rename when moving files into a parked unit (test seam).
	renameFile func(oldpath, newpath string) error
}

// readyFile is what Drain reads a ready file through.
type readyFile interface {
	io.ReadSeekCloser
}

// ErrAnalyticsOutboxHeld means an in-flight append's line is visible in
// staging but could not be made durable (staging sync keeps failing). The
// intent is kept and appends and finalization are held until a later
// operation can sync and commit it (or finds the line gone): an uncertain
// event is never claimed durable, and nothing ships behind it.
var ErrAnalyticsOutboxHeld = errors.New("analytics outbox: held on an unresolved append (staging sync failing)")

// errAppendUnresolved wraps ErrAnalyticsOutboxHeld for the append whose own
// line is the unresolved one (counted as unresolved, not as lost).
var errAppendUnresolved = fmt.Errorf("this append is unresolved: %w", ErrAnalyticsOutboxHeld)

// errSimulatedCrash is returned by appendUsage at a crashAt step (tests).
var errSimulatedCrash = errors.New("analytics outbox: simulated crash")

// OpenAnalyticsOutbox opens (creating if needed) the outbox at dir, owned by
// the current user.
func OpenAnalyticsOutbox(dir string) (*AnalyticsOutbox, error) {
	return OpenAnalyticsOutboxOwned(dir, nil)
}

// OpenAnalyticsOutboxOwned opens (creating if needed) the outbox at dir.
// When owner is set and the process runs as root, everything the outbox
// creates is chowned to owner.
func OpenAnalyticsOutboxOwned(dir string, owner *OutboxOwner) (*AnalyticsOutbox, error) {
	o := newOutboxHandle(dir, owner)
	if err := o.open(false); err != nil {
		return nil, err
	}
	return o, nil
}

// openAnalyticsOutboxTolerant is OpenAnalyticsOutboxOwned for the
// long-lived pipeline: a lock timeout on an already-initialized outbox
// (epoch present) is tolerated, deferring intent recovery to the first
// locked operation, instead of disabling analytics for the process's life.
func openAnalyticsOutboxTolerant(dir string, owner *OutboxOwner) (*AnalyticsOutbox, error) {
	o := newOutboxHandle(dir, owner)
	if err := o.open(true); err != nil {
		return nil, err
	}
	return o, nil
}

// outboxGeteuid and outboxChown are the process euid and chown used by new
// outbox handles (test seams for the root-init ownership path).
var (
	outboxGeteuid = os.Geteuid
	outboxChown   = os.Lchown
)

func newOutboxHandle(dir string, owner *OutboxOwner) *AnalyticsOutbox {
	return &AnalyticsOutbox{
		dir:        dir,
		maxPending: analyticsOutboxMaxPending,
		indexTTL:   analyticsIndexTTL,
		indexMax:   analyticsIndexMaxEntries,
		now:        time.Now,
		link:       os.Link,
		sweepAge:   analyticsTmpSweepAge,
		owner:      owner,
		geteuid:    outboxGeteuid,
		chown:      outboxChown,
		openFile:   func(name string) (readyFile, error) { return os.Open(name) },
		fsyncFile:  func(f *os.File) error { return f.Sync() },
		fsyncDir:   syncDir,
	}
}

func (o *AnalyticsOutbox) open(tolerateLocked bool) error {
	if o.dir == "" {
		return errors.New("analytics outbox: empty directory")
	}
	// The agent home normally exists; create it (unchowned) only if a test
	// or unusual layout lacks it. Then create the home's .scion, the
	// outbox and its index one level at a time so each new one is chowned.
	if err := os.MkdirAll(filepath.Dir(filepath.Dir(o.dir)), 0o755); err != nil {
		return fmt.Errorf("analytics outbox: %w", err)
	}
	for _, d := range []string{filepath.Dir(o.dir), o.dir, o.indexDir()} {
		if err := o.mkdir(d); err != nil {
			return err
		}
	}
	unlock, err := o.lock()
	if err != nil {
		if tolerateLocked && errors.Is(err, ErrAnalyticsOutboxLocked) {
			if e, rerr := o.readTrimmed("epoch"); rerr == nil && e != "" {
				return nil
			}
		}
		return err
	}
	defer unlock()
	if _, err := os.Stat(o.path("epoch")); errors.Is(err, os.ErrNotExist) {
		if err := o.writeFileAtomic("epoch", []byte(telemetrycontract.NewEventID())); err != nil {
			if !tolerateLocked {
				o.consumeSeqDuringHold() // a lazy producer's observation is lost with the lock held
			}
			return err
		}
	}
	// A held outbox still opens (hooks need a handle to count failures);
	// mutating operations stay blocked until the intent resolves.
	if err := o.recoverIntentLocked(); err != nil && !errors.Is(err, ErrAnalyticsOutboxHeld) {
		// The open fails; a lazy producer then loses its observation with
		// the lock held, so consume a seq for it (a visible gap). The
		// pipeline's open (tolerateLocked) has no observation in flight.
		if !tolerateLocked {
			o.consumeSeqDuringHold()
		}
		return err
	}
	if err := o.recoverRelocateIntentLocked(); err != nil {
		if !tolerateLocked {
			o.consumeSeqDuringHold()
		}
		return err
	}
	return nil
}

// mkdir creates d (whose parent must exist) if missing, chowns it, and
// syncs the parent directory.
func (o *AnalyticsOutbox) mkdir(d string) error {
	if _, err := os.Stat(d); err == nil {
		return nil
	}
	if err := os.Mkdir(d, 0o700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil // another process created it (and owns it)
		}
		return fmt.Errorf("analytics outbox: %w", err)
	}
	if err := o.own(d); err != nil {
		_ = os.Remove(d) // retried, and re-chowned, by the next open
		return err
	}
	return syncDir(filepath.Dir(d))
}

// openCreateOwned opens path with flags, creating it (mode 0600) if it
// does not exist. A file this call creates (O_EXCL, so creation is known
// exactly) is chowned to the owner before anything is written; if that
// chown fails the new file is removed again, so a later attempt re-creates
// and re-chowns it instead of finding a root-owned file it skips.
func (o *AnalyticsOutbox) openCreateOwned(path string, flags int) (f *os.File, created bool, err error) {
	f, err = os.OpenFile(path, flags|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		if oerr := o.own(path); oerr != nil {
			_ = f.Close()
			_ = os.Remove(path)
			return nil, false, oerr
		}
		return f, true, nil
	}
	if !errors.Is(err, os.ErrExist) {
		return nil, false, fmt.Errorf("analytics outbox: %w", err)
	}
	f, err = os.OpenFile(path, flags, 0)
	if err != nil {
		return nil, false, fmt.Errorf("analytics outbox: %w", err)
	}
	return f, false, nil
}

// own chowns a path this process created to the outbox owner, when one is
// set and the process runs as root.
func (o *AnalyticsOutbox) own(path string) error {
	if o.owner == nil || o.geteuid() != 0 || o.owner.UID <= 0 {
		return nil
	}
	if err := o.chown(path, o.owner.UID, o.owner.GID); err != nil {
		return fmt.Errorf("analytics outbox: chown %s: %w", path, err)
	}
	return nil
}

// errNilOutbox is returned by mutating methods on a nil outbox (a producer
// whose outbox could not be opened has none).
var errNilOutbox = errors.New("analytics outbox: not open")

// Dir returns the outbox directory ("" on a nil outbox).
func (o *AnalyticsOutbox) Dir() string {
	if o == nil {
		return ""
	}
	return o.dir
}

func (o *AnalyticsOutbox) path(name string) string { return filepath.Join(o.dir, name) }
func (o *AnalyticsOutbox) indexDir() string        { return filepath.Join(o.dir, "index") }

// AppendUsage assigns the event's ledger fields -- source_occurrence,
// identity_ambiguous, event_id, producer_epoch, producer_seq and (when
// pinned) hub_id -- under the outbox lock, then durably appends its final
// bytes to staging. The caller fills every other field. On
// AppendCertainDuplicate and AppendOverflow nothing is written.
func (o *AnalyticsOutbox) AppendUsage(ev *telemetrycontract.UsageEvent) (AppendOutcome, error) {
	return o.appendUsageChecked(ev, false)
}

// AppendUsageUnique is like AppendUsage, except any event whose
// (producer_namespace, source_kind, source_event_id) is already recorded in
// the outbox index is treated as a certain duplicate (AppendCertainDuplicate)
// regardless of SourceIdentity or EventTS. Used by producers whose
// source_event_id (such as agydecode.Record.EmissionKey) already uniquely
// identifies one exact emission so crash/retry replays never mint a second
// event_id.
func (o *AnalyticsOutbox) AppendUsageUnique(ev *telemetrycontract.UsageEvent) (AppendOutcome, error) {
	return o.appendUsageChecked(ev, true)
}

func (o *AnalyticsOutbox) appendUsageChecked(ev *telemetrycontract.UsageEvent, uniqueByEventID bool) (AppendOutcome, error) {
	if o == nil {
		return 0, errNilOutbox
	}
	outcome, err := o.appendUsage(ev, uniqueByEventID)
	switch {
	case errors.Is(err, errAppendUnresolved):
		// Not known lost: the intent persists and decides later.
		o.unresolved.Add(1)
	case err != nil:
		o.appendFailed.Add(1)
		// Persisted, lock-free evidence of the loss (a hook process's
		// in-memory counter dies with it).
		o.bumpAppendFailed()
	case outcome == AppendWritten:
		o.appended.Add(1)
	case outcome == AppendCertainDuplicate:
		o.certainDup.Add(1)
	case outcome == AppendOverflow, outcome == AppendOversize:
		o.overflow.Add(1)
	case outcome == AppendRefusedRelocated:
		o.relocatedRefused.Add(1)
	}
	return outcome, err
}

// bumpAppendFailed appends one byte to the append_failed file with
// O_APPEND, without the lock (it may be the lock that failed); the file
// size is the persisted count.
func (o *AnalyticsOutbox) bumpAppendFailed() { o.bumpPersisted("append_failed") }

// bumpPersisted appends one byte to the named counter file (O_APPEND, no
// lock needed); its size is the persisted count, visible across hook
// processes and restarts.
func (o *AnalyticsOutbox) bumpPersisted(name string) {
	f, _, err := o.openCreateOwned(o.path(name), os.O_WRONLY|os.O_APPEND)
	if err != nil {
		return
	}
	_, _ = f.Write([]byte{'x'})
	_ = f.Sync()
	_ = f.Close()
}

// refuseLocked consumes seq and increments the persisted counter file name
// (overflow or oversize), leaving a visible seq gap for a refused event.
func (o *AnalyticsOutbox) refuseLocked(seq int64, counter string) error {
	if err := o.writeFileAtomic("seq", []byte(strconv.FormatInt(seq, 10))); err != nil {
		return err
	}
	n, _ := o.readInt(counter)
	return o.writeFileAtomic(counter, []byte(strconv.FormatInt(n+1, 10)))
}

func (o *AnalyticsOutbox) appendUsage(ev *telemetrycontract.UsageEvent, uniqueByEventID bool) (outcome AppendOutcome, err error) {
	unlock, err := o.lock()
	if err != nil {
		return 0, err
	}
	defer unlock()
	if err := o.recoverIntentLocked(); err != nil {
		// This observation is refused (held, or recovery failed): consume
		// a seq for it (after any intent's), so the loss is a visible gap.
		o.consumeSeqDuringHold()
		return 0, err
	}
	if err := o.recoverRelocateIntentLocked(); err != nil {
		o.consumeSeqDuringHold()
		return 0, err
	}
	if err := o.ensureRunEpochLocked(ev.RunID); err != nil {
		o.consumeSeqDuringHold()
		return 0, err
	}

	epoch, err := o.readTrimmed("epoch")
	if err != nil {
		o.consumeSeqDuringHold()
		return 0, fmt.Errorf("analytics outbox: reading epoch: %w", err)
	}
	if epoch == "" {
		o.consumeSeqDuringHold()
		return 0, errors.New("analytics outbox: epoch missing")
	}
	seq, err := o.readInt("seq")
	if err != nil {
		return 0, err
	}
	seq++
	// Any failure from here on consumes the seq (best effort), so the lost
	// observation is a visible gap; AppendUsage also persists the count.
	committed := false
	defer func() {
		if err != nil && !committed && !errors.Is(err, errSimulatedCrash) {
			if cur, rerr := o.readInt("seq"); rerr == nil && cur < seq {
				_ = o.writeFileAtomic("seq", []byte(strconv.FormatInt(seq, 10)))
			}
		}
	}()

	// A legacy sticky relocated marker refuses new observations until a
	// drainer relocates the outbox to the new hub. When relocated is a
	// directory (parked prior-hub events), appends flow normally to the
	// current hub.
	if relocated, rerr := o.readRelocatedMarker(); rerr != nil {
		return 0, rerr
	} else if relocated != "" {
		if err := o.refuseLocked(seq, "relocated_refused"); err != nil {
			return 0, err
		}
		return AppendRefusedRelocated, nil
	}

	ev.ProducerEpoch = epoch
	ev.ProducerSeq = seq
	// Never stamp hub_id at append: a staged line is provisional, and only
	// a finalize authorized by a hub verification in the finalizing process
	// gives it the pin (a pin on disk may be stale: a copied home).
	ev.HubID = ""

	// Occurrence from the persisted index. A verified request ID repeat is
	// a certain duplicate only if its semantic content matches a recorded
	// observation; conflicting content is written as a further occurrence
	// (WP4 quarantines a request_id group with more than one distinct row).
	var indexName, fingerprint string
	var entry indexEntry
	occurrence := int64(1)
	if ev.SourceIdentity != telemetrycontract.SourceIdentityNone {
		indexName = analyticsIndexName(ev.ProducerNamespace, ev.SourceKind, ev.SourceEventID)
		if entry, err = o.readIndex(indexName); err != nil {
			return 0, err
		}
		if uniqueByEventID && entry.count > 0 {
			return AppendCertainDuplicate, nil
		}
		if ev.SourceIdentity == telemetrycontract.SourceIdentityRequestID {
			if fingerprint, err = usageSemanticFingerprint(ev); err != nil {
				return 0, err
			}
			if entry.count > 0 {
				if entry.has(fingerprint) {
					return AppendCertainDuplicate, nil
				}
				o.conflicts.Add(1)
			}
		}
		occurrence = entry.count + 1
	}
	ev.SourceOccurrence = occurrence
	if occurrence > 1 || ev.SourceIdentity == telemetrycontract.SourceIdentityNone {
		ev.IdentityAmbiguous = true
	}
	if ev.SourceIdentity == telemetrycontract.SourceIdentityNone {
		ev.EventID = telemetrycontract.NewEventID()
	} else {
		ev.EventID = usageEventID(ev.ProducerNamespace, ev.SourceKind, ev.SourceEventID, occurrence)
	}

	line, err := telemetrycontract.Marshal(ev)
	if err != nil {
		return 0, err
	}
	// Refusals consume the seq (a visible gap) and leave the index
	// untouched (the observation was not accepted).
	if len(line)+1 > analyticsMaxLineBytes {
		committed = true
		return AppendOversize, o.refuseLocked(seq, "oversize")
	}
	retained, err := o.retainedBytes()
	if err != nil {
		return 0, err
	}
	if retained+int64(len(line))+1 > o.maxPending {
		committed = true
		return AppendOverflow, o.refuseLocked(seq, "overflow")
	}

	next := entry
	if indexName != "" {
		next.count = occurrence
		if fingerprint != "" && !next.has(fingerprint) {
			next.fingerprints = append(append([]string(nil), entry.fingerprints...), fingerprint)
		}
	}
	in := appendIntent{EventID: ev.EventID, Seq: seq, Index: indexName, Count: next.count, Fingerprints: next.fingerprints}
	if err := o.writeIntent(in); err != nil {
		return 0, err
	}
	if o.crashAt == "intent" {
		return 0, errSimulatedCrash
	}
	if before, err := o.appendLineAt("staging.jsonl", line); err != nil {
		// An error does not prove the line is absent (a failed fsync can
		// follow a complete write). Try to take the write back, then let
		// recovery decide from the file itself: either the line is absent
		// (intent discarded, the event is lost and counted) or it is the
		// last complete line (seq and index committed, the event stands).
		// Never "present but unindexed".
		if before >= 0 {
			if terr := o.truncateTo("staging.jsonl", before); terr != nil {
				err = errors.Join(err, terr)
			}
		}
		landed, rerr := o.recoverIntent()
		if landed && rerr != nil && !errors.Is(rerr, ErrAnalyticsOutboxHeld) {
			// Staging synced (the line is durable) but the commit failed:
			// not a loss; the intent stays and the next locked operation
			// completes it (as for a commit failure on the main path).
			committed = true
			o.commitDeferred.Add(1)
			o.bumpPersisted("commit_deferred")
			return AppendWritten, nil
		}
		if errors.Is(rerr, ErrAnalyticsOutboxHeld) {
			// Visible but not durable: neither accepted nor lost yet.
			committed = true // seq stays with the intent
			return 0, errAppendUnresolved
		}
		if rerr != nil {
			return 0, errors.Join(err, rerr)
		}
		if landed {
			// The first sync failed, but recovery synced the line and
			// committed it: durable now, not a loss.
			committed = true
			o.syncUncertain.Add(1)
			o.bumpPersisted("sync_uncertain")
			return AppendWritten, nil
		}
		return 0, err
	}
	if o.crashAt == "line" {
		return 0, errSimulatedCrash
	}
	committed = true // the line is durable; a failed commit is completed by recovery
	if err := o.commitIntent(in); err != nil {
		// Not a loss: the intent stays and the next locked operation
		// completes it from the durable line.
		o.commitDeferred.Add(1)
		o.bumpPersisted("commit_deferred")
		return AppendWritten, nil
	}
	return AppendWritten, nil
}

// truncateTo cuts name back to size and syncs it, undoing an append whose
// durability is uncertain.
func (o *AnalyticsOutbox) truncateTo(name string, size int64) error {
	if o.truncateHook != nil {
		return o.truncateHook()
	}
	f, err := os.OpenFile(o.path(name), os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("analytics outbox: %w", err)
	}
	defer func() { _ = f.Close() }()
	if err := f.Truncate(size); err != nil {
		return fmt.Errorf("analytics outbox: truncating %s: %w", name, err)
	}
	return o.fsyncFile(f)
}

// consumeSeqDuringHold advances seq past both the persisted value and the
// held intent's seq (best effort; caller holds the lock).
func (o *AnalyticsOutbox) consumeSeqDuringHold() {
	cur, err := o.readInt("seq")
	if err != nil {
		return
	}
	if b, err := os.ReadFile(o.path("intent")); err == nil {
		var in appendIntent
		if json.Unmarshal(b, &in) == nil && in.Seq > cur {
			cur = in.Seq
		}
	}
	// Also past the last staged line's seq: an unreadable intent may have
	// held a seq whose line landed (re-indexed later), which must not be
	// handed out again.
	if _, lastSeq, err := o.lastStagingIdentity(); err == nil && lastSeq > cur {
		cur = lastSeq
	}
	_ = o.writeFileAtomic("seq", []byte(strconv.FormatInt(cur+1, 10)))
}

// appendIntent is the in-flight append record (see the file comment).
type appendIntent struct {
	EventID      string   `json:"event_id"`
	Seq          int64    `json:"seq"`
	Index        string   `json:"index,omitempty"`
	Count        int64    `json:"count,omitempty"`
	Fingerprints []string `json:"fingerprints,omitempty"`
}

func (o *AnalyticsOutbox) writeIntent(in appendIntent) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return o.writeFileAtomic("intent", b)
}

// commitIntent persists the intent's seq and index entry, then removes it.
func (o *AnalyticsOutbox) commitIntent(in appendIntent) error {
	if o.crashAt == "commit" {
		return errSimulatedCrash
	}
	if cur, err := o.readInt("seq"); err != nil {
		return err
	} else if in.Seq > cur {
		if err := o.writeFileAtomic("seq", []byte(strconv.FormatInt(in.Seq, 10))); err != nil {
			return err
		}
	}
	if in.Index != "" {
		if err := o.writeIndex(in.Index, indexEntry{count: in.Count, fingerprints: in.Fingerprints}); err != nil {
			return err
		}
	}
	if err := os.Remove(o.path("intent")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("analytics outbox: %w", err)
	}
	return syncDir(o.dir)
}

// recoverIntentLocked completes or discards a leftover intent (caller
// holds the lock). Appends are serialized, so the intent's line, if it
// became durable, is the staging file's last complete line.
func (o *AnalyticsOutbox) recoverIntentLocked() error {
	_, err := o.recoverIntent()
	return err
}

// recoverIntent is recoverIntentLocked that reports whether the intent's
// line was found and committed.
func (o *AnalyticsOutbox) recoverIntent() (landed bool, err error) {
	b, err := os.ReadFile(o.path("intent"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("analytics outbox: %w", err)
	}
	var in appendIntent
	if json.Unmarshal(b, &in) != nil || in.EventID == "" {
		// Unreadable intent (atomic rename makes this unexpected). Its line,
		// if it landed, is staging's last complete line: re-derive that
		// event's seq and index entry from the line itself (idempotent for
		// an already indexed event), after making staging durable. Then
		// keep the intent for inspection as intent.corrupt-<ns>.
		if err := o.syncStaging(); err != nil {
			return false, fmt.Errorf("%w: %v", ErrAnalyticsOutboxHeld, err)
		}
		if err := o.reindexLastStagingLine(); err != nil {
			return false, err
		}
		o.corruptIntents.Add(1)
		name := fmt.Sprintf("intent.corrupt-%d", o.now().UnixNano())
		if err := os.Rename(o.path("intent"), o.path(name)); err != nil {
			return false, fmt.Errorf("analytics outbox: quarantining intent: %w", err)
		}
		return false, o.fsyncDir(o.dir)
	}
	lastID, lastSeq, err := o.lastStagingIdentity()
	if err != nil {
		return false, err
	}
	// The intent's own line, not an older line with the same deterministic
	// event_id (possible after the index horizon): compare the seq too.
	if lastID == in.EventID && lastSeq == in.Seq {
		// Visible is not durable: commit the index only after staging
		// (and its directory entry) sync. Otherwise keep the intent and
		// hold.
		if err := o.syncStaging(); err != nil {
			return true, fmt.Errorf("%w: %v", ErrAnalyticsOutboxHeld, err)
		}
		return true, o.commitIntent(in)
	}
	// The line is absent -- but "absent" must be durable too (a truncate
	// whose sync failed could reappear after a crash). Hold until staging
	// syncs, as the commit branch does.
	if err := o.syncStaging(); err != nil {
		return false, fmt.Errorf("%w: %v", ErrAnalyticsOutboxHeld, err)
	}
	// The line did not survive: the observation is lost. Consume its seq so
	// the loss is a visible gap downstream (the index is left untouched, so
	// a source retry is a clean first sighting).
	if cur, err := o.readInt("seq"); err != nil {
		return false, err
	} else if in.Seq > cur {
		if err := o.writeFileAtomic("seq", []byte(strconv.FormatInt(in.Seq, 10))); err != nil {
			return false, err
		}
	}
	if err := os.Remove(o.path("intent")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("analytics outbox: %w", err)
	}
	return false, o.fsyncDir(o.dir)
}

// syncStaging fsyncs the staging file and the outbox directory, making a
// visible staged line durable.
func (o *AnalyticsOutbox) syncStaging() error {
	f, err := os.Open(o.path("staging.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return o.fsyncDir(o.dir)
	}
	if err != nil {
		return fmt.Errorf("analytics outbox: %w", err)
	}
	defer func() { _ = f.Close() }()
	if err := o.fsyncFile(f); err != nil {
		return fmt.Errorf("analytics outbox: syncing staging: %w", err)
	}
	return o.fsyncDir(o.dir)
}

// lastStagingIdentity returns the event_id and producer_seq of the staging
// file's last complete (newline-terminated) line, or ("", 0) if there is
// none or the file ends in a torn fragment.
func (o *AnalyticsOutbox) lastStagingIdentity() (string, int64, error) {
	body, err := o.lastStagingLine()
	if err != nil || body == nil {
		return "", 0, err
	}
	var head struct {
		EventID     string `json:"event_id"`
		ProducerSeq int64  `json:"producer_seq"`
	}
	if json.Unmarshal(body, &head) != nil {
		return "", 0, nil
	}
	return head.EventID, head.ProducerSeq, nil
}

// lastStagingLine returns the staging file's last complete
// (newline-terminated) line, or nil if there is none or the file ends in a
// torn fragment.
func (o *AnalyticsOutbox) lastStagingLine() ([]byte, error) {
	f, err := os.Open(o.path("staging.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("analytics outbox: %w", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("analytics outbox: %w", err)
	}
	size := info.Size()
	if size == 0 {
		return nil, nil
	}
	start := size - analyticsMaxLineBytes - 1
	if start < 0 {
		start = 0
	}
	tail := make([]byte, size-start)
	if _, err := f.ReadAt(tail, start); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("analytics outbox: %w", err)
	}
	if tail[len(tail)-1] != '\n' {
		return nil, nil
	}
	body := tail[:len(tail)-1]
	if i := bytes.LastIndexByte(body, '\n'); i >= 0 {
		body = body[i+1:]
	}
	return body, nil
}

// reindexLastStagingLine makes sure the event on staging's last complete
// line is reflected in seq and its occurrence index entry (count at least
// its occurrence; its fingerprint recorded for a verified request ID). It
// is idempotent for an event that is already indexed.
func (o *AnalyticsOutbox) reindexLastStagingLine() error {
	body, err := o.lastStagingLine()
	if err != nil || body == nil {
		return err
	}
	var ev telemetrycontract.UsageEvent
	if telemetrycontract.Unmarshal(body, &ev) != nil {
		return nil // torn or foreign: nothing to index
	}
	if cur, err := o.readInt("seq"); err != nil {
		return err
	} else if ev.ProducerSeq > cur {
		if err := o.writeFileAtomic("seq", []byte(strconv.FormatInt(ev.ProducerSeq, 10))); err != nil {
			return err
		}
	}
	if ev.SourceIdentity == telemetrycontract.SourceIdentityNone {
		return nil
	}
	name := analyticsIndexName(ev.ProducerNamespace, ev.SourceKind, ev.SourceEventID)
	entry, err := o.readIndex(name)
	if err != nil {
		return err
	}
	changed := false
	if entry.count < ev.SourceOccurrence {
		entry.count, changed = ev.SourceOccurrence, true
	}
	if ev.SourceIdentity == telemetrycontract.SourceIdentityRequestID {
		fp, err := usageSemanticFingerprint(&ev)
		if err != nil {
			return err
		}
		if !entry.has(fp) {
			entry.fingerprints = append(entry.fingerprints, fp)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return o.writeIndex(name, entry)
}

// EnsureRunEpoch rotates the outbox's producer_epoch and resets producer_seq
// to 0 whenever runID differs from the outbox's recorded run_id, so each new
// agent run starts its sequence numbering at 1 without creating a [1..N] gap
// for a previous run's sequences. Already-staged/ready events from earlier
// runs keep their original producer_epoch, producer_seq, and run_id bytes.
func (o *AnalyticsOutbox) EnsureRunEpoch(runID string) error {
	if o == nil || strings.TrimSpace(runID) == "" {
		return nil
	}
	unlock, err := o.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := o.recoverIntentLocked(); err != nil {
		return err
	}
	if err := o.recoverRelocateIntentLocked(); err != nil {
		return err
	}
	return o.ensureRunEpochLocked(runID)
}

func (o *AnalyticsOutbox) ensureRunEpochLocked(runID string) error {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil
	}
	currentRunID, err := o.readTrimmed("run_id")
	if err != nil {
		return err
	}
	if currentRunID == runID {
		return nil
	}
	seq, err := o.readInt("seq")
	if err != nil {
		return err
	}
	// Rotate epoch and reset seq when moving from another run, or when
	// adopting a persisted legacy outbox that already allocated sequences
	// without a run_id marker.
	if currentRunID != "" || seq > 0 {
		if err := o.writeFileAtomic("epoch", []byte(telemetrycontract.NewEventID())); err != nil {
			return err
		}
		if err := o.writeFileAtomic("seq", []byte("0")); err != nil {
			return err
		}
	}
	return o.writeFileAtomic("run_id", []byte(runID))
}

// usageSemanticFingerprint hashes the event's source-determined content:
// everything except observation and ledger fields (event_id, observed_ts,
// producer_build, harness_version, hub_id, run_id, producer_epoch/seq,
// source_occurrence, identity_ambiguous). A retransmission matches; a
// conflicting payload (or a changed normalization) does not.
func usageSemanticFingerprint(ev *telemetrycontract.UsageEvent) (string, error) {
	c := *ev
	c.EventID, c.ObservedTS, c.ProducerBuild, c.HarnessVersion, c.HubID, c.RunID = "", "", "", "", "", ""
	c.ProducerEpoch, c.ProducerSeq, c.SourceOccurrence, c.IdentityAmbiguous = "", 0, 0, false
	b, err := json.Marshal(&c)
	if err != nil {
		return "", fmt.Errorf("analytics outbox: fingerprint: %w", err)
	}
	return lengthPrefixedHash(string(b)), nil
}

// usageEventID is the deterministic event ID for a source observation
// (design section 4): u1- plus 32 hex characters of sha256 over the
// length-prefixed namespace, source kind, source event ID and occurrence.
func usageEventID(namespace, sourceKind, sourceEventID string, occurrence int64) string {
	sum := lengthPrefixedHash(namespace, sourceKind, sourceEventID, strconv.FormatInt(occurrence, 10))
	return "u1-" + sum[:32]
}

func analyticsIndexName(namespace, sourceKind, sourceEventID string) string {
	return lengthPrefixedHash(namespace, sourceKind, sourceEventID)
}

// lengthPrefixedHash hashes parts unambiguously: each part is preceded by
// its decimal length and a colon, so no concatenation of different parts
// can collide.
func lengthPrefixedHash(parts ...string) string {
	return telemetrycontract.LengthPrefixedHash(parts...)
}

// appendLine durably appends line plus a newline to name. If the file does
// not end in a newline (a torn line left by a crashed writer), a newline is
// written first so the torn fragment stays a separate, undecodable line.
func (o *AnalyticsOutbox) appendLine(name string, line []byte) error {
	_, err := o.appendLineAt(name, line)
	return err
}

// appendLineAt is appendLine that also reports the file size before the
// write (-1 if the file could not be opened), so a caller can truncate a
// write whose durability is uncertain.
func (o *AnalyticsOutbox) appendLineAt(name string, line []byte) (int64, error) {
	f, created, err := o.openCreateOwned(o.path(name), os.O_RDWR|os.O_APPEND)
	if err != nil {
		return -1, err
	}
	defer func() { _ = f.Close() }()
	// The pre-append size is the truncate-back point; without it nothing
	// may be written (a wrong offset could cut committed lines).
	info, err := f.Stat()
	if err != nil {
		return -1, fmt.Errorf("analytics outbox: stat %s: %w", name, err)
	}
	before := info.Size()
	buf := make([]byte, 0, len(line)+2)
	if before > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, before-1); err != nil {
			return -1, fmt.Errorf("analytics outbox: reading %s: %w", name, err)
		}
		if last[0] != '\n' {
			buf = append(buf, '\n')
		}
	}
	buf = append(buf, line...)
	buf = append(buf, '\n')
	if _, err := f.Write(buf); err != nil {
		return before, fmt.Errorf("analytics outbox: writing %s: %w", name, err)
	}
	if err := o.fsyncFile(f); err != nil {
		return before, fmt.Errorf("analytics outbox: syncing %s: %w", name, err)
	}
	if created {
		if err := o.fsyncDir(o.dir); err != nil {
			return before, err
		}
	}
	return before, nil
}

// PinHubID records hubID as the outbox's hub on first call; later calls
// with a different value keep the pinned one (never restamping anything)
// and record nothing: a confirmed relocation is handled separately
// (relocateToHub, by the drainer), which is also what HubIDMismatch
// counts.
func (o *AnalyticsOutbox) PinHubID(hubID string) (pinned string, err error) {
	if o == nil {
		return "", errNilOutbox
	}
	if err := validHubID(hubID); err != nil {
		return "", err
	}
	unlock, err := o.lock()
	if err != nil {
		return "", err
	}
	defer unlock()
	if err := o.recoverRelocateIntentLocked(); err != nil {
		return "", err
	}
	current, err := o.readTrimmed("hub_id")
	if err != nil {
		return "", err
	}
	if current != "" {
		return current, nil
	}
	if err := o.writeFileAtomic("hub_id", []byte(hubID)); err != nil {
		return "", err
	}
	return hubID, nil
}

const (
	relocatedDirName         = "relocated"
	relocateIntentName       = "relocate_intent"
	relocatedUndeliveredName = "relocated_undelivered"
	parkedEventCountName     = "event_count"
)

// relocateIntent is the crash-recovery WAL for atomic hub relocation:
// parking pending files under relocated/<old_hub_id>/, starting a new
// reporting period pinned to new_hub_id with a fresh epoch and seq=0, and
// updating relocated_undelivered and hub_mismatch.
type relocateIntent struct {
	OldHubID string   `json:"old_hub_id"`
	NewHubID string   `json:"new_hub_id"`
	ParkDir  string   `json:"park_dir,omitempty"`
	Files    []string `json:"files,omitempty"`
	NewEpoch string   `json:"new_epoch"`
	Moved    int64    `json:"moved,omitempty"`
	Counted  bool     `json:"counted,omitempty"`
}

// readRelocatedMarker reads a legacy sticky "relocated" marker file if
// present. When "relocated" is absent or is a directory (holding parked
// prior-hub outbox files), it returns ("", nil).
func (o *AnalyticsOutbox) readRelocatedMarker() (string, error) {
	info, err := os.Lstat(o.path(relocatedDirName))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("analytics outbox: %w", err)
	}
	if info.IsDir() {
		return "", nil
	}
	return o.readTrimmed(relocatedDirName)
}

// relocateToHub atomically parks any pending events for the previously pinned
// hub under relocated/<old_hub_id>/, starts a new reporting period pinned to
// observed with a fresh producer_epoch and seq=0, clears any legacy sticky
// relocated marker, and updates persisted relocated_undelivered and
// hub_mismatch counters. It returns the number of pending events parked.
func (o *AnalyticsOutbox) relocateToHub(observed string) (int64, error) {
	if err := validHubID(observed); err != nil {
		return 0, err
	}
	unlock, err := o.lock()
	if err != nil {
		return 0, err
	}
	defer unlock()
	if err := o.recoverIntentLocked(); err != nil {
		return 0, err
	}
	if err := o.recoverRelocateIntentLocked(); err != nil {
		return 0, err
	}
	pinned, err := o.readTrimmed("hub_id")
	if err != nil {
		return 0, err
	}
	if pinned == "" || pinned == observed {
		return 0, fmt.Errorf("analytics outbox: no relocation: pinned %q, observed %q", pinned, observed)
	}
	moved, err := o.relocateToHubLocked(pinned, observed)
	if err != nil {
		return 0, err
	}
	o.hubIDMismatch.Add(1)
	return moved, nil
}

// relocateToHubLocked prepares and executes a crash-safe relocation WAL
// under the outbox lock.
func (o *AnalyticsOutbox) relocateToHubLocked(oldHub, newHub string) (int64, error) {
	curFile, curOffset, err := o.readCursor()
	if err != nil {
		return 0, err
	}
	var files []string
	var moved int64

	if info, serr := os.Stat(o.path("staging.jsonl")); serr == nil && info.Size() > 0 {
		n, cerr := countFileLinesFrom(o.path("staging.jsonl"), 0)
		if cerr != nil {
			return 0, cerr
		}
		files = append(files, "staging.jsonl")
		moved += n
	} else if serr != nil && !errors.Is(serr, os.ErrNotExist) {
		return 0, fmt.Errorf("analytics outbox: %w", serr)
	}

	finalizing, err := o.finalizingFiles()
	if err != nil {
		return 0, err
	}
	for _, name := range finalizing {
		n, cerr := countFileLinesFrom(o.path(name), 0)
		if cerr != nil {
			return 0, cerr
		}
		files = append(files, name)
		moved += n
	}

	readyNums, err := o.readyFiles()
	if err != nil {
		return 0, err
	}
	hasReady := false
	for _, n := range readyNums {
		name := readyName(n)
		if n < curFile {
			_ = os.Remove(o.path(name))
			continue
		}
		offset := int64(0)
		if n == curFile {
			offset = curOffset
		}
		cnt, cerr := countFileLinesFrom(o.path(name), offset)
		if cerr != nil {
			return 0, cerr
		}
		if cnt == 0 {
			_ = os.Remove(o.path(name))
			continue
		}
		files = append(files, name)
		moved += cnt
		hasReady = true
	}
	if hasReady {
		if _, serr := os.Stat(o.path("cursor")); serr == nil {
			files = append(files, "cursor")
		}
	}

	var parkDir string
	if moved > 0 {
		parkDir, err = o.chooseParkDirLocked(oldHub)
		if err != nil {
			return 0, err
		}
	} else {
		files = nil
	}

	in := relocateIntent{
		OldHubID: oldHub,
		NewHubID: newHub,
		ParkDir:  parkDir,
		Files:    files,
		NewEpoch: telemetrycontract.NewEventID(),
		Moved:    moved,
	}
	b, err := json.Marshal(in)
	if err != nil {
		return 0, fmt.Errorf("analytics outbox: encoding relocate_intent: %w", err)
	}
	if err := o.writeFileAtomic(relocateIntentName, b); err != nil {
		return 0, err
	}
	if o.relocateCrashAt == "intent" {
		return 0, errSimulatedCrash
	}
	if err := o.executeRelocateIntentLocked(&in); err != nil {
		return 0, err
	}
	return moved, nil
}

// chooseParkDirLocked picks the relative directory under o.dir to park
// oldHub's pending files: "relocated/<oldHub>" when empty or absent, or
// "relocated/<oldHub>/period-<N>" if an earlier parked batch for oldHub
// still has undelivered files.
func (o *AnalyticsOutbox) chooseParkDirLocked(oldHub string) (string, error) {
	baseRel := filepath.Join(relocatedDirName, oldHub)
	baseAbs := o.path(baseRel)
	info, err := os.Lstat(baseAbs)
	if errors.Is(err, os.ErrNotExist) {
		return baseRel, nil
	}
	if err != nil {
		return "", fmt.Errorf("analytics outbox: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("analytics outbox: %s is not a directory", baseRel)
	}
	if !dirHasPendingOutboxFiles(baseAbs) {
		return baseRel, nil
	}
	entries, err := os.ReadDir(baseAbs)
	if err != nil {
		return "", fmt.Errorf("analytics outbox: %w", err)
	}
	var maxPeriod int64
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "period-") {
			continue
		}
		if n, perr := strconv.ParseInt(strings.TrimPrefix(e.Name(), "period-"), 10, 64); perr == nil && n > maxPeriod {
			maxPeriod = n
		}
	}
	return filepath.Join(baseRel, fmt.Sprintf("period-%d", maxPeriod+1)), nil
}

// recoverRelocateIntentLocked completes an interrupted relocation WAL under
// the outbox lock.
func (o *AnalyticsOutbox) recoverRelocateIntentLocked() error {
	b, err := os.ReadFile(o.path(relocateIntentName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("analytics outbox: %w", err)
	}
	var in relocateIntent
	if json.Unmarshal(b, &in) != nil || in.NewHubID == "" || in.NewEpoch == "" {
		name := fmt.Sprintf("%s.corrupt-%d", relocateIntentName, o.now().UnixNano())
		if rerr := os.Rename(o.path(relocateIntentName), o.path(name)); rerr != nil {
			return fmt.Errorf("analytics outbox: quarantining relocate_intent: %w", rerr)
		}
		return o.fsyncDir(o.dir)
	}
	return o.executeRelocateIntentLocked(&in)
}

// executeRelocateIntentLocked idempotently carries out all steps of a
// relocateIntent under the outbox lock.
func (o *AnalyticsOutbox) executeRelocateIntentLocked(in *relocateIntent) error {
	if in.ParkDir != "" && len(in.Files) > 0 {
		relocRoot := o.path(relocatedDirName)
		if info, err := os.Lstat(relocRoot); err == nil && !info.IsDir() {
			if rerr := os.Remove(relocRoot); rerr != nil {
				return fmt.Errorf("analytics outbox: removing legacy relocated marker: %w", rerr)
			}
			if serr := o.fsyncDir(o.dir); serr != nil {
				return serr
			}
		}
		parkAbs := o.path(in.ParkDir)
		// Create each directory level from relocated/ down to parkAbs so
		// ownership is applied to every newly created directory.
		relParts := strings.Split(filepath.ToSlash(in.ParkDir), "/")
		cur := o.dir
		for _, part := range relParts {
			if part == "" {
				continue
			}
			cur = filepath.Join(cur, part)
			if err := o.mkdir(cur); err != nil {
				return err
			}
		}
		if err := o.writeFileIn(parkAbs, "hub_id", []byte(in.OldHubID)); err != nil {
			return err
		}
		if err := o.writeFileIn(parkAbs, parkedEventCountName, []byte(strconv.FormatInt(in.Moved, 10))); err != nil {
			return err
		}
		movedAny := false
		rename := o.renameFile
		if rename == nil {
			rename = os.Rename
		}
		for _, name := range in.Files {
			src := o.path(name)
			dst := filepath.Join(parkAbs, name)
			if _, err := os.Stat(src); err == nil {
				if rerr := rename(src, dst); rerr != nil {
					return fmt.Errorf("analytics outbox: parking %s: %w", name, rerr)
				}
				movedAny = true
				if o.relocateCrashAt == "after_first_file" {
					return errSimulatedCrash
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("analytics outbox: stat %s: %w", name, err)
			}
		}
		if movedAny {
			if err := o.fsyncDir(parkAbs); err != nil {
				return err
			}
			if err := o.fsyncDir(o.dir); err != nil {
				return err
			}
		}
	}

	// Clear cursor (and any empty staging) in the active outbox so the new
	// reporting period starts clean.
	if err := os.Remove(o.path("cursor")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("analytics outbox: clearing cursor: %w", err)
	}
	if o.relocateCrashAt == "after_move" {
		return errSimulatedCrash
	}

	// Start the new reporting period: new epoch, seq=0, re-pinned hub_id,
	// and clear any legacy sticky relocated file.
	if err := o.writeFileAtomic("epoch", []byte(in.NewEpoch)); err != nil {
		return err
	}
	if err := o.writeFileAtomic("seq", []byte("0")); err != nil {
		return err
	}
	if err := o.writeFileAtomic("hub_id", []byte(in.NewHubID)); err != nil {
		return err
	}
	if info, err := os.Lstat(o.path(relocatedDirName)); err == nil && !info.IsDir() {
		if rerr := os.Remove(o.path(relocatedDirName)); rerr != nil {
			return fmt.Errorf("analytics outbox: clearing legacy relocated marker: %w", rerr)
		}
		if serr := o.fsyncDir(o.dir); serr != nil {
			return serr
		}
	}
	if o.relocateCrashAt == "after_repin" {
		return errSimulatedCrash
	}

	// Recompute relocated_undelivered idempotently from parked directories.
	if err := o.recomputeRelocatedUndeliveredLocked(); err != nil {
		return err
	}
	if !in.Counted {
		n, err := o.readInt("hub_mismatch")
		if err != nil {
			return err
		}
		if err := o.writeFileAtomic("hub_mismatch", []byte(strconv.FormatInt(n+1, 10))); err != nil {
			return err
		}
		in.Counted = true
		if b, merr := json.Marshal(in); merr == nil {
			if werr := o.writeFileAtomic(relocateIntentName, b); werr != nil {
				return werr
			}
		}
	}
	if o.relocateCrashAt == "after_count" {
		return errSimulatedCrash
	}

	if err := os.Remove(o.path(relocateIntentName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("analytics outbox: removing relocate_intent: %w", err)
	}
	return o.fsyncDir(o.dir)
}

// countFileLinesFrom counts non-empty lines from offset to EOF. A torn
// trailing fragment without a newline is counted conservatively as a line so
// relocated_undelivered never under-reports parked material.
func countFileLinesFrom(path string, offset int64) (int64, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("analytics outbox: %w", err)
	}
	defer func() { _ = f.Close() }()
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return 0, fmt.Errorf("analytics outbox: %w", err)
		}
	}
	r := bufio.NewReaderSize(f, 64<<10)
	var count int64
	for {
		line, readErr := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			count++
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return count, fmt.Errorf("analytics outbox: reading %s: %w", filepath.Base(path), readErr)
		}
	}
	return count, nil
}

func dirHasPendingOutboxFiles(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if name == "staging.jsonl" ||
			(strings.HasPrefix(name, "finalizing-") && strings.HasSuffix(name, ".jsonl")) ||
			(strings.HasPrefix(name, "ready-") && strings.HasSuffix(name, ".jsonl")) {
			return true
		}
	}
	return false
}

// parkedUnitCount returns the pending event count for a single parked unit
// directory (either relocated/<hub> or relocated/<hub>/period-<N>).
func parkedUnitCount(dir string) int64 {
	b, err := os.ReadFile(filepath.Join(dir, parkedEventCountName))
	if err == nil {
		if n, perr := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); perr == nil && n >= 0 {
			return n
		}
	}
	// Fallback: count live lines directly if event_count is absent.
	n, _ := countPendingEventsInDir(dir)
	return n
}

func countPendingEventsInDir(dir string) (int64, error) {
	var total int64
	n, err := countFileLinesFrom(filepath.Join(dir, "staging.jsonl"), 0)
	if err != nil {
		return 0, err
	}
	total += n
	entries, err := os.ReadDir(dir)
	if err != nil {
		return total, fmt.Errorf("analytics outbox: %w", err)
	}
	var curFile, curOffset int64
	if cb, cerr := os.ReadFile(filepath.Join(dir, "cursor")); cerr == nil {
		if a, b, ok := strings.Cut(strings.TrimSpace(string(cb)), " "); ok {
			if f, ferr := strconv.ParseInt(a, 10, 64); ferr == nil {
				if off, oerr := strconv.ParseInt(b, 10, 64); oerr == nil {
					curFile, curOffset = f, off
				}
			}
		}
	} else if !errors.Is(cerr, os.ErrNotExist) {
		return total, fmt.Errorf("analytics outbox: %w", cerr)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		switch {
		case strings.HasPrefix(name, "finalizing-") && strings.HasSuffix(name, ".jsonl"):
			n, err := countFileLinesFrom(filepath.Join(dir, name), 0)
			if err != nil {
				return total, err
			}
			total += n
		case strings.HasPrefix(name, "ready-") && strings.HasSuffix(name, ".jsonl"):
			num, perr := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(name, "ready-"), ".jsonl"), 10, 64)
			if perr != nil || num < curFile {
				continue
			}
			off := int64(0)
			if num == curFile {
				off = curOffset
			}
			n, err := countFileLinesFrom(filepath.Join(dir, name), off)
			if err != nil {
				return total, err
			}
			total += n
		}
	}
	return total, nil
}

// Parked-unit file classification table (every file kind in the outbox layout):
//
//	File / directory                       Classification             Cleanup action
//	-------------------------------------  -------------------------  --------------------------------------------------------
//	staging.jsonl                          delivered-then-removable   Remove only when remaining==0 and file size==0
//	finalizing-*.jsonl                     delivered-then-removable   Consumed by finalize; never removed if still present
//	ready-*.jsonl                          delivered-then-removable   Consumed by Drain/DrainBatch; never removed if present
//	cursor, event_count, hub_id, lock      delivered-then-removable   Remove only after all merges succeed and remaining==0
//	epoch, seq, run_id                     delivered-then-removable   Remove only after all merges succeed and remaining==0
//	dead_letters                           delivered-then-removable   Unit counter; accounted for by dead_letter.jsonl merge
//	index/                                 delivered-then-removable   Remove only if empty (os.Remove) after remaining==0
//	dead_letter.jsonl                      merged-into-parent (file)  Collision-safe rename to dead_letter-parked-<ns>.jsonl +
//	                                                                  add line count to parent dead_letters under parent lock
//	quarantine-*.jsonl                     merged-into-parent (file)  Collision-safe rename into parent outbox under lock
//	intent.corrupt-*, relocate_intent.corrupt-*
//	                                       merged-into-parent (file)  Collision-safe rename into parent outbox under lock
//	overflow, oversize                     merged-into-parent (int)   Add integer count to parent under lock, then remove
//	append_failed, sync_uncertain, commit_deferred
//	                                       merged-into-parent (byte)  Append byte count to parent under lock, then remove
//	intent, relocate_intent                kept                       In-flight WAL; never deleted by cleanup
//	relocation_history.jsonl               kept                       Append-only operator audit log; never deleted
//	period-* (subdirs)                     kept                       Child parked units drained separately
//	<any other / unknown entry>            kept                       Fail-safe default: never deleted; os.Remove keeps dir
type parkedFileClass int

const (
	parkedClassKept parkedFileClass = iota
	parkedClassRemovable
	parkedClassMergeFile
	parkedClassMergeIntCounter
	parkedClassMergeByteCounter
)

func classifyParkedEntry(name string, isDir bool) parkedFileClass {
	if isDir {
		if name == "index" {
			return parkedClassRemovable
		}
		// period-* subdirs and any unknown directory are kept.
		return parkedClassKept
	}
	switch name {
	case "staging.jsonl", "cursor", "hub_id", parkedEventCountName, "lock", "dead_letters", "epoch", "seq", "run_id":
		return parkedClassRemovable
	case "dead_letter.jsonl":
		return parkedClassMergeFile
	case "overflow", "oversize":
		return parkedClassMergeIntCounter
	case "append_failed", "sync_uncertain", "commit_deferred":
		return parkedClassMergeByteCounter
	case "intent", relocateIntentName, "relocation_history.jsonl":
		return parkedClassKept
	}
	if strings.HasPrefix(name, "quarantine-") && strings.HasSuffix(name, ".jsonl") {
		return parkedClassMergeFile
	}
	if strings.HasPrefix(name, "intent.corrupt-") || strings.HasPrefix(name, relocateIntentName+".corrupt-") {
		return parkedClassMergeFile
	}
	// finalizing-*.jsonl, ready-*.jsonl (if still present), and any unknown
	// file are never deleted by cleanup.
	return parkedClassKept
}

// dirHasParkedWork reports whether dir contains pending outbox files or
// mergeable retained files/counters awaiting transfer back into the parent.
func dirHasParkedWork(dir string) bool {
	if dirHasPendingOutboxFiles(dir) {
		return true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		switch classifyParkedEntry(e.Name(), e.IsDir()) {
		case parkedClassMergeFile, parkedClassMergeIntCounter, parkedClassMergeByteCounter:
			return true
		}
	}
	return false
}

// parkedSummary scans relocated/<hub>/ directories and returns the total
// undelivered parked event count and the number of distinct parked hubs.
func (o *AnalyticsOutbox) parkedSummary() (undelivered int64, hubCount int64, err error) {
	relocRoot := o.path(relocatedDirName)
	info, err := os.Lstat(relocRoot)
	if errors.Is(err, os.ErrNotExist) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("analytics outbox: %w", err)
	}
	if !info.IsDir() {
		return 0, 0, nil
	}
	hubs, err := os.ReadDir(relocRoot)
	if err != nil {
		return 0, 0, fmt.Errorf("analytics outbox: %w", err)
	}
	for _, h := range hubs {
		if !h.IsDir() {
			continue
		}
		hubDir := filepath.Join(relocRoot, h.Name())
		var hubTotal int64
		if dirHasPendingOutboxFiles(hubDir) {
			hubTotal += parkedUnitCount(hubDir)
		}
		if subEntries, rerr := os.ReadDir(hubDir); rerr == nil {
			for _, sub := range subEntries {
				if sub.IsDir() && strings.HasPrefix(sub.Name(), "period-") {
					subDir := filepath.Join(hubDir, sub.Name())
					if dirHasPendingOutboxFiles(subDir) {
						hubTotal += parkedUnitCount(subDir)
					}
				}
			}
		}
		if hubTotal > 0 {
			hubCount++
			undelivered += hubTotal
		}
	}
	return undelivered, hubCount, nil
}

func (o *AnalyticsOutbox) recomputeRelocatedUndeliveredLocked() error {
	undelivered, _, err := o.parkedSummary()
	if err != nil {
		return err
	}
	return o.writeFileAtomic(relocatedUndeliveredName, []byte(strconv.FormatInt(undelivered, 10)))
}

// hasParkedForHub reports whether relocated/<hubID>/ or any of its period-*
// subdirectories contains pending outbox files or mergeable retained files
// awaiting drain/cleanup. A directory left behind solely because it holds a
// non-allow-listed kept file returns false so subsequent ticks do not
// repeatedly re-run finalize and drain on an empty unit.
func (o *AnalyticsOutbox) hasParkedForHub(hubID string) bool {
	if o == nil || hubID == "" || validHubID(hubID) != nil {
		return false
	}
	parkRoot := filepath.Join(o.dir, relocatedDirName, hubID)
	info, err := os.Lstat(parkRoot)
	if err != nil || !info.IsDir() {
		return false
	}
	if dirHasParkedWork(parkRoot) {
		return true
	}
	entries, err := os.ReadDir(parkRoot)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "period-") {
			if dirHasParkedWork(filepath.Join(parkRoot, e.Name())) {
				return true
			}
		}
	}
	return false
}

// drainParkedForHub finalizes and drains any parked events under
// relocated/<verifiedHub>/ using the single-line GCP send function. When a
// parked unit is completely drained it is removed and relocated_undelivered
// is decremented.
func (o *AnalyticsOutbox) drainParkedForHub(ctx context.Context, verifiedHub string, send AnalyticsSendFunc) (int, error) {
	return o.drainParkedUnits(ctx, verifiedHub, func(po *AnalyticsOutbox) (int, error) {
		return po.Drain(ctx, send)
	})
}

// drainParkedBatchForHub finalizes and drains any parked events under
// relocated/<verifiedHub>/ using the Hub batch send function. When a parked
// unit is completely drained it is removed and relocated_undelivered is
// decremented.
func (o *AnalyticsOutbox) drainParkedBatchForHub(ctx context.Context, verifiedHub string, maxEvents, maxBytes int, send AnalyticsBatchSendFunc) (int, error) {
	return o.drainParkedUnits(ctx, verifiedHub, func(po *AnalyticsOutbox) (int, error) {
		return po.DrainBatch(ctx, maxEvents, maxBytes, send)
	})
}

func (o *AnalyticsOutbox) drainParkedUnits(ctx context.Context, verifiedHub string, drainFn func(po *AnalyticsOutbox) (int, error)) (int, error) {
	if !o.hasParkedForHub(verifiedHub) {
		return 0, nil
	}
	parkRoot := filepath.Join(o.dir, relocatedDirName, verifiedHub)
	var units []string
	if dirHasParkedWork(parkRoot) {
		units = append(units, parkRoot)
	}
	if entries, err := os.ReadDir(parkRoot); err == nil {
		var periods []string
		for _, e := range entries {
			if e.IsDir() && strings.HasPrefix(e.Name(), "period-") {
				subDir := filepath.Join(parkRoot, e.Name())
				if dirHasParkedWork(subDir) {
					periods = append(periods, subDir)
				}
			}
		}
		sort.Slice(periods, func(i, j int) bool {
			ni, ei := strconv.ParseInt(strings.TrimPrefix(filepath.Base(periods[i]), "period-"), 10, 64)
			nj, ej := strconv.ParseInt(strings.TrimPrefix(filepath.Base(periods[j]), "period-"), 10, 64)
			if ei == nil && ej == nil && ni != nj {
				return ni < nj
			}
			return periods[i] < periods[j]
		})
		units = append(units, periods...)
	}

	totalSent := 0
	var firstErr error
	for _, unitDir := range units {
		if ctx.Err() != nil {
			firstErr = ctx.Err()
			break
		}
		po := newOutboxHandle(unitDir, o.owner)
		po.now = o.now
		po.openFile = o.openFile
		po.fsyncFile = o.fsyncFile
		po.fsyncDir = o.fsyncDir
		po.link = o.link

		// Finalize any provisional lines under the verified hub ID.
		if fin, ferr := po.finalize(ctx, verifiedHub); ferr != nil {
			if firstErr == nil {
				firstErr = ferr
			}
		} else if fin > 0 {
			o.finalized.Add(int64(fin))
		}

		n, derr := drainFn(po)
		totalSent += n
		o.delivered.Add(po.delivered.Load())
		o.sendFailures.Add(po.sendFailures.Load())
		o.quarantined.Add(po.quarantined.Load())
		o.deadLetters.Add(po.deadLetters.Load())
		o.torn.Add(po.torn.Load())
		o.invalidLines.Add(po.invalidLines.Load())

		// Classify and merge every retained file/counter into the parent
		// outbox, then clean up only delivered-then-removable bookkeeping
		// files if remaining==0 and every merge succeeded. Any error leaves
		// the unit intact and is returned to the caller.
		if cerr := o.cleanupParkedUnit(po, unitDir, parkRoot); cerr != nil && firstErr == nil {
			firstErr = cerr
		}
		if derr != nil {
			if firstErr == nil {
				firstErr = derr
			}
			break
		}
	}

	// Remove parkRoot only if it is completely empty (os.Remove fails if any
	// pending files, period-* subdirs, or kept files remain).
	if err := os.Remove(parkRoot); err == nil {
		_ = o.fsyncDir(filepath.Join(o.dir, relocatedDirName))
	}
	// Remove relocated/ root if completely empty.
	relocRoot := filepath.Join(o.dir, relocatedDirName)
	if err := os.Remove(relocRoot); err == nil {
		_ = o.fsyncDir(o.dir)
	}

	if unlock, lerr := o.lock(); lerr == nil {
		_ = o.recomputeRelocatedUndeliveredLocked()
		unlock()
	}
	return totalSent, firstErr
}

// cleanupParkedUnit runs the generic fail-safe parked-unit cleanup according
// to the classification table above:
//  1. Merge every merged-into-parent file (collision-safe rename) and counter
//     (under the parent lock). Any error aborts immediately, leaving the unit
//     intact.
//  2. Count remaining pending events. Any read error aborts immediately.
//  3. Only when remaining==0 and every merge succeeded, remove only
//     delivered-then-removable bookkeeping files (and staging.jsonl only if
//     empty), then attempt os.Remove on unitDir (succeeds only when empty, so
//     all kept/unknown entries survive).
func (o *AnalyticsOutbox) cleanupParkedUnit(po *AnalyticsOutbox, unitDir, parkRoot string) error {
	entries, err := os.ReadDir(unitDir)
	if err != nil {
		return fmt.Errorf("analytics outbox: reading parked unit: %w", err)
	}

	// Phase 1: merge all retained files and counters into the parent outbox.
	for _, e := range entries {
		name := e.Name()
		cls := classifyParkedEntry(name, e.IsDir())
		switch cls {
		case parkedClassMergeFile:
			if o.parkedMergeHook != nil {
				if herr := o.parkedMergeHook(name); herr != nil {
					return herr
				}
			}
			if name == "dead_letter.jsonl" {
				if merr := o.mergeParkedDeadLetters(unitDir); merr != nil {
					return merr
				}
			} else {
				if merr := o.mergeParkedFileByRename(unitDir, name); merr != nil {
					return merr
				}
			}
		case parkedClassMergeIntCounter:
			if o.parkedMergeHook != nil {
				if herr := o.parkedMergeHook(name); herr != nil {
					return herr
				}
			}
			if merr := o.mergeParkedIntCounter(unitDir, name); merr != nil {
				return merr
			}
		case parkedClassMergeByteCounter:
			if o.parkedMergeHook != nil {
				if herr := o.parkedMergeHook(name); herr != nil {
					return herr
				}
			}
			if merr := o.mergeParkedByteCounter(unitDir, name); merr != nil {
				return merr
			}
		}
	}

	// Phase 2: verify no pending events remain (propagate any read error).
	remaining, countErr := countPendingEventsInDir(unitDir)
	if countErr != nil {
		return countErr
	}
	if remaining > 0 {
		return po.writeFileAtomic(parkedEventCountName, []byte(strconv.FormatInt(remaining, 10)))
	}

	// Phase 3: remove only delivered-then-removable bookkeeping entries.
	entries, err = os.ReadDir(unitDir)
	if err != nil {
		return fmt.Errorf("analytics outbox: re-reading parked unit: %w", err)
	}
	for _, e := range entries {
		name := e.Name()
		if classifyParkedEntry(name, e.IsDir()) != parkedClassRemovable {
			continue
		}
		p := filepath.Join(unitDir, name)
		if name == "staging.jsonl" {
			info, serr := os.Stat(p)
			if serr != nil && !errors.Is(serr, os.ErrNotExist) {
				return fmt.Errorf("analytics outbox: stat parked staging: %w", serr)
			}
			if serr == nil && info.Size() > 0 {
				continue
			}
		}
		_ = os.Remove(p)
	}
	if unitDir != parkRoot {
		_ = os.Remove(unitDir)
	}
	return nil
}

// mergeParkedFileByRename atomically moves a retained file (quarantine-*.jsonl,
// intent.corrupt-*, relocate_intent.corrupt-*) from unitDir into the parent
// outbox under the parent lock using a collision-safe name.
func (o *AnalyticsOutbox) mergeParkedFileByRename(unitDir, name string) error {
	src := filepath.Join(unitDir, name)
	if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("analytics outbox: stat parked %s: %w", name, err)
	}
	unlock, err := o.lock()
	if err != nil {
		return err
	}
	defer unlock()
	dst := o.path(name)
	if _, serr := os.Stat(dst); serr == nil {
		baseNS := o.now().UnixNano()
		if strings.HasSuffix(name, ".jsonl") {
			stem := strings.TrimSuffix(name, ".jsonl")
			dst = o.path(fmt.Sprintf("%s.%d.jsonl", stem, baseNS))
			for suffix := 1; ; suffix++ {
				if _, err := os.Stat(dst); errors.Is(err, os.ErrNotExist) {
					break
				}
				dst = o.path(fmt.Sprintf("%s.%d.%d.jsonl", stem, baseNS, suffix))
			}
		} else {
			dst = o.path(fmt.Sprintf("%s.%d", name, baseNS))
			for suffix := 1; ; suffix++ {
				if _, err := os.Stat(dst); errors.Is(err, os.ErrNotExist) {
					break
				}
				dst = o.path(fmt.Sprintf("%s.%d.%d", name, baseNS, suffix))
			}
		}
	} else if !errors.Is(serr, os.ErrNotExist) {
		return fmt.Errorf("analytics outbox: stat target %s: %w", name, serr)
	}
	if rerr := os.Rename(src, dst); rerr != nil {
		return fmt.Errorf("analytics outbox: preserving parked %s: %w", name, rerr)
	}
	if err := o.fsyncDir(o.dir); err != nil {
		return err
	}
	_ = o.fsyncDir(unitDir)
	return nil
}

// mergeParkedIntCounter adds an integer counter file (overflow, oversize) from
// unitDir into the parent outbox under the parent lock, removing the unit file
// only after the parent counter write succeeds.
func (o *AnalyticsOutbox) mergeParkedIntCounter(unitDir, name string) error {
	src := filepath.Join(unitDir, name)
	b, err := os.ReadFile(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("analytics outbox: reading parked %s: %w", name, err)
	}
	trimmed := strings.TrimSpace(string(b))
	var delta int64
	if trimmed != "" {
		delta, err = strconv.ParseInt(trimmed, 10, 64)
		if err != nil || delta < 0 {
			return fmt.Errorf("analytics outbox: malformed parked %s %q", name, trimmed)
		}
	}
	unlock, err := o.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if delta > 0 {
		cur, rerr := o.readInt(name)
		if rerr != nil {
			return rerr
		}
		if werr := o.writeFileAtomic(name, []byte(strconv.FormatInt(cur+delta, 10))); werr != nil {
			return werr
		}
	}
	if rerr := os.Remove(src); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		return fmt.Errorf("analytics outbox: removing merged parked %s: %w", name, rerr)
	}
	_ = o.fsyncDir(unitDir)
	return nil
}

// mergeParkedByteCounter adds a one-byte-per-event counter file (append_failed,
// sync_uncertain, commit_deferred) from unitDir into the parent outbox under
// the parent lock, removing the unit file only after the parent write syncs.
func (o *AnalyticsOutbox) mergeParkedByteCounter(unitDir, name string) error {
	src := filepath.Join(unitDir, name)
	info, err := os.Stat(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("analytics outbox: stat parked %s: %w", name, err)
	}
	delta := info.Size()
	unlock, err := o.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if delta > 0 {
		f, created, oerr := o.openCreateOwned(o.path(name), os.O_WRONLY|os.O_APPEND)
		if oerr != nil {
			return oerr
		}
		buf := bytes.Repeat([]byte{'x'}, int(delta))
		_, werr := f.Write(buf)
		if werr == nil {
			werr = o.fsyncFile(f)
		}
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			return fmt.Errorf("analytics outbox: merging parked %s: %w", name, werr)
		}
		if created {
			if serr := o.fsyncDir(o.dir); serr != nil {
				return serr
			}
		}
	}
	if rerr := os.Remove(src); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		return fmt.Errorf("analytics outbox: removing merged parked %s: %w", name, rerr)
	}
	_ = o.fsyncDir(unitDir)
	return nil
}

// mergeParkedDeadLetters atomically moves a parked unit's dead_letter.jsonl
// into the parent outbox under the parent lock using a collision-safe name
// (dead_letter-parked-<ns>.jsonl), updates the persisted dead_letters count,
// and syncs both directories. Using a single rename avoids crash-induced line
// duplication, never double-counts the in-memory deadLetters counter (already
// propagated from the parked handle), and preserves the source file untouched
// on any error.
func (o *AnalyticsOutbox) mergeParkedDeadLetters(unitDir string) error {
	dlPath := filepath.Join(unitDir, "dead_letter.jsonl")
	info, err := os.Stat(dlPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("analytics outbox: stat parked dead letters: %w", err)
	}
	if info.Size() == 0 {
		if rerr := os.Remove(dlPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return fmt.Errorf("analytics outbox: removing empty parked dead letters: %w", rerr)
		}
		return nil
	}
	lineCount, err := countFileLinesFrom(dlPath, 0)
	if err != nil {
		return err
	}
	unlock, err := o.lock()
	if err != nil {
		return err
	}
	defer unlock()

	baseNS := o.now().UnixNano()
	dst := o.path(fmt.Sprintf("dead_letter-parked-%d.jsonl", baseNS))
	for suffix := 1; ; suffix++ {
		if _, serr := os.Stat(dst); errors.Is(serr, os.ErrNotExist) {
			break
		} else if serr != nil {
			return fmt.Errorf("analytics outbox: stat dead letter target: %w", serr)
		}
		dst = o.path(fmt.Sprintf("dead_letter-parked-%d.%d.jsonl", baseNS, suffix))
	}

	if err := os.Rename(dlPath, dst); err != nil {
		return fmt.Errorf("analytics outbox: preserving parked dead letters: %w", err)
	}
	if lineCount > 0 {
		n, rerr := o.readInt("dead_letters")
		if rerr != nil {
			return rerr
		}
		if werr := o.writeFileAtomic("dead_letters", []byte(strconv.FormatInt(n+lineCount, 10))); werr != nil {
			return werr
		}
	}
	if err := o.fsyncDir(o.dir); err != nil {
		return err
	}
	_ = o.fsyncDir(unitDir)
	return nil
}

// validHubID bounds a hub ID taken from an unauthenticated /healthz body
// using the shared telemetrycontract validator.
func validHubID(id string) error {
	if err := telemetrycontract.ValidateHubID(id); err != nil {
		return fmt.Errorf("analytics outbox: %w", err)
	}
	return nil
}

// ensureNoPendingRelocateIntent checks whether a half-executed relocate_intent
// exists on disk and, if so, recovers it under the outbox lock before Drain or
// DrainBatch touches active ready files or the cursor. If recovery fails, the
// active drain is skipped so the cursor can never advance past partially-parked
// ready files.
func (o *AnalyticsOutbox) ensureNoPendingRelocateIntent() error {
	if _, err := os.Stat(o.path(relocateIntentName)); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("analytics outbox: %w", err)
	}
	unlock, err := o.lock()
	if err != nil {
		return err
	}
	defer unlock()
	return o.recoverRelocateIntentLocked()
}

// PinnedHubID returns the pinned hub ID, or "".
func (o *AnalyticsOutbox) PinnedHubID() string {
	if o == nil {
		return ""
	}
	id, _ := o.readTrimmed("hub_id")
	return id
}

// finalize and Drain must be called from one goroutine, sequentially (the
// pipeline's drainer): Drain reads ready files and the cursor without the
// lock, and only finalize creates finalizing and ready files (rotating
// staging under the lock, streaming outside it).
//
// finalize moves staging lines to a new ready file as final bytes: lines
// that carry hub_id (written by an older build) are copied unchanged;
// lines without it get the pinned hub ID and are re-marshaled.
//
// verifiedHub is the caller's process-local authorization: the hub ID this
// process resolved and found equal to the pin (AnalyticsDrainer). finalize
// does nothing (ErrAnalyticsHubNotVerified) unless verifiedHub equals the
// pin, and nothing (ErrAnalyticsOutboxRelocated) once a relocation is
// recorded -- checked under the outbox lock at rotation and again before
// each ready file is committed, so a relocation recorded by another
// process after this one verified is never bypassed.
// Undecodable (torn or invalid) lines are kept in the dead-letter file and
// counted, persisted together with the ready-file commit. A crash after the
// ready file is synced but before staging is truncated repeats the copy;
// the duplicate lines are byte-identical, which is neutral downstream.
//
// finalize is unexported on purpose: the only production caller is the
// AnalyticsDrainer, which passes the hub it verified through its resolver
// (VerifiedHubID); no other package can finalize with a bare string. It
// stops between files when ctx is done. Once authorized, leftover
// finalizing files are streamed even when rotation is held or fails (a
// stuck intent stalls only staging, not what is already rotated).
func (o *AnalyticsOutbox) finalize(ctx context.Context, verifiedHub string) (int, error) {
	if o == nil {
		return 0, errNilOutbox
	}
	// Under the lock, only recover an intent and rotate staging to a
	// finalizing file (cheap renames), so appenders never wait for the
	// copy. The finalizing files are then streamed into ready files
	// without the lock. One drainer per home is expected; a second one
	// sharing the home can only produce byte-identical duplicate lines
	// (each ready file is committed under the lock with a fresh number).
	hubID, rotErr := o.rotateStaging(verifiedHub)
	if errors.Is(rotErr, ErrAnalyticsOutboxRelocated) || errors.Is(rotErr, ErrAnalyticsHubNotVerified) {
		return 0, rotErr
	}
	if hubID == "" {
		return 0, rotErr
	}
	files, err := o.finalizingFiles()
	if err != nil {
		return 0, errors.Join(rotErr, err)
	}
	total := 0
	for _, name := range files {
		if err := ctx.Err(); err != nil {
			return total, errors.Join(rotErr, err)
		}
		n, err := o.finalizeFile(name, hubID)
		total += n
		if err != nil {
			o.finalized.Add(int64(total))
			return total, errors.Join(rotErr, err)
		}
	}
	o.finalized.Add(int64(total))
	return total, rotErr
}

// rotateStaging checks the finalize authorization, then renames a
// non-empty staging file to finalizing-<n>.jsonl under the lock, after
// recovering any intent (its line is then either committed or absent). It
// returns the pinned hub ID once authorized, even when rotation itself
// fails (leftover finalizing files are still streamed).
func (o *AnalyticsOutbox) rotateStaging(verifiedHub string) (string, error) {
	unlock, err := o.lock()
	if err != nil {
		return "", err
	}
	defer unlock()
	if err := o.recoverRelocateIntentLocked(); err != nil {
		return "", err
	}
	if err := o.authorizedLocked(verifiedHub); err != nil {
		return "", err
	}
	o.sweepTempLocked()
	hubID := verifiedHub
	if err := o.recoverIntentLocked(); err != nil {
		return hubID, err
	}
	info, err := os.Stat(o.path("staging.jsonl"))
	if errors.Is(err, os.ErrNotExist) || err == nil && info.Size() == 0 {
		return hubID, nil
	}
	if err != nil {
		return hubID, fmt.Errorf("analytics outbox: %w", err)
	}
	// Monotonic name among existing finalizing files (highest + 1,
	// zero-padded so lexical order is numeric order); numbers restart once
	// all are finalized, which is safe because only the drainer goroutine
	// creates and consumes them. An existing file is never replaced.
	existing, err := o.finalizingFiles()
	if err != nil {
		return hubID, err
	}
	next := int64(1)
	if len(existing) > 0 {
		last := existing[len(existing)-1]
		n, perr := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(last, "finalizing-"), ".jsonl"), 10, 64)
		if perr != nil {
			return hubID, fmt.Errorf("analytics outbox: unexpected file %s", last)
		}
		next = n + 1
	}
	name := fmt.Sprintf("finalizing-%020d.jsonl", next)
	if _, err := os.Stat(o.path(name)); err == nil {
		return hubID, fmt.Errorf("analytics outbox: %s already exists", name)
	}
	if err := os.Rename(o.path("staging.jsonl"), o.path(name)); err != nil {
		return hubID, fmt.Errorf("analytics outbox: rotating staging: %w", err)
	}
	return hubID, o.fsyncDir(o.dir)
}

// sweepTempLocked removes leftover .ready.tmp-* files older than sweepAge
// (a crash between linking a ready file and removing its temp name, or
// mid-fill). Younger ones may belong to a commit in progress in another
// process and are kept. Best effort; the caller holds the lock.
func (o *AnalyticsOutbox) sweepTempLocked() {
	tmps, err := filepath.Glob(o.path(".ready.tmp-*"))
	if err != nil {
		return
	}
	for _, t := range tmps {
		if info, err := os.Lstat(t); err == nil && o.now().Sub(info.ModTime()) >= o.sweepAge {
			_ = os.Remove(t)
		}
	}
}

// authorizedLocked reports whether a finalize authorized by verifiedHub
// may proceed: no relocation recorded and verifiedHub equal to the pin.
// The caller holds the lock.
func (o *AnalyticsOutbox) authorizedLocked(verifiedHub string) error {
	relocated, err := o.readRelocatedMarker()
	if err != nil {
		return err
	}
	if relocated != "" {
		return ErrAnalyticsOutboxRelocated
	}
	pinned, err := o.readTrimmed("hub_id")
	if err != nil {
		return err
	}
	if verifiedHub == "" || pinned != verifiedHub {
		return ErrAnalyticsHubNotVerified
	}
	return nil
}

// finalizingFiles lists finalizing files oldest first (including leftovers
// from a crash mid-finalize).
func (o *AnalyticsOutbox) finalizingFiles() ([]string, error) {
	entries, err := os.ReadDir(o.dir)
	if err != nil {
		return nil, fmt.Errorf("analytics outbox: %w", err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "finalizing-") && strings.HasSuffix(e.Name(), ".jsonl") {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out) // zero-padded numbers: lexical order is numeric order
	return out, nil
}

// finalizeFile streams one finalizing file into a new ready file (lines
// with hub_id copied byte for byte, others stamped and re-marshaled,
// undecodable lines dead-lettered and counted), then removes it. A crash after
// the ready file is renamed but before the remove repeats the copy; the
// duplicate lines are byte-identical, which is neutral downstream.
func (o *AnalyticsOutbox) finalizeFile(name, hubID string) (int, error) {
	src, err := os.Open(o.path(name))
	if err != nil {
		return 0, fmt.Errorf("analytics outbox: %w", err)
	}
	defer func() { _ = src.Close() }()
	var dead []deadLine
	n := 0
	errNothing := errors.New("nothing to finalize")
	err = o.writeFileFromCommit(o.dir, "ready", func(w io.Writer) error {
		r := bufio.NewReaderSize(src, 64<<10)
		for {
			line, readErr := r.ReadBytes('\n')
			line = bytes.TrimSuffix(line, []byte("\n"))
			if len(line) > 0 {
				var ev telemetrycontract.UsageEvent
				final := line
				uerr := telemetrycontract.Unmarshal(line, &ev)
				if uerr == nil && ev.HubID == "" {
					ev.HubID = hubID
					final, uerr = telemetrycontract.Marshal(&ev)
				}
				if uerr != nil {
					// A torn fragment (no newline: a crashed writer) or a
					// complete line this build cannot accept (e.g. written
					// by an older build): never drop it -- keep it for the
					// dead-letter file, persisted with the commit below so
					// a refused or failed commit does not count it twice.
					dead = append(dead, deadLine{line: append([]byte(nil), line...), torn: readErr != nil})
				} else {
					if _, werr := w.Write(append(final, '\n')); werr != nil {
						return werr
					}
					n++
				}
			}
			if readErr != nil {
				if errors.Is(readErr, io.EOF) {
					break
				}
				return readErr
			}
		}
		if n == 0 {
			return errNothing
		}
		return nil
	}, func(link func(dst string) error) error {
		// Under the lock: re-check the authorization right before the
		// ready file appears (another process may have recorded a
		// relocation since rotation), and pick the ready number here, so
		// two drainers sharing a home never choose the same name.
		unlock, err := o.lock()
		if err != nil {
			return err
		}
		defer unlock()
		if err := o.authorizedLocked(hubID); err != nil {
			return err
		}
		next, err := o.nextReadyNumber()
		if err != nil {
			return err
		}
		if err := link(o.path(readyName(next))); err != nil {
			return err
		}
		return o.persistDeadLocked(dead)
	})
	if errors.Is(err, errNothing) {
		// Only dead lines: nothing becomes ready; persist them and retire
		// the finalizing file.
		unlock, lerr := o.lock()
		if lerr != nil {
			return 0, lerr
		}
		err = o.persistDeadLocked(dead)
		unlock()
	}
	if err != nil {
		return 0, err
	}
	if err := os.Remove(o.path(name)); err != nil {
		return n, fmt.Errorf("analytics outbox: %w", err)
	}
	return n, o.fsyncDir(o.dir)
}

func readyName(n int64) string { return fmt.Sprintf("ready-%d.jsonl", n) }

// readyFiles lists ready file numbers in ascending order.
func (o *AnalyticsOutbox) readyFiles() ([]int64, error) {
	entries, err := os.ReadDir(o.dir)
	if err != nil {
		return nil, fmt.Errorf("analytics outbox: %w", err)
	}
	var out []int64
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "ready-") || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(name, "ready-"), ".jsonl"), 10, 64)
		if err == nil {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

func (o *AnalyticsOutbox) nextReadyNumber() (int64, error) {
	files, err := o.readyFiles()
	if err != nil {
		return 0, err
	}
	// Never hand out a number the cursor still points into (a stale cursor at
	// offset > 0 after an interrupted quarantine or delete), nor one a ready or
	// quarantine file already uses.
	cursorFile, cursorOffset, err := o.readCursor()
	if err != nil {
		return 0, err
	}
	next := cursorFile
	if cursorOffset > 0 {
		next = cursorFile + 1
	}
	if len(files) > 0 && files[len(files)-1] >= next {
		next = files[len(files)-1] + 1
	}
	if q, err := o.highestQuarantine(); err != nil {
		return 0, err
	} else if q >= next {
		next = q + 1
	}
	if next < 1 {
		next = 1
	}
	return next, nil
}

// highestQuarantine returns the highest N among quarantine-N*.jsonl files
// (0 if none).
func (o *AnalyticsOutbox) highestQuarantine() (int64, error) {
	matches, err := filepath.Glob(o.path("quarantine-*.jsonl"))
	if err != nil {
		return 0, fmt.Errorf("analytics outbox: %w", err)
	}
	var high int64
	for _, m := range matches {
		num := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(m), "quarantine-"), ".jsonl")
		if i := strings.IndexByte(num, '.'); i >= 0 {
			num = num[:i]
		}
		if n, err := strconv.ParseInt(num, 10, 64); err == nil && n > high {
			high = n
		}
	}
	return high, nil
}

// permanentSendError marks a send failure the destination will repeat for
// the same bytes (invalid argument, oversized entry, unparsable line).
type permanentSendError struct{ err error }

func (e permanentSendError) Error() string { return "permanent: " + e.err.Error() }
func (e permanentSendError) Unwrap() error { return e.err }

// PermanentSendError wraps err as a permanent send failure.
func PermanentSendError(err error) error { return permanentSendError{err} }

// IsPermanentSendError reports whether err was wrapped by PermanentSendError.
func IsPermanentSendError(err error) bool {
	var p permanentSendError
	return errors.As(err, &p)
}

// deadLetter durably appends a permanently rejected line to
// dead_letter.jsonl and increments the persisted dead_letters count. A
// crash (or a failed rename/cursor write) right after it can make the next
// pass dead-letter the same line again: lines are never lost, but the count
// can exceed the number of distinct lines. The
// file counts against the outbox cap (retainedBytes), so a destination
// that rejects everything ends in visible overflow, not unbounded disk.
// deadLine is an undecodable line collected by finalizeFile; torn marks a
// fragment without a newline.
type deadLine struct {
	line []byte
	torn bool
}

// persistDeadLocked writes dead lines collected during one finalizeFile
// (the caller holds the lock) and counts them.
func (o *AnalyticsOutbox) persistDeadLocked(dead []deadLine) error {
	for _, d := range dead {
		if err := o.deadLetter(d.line); err != nil {
			return err
		}
		if d.torn {
			o.torn.Add(1)
		} else {
			o.invalidLines.Add(1)
		}
	}
	return nil
}

func (o *AnalyticsOutbox) deadLetter(line []byte) error {
	if err := o.appendLine("dead_letter.jsonl", line); err != nil {
		return err
	}
	o.deadLetters.Add(1)
	n, _ := o.readInt("dead_letters")
	return o.writeFileAtomic("dead_letters", []byte(strconv.FormatInt(n+1, 10)))
}

// retainedBytes is everything the outbox keeps on disk for events:
// undelivered bytes plus dead-lettered and quarantined files. The cap
// applies to it.
func (o *AnalyticsOutbox) retainedBytes() (int64, error) {
	pending, _, err := o.pendingBytes()
	if err != nil {
		return 0, err
	}
	kept, err := o.keptBytes()
	return pending + kept, err
}

// keptBytes sums dead-letter and quarantine files (kept, not delivered).
func (o *AnalyticsOutbox) keptBytes() (int64, error) {
	entries, err := os.ReadDir(o.dir)
	if err != nil {
		return 0, fmt.Errorf("analytics outbox: %w", err)
	}
	var kept int64
	for _, e := range entries {
		name := e.Name()
		if name == "dead_letter.jsonl" || strings.HasPrefix(name, "dead_letter-parked-") || strings.HasPrefix(name, "quarantine-") {
			if info, err := e.Info(); err == nil {
				kept += info.Size()
			}
		}
	}
	return kept, nil
}

func (o *AnalyticsOutbox) readCursor() (file, offset int64, err error) {
	s, err := o.readTrimmed("cursor")
	if err != nil || s == "" {
		return 0, 0, err
	}
	a, b, ok := strings.Cut(s, " ")
	if !ok {
		return 0, 0, fmt.Errorf("analytics outbox: malformed cursor %q", s)
	}
	if file, err = strconv.ParseInt(a, 10, 64); err == nil {
		offset, err = strconv.ParseInt(b, 10, 64)
	}
	if err != nil {
		return 0, 0, fmt.Errorf("analytics outbox: malformed cursor %q", s)
	}
	return file, offset, nil
}

func (o *AnalyticsOutbox) writeCursor(file, offset int64) error {
	return o.writeFileAtomic("cursor", []byte(fmt.Sprintf("%d %d", file, offset)))
}

// advanceCursor updates the cursor to (file, offset) under the outbox lock,
// only if it moves forward relative to the currently persisted position.
func (o *AnalyticsOutbox) advanceCursor(file, offset int64) error {
	unlock, err := o.lock()
	if err != nil {
		return err
	}
	defer unlock()
	curFile, curOffset, err := o.readCursor()
	if err == nil && (curFile > file || (curFile == file && curOffset > offset)) {
		return nil
	}
	return o.writeCursor(file, offset)
}

// AnalyticsSendFunc delivers one final event line. A nil error means the
// destination accepted it; an error wrapped by PermanentSendError means it
// never will (the line is dead-lettered); any other error is retried.
type AnalyticsSendFunc func(ctx context.Context, line []byte) error

// BatchSendOutcome describes the destination's per-line disposition of one
// batch of ready outbox lines.
type BatchSendOutcome struct {
	// RejectedIndices lists 0-based indices into the batch slice that the
	// destination permanently rejected; each is dead-lettered and not retried.
	RejectedIndices []int
}

// AnalyticsBatchSendFunc delivers an ordered batch of final event lines.
// A nil error means the batch was acknowledged: lines not listed in
// outcome.RejectedIndices are counted delivered and rejected lines are
// dead-lettered. A non-nil error means the batch was not acknowledged: if
// IsPermanentSendError(err) is true, every line in the batch is dead-lettered;
// otherwise the cursor does not advance and the exact same bytes are retried
// on the next drain.
type AnalyticsBatchSendFunc func(ctx context.Context, lines [][]byte) (BatchSendOutcome, error)

// DrainBatch sends ready lines in order from the cursor in batches bounded by
// maxEvents and maxBytes (JSON array payload bytes excluding outer envelope),
// committing the cursor under the outbox lock after each acknowledged batch
// and deleting a ready file once fully sent. It stops at the first transient
// send error without advancing the cursor, so the next drain replays the exact
// same bytes and event IDs. Called only from the pipeline's drainer goroutine.
func (o *AnalyticsOutbox) DrainBatch(ctx context.Context, maxEvents, maxBytes int, send AnalyticsBatchSendFunc) (int, error) {
	if o == nil {
		return 0, errNilOutbox
	}
	if err := o.ensureNoPendingRelocateIntent(); err != nil {
		return 0, err
	}
	if maxEvents <= 0 {
		maxEvents = telemetrycontract.UsageIngestMaxBatchEvents
	}
	if maxBytes <= 0 {
		maxBytes = telemetrycontract.UsageIngestMaxBatchBytes
	}
	files, err := o.readyFiles()
	if err != nil {
		return 0, err
	}
	curFile, curOffset, err := o.readCursor()
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, n := range files {
		if n < curFile {
			// Fully sent before a crash interrupted the delete.
			_ = os.Remove(o.path(readyName(n)))
			continue
		}
		offset := int64(0)
		if n == curFile {
			offset = curOffset
		}
		f, err := o.openFile(o.path(readyName(n)))
		if err != nil {
			return sent, fmt.Errorf("analytics outbox: %w", err)
		}
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			_ = f.Close()
			return sent, fmt.Errorf("analytics outbox: %w", err)
		}
		r := bufio.NewReaderSize(f, 64<<10)
		var batch [][]byte
		batchBytes := 0
		batchEndOffset := offset

		flushBatch := func() error {
			if len(batch) == 0 {
				return nil
			}
			outcome, serr := send(ctx, batch)
			if serr != nil {
				o.sendFailures.Add(1)
				if !IsPermanentSendError(serr) {
					return serr
				}
				for _, line := range batch {
					if derr := o.deadLetter(line); derr != nil {
						return derr
					}
				}
			} else {
				rejected := make(map[int]struct{}, len(outcome.RejectedIndices))
				for _, idx := range outcome.RejectedIndices {
					if idx >= 0 && idx < len(batch) {
						rejected[idx] = struct{}{}
					}
				}
				for i, line := range batch {
					if _, isRej := rejected[i]; isRej {
						o.sendFailures.Add(1)
						if derr := o.deadLetter(line); derr != nil {
							return derr
						}
					} else {
						sent++
						o.delivered.Add(1)
					}
				}
			}
			if werr := o.advanceCursor(n, batchEndOffset); werr != nil {
				return werr
			}
			batch = batch[:0]
			batchBytes = 0
			return nil
		}

		truncated := false
		for {
			if err := ctx.Err(); err != nil {
				_ = f.Close()
				return sent, err
			}
			line, readErr := r.ReadBytes('\n')
			if readErr == nil {
				body := line[:len(line)-1]
				if len(body) == 0 {
					offset += int64(len(line))
					batchEndOffset = offset
					if len(batch) == 0 {
						if err := o.advanceCursor(n, offset); err != nil {
							_ = f.Close()
							return sent, err
						}
					}
					continue
				}
				entryBytes := len(body)
				if len(batch) > 0 {
					entryBytes++ // JSON comma separator
				}
				if len(batch) > 0 && (len(batch) >= maxEvents || batchBytes+entryBytes > maxBytes) {
					if err := flushBatch(); err != nil {
						_ = f.Close()
						return sent, err
					}
					entryBytes = len(body)
				}
				batch = append(batch, body)
				batchBytes += entryBytes
				offset += int64(len(line))
				batchEndOffset = offset
				if len(batch) >= maxEvents {
					if err := flushBatch(); err != nil {
						_ = f.Close()
						return sent, err
					}
				}
				continue
			}
			if !errors.Is(readErr, io.EOF) {
				_ = f.Close()
				return sent, fmt.Errorf("analytics outbox: reading %s: %w", readyName(n), readErr)
			}
			truncated = len(line) > 0
			break
		}
		if err := flushBatch(); err != nil {
			_ = f.Close()
			return sent, err
		}
		_ = f.Close()
		if truncated {
			o.quarantined.Add(1)
			target := o.path(fmt.Sprintf("quarantine-%d.jsonl", n))
			if _, err := os.Stat(target); err == nil {
				target = o.path(fmt.Sprintf("quarantine-%d.%d.jsonl", n, o.now().UnixNano()))
			}
			if err := os.Rename(o.path(readyName(n)), target); err != nil {
				return sent, fmt.Errorf("analytics outbox: quarantining %s: %w", readyName(n), err)
			}
			if err := syncDir(o.dir); err != nil {
				return sent, err
			}
			if err := o.advanceCursor(n+1, 0); err != nil {
				return sent, err
			}
			continue
		}
		if err := o.advanceCursor(n+1, 0); err != nil {
			return sent, err
		}
		if err := os.Remove(o.path(readyName(n))); err != nil && !errors.Is(err, os.ErrNotExist) {
			return sent, fmt.Errorf("analytics outbox: %w", err)
		}
		if err := syncDir(o.dir); err != nil {
			return sent, err
		}
	}
	return sent, nil
}

// Drain sends ready lines in order from the cursor, committing the cursor
// after each accepted line and deleting a ready file once fully sent. It
// stops at the first send error and returns it; the same bytes are sent
// again next time. Called only from the pipeline's drainer goroutine.
func (o *AnalyticsOutbox) Drain(ctx context.Context, send AnalyticsSendFunc) (int, error) {
	if o == nil {
		return 0, errNilOutbox
	}
	if err := o.ensureNoPendingRelocateIntent(); err != nil {
		return 0, err
	}
	files, err := o.readyFiles()
	if err != nil {
		return 0, err
	}
	curFile, curOffset, err := o.readCursor()
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, n := range files {
		if n < curFile {
			// Fully sent before a crash interrupted the delete.
			_ = os.Remove(o.path(readyName(n)))
			continue
		}
		offset := int64(0)
		if n == curFile {
			offset = curOffset
		}
		f, err := o.openFile(o.path(readyName(n)))
		if err != nil {
			return sent, fmt.Errorf("analytics outbox: %w", err)
		}
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			_ = f.Close()
			return sent, fmt.Errorf("analytics outbox: %w", err)
		}
		r := bufio.NewReaderSize(f, 64<<10)
		truncated := false
		for {
			if err := ctx.Err(); err != nil {
				_ = f.Close()
				return sent, err
			}
			line, readErr := r.ReadBytes('\n')
			if readErr == nil {
				if body := line[:len(line)-1]; len(body) > 0 {
					if err := send(ctx, body); err != nil {
						o.sendFailures.Add(1)
						if !IsPermanentSendError(err) {
							_ = f.Close()
							return sent, err
						}
						// The destination will never accept this line:
						// keep it in the dead-letter file (counted) and move
						// on instead of blocking every later event.
						if derr := o.deadLetter(body); derr != nil {
							_ = f.Close()
							return sent, derr
						}
					} else {
						sent++
						o.delivered.Add(1)
					}
				}
				offset += int64(len(line))
				if err := o.writeCursor(n, offset); err != nil {
					_ = f.Close()
					return sent, err
				}
				continue
			}
			if !errors.Is(readErr, io.EOF) {
				// A read failure is never completion: keep the cursor and
				// the file, and retry later.
				_ = f.Close()
				return sent, fmt.Errorf("analytics outbox: reading %s: %w", readyName(n), readErr)
			}
			// Clean EOF. Only a complete-line boundary finishes the file;
			// leftover bytes mean the file was truncated.
			truncated = len(line) > 0
			break
		}
		_ = f.Close()
		if truncated {
			// Ready files are written whole, so a partial tail is
			// corruption: keep the file byte-for-byte as quarantine-N for
			// explicit recovery (never sent, never counted delivered), and
			// move on so later events are not blocked behind it.
			o.quarantined.Add(1)
			target := o.path(fmt.Sprintf("quarantine-%d.jsonl", n))
			if _, err := os.Stat(target); err == nil {
				// Never overwrite kept bytes.
				target = o.path(fmt.Sprintf("quarantine-%d.%d.jsonl", n, o.now().UnixNano()))
			}
			if err := os.Rename(o.path(readyName(n)), target); err != nil {
				return sent, fmt.Errorf("analytics outbox: quarantining %s: %w", readyName(n), err)
			}
			if err := syncDir(o.dir); err != nil {
				return sent, err
			}
			if err := o.writeCursor(n+1, 0); err != nil {
				return sent, err
			}
			continue
		}
		if err := o.writeCursor(n+1, 0); err != nil {
			return sent, err
		}
		if err := os.Remove(o.path(readyName(n))); err != nil && !errors.Is(err, os.ErrNotExist) {
			return sent, fmt.Errorf("analytics outbox: %w", err)
		}
		if err := syncDir(o.dir); err != nil {
			return sent, err
		}
	}
	return sent, nil
}

// analyticsExpireBatch bounds how many index entries one lock hold
// removes, so appenders (lock wait 2 s) never starve behind expiry.
const analyticsExpireBatch = 500

// ExpireIndex removes occurrence index entries older than the index TTL,
// then the oldest entries beyond the entry cap. It lists the index without
// the lock and removes candidates in short locked batches, re-checking
// each entry's age under the lock (an appender may have just updated it).
func (o *AnalyticsOutbox) ExpireIndex() (removed int, err error) {
	if o == nil {
		return 0, errNilOutbox
	}
	entries, err := os.ReadDir(o.indexDir())
	if err != nil {
		return 0, fmt.Errorf("analytics outbox: %w", err)
	}
	cutoff := o.now().Add(-o.indexTTL)
	var expired, keep []indexAge
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			// Remove if still older than the cutoff under the lock.
			expired = append(expired, indexAge{e.Name(), cutoff})
		} else {
			keep = append(keep, indexAge{e.Name(), info.ModTime()})
		}
	}
	if excess := len(keep) - o.indexMax; excess > 0 {
		sort.Slice(keep, func(i, j int) bool { return keep[i].mod.Before(keep[j].mod) })
		for _, a := range keep[:excess] {
			// Evict only if unchanged since listing.
			expired = append(expired, indexAge{a.name, a.mod.Add(time.Nanosecond)})
		}
	}
	batch := o.expireBatch
	if batch <= 0 {
		batch = analyticsExpireBatch
	}
	for start := 0; start < len(expired); start += batch {
		end := start + batch
		if end > len(expired) {
			end = len(expired)
		}
		if o.beforeExpireBatch != nil {
			o.beforeExpireBatch()
		}
		n, err := o.removeIndexBatch(expired[start:end])
		removed += n
		if err != nil {
			return removed, err
		}
	}
	return removed, nil
}

// indexAge is an index entry name with the modification-time limit below
// which it may be removed.
type indexAge struct {
	name string
	mod  time.Time
}

// removeIndexBatch removes the named entries under one lock hold, each only
// if its current mtime is still before the recorded limit.
func (o *AnalyticsOutbox) removeIndexBatch(batch []indexAge) (int, error) {
	unlock, err := o.lock()
	if err != nil {
		return 0, err
	}
	defer unlock()
	removed := 0
	for _, a := range batch {
		p := filepath.Join(o.indexDir(), a.name)
		info, err := os.Stat(p)
		if err != nil || !info.ModTime().Before(a.mod) {
			continue
		}
		if os.Remove(p) == nil {
			removed++
		}
	}
	if removed > 0 {
		return removed, o.fsyncDir(o.indexDir())
	}
	return 0, nil
}

// OutboxLedger is a typed, read-only snapshot of the outbox's on-disk
// ledger: everything shared by all producer processes and kept across
// restarts. It is the only supported way for other code (WP3 diagnostics)
// to read the ledger; the file names stay private here.
type OutboxLedger struct {
	Dir         string
	Epoch       string // never "" for an opened outbox
	LastSeq     int64  // last allocated producer_seq
	PinnedHubID string // "" until pinned
	// RelocatedHubID is the first CONFIRMED hub ID differing from the pin
	// ("" unless relocated); sticky: while set, new appends and finalize
	// are refused.
	RelocatedHubID string

	// HubMismatchTotal counts confirmed relocations recorded;
	// RelocatedRefusedTotal counts append attempts refused while a legacy
	// sticky relocated marker was present. RelocatedUndelivered is the
	// persisted count of events currently parked under relocated/<hub>/,
	// and RelocatedHubCount is the number of distinct parked hub dirs.
	HubMismatchTotal      int64
	RelocatedRefusedTotal int64
	RelocatedUndelivered  int64
	RelocatedHubCount     int64

	OverflowTotal, OversizeTotal, AppendFailedTotal, DeadLettersTotal int64
	SyncUncertainTotal, CommitDeferredTotal                           int64

	QuarantineFiles int64 // truncated ready files kept as quarantine-N.jsonl

	Held          bool  // an unresolved append intent is on disk
	PendingBytes  int64 // undelivered: staging, finalizing, ready past the cursor
	RetainedBytes int64 // PendingBytes (same read) + dead-letter + quarantine files
	// OldestPending is the oldest pending file's modification time; zero
	// when nothing is pending.
	OldestPending time.Time
}

// LedgerSnapshot reads every ledger value once under the outbox lock, so
// the values are consistent with respect to producers (no in-flight append
// or rotation between them); the drainer works without the lock, so drain
// progress (cursor, a dead letter, a deleted ready file) may be mid-step.
// A counter file that does not exist yet reads as 0; any other read or
// parse error, or ErrAnalyticsOutboxLocked, is returned.
func (o *AnalyticsOutbox) LedgerSnapshot() (OutboxLedger, error) {
	if o == nil {
		return OutboxLedger{}, errNilOutbox
	}
	unlock, err := o.lock()
	if err != nil {
		return OutboxLedger{Dir: o.dir}, err
	}
	defer unlock()
	return o.ledgerLocked()
}

// ledgerLocked reads the ledger; the caller holds the lock.
func (o *AnalyticsOutbox) ledgerLocked() (OutboxLedger, error) {
	d := OutboxLedger{Dir: o.dir}
	var err error
	if d.Epoch, err = o.readTrimmed("epoch"); err != nil {
		return d, err
	}
	if d.Epoch == "" {
		return d, errors.New("analytics outbox: epoch missing")
	}
	if d.PinnedHubID, err = o.readTrimmed("hub_id"); err != nil {
		return d, err
	}
	if d.RelocatedHubID, err = o.readRelocatedMarker(); err != nil {
		return d, err
	}
	for name, dst := range map[string]*int64{
		"seq": &d.LastSeq, "overflow": &d.OverflowTotal, "oversize": &d.OversizeTotal, "dead_letters": &d.DeadLettersTotal,
		"hub_mismatch": &d.HubMismatchTotal, "relocated_refused": &d.RelocatedRefusedTotal,
		relocatedUndeliveredName: &d.RelocatedUndelivered,
	} {
		if *dst, err = o.readInt(name); err != nil {
			return d, err
		}
	}
	if _, hubCount, perr := o.parkedSummary(); perr == nil {
		d.RelocatedHubCount = hubCount
	}
	for name, dst := range map[string]*int64{
		"append_failed": &d.AppendFailedTotal, "sync_uncertain": &d.SyncUncertainTotal, "commit_deferred": &d.CommitDeferredTotal,
	} {
		if *dst, err = o.byteCounter(name); err != nil {
			return d, err
		}
	}
	if _, err := os.Stat(o.path("intent")); err == nil {
		d.Held = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return d, fmt.Errorf("analytics outbox: %w", err)
	}
	if d.PendingBytes, d.OldestPending, err = o.pendingBytes(); err != nil {
		return d, err
	}
	kept, err := o.keptBytes()
	if err != nil {
		return d, err
	}
	d.RetainedBytes = d.PendingBytes + kept
	if q, err := filepath.Glob(o.path("quarantine-*.jsonl")); err == nil {
		d.QuarantineFiles = int64(len(q))
	}
	return d, nil
}

// byteCounter reads a one-byte-per-event counter file (its size).
func (o *AnalyticsOutbox) byteCounter(name string) (int64, error) {
	info, err := os.Stat(o.path(name))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("analytics outbox: %w", err)
	}
	return info.Size(), nil
}

// MemoryStats returns only this process's in-memory counters (no disk
// access); the Persisted*/disk-derived fields are left zero. Use
// LedgerSnapshot for the ledger.
func (o *AnalyticsOutbox) MemoryStats() AnalyticsOutboxStats {
	if o == nil {
		return AnalyticsOutboxStats{}
	}
	s := AnalyticsOutboxStats{
		Appended:          o.appended.Load(),
		CertainDuplicates: o.certainDup.Load(),
		Overflow:          o.overflow.Load(),
		AppendFailed:      o.appendFailed.Load(),
		Finalized:         o.finalized.Load(),
		Delivered:         o.delivered.Load(),
		SendFailures:      o.sendFailures.Load(),
		Torn:              o.torn.Load(),
		HubIDMismatch:     o.hubIDMismatch.Load(),
		RelocatedRefused:  o.relocatedRefused.Load(),
		Conflicts:         o.conflicts.Load(),
		Quarantined:       o.quarantined.Load(),
		DeadLetters:       o.deadLetters.Load(),
		SyncUncertain:     o.syncUncertain.Load(),
		CorruptIntents:    o.corruptIntents.Load(),
		Unresolved:        o.unresolved.Load(),
		CommitDeferred:    o.commitDeferred.Load(),
		InvalidLines:      o.invalidLines.Load(),
	}
	s.CommitLinkFallbacks = o.commitLinkFallbacks.Load()
	s.FinalizeFailures = o.finalizeFailures.Load()
	return s
}

// Stats returns MemoryStats plus the disk-derived fields from one
// LedgerSnapshot (best effort: a snapshot error leaves them zero).
func (o *AnalyticsOutbox) Stats() AnalyticsOutboxStats {
	if o == nil {
		return AnalyticsOutboxStats{}
	}
	s := o.MemoryStats()
	d, err := o.LedgerSnapshot()
	if err != nil {
		return s
	}
	s.HeldIntent = d.Held
	s.PersistedOverflow = d.OverflowTotal
	s.PersistedOversize = d.OversizeTotal
	s.PersistedAppendFailed = d.AppendFailedTotal
	s.PersistedSyncUncertain = d.SyncUncertainTotal
	s.PersistedCommitDeferred = d.CommitDeferredTotal
	s.PersistedDeadLetters = d.DeadLettersTotal
	s.PersistedHubMismatch = d.HubMismatchTotal
	s.PersistedRelocatedRefused = d.RelocatedRefusedTotal
	s.PersistedRelocatedUndelivered = d.RelocatedUndelivered
	s.RelocatedHubCount = d.RelocatedHubCount
	s.Relocated = d.RelocatedHubID != ""
	s.PendingBytes = d.PendingBytes
	s.RetainedBytes = d.RetainedBytes
	if !d.OldestPending.IsZero() {
		s.OldestPendingAge = o.now().Sub(d.OldestPending)
	}
	return s
}

// pendingBytes sums undelivered bytes (staging plus ready files past the
// cursor) and reports the oldest pending file's modification time. It reads
// only file metadata and is safe without the lock; AppendUsage calls it
// under the lock for an exact cap check.
func (o *AnalyticsOutbox) pendingBytes() (int64, time.Time, error) {
	var total int64
	var oldest time.Time
	note := func(info os.FileInfo) {
		if oldest.IsZero() || info.ModTime().Before(oldest) {
			oldest = info.ModTime()
		}
	}
	if info, err := os.Stat(o.path("staging.jsonl")); err == nil && info.Size() > 0 {
		total += info.Size()
		note(info)
	}
	finalizing, err := o.finalizingFiles()
	if err != nil {
		return 0, time.Time{}, err
	}
	for _, name := range finalizing {
		if info, err := os.Stat(o.path(name)); err == nil {
			total += info.Size()
			note(info)
		}
	}
	files, err := o.readyFiles()
	if err != nil {
		return 0, time.Time{}, err
	}
	curFile, curOffset, err := o.readCursor()
	if err != nil {
		return 0, time.Time{}, err
	}
	for _, n := range files {
		if n < curFile {
			continue
		}
		info, err := os.Stat(o.path(readyName(n)))
		if err != nil {
			continue
		}
		size := info.Size()
		if n == curFile {
			size -= curOffset
		}
		if size > 0 {
			total += size
			note(info)
		}
	}
	return total, oldest, nil
}

func (o *AnalyticsOutbox) readTrimmed(name string) (string, error) {
	b, err := os.ReadFile(o.path(name))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("analytics outbox: %w", err)
	}
	return strings.TrimSpace(string(b)), nil
}

func (o *AnalyticsOutbox) readInt(name string) (int64, error) {
	s, err := o.readTrimmed(name)
	if err != nil || s == "" {
		return 0, err
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("analytics outbox: malformed %s %q", name, s)
	}
	return n, nil
}

// indexEntry is one persisted occurrence record: the number of accepted
// observations and, for verified request IDs, the distinct semantic
// fingerprints seen. File format: the count on the first line, then one
// fingerprint per line.
type indexEntry struct {
	count        int64
	fingerprints []string
}

func (e indexEntry) has(fp string) bool {
	for _, f := range e.fingerprints {
		if f == fp {
			return true
		}
	}
	return false
}

func (o *AnalyticsOutbox) readIndex(name string) (indexEntry, error) {
	b, err := os.ReadFile(filepath.Join(o.indexDir(), name))
	if errors.Is(err, os.ErrNotExist) {
		return indexEntry{}, nil
	}
	if err != nil {
		return indexEntry{}, fmt.Errorf("analytics outbox: %w", err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	n, err := strconv.ParseInt(strings.TrimSpace(lines[0]), 10, 64)
	if err != nil || n < 1 {
		// Unreadable entry: treat the identity as seen once with unknown
		// content, so the next observation is an ambiguous repeat (or a
		// conflict) rather than a silent first sighting or duplicate.
		return indexEntry{count: 1}, nil
	}
	return indexEntry{count: n, fingerprints: lines[1:]}, nil
}

func (o *AnalyticsOutbox) writeIndex(name string, e indexEntry) error {
	var b strings.Builder
	b.WriteString(strconv.FormatInt(e.count, 10))
	for _, fp := range e.fingerprints {
		b.WriteString("\n" + fp)
	}
	return o.writeFileIn(o.indexDir(), name, []byte(b.String()))
}

func (o *AnalyticsOutbox) writeFileAtomic(name string, data []byte) error {
	return o.writeFileIn(o.dir, name, data)
}

// writeFileIn writes dir/name via a synced, owner-chowned temporary file,
// rename and directory sync.
func (o *AnalyticsOutbox) writeFileIn(dir, name string, data []byte) error {
	return o.writeFileFrom(dir, name, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

// writeFileFrom is writeFileIn with streamed content.
func (o *AnalyticsOutbox) writeFileFrom(dir, name string, fill func(io.Writer) error) error {
	return o.writeFileFromCommit(dir, name, fill, nil)
}

// linkNoReplace hard-links tmp to dst, failing if dst exists. When the
// link error means hard links are unsupported here (EPERM, EXDEV, ENOTSUP,
// EOPNOTSUPP, EMLINK, ENOSYS), it falls back to a rename after checking
// that dst does not exist; any other error is returned (finalize fails, is
// counted, and is retried). That fallback is
// no-replace only because every creator of ready-* files does this under
// the outbox lock (finalizeFile's commit guard is the only one; Drain only
// removes or quarantines ready files), so nothing can create dst between
// the check and the rename.
func (o *AnalyticsOutbox) linkNoReplace(tmp, dst string) error {
	err := o.link(tmp, dst)
	if err == nil || !linksUnsupported(err) {
		return err
	}
	if _, serr := os.Lstat(dst); !errors.Is(serr, fs.ErrNotExist) {
		return fmt.Errorf("analytics outbox: link %s: %w (rename fallback refused: %v)", dst, err, serr)
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	o.commitLinkFallbacks.Add(1)
	return nil
}

// writeFileFromCommit is writeFileFrom whose final step runs inside guard
// (when non-nil): guard decides the destination and calls link, which
// places the synced temp file there without replacing an existing file
// (linkNoReplace); guard must hold the outbox lock. guard may refuse. The
// temp name never survives: it is removed, or consumed by the fallback
// rename.
func (o *AnalyticsOutbox) writeFileFromCommit(dir, name string, fill func(io.Writer) error, guard func(link func(dst string) error) error) error {
	tmp, err := os.CreateTemp(dir, "."+name+".tmp-*")
	if err != nil {
		return fmt.Errorf("analytics outbox: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	err = fill(tmp)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = o.own(tmpName)
	}
	if err == nil {
		if guard != nil {
			err = guard(func(dst string) error { return o.linkNoReplace(tmpName, dst) })
		} else {
			err = os.Rename(tmpName, filepath.Join(dir, name))
		}
	}
	if err != nil {
		return fmt.Errorf("analytics outbox: writing %s: %w", name, err)
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("analytics outbox: %w", err)
	}
	defer func() { _ = d.Close() }()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("analytics outbox: syncing %s: %w", dir, err)
	}
	return nil
}
