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

//go:build !unix

package desktop

import (
	"errors"
	"fmt"
)

// The fixed-console attachment runs only on the Unix Runtime Broker. On other
// platforms every helper fails closed.

func errFixedConsoleUnsupported() error {
	return fmt.Errorf("fixed console: %w on this platform", errors.ErrUnsupported)
}

func checkPrivateDir(string) error                  { return errFixedConsoleUnsupported() }
func ensurePrivateDir(string) error                 { return errFixedConsoleUnsupported() }
func checkOwnedSocket(string) error                 { return errFixedConsoleUnsupported() }
func readPrivateFile(string, int64) ([]byte, error) { return nil, errFixedConsoleUnsupported() }
func markerExists(string, string) (bool, error)     { return false, errFixedConsoleUnsupported() }
func writeMarker(string, string, []byte) error      { return errFixedConsoleUnsupported() }
