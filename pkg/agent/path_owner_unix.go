//go:build unix

// Copyright 2026 The Scion Authors.

package agent

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

func pathOwner(path string) (uid, gid int, ok bool) {
	fi, err := os.Lstat(path)
	if err != nil {
		return 0, 0, false
	}
	return fileInfoOwner(fi)
}

func fileInfoOwner(fi fs.FileInfo) (uid, gid int, ok bool) {
	if fi == nil {
		return 0, 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return int(st.Uid), int(st.Gid), true
}

// isDeleteRepairableErr reports whether err is a filesystem removal error that
// repairing agent home ownership can resolve (EACCES/EPERM, or ENOTEMPTY when
// a foreign-owned 0700 subdirectory could not be listed).
func isDeleteRepairableErr(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.ENOTEMPTY)
}
