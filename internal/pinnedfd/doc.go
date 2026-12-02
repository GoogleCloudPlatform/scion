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

// Package pinnedfd provides race-resistant Unix file-descriptor helpers for
// opening existing regular files strictly beneath a pinned directory file
// descriptor without following symlinks or invoking open() on non-regular
// inodes (such as FIFOs or device nodes).
package pinnedfd
