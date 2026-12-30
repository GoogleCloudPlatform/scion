//go:build unix

/*
Copyright 2026 The Scion Authors.
*/

package dirfd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// ErrNotSingleLinkRegular is returned by ReadAtNoFollow (and everything
// built on it) when the opened entry is not a regular file with exactly one
// hard link: a FIFO, a device, a directory, or a hardlink to an unrelated
// (possibly root-owned) file. A symlink at the leaf never reaches this
// check at all — O_NOFOLLOW on the open refuses it first (ELOOP) — but the
// same sentinel is used for both so callers have one thing to test for
// "this wasn't a plain file I can safely read", whichever way the refusal
// happened.
//
// Callers running in a root context are expected to treat this the way
// readServicesYAML's enforced branch already does: log the path and skip —
// not crash or fail hard — since a workload that owns the containing
// directory can always produce one of these instead of the file root
// expects, and root must not let that choice affect its own control flow.
var ErrNotSingleLinkRegular = errors.New("dirfd: not a single-link regular file")

// ErrUnlinked is returned by ReadAtNoFollow (and everything built on it),
// always together with ErrNotSingleLinkRegular, when the opened entry is a
// regular file with no hard link left: it was removed or replaced (for
// example by a rename over its name) after it was opened. Every caller
// that tests for ErrNotSingleLinkRegular still sees the refusal; a caller
// that rereads a file which is replaced by rename can test for ErrUnlinked
// to tell this case apart and read the name again.
var ErrUnlinked = errors.New("dirfd: file has no link left")

// ErrTooLarge is returned when a read's content would exceed the caller-
// supplied byte limit. Detected via io.LimitReader(f, max+1): if that many
// bytes come back, the file is at least max+1 bytes long, so the read never
// buffers more than one byte past the limit before refusing it.
var ErrTooLarge = errors.New("dirfd: content exceeds size limit")

// ErrPathEscapesRoot is returned by ReadUnderRootNoFollow when path, once
// normalized, does not resolve to somewhere inside root — either because it
// requires a ".." to get there, or because filepath.Rel could not express
// it as a descendant of root at all. Refused before any filesystem call is
// made, since no amount of walking changes that answer. It is also returned
// once the walk is underway if a symlink encountered along the way (at any
// component, including the leaf) targets something this walk cannot prove
// stays under root: an absolute path, or a relative path containing "..".
var ErrPathEscapesRoot = errors.New("dirfd: path escapes root")

// ErrTooManySymlinksUnderRoot is returned by ReadUnderRootNoFollow when
// resolving path would require following more symlink hops than
// maxSymlinkResolutionsUnderRoot. This guards against a symlink loop
// planted by whatever owns the containing directory (e.g. "a" -> "b", "b"
// -> "a") spinning the walk forever — the same failure mode a kernel path
// lookup itself reports as ELOOP.
var ErrTooManySymlinksUnderRoot = errors.New("dirfd: too many symlinks resolving path under root")

// maxSymlinkResolutionsUnderRoot bounds how many symlink targets
// ReadUnderRootNoFollow will splice into its remaining path components
// while resolving path under root. A real Kubernetes projected-secret
// volume needs at most two hops to read one key: the key's own entry is a
// symlink through "..data" (e.g. "key" -> "..data/key"), and "..data"
// itself is a symlink to a timestamped directory (e.g. "..data" ->
// "..2026_09_28_12_00_00.123456789"). This is generously beyond that, the
// same order of headroom VerifyRootOwnedExecutable's maxSymlinkHops gives a
// root-owned binary's own alternatives chain, while still refusing a
// symlink loop instead of spinning forever.
const maxSymlinkResolutionsUnderRoot = 20

// ReadAtNoFollow opens name relative to dirFd for reading with
// O_NOFOLLOW|O_NONBLOCK — refusing (ELOOP), not following, a symlink
// planted at name, and never blocking the open even if name is a FIFO with
// no writer waiting (O_NONBLOCK makes open(2) return immediately instead of
// waiting for a writer to connect, which matters because this can run in
// root's own PID-1 process and must never hang it). It then fstats the
// result and requires a single-link regular file — ErrNotSingleLinkRegular
// otherwise, which also covers the FIFO case: a FIFO fails the S_IFREG
// check right here, before any read is ever attempted, so O_NONBLOCK's
// read-side semantics (which only prevent a blocking read, not guarantee
// one byte of data) never come into play. Finally it reads at most max+1
// bytes via io.LimitReader and reports ErrTooLarge if that bound is
// exceeded, the same "read one byte past the limit and check" pattern
// readServicesYAML uses.
//
// This is the shared core behind every bounded, no-follow read in this
// package: callers that already hold an open, symlink-safe directory fd —
// a root anchor from OpenDirNoFollow, or a caller doing its own component
// walk — call this directly; ReadFileNoFollow wraps it for the common
// "read one absolute path" case.
func ReadAtNoFollow(dirFd int, name string, max int64) ([]byte, error) {
	data, _, err := ReadAtNoFollowStat(dirFd, name, max)
	return data, err
}

