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

//go:build !unix && !windows

package scionfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// Dir is an anchored, confined directory handle (unsupported on this platform).
type Dir struct {
	path string
}

func isSymlinkOrReparse(mode fs.FileMode) bool {
	return mode&fs.ModeSymlink != 0
}

func unsupported(op string) error {
	return fmt.Errorf("scionfs: %s: %w on this platform", op, errors.ErrUnsupported)
}

func Open(_ string, _ Options) (*Dir, error) {
	return nil, unsupported("Open")
}

func OpenBelow(_, _ string, _ Options) (*Dir, error) {
	return nil, unsupported("OpenBelow")
}

func OpenCreate(_, _ string, _ fs.FileMode, _ Options) (*Dir, error) {
	return nil, unsupported("OpenCreate")
}

func FromRoot(_ *os.Root, _ string, _ Options) (*Dir, error) {
	return nil, unsupported("FromRoot")
}

func (d *Dir) OpenDir(_ string) (*Dir, error) {
	return nil, unsupported("OpenDir")
}

func (d *Dir) Path() string {
	return d.path
}

func (d *Dir) Close() error {
	return nil
}

func (d *Dir) Lstat(_ string) (fs.FileInfo, error) {
	return nil, unsupported("Lstat")
}

func (d *Dir) ReadDir(_ string) ([]fs.DirEntry, error) {
	return nil, unsupported("ReadDir")
}

func (d *Dir) OpenRead(_ string) (*os.File, fs.FileInfo, error) {
	return nil, nil, unsupported("OpenRead")
}

func (d *Dir) ReadFile(_ string) ([]byte, error) {
	return nil, unsupported("ReadFile")
}

func (d *Dir) MkdirAll(_ string, _ fs.FileMode) error {
	return unsupported("MkdirAll")
}

func (d *Dir) WriteFileAtomic(_ string, _ []byte, _ fs.FileMode) error {
	return unsupported("WriteFileAtomic")
}

func (d *Dir) CreateExclusive(_ string, _ []byte, _ fs.FileMode) error {
	return unsupported("CreateExclusive")
}

func (d *Dir) Remove(_ string) error {
	return unsupported("Remove")
}

func (d *Dir) RemoveAll(_ string) error {
	return unsupported("RemoveAll")
}

// SameFile reports whether fi1 and fi2 describe the same underlying file or
// directory.
func SameFile(fi1, fi2 fs.FileInfo) bool {
	if fi1 == nil || fi2 == nil {
		return false
	}
	return os.SameFile(fi1, fi2)
}
