//go:build !unix

// Copyright 2026 The Scion Authors.

package agent

import (
	"errors"
	"io/fs"
)

// pathOwner reports no owner: this platform has no numeric file owner.
func pathOwner(path string) (uid, gid int, ok bool) {
	return 0, 0, false
}

// fileInfoOwner reports no owner: this platform has no numeric file owner.
func fileInfoOwner(fi fs.FileInfo) (uid, gid int, ok bool) {
	return 0, 0, false
}

// isDeleteRepairableErr reports whether err is a permission error.
func isDeleteRepairableErr(err error) bool {
	return errors.Is(err, fs.ErrPermission)
}