// ReadAtNoFollowStat is ReadAtNoFollow that also returns the fstat of the
// file it read, taken on the same open descriptor, so a caller can apply a
// further check (such as on the file's owner) to exactly the file whose
// content it got. On error the returned Stat_t is not meaningful.
//
// A regular file with no link left is refused with an error that wraps
// both ErrNotSingleLinkRegular and ErrUnlinked.
func ReadAtNoFollowStat(dirFd int, name string, max int64) ([]byte, Stat, error) {
	var st syscall.Stat_t
	f, err := OpenAt(dirFd, name, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, st, fmt.Errorf("dirfd: open %s: %w", name, err)
	}
	defer func() { _ = f.Close() }()
	if readAtPostOpenTestHook != nil {
		readAtPostOpenTestHook(name)
	}

	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return nil, st, fmt.Errorf("dirfd: stat %s: %w", name, err)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Nlink != 1 {
		if st.Mode&syscall.S_IFMT == syscall.S_IFREG && st.Nlink == 0 {
			return nil, st, fmt.Errorf("dirfd: %s: %w: %w", name, ErrNotSingleLinkRegular, ErrUnlinked)
		}
		return nil, st, fmt.Errorf("dirfd: %s: %w", name, ErrNotSingleLinkRegular)
	}

	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, st, fmt.Errorf("dirfd: read %s: %w", name, err)
	}
	if int64(len(data)) > max {
		return nil, st, fmt.Errorf("dirfd: %s: %w", name, ErrTooLarge)
	}
	return data, st, nil
}

// ReadAtNoFollowInfo is ReadAtNoFollowStat that returns the os.FileInfo of the
// same open descriptor, giving portable ModTime, Size, and Mode across Unix
// operating systems without referencing OS-specific Stat_t timestamp fields.
func ReadAtNoFollowInfo(dirFd int, name string, max int64) ([]byte, os.FileInfo, error) {
	var st syscall.Stat_t
	f, err := OpenAt(dirFd, name, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("dirfd: open %s: %w", name, err)
	}
	defer func() { _ = f.Close() }()
	if readAtPostOpenTestHook != nil {
		readAtPostOpenTestHook(name)
	}

	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return nil, nil, fmt.Errorf("dirfd: stat %s: %w", name, err)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Nlink != 1 {
		if st.Mode&syscall.S_IFMT == syscall.S_IFREG && st.Nlink == 0 {
			return nil, nil, fmt.Errorf("dirfd: %s: %w: %w", name, ErrNotSingleLinkRegular, ErrUnlinked)
		}
		return nil, nil, fmt.Errorf("dirfd: %s: %w", name, ErrNotSingleLinkRegular)
	}

	info, err := f.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("dirfd: fstat %s: %w", name, err)
	}

	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, nil, fmt.Errorf("dirfd: read %s: %w", name, err)
	}
	if int64(len(data)) > max {
		return nil, nil, fmt.Errorf("dirfd: %s: %w", name, ErrTooLarge)
	}
	return data, info, nil
}

// readAtPostOpenTestHook, when non-nil, fires in ReadAtNoFollowStat right
// after the open and before the fstat. It receives the leaf name, so a test
// can remove or replace the file in that window and check how the open
// descriptor is classified. Production code never sets it.
var readAtPostOpenTestHook func(name string)

// ReadFileNoFollow reads path the way readServicesYAML's enforced branch
// does: OpenParentNoFollow walks every directory component from "/" down
// with O_NOFOLLOW, so a symlinked intermediate directory is refused rather
// than followed, then ReadAtNoFollow opens and bounds-checks the leaf.
// path does not need to exist; a missing leaf or a missing intermediate
// directory both come back satisfying errors.Is(err, os.ErrNotExist), so
// callers that treat "absent" as "nothing to read" keep that behaviour.
func ReadFileNoFollow(path string, max int64) ([]byte, error) {
	dirFd, leaf, err := OpenParentNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = syscall.Close(dirFd) }()

	return ReadAtNoFollow(dirFd, leaf, max)
}

