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

//go:build windows

package tunnelclient

import (
	"errors"
	"fmt"
	"net"
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsIsAddrInUse(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"WSAEADDRINUSE", fmt.Errorf("bind: %w", windows.WSAEADDRINUSE), true},
		{"net.OpError wrapping WSAEADDRINUSE", &net.OpError{Op: "listen", Err: &os.SyscallError{Syscall: "bind", Err: windows.WSAEADDRINUSE}}, true},
		{"nil", nil, false},
		{"WSAEADDRNOTAVAIL", fmt.Errorf("bind: %w", windows.WSAEADDRNOTAVAIL), false},
		{"WSAEACCES", fmt.Errorf("bind: %w", windows.WSAEACCES), false},
		{"other", errors.New("unrelated"), false},
	} {
		if got := isAddrInUse(c.err); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
