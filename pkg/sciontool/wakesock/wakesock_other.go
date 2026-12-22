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

package wakesock

import (
	"errors"
	"fmt"
	"io"
)

// Listen fails closed with errors.ErrUnsupported on non-Unix platforms.
func Listen(_ string, _ Options, _ func(byte)) (io.Closer, error) {
	return nil, fmt.Errorf("wake socket listener: %w on this platform", errors.ErrUnsupported)
}

// ListenDatagram fails closed with errors.ErrUnsupported on non-Unix platforms.
func ListenDatagram(_ string, _ Options, _ int, _ func([]byte)) (io.Closer, error) {
	return nil, fmt.Errorf("wake socket listener: %w on this platform", errors.ErrUnsupported)
}

// SendDatagram fails closed with errors.ErrUnsupported on non-Unix platforms.
func SendDatagram(_ string, _ []byte) error {
	return fmt.Errorf("wake socket send: %w on this platform", errors.ErrUnsupported)
}

// Notify is a no-op on non-Unix platforms.
func Notify(_ string, _ byte) {}