// writeNoFollowPreChmodTestHook, when non-nil, fires in WriteFileNoFollow
// right after the temp file has been written and before it is chmod'd (and
// chowned, if requested). It receives the temp file's leaf name — purely
// informational, so a test can simulate "the temp file's directory entry
// was unlinked and replaced with a symlink to some unrelated file in
// exactly this window" and then prove the subsequent Chmod/Chown still
// land on the original temp file's inode, never on whatever the swapped-in
// symlink points to, because both calls are fd-based (fchmod/fchown on the
// already-open descriptor) rather than a path-based lookup of the name.
// Always nil in production; unexported — this package's own tests are the
// only thing that may set it. Same purpose and fd-immutability guarantee
// as walk.go's chownWalkTestHook family; see its doc comment.
var writeNoFollowPreChmodTestHook func(tmpName string)

// LeafPolicy controls what WriteFileNoFollow does when path's own leaf
// entry ALREADY exists as something other than a plain regular file it is
// about to atomically replace.
//
// The zero value, LeafPolicyUnset, is deliberately not a usable choice:
// WriteFileNoFollow refuses it outright rather than silently behaving as
// either policy, so every caller must say which one it means. This exists
// because the two policies protect different things, and picking the wrong
// one by omission — inheriting whichever happens to be zero — would be a
// silent security decision, not a default worth having.
type LeafPolicy int

const (
	// LeafPolicyUnset is LeafPolicy's zero value. WriteFileNoFollow returns
	// an error if it is ever passed; it has no meaning of its own.
	LeafPolicyUnset LeafPolicy = iota

	// ReplaceLeaf renames the new content over path's leaf unconditionally,
	// whatever currently sits there — a symlink, a FIFO, a regular file, or
	// nothing. RenameAt (renameat(2)) replaces a directory ENTRY without
	// ever dereferencing it, so a symlink at the leaf is replaced outright,
	// never followed or written through, the same guarantee either policy
	// gives; the two differ only in whether that pre-existing entry is worth
	// refusing on sight.
	//
	// Use this for installing content into a location inside a directory
	// the WORKLOAD owns outright (e.g. $HOME's agent-limits.json,
	// agent-info.json): the workload can always recreate that same
	// substitution the instant after a refusal would have run anyway, so
	// refusing buys nothing, and a legitimate stale leaf (yesterday's
	// agent-limits.json, yesterday's status file) is exactly what this call
	// means to overwrite.
	ReplaceLeaf

	// RefuseSymlink checks path's leaf BEFORE doing any work — via
	// RefuseSymlinkOrNonRegularAt, against the same already-open parent
	// dirFd this call holds — and fails closed if it is already a symlink or
	// any non-regular file (FIFO, device, directory), instead of silently
	// replacing it.
	//
	// Use this for credential and state files whose directory is NOT
	// necessarily under the same party's control as the content being
	// written (an auth token, scion-env): a planted link at the destination
	// there means tampering worth refusing loudly, not a stale leaf to
	// overwrite quietly.
	RefuseSymlink

	// TruncateInPlaceOrCreate refuses an existing symlink or any other
	// non-regular leaf exactly like RefuseSymlink does, but when the leaf
	// already exists AS a regular file, WriteFileNoFollow rewrites that
	// file IN PLACE: it reopens the leaf O_WRONLY|O_NOFOLLOW|O_NONBLOCK|
	// O_CLOEXEC through the same already-open parent dirFd — deliberately
	// without O_TRUNC — fstats that SAME fd, refuses a non-regular or
	// hardlinked (Nlink != 1) leaf, and only then Ftruncates and rewrites
	// it; there is no create-in-tmp-then-rename. A missing leaf is still
	// created via the ordinary create-then-rename path below, since there
	// is nothing yet to write in place.
	//
	// Trade-off (present tense): writing in place gives up
	// WriteFileNoFollow's usual crash-atomicity for an existing regular
	// leaf. This policy exists because the leaf may be bind-mounted:
	// replacing a bind-mounted regular file's directory entry via
	// rename(2) fails EBUSY, so create+rename is not an option there, and
	// truncating the existing inode in place is the only way to update
	// its content without unmounting it.
	//
	// This is deliberately its own opt-in policy value, not a change to
	// ReplaceLeaf's or RefuseSymlink's own behavior: every other
	// WriteFileNoFollow/WriteFileNoFollowWithChown caller keeps the
	// existing create+rename atomicity guarantee. Use this only for a leaf
	// that is known to sometimes be a bind-mount target.
	TruncateInPlaceOrCreate

	// CreateExclusive creates the leaf directly with O_CREAT|O_EXCL|O_NOFOLLOW
	// relative to the open parent dirFd and refuses with os.ErrExist (EEXIST)
	// if any entry — regular file, symlink, directory, or FIFO — already
	// exists at that name. Used for create-time HomeFiles so an allowed path
	// can never overwrite a pre-existing file (for example in a leftover agent
	// directory). On any post-create write/chmod/chown/fsync error the newly
	// created leaf is unlinked.
	CreateExclusive
)

// WriteFileNoFollow atomically replaces path's content the way
// writeLimitsState does: it resolves path's parent directory once via
// OpenParentNoFollow, optionally refuses an existing non-regular leaf (see
// LeafPolicy), creates a temp file in that directory with CreateExclAt
// (O_CREAT|O_EXCL|O_NOFOLLOW, so the temp name itself cannot already be a
// pre-planted symlink), writes data to it, sets its permission bits via
// Chmod on the open *os.File (fchmod on the fd — never a path-based
// os.Chmod, which a symlink swapped in at the temp path between create and
// chmod could redirect to an arbitrary target's permissions) and, when
// uid > 0, its ownership the same fd-based way, fsyncs it, then renames it
// into place with a single fd-relative RenameAt. The temp file is removed
// on any error path.
//
// This is the one fd-anchored writer every atomic-install caller in this
// codebase shares; hub.WriteFileNoFollowChown is a thin wrapper over
// WriteFileNoFollowWithChown (this function's own core, see its doc
// comment) rather than a second, independent implementation of the same
// create-write-chmod-chown-fsync-rename sequence.
func WriteFileNoFollow(path string, data []byte, mode os.FileMode, uid, gid int, policy LeafPolicy) error {
	return WriteFileNoFollowWithChown(path, data, mode, uid, gid, policy, syscall.Fchown)
}

// WriteFileNoFollowWithChown is WriteFileNoFollow's core, parameterized on
// the fd-based chown call itself. Production code always gets there through
// WriteFileNoFollow, which passes syscall.Fchown; a caller that needs its
// own test seam for the chown step — hub.WriteFileNoFollowChown does, so
// its existing tests can intercept the fchown call without actually needing
// CAP_CHOWN — calls this directly with its own chown function instead.
func WriteFileNoFollowWithChown(path string, data []byte, mode os.FileMode, uid, gid int, policy LeafPolicy, chown func(fd, uid, gid int) error) (err error) {
	dirFd, leaf, err := OpenParentNoFollow(path)
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Close(dirFd) }()

	return WriteAtNoFollowWithChown(dirFd, leaf, path, data, mode, uid, gid, policy, chown)
}

// WriteAtNoFollowWithChown is WriteFileNoFollowWithChown's core, taking an
// already-open, already-verified parent directory fd and the leaf name
// directly instead of resolving them itself via OpenParentNoFollow. A
// caller that has already walked to its own parent directory by some other
// no-follow-safe means (e.g. EnsureDirTrustedAncestorFollow) calls this
// directly, so the leaf write is anchored at the SAME fd that walk
// produced — never re-resolving dirFd's path as a string, which could let
// something swapped in between the walk and the write redirect the
// destination again. pathForErrors is used only in error messages, never to
// resolve anything.
func WriteAtNoFollowWithChown(dirFd int, leaf, pathForErrors string, data []byte, mode os.FileMode, uid, gid int, policy LeafPolicy, chown func(fd, uid, gid int) error) error {
	if policy != ReplaceLeaf && policy != RefuseSymlink && policy != TruncateInPlaceOrCreate && policy != CreateExclusive {
		return fmt.Errorf("dirfd: WriteFileNoFollow %s: invalid LeafPolicy %d (every caller must choose ReplaceLeaf, RefuseSymlink, TruncateInPlaceOrCreate, or CreateExclusive)", pathForErrors, policy)
	}

	if policy == CreateExclusive {
		return writeExclusiveAt(dirFd, leaf, pathForErrors, data, mode, uid, gid, chown)
	}

	if policy == RefuseSymlink {
		if rerr := RefuseSymlinkOrNonRegularAt(dirFd, leaf); rerr != nil {
			return fmt.Errorf("dirfd: refusing to write %s: %w", pathForErrors, rerr)
		}
	}

	if policy == TruncateInPlaceOrCreate {
		isRegular, cerr := existingLeafIsRegularAt(dirFd, leaf)
		if cerr != nil {
			return fmt.Errorf("dirfd: refusing to write %s: %w", pathForErrors, cerr)
		}
		if isRegular {
			return writeInPlaceAt(dirFd, leaf, pathForErrors, data, mode, uid, gid, chown)
		}
		// Leaf is absent: fall through to the create-then-rename path
		// below, exactly like every other policy takes for a missing leaf.
	}

	// PID + nanosecond timestamp is unique enough that CreateExclAt's
	// O_EXCL is only ever a defense against a pre-planted entry at this
	// name, not a collision this process itself needs to retry.
	tmpName := fmt.Sprintf(".%s.tmp-%d-%d", leaf, os.Getpid(), time.Now().UnixNano())
	tmpFile, err := CreateExclAt(dirFd, tmpName, 0o600)
	if err != nil {
		return fmt.Errorf("dirfd: create temp for %s: %w", pathForErrors, err)
	}
	return writeTempAndRename(dirFd, tmpFile, tmpName, leaf, pathForErrors, data, mode, uid, gid, chown)
}

// existingLeafIsRegularAt reports whether leaf, relative to dirFd, already
// exists as a plain regular file: (false, nil) when nothing exists there yet
// (matching os.IsNotExist semantics — a caller that treats "absent" as "go
// create it" keeps that behaviour), (true, nil) when it exists and is a
// regular file, or (false, non-nil) when it exists as something else (a
// symlink or any other non-regular entry) that must be refused rather than
// written through or replaced in place.
//
// This opens the entry read-only, non-blocking (so a planted FIFO can't hang
// the check — same reasoning as RefuseSymlinkOrNonRegularAt), purely to fstat
// it, then closes it immediately; it never touches the leaf's content. A
// symlink swapped in between this check and writeInPlaceAt's own open is
// still safe — that open also carries O_NOFOLLOW, so it can only ever
// resolve to a real regular file or fail, never follow the swap — this
// function only decides which of the two paths (in place vs. create+rename)
// to take, not the safety of either.
func existingLeafIsRegularAt(dirFd int, leaf string) (isRegular bool, err error) {
	fd, operr := unix.Openat(dirFd, leaf, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if operr != nil {
		if os.IsNotExist(operr) {
			return false, nil
		}
		if operr == syscall.ELOOP {
			return false, fmt.Errorf("existing entry is a symlink")
		}
		return false, operr
	}
	defer func() { _ = syscall.Close(fd) }()

	var st syscall.Stat_t
	if serr := syscall.Fstat(fd, &st); serr != nil {
		return false, serr
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		return false, fmt.Errorf("existing entry is not a regular file")
	}
	return true, nil
}

// writeInPlaceAt implements TruncateInPlaceOrCreate's own path: leaf is
// reopened O_WRONLY|O_NOFOLLOW|O_NONBLOCK relative to dirFd — deliberately
// WITHOUT O_TRUNC, so nothing is touched before this function has verified
// the fd it just opened — then fstat'd on that SAME fd, never a second
// open, so there is no window between checking and truncating for a
// symlink-or-hardlink swap to land in the way existingLeafIsRegularAt's own
// separate, earlier check could not by itself prevent. A non-regular entry,
// or a regular file with more than one hard link — a workload can always
// pre-plant a hard link to an unrelated (possibly root-owned) file it does
// not itself own, the same threat ReadAtNoFollow's own Nlink check and
// hub.ChownTokenFile guard against — is refused, naming the link count,
// before anything is truncated. Only then is the file truncated
// (Ftruncate), rewritten, chmod'd/chown'd via the same fd, and fsync'd.
// O_NONBLOCK also means a FIFO swapped in at the leaf can never hang this
// open waiting for a reader/writer to connect, the same reasoning
// RefuseSymlinkOrNonRegularAt and ReadAtNoFollow already use (O_NONBLOCK is
// a no-op for an ordinary regular file, so it changes nothing for the
// common case). There is no rename: the leaf's directory entry, and the
// inode it names, are exactly what they were before this call, just as
// required for a bind-mounted target where a rename over the entry would
// fail EBUSY.
func writeInPlaceAt(dirFd int, leaf, path string, data []byte, mode os.FileMode, uid, gid int, chown func(fd, uid, gid int) error) (err error) {
	fd, operr := unix.Openat(dirFd, leaf, syscall.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if operr != nil {
		return fmt.Errorf("dirfd: open %s for in-place write: %w", path, operr)
	}
	f := os.NewFile(uintptr(fd), leaf)
	defer func() { _ = f.Close() }()

	var st syscall.Stat_t
	if serr := syscall.Fstat(int(f.Fd()), &st); serr != nil {
		return fmt.Errorf("dirfd: stat %s for in-place write: %w", path, serr)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Nlink != 1 {
		return fmt.Errorf("dirfd: refusing in-place write to %s: not a single-link regular file (mode=%#o, link count=%d)", path, st.Mode&syscall.S_IFMT, st.Nlink)
	}

	if terr := unix.Ftruncate(int(f.Fd()), 0); terr != nil {
		return fmt.Errorf("dirfd: truncate %s for in-place write: %w", path, terr)
	}
	if _, werr := f.Write(data); werr != nil {
		return fmt.Errorf("dirfd: write %s: %w", path, werr)
	}
	if cerr := f.Chmod(mode); cerr != nil {
		return fmt.Errorf("dirfd: chmod %s: %w", path, cerr)
	}
	if uid > 0 {
		if cerr := chown(int(f.Fd()), uid, gid); cerr != nil {
			return fmt.Errorf("dirfd: chown %s: %w", path, cerr)
		}
	}
	if serr := f.Sync(); serr != nil {
		return fmt.Errorf("dirfd: fsync %s: %w", path, serr)
	}
	return nil
}

func writeTempAndRename(dirFd int, tmpFile *os.File, tmpName, leaf, path string, data []byte, mode os.FileMode, uid, gid int, chown func(fd, uid, gid int) error) (err error) {
	defer func() {
		if err != nil {
			_ = UnlinkAt(dirFd, tmpName)
		}
	}()

	if _, werr := tmpFile.Write(data); werr != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("dirfd: write temp for %s: %w", path, werr)
	}

	if writeNoFollowPreChmodTestHook != nil {
		writeNoFollowPreChmodTestHook(tmpName)
	}

	if cerr := tmpFile.Chmod(mode); cerr != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("dirfd: chmod temp for %s: %w", path, cerr)
	}
	if uid > 0 {
		if cerr := chown(int(tmpFile.Fd()), uid, gid); cerr != nil {
			_ = tmpFile.Close()
			return fmt.Errorf("dirfd: chown temp for %s: %w", path, cerr)
		}
	}
	// fsync after every metadata change and before the rename that makes
	// this content visible at path: a crash between rename and a later
	// fsync could otherwise leave path pointing at a temp file whose
	// content, mode, or ownership never made it to disk, even though
	// renameat(2) itself already completed.
	if serr := tmpFile.Sync(); serr != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("dirfd: fsync temp for %s: %w", path, serr)
	}
	if cerr := tmpFile.Close(); cerr != nil {
		return fmt.Errorf("dirfd: close temp for %s: %w", path, cerr)
	}

	if rerr := RenameAt(dirFd, tmpName, leaf); rerr != nil {
		return fmt.Errorf("dirfd: rename into %s: %w", path, rerr)
	}
	return nil
}

// writeExclusiveAt implements CreateExclusive: creates leaf directly via
// CreateExclAt (O_CREAT|O_EXCL|O_WRONLY|O_NOFOLLOW|O_CLOEXEC) so any existing
// entry (regular file, symlink, directory, FIFO) fails atomically with EEXIST.
// If any subsequent step fails, the newly created leaf is unlinked.
func writeExclusiveAt(dirFd int, leaf, path string, data []byte, mode os.FileMode, uid, gid int, chown func(fd, uid, gid int) error) (err error) {
	f, cerr := CreateExclAt(dirFd, leaf, 0o600)
	if cerr != nil {
		return fmt.Errorf("dirfd: create exclusive %s: %w", path, cerr)
	}
	defer func() {
		if err != nil {
			_ = UnlinkAt(dirFd, leaf)
		}
	}()

	if _, werr := f.Write(data); werr != nil {
		_ = f.Close()
		return fmt.Errorf("dirfd: write %s: %w", path, werr)
	}
	if cerr := f.Chmod(mode); cerr != nil {
		_ = f.Close()
		return fmt.Errorf("dirfd: chmod %s: %w", path, cerr)
	}
	if uid > 0 {
		if cerr := chown(int(f.Fd()), uid, gid); cerr != nil {
			_ = f.Close()
			return fmt.Errorf("dirfd: chown %s: %w", path, cerr)
		}
	}
	if serr := f.Sync(); serr != nil {
		_ = f.Close()
		return fmt.Errorf("dirfd: fsync %s: %w", path, serr)
	}
	if cerr := f.Close(); cerr != nil {
		return fmt.Errorf("dirfd: close %s: %w", path, cerr)
	}
	return nil
}

// relUnderRoot resolves path and root to absolute form and reports the
// path relative to root, refusing (ErrPathEscapesRoot) anything that
// requires a ".." to get there, is root itself, or that filepath.Rel could
// not express as a descendant of root at all. This is a string-level
// pre-check only — ReadUnderRootNoFollow does not trust it for safety, only
// for turning path into the list of component names it walks one openat
// per component; containment itself is enforced by that walk never
// resolving a name outside the fd chain it holds, not by this check.
func relUnderRoot(root, path string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("dirfd: resolve root %s: %w", root, err)
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("dirfd: resolve %s: %w", path, err)
	}
	rel, err := filepath.Rel(absRoot, absPath)
	escapes := err != nil || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel)
	if !escapes {
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			if part == "" || part == "." || part == ".." {
				escapes = true
				break
			}
		}
	}
	if escapes {
		return "", fmt.Errorf("dirfd: %s: %w", path, ErrPathEscapesRoot)
	}
	return rel, nil
}

// readUnderRootIntermediateCloseTestHook, when non-nil, fires in
// ReadUnderRootNoFollow immediately after an owned intermediate directory
// fd is closed — whether the next component's openat succeeded or not. It
// receives the exact fd number that was just closed, purely informational,
// so a test can immediately dup a sentinel onto that number (claiming it
// deterministically, rather than hoping the kernel's normal allocator
// happens to reuse it for something else first) and later prove this
// package's own deferred closer never touches that number again. Always
// nil in production; unexported — this package's own tests are the only
// thing that may set it. Same purpose as walk.go's chownWalkTestHook
// family; see its doc comment.
var readUnderRootIntermediateCloseTestHook func(closedFd int)

// ReadUnderRootNoFollow reads path, which must resolve to somewhere inside
// root, by walking from root down to path one component at a time with
// openat(..., O_NOFOLLOW): root itself is opened once via OpenDirNoFollow
// (refusing a symlink at root's own leaf too), and every remaining
// directory component is opened relative to the previous component's own
// already-open fd — never by re-parsing a path string — with
// O_DIRECTORY|O_NOFOLLOW, before the final component is read via
// ReadAtNoFollow's own O_NOFOLLOW|O_NONBLOCK open and bounded read.
//
// Containment is checked by walking, not by comparing path strings, which a
// string-prefix or filepath.Rel check alone cannot make symlink-safe: a
// symlink whose own *name* sits inside root but whose target does not
// (root/link -> /etc/shadow) must be refused even though the string form
// "root/link" passes any textual containment check. relUnderRoot's job is
// only to turn path into the list of component names this function walks;
// every actual safety guarantee comes from resolving each of those names
// against an fd already anchored inside root, with no step that ever looks
// a name up starting from "/" again.
//
// Unlike a bare O_NOFOLLOW walk, a symlink encountered at ANY component —
// intermediate or leaf — is not refused outright: this function follows it
// exactly as far as it can prove, by continuing the same fd-anchored walk,
// that the target stays under root. When the no-follow open of a component
// fails, isSymlinkAt fstats that exact name (AT_SYMLINK_NOFOLLOW, against
// the same dirFd, so still no path re-lookup) to tell "this failed because
// it's a symlink" apart from every other reason an open can fail — the two
// look identical in errno terms for an intermediate component: an
// O_DIRECTORY|O_NOFOLLOW open of a symlink fails ENOTDIR on Linux, the same
// code a plain file in that position would also produce, not the ELOOP a
// non-O_DIRECTORY open of a symlink gives. Only a confirmed symlink is
// resolved; every other failure (missing, wrong type, permission) is
// returned as-is. Once confirmed, the target is read with unix.Readlinkat
// against the fd this walk already holds for its containing directory —
// never os.Readlink or filepath.EvalSymlinks, both of which re-parse a path
// string from scratch, reopening the TOCTOU window a workload that owns the
// directory could use to swap an ancestor between the read and the reopen —
// and its components are spliced in front of the remaining path and walked
// the same way. An absolute target, or one containing "..", is refused
// (ErrPathEscapesRoot): this walk has no way to prove either stays under
// root without trusting the target's own text, which is exactly what it
// must not do. A chain longer than maxSymlinkResolutionsUnderRoot hops is
// refused (ErrTooManySymlinksUnderRoot) rather than followed forever.
//
// This is what makes a real Kubernetes projected-secret volume readable:
// kubelet lays each key out as "key" -> "..data/key", and "..data" itself
// as a symlink to a timestamped directory holding the actual files — two
// ordinary, root-relative symlink hops that never leave the volume's own
// directory, which a blanket symlink refusal broke unconditionally.
//
// There is no separate stat anywhere in this path beyond what resolving a
// symlink requires: the file content itself is read exactly once, from the
// fd the walk finally verifies, by ReadAtNoFollow.
func ReadUnderRootNoFollow(root, path string, max int64) ([]byte, error) {
	rel, err := relUnderRoot(root, path)
	if err != nil {
		return nil, err
	}

	rootFile, err := OpenDirNoFollow(root)
	if err != nil {
		return nil, fmt.Errorf("dirfd: open root %s: %w", root, err)
	}
	defer func() { _ = rootFile.Close() }()

	queue := strings.Split(rel, string(filepath.Separator))
	curFd := int(rootFile.Fd())
	ownsCur := false
	defer func() {
		if ownsCur {
			_ = syscall.Close(curFd)
		}
	}()

	symlinksLeft := maxSymlinkResolutionsUnderRoot
	for {
		name := queue[0]
		queue = queue[1:]
		last := len(queue) == 0

		if last {
			data, rerr := ReadAtNoFollow(curFd, name, max)
			if rerr == nil {
				return data, nil
			}
			if !isSymlinkAt(curFd, name) {
				return nil, rerr
			}
		} else {
			child, operr := unix.Openat(curFd, name, syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
			if operr == nil {
				if ownsCur {
					_ = syscall.Close(curFd)
					if readUnderRootIntermediateCloseTestHook != nil {
						readUnderRootIntermediateCloseTestHook(curFd)
					}
					// Mark curFd's ownership released the instant it's
					// closed, not after the branch below: in a
					// multi-threaded process — this walk can run in root's
					// own PID-1 — a second goroutine can have already been
					// handed that number back by the kernel by the time
					// anything later in this function looks at ownsCur, so
					// leaving it true a moment longer risks a second close
					// of somebody else's fd.
					ownsCur = false
				}
				curFd = child
				ownsCur = true
				continue
			}
			if !isSymlinkAt(curFd, name) {
				if ownsCur {
					_ = syscall.Close(curFd)
					if readUnderRootIntermediateCloseTestHook != nil {
						readUnderRootIntermediateCloseTestHook(curFd)
					}
					ownsCur = false
				}
				return nil, fmt.Errorf("dirfd: open %s: %w", name, operr)
			}
			// name is a confirmed symlink. curFd (the directory name was
			// resolved against) is deliberately left open here — the
			// symlink resolution below reads its target through this same
			// fd — rather than closed the way the success and hard-failure
			// branches above close it.
		}

		// Both branches above only fall through here for a confirmed
		// symlink: name is a symlink in the directory curFd is open on.
		// Resolve it through curFd itself, never by re-parsing path or
		// root as strings and looking name up again from scratch.
		symlinksLeft--
		if symlinksLeft < 0 {
			return nil, fmt.Errorf("dirfd: %s: %w", name, ErrTooManySymlinksUnderRoot)
		}
		target, terr := readlinkAt(curFd, name)
		if terr != nil {
			return nil, fmt.Errorf("dirfd: readlink %s: %w", name, terr)
		}
		if filepath.IsAbs(target) {
			return nil, fmt.Errorf("dirfd: symlink %s targets absolute path %q: %w", name, target, ErrPathEscapesRoot)
		}
		spliced := make([]string, 0, len(queue)+2)
		for _, part := range strings.Split(target, string(filepath.Separator)) {
			switch part {
			case "", ".":
				continue
			case "..":
				return nil, fmt.Errorf("dirfd: symlink %s targets %q, which climbs above its own directory: %w", name, target, ErrPathEscapesRoot)
			default:
				spliced = append(spliced, part)
			}
		}
		if len(spliced) == 0 {
			return nil, fmt.Errorf("dirfd: symlink %s resolved to an empty target: %w", name, ErrPathEscapesRoot)
		}
		queue = append(spliced, queue...)
	}
}

// isSymlinkAt reports whether name, relative to dirFd, is currently a
// symlink, via unix.Fstatat with AT_SYMLINK_NOFOLLOW — the fd-relative
// equivalent of Lstat, so this is still resolved against the fd the caller's
// walk already holds, never by re-parsing a path string. Used only to
// classify why a preceding no-follow open of the same name just failed: a
// missing name, a permission error, or (for an O_DIRECTORY open) a
// non-symlink non-directory all report false here, so the caller's original
// error is what gets returned for those. It never fires on a name that
// resolved successfully — this function is not part of the "is name safe to
// use" decision, only "was that failure a symlink."
func isSymlinkAt(dirFd int, name string) bool {
	var st unix.Stat_t
	if err := unix.Fstatat(dirFd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false
	}
	return st.Mode&unix.S_IFMT == unix.S_IFLNK
}

// readlinkAt reads the symlink at name relative to dirFd via
// unix.Readlinkat, not os.Readlink or filepath.EvalSymlinks — both of
// which take a path string and re-resolve it from scratch — so the read
// happens against the same already-open, already-verified directory fd the
// caller's walk holds, with no second name lookup for a concurrent
// rename/symlink-swap of an ancestor to land in.
func readlinkAt(dirFd int, name string) (string, error) {
	buf := make([]byte, 4096)
	n, err := unix.Readlinkat(dirFd, name, buf)
	if err != nil {
		return "", err
	}
	return string(buf[:n]), nil
}

// Stat is the stat result ReadAtNoFollowStat returns.
type Stat = syscall.Stat_t
