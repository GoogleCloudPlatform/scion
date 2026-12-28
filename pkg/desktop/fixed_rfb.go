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

package desktop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Errors returned by a fixed-console project binding.
var (
	// ErrProjectBindingMismatch is returned when a project other than the one
	// the fixed console is bound to asks for a desktop on it.
	ErrProjectBindingMismatch = errors.New("fixed console is bound to a different project")
	// ErrBindingRetired is returned once the fixed console's binding has been
	// retired by a Delete, until an operator provisions a clean console.
	ErrBindingRetired = errors.New("fixed console binding is retired; operator must reprovision the console")
	// ErrUnverifiedSource is returned for any desktop source whose origin is
	// not cryptographically and externally verified. Every fixed console is
	// unverified: a loopback or Unix-socket address cannot prove whether it
	// leads to a local display or to a forwarded external machine, so nothing
	// is created, attached or dialed for it.
	ErrUnverifiedSource = errors.New("desktop source is unverified; fixed console endpoints are refused")
)

// ProjectBinding restricts a Runtime Broker's desktop source to one project
// and one allocation lifetime. A broker configured with a binding is also
// excluded from generic auto-placement.
type ProjectBinding interface {
	// Admit returns nil only when projectID is the bound project and the
	// binding is not retired. It is checked before any attachment.
	Admit(projectID string) error
	// Retire durably retires the binding (surviving broker restart). It is
	// idempotent.
	Retire() error
	// SourceVerified reports whether the source's origin is verified. An
	// unverified source is refused before any capacity reservation or dial.
	SourceVerified() bool
}

var fixedConsoleIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// maxFixedConsolePasswordFile bounds the credential file size.
const maxFixedConsolePasswordFile = 256

// FixedConsoleConfig is the operator-supplied description of ONE fixed
// upstream console (for example a TightVNC listener reached through a
// private SSH forward). Every field comes from broker configuration; nothing
// in it is ever derived from an API request.
type FixedConsoleConfig struct {
	// ConsoleID identifies the console binding in the retirement marker.
	// Provisioning a clean console means choosing a new ConsoleID or clearing
	// the marker.
	ConsoleID string
	// ProjectID is the only project allowed to attach.
	ProjectID string
	// Address is either "unix:///abs/path/to/vnc.sock" (preferred; the parent
	// directory must be 0700 and owned by the broker user) or a loopback
	// "host:port" with a literal loopback IP.
	Address string
	// Password is the view-only RFB VNC Authentication credential.
	Password []byte
	// StateDir is a 0700 directory owned by the broker user that holds the
	// retirement marker.
	StateDir string
}

// Production safeguard. No fixed console is ever verified in production: there
// is no environment variable, flag or configuration that enables one, and the
// broker wiring never constructs one. Watch-only mode, a credential, an
// operator declaration and a project binding do not prove where an endpoint
// leads. Fixed consoles exist only as test fixtures (NewFixedConsoleForTest,
// which refuses to run outside a test binary).
//
// Any future external attachment must first meet the identity and local
// consent requirements of ptone/scion#13123 (an authenticated, externally
// identified session that the local person has consented to). That work is
// separate and is not implemented here.
//
// A fixed console launches nothing and never starts a session on the Hub or
// Runtime Broker host. It only dials the one address the operator configured
// (a private forward to a separate machine or VM), as a view-only, project-bound
// source with capacity one that generic placement never selects. The loopback or
// private-socket check constrains the address form; that the forward leads off
// the infrastructure host is the operator's responsibility and cannot be
// verified here.

// FixedConsole is a validated FixedConsoleConfig. It implements
// ProjectBinding and supplies the single SourceFactory for the console.
type FixedConsole struct {
	consoleID string
	projectID string
	address   string
	password  rfbSecret
	stateDir  string
	marker    string
	// testFixture is set only by NewFixedConsoleForTest.
	testFixture bool
}

// NewFixedConsole validates cfg and returns a FixedConsole. The password is
// copied. No error contains the password.
func NewFixedConsole(cfg FixedConsoleConfig) (*FixedConsole, error) {
	if !fixedConsoleIDPattern.MatchString(cfg.ConsoleID) {
		return nil, errors.New("fixed console: console id must match [A-Za-z0-9][A-Za-z0-9._-]{0,63}")
	}
	if strings.TrimSpace(cfg.ProjectID) == "" {
		return nil, errors.New("fixed console: project id is required")
	}
	if len(cfg.Password) == 0 {
		return nil, errors.New("fixed console: view-only password is required")
	}
	if err := validateFixedAddress(cfg.Address); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(cfg.StateDir) {
		return nil, errors.New("fixed console: state dir must be an absolute path")
	}
	if err := ensurePrivateDir(cfg.StateDir); err != nil {
		return nil, fmt.Errorf("fixed console: state dir: %w", err)
	}
	sum := sha256.Sum256([]byte(cfg.ConsoleID + "\x00" + cfg.ProjectID))
	return &FixedConsole{
		consoleID: cfg.ConsoleID,
		projectID: cfg.ProjectID,
		address:   cfg.Address,
		password:  append(rfbSecret(nil), cfg.Password...),
		stateDir:  cfg.StateDir,
		marker:    "retired-" + hex.EncodeToString(sum[:16]),
	}, nil
}

// NewFixedConsoleForTest is NewFixedConsole for test fixtures that need an
// attachable console. It panics outside a test binary, so production code can
// never obtain a verified console from it.
func NewFixedConsoleForTest(cfg FixedConsoleConfig) (*FixedConsole, error) {
	if !testing.Testing() {
		panic("desktop: NewFixedConsoleForTest is only available in test binaries")
	}
	c, err := NewFixedConsole(cfg)
	if c != nil {
		c.testFixture = true
	}
	return c, err
}

// SourceVerified implements ProjectBinding. It is true only for a test
// fixture inside a test binary.
func (c *FixedConsole) SourceVerified() bool { return c.testFixture && testing.Testing() }

func validateFixedAddress(addr string) error {
	if p, ok := strings.CutPrefix(addr, "unix://"); ok {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return errors.New("fixed console: unix address must be a clean absolute path")
		}
		if err := checkPrivateDir(filepath.Dir(p)); err != nil {
			return fmt.Errorf("fixed console: socket directory: %w", err)
		}
		return nil
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return errors.New("fixed console: address must be unix:///path or a loopback host:port")
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return errors.New("fixed console: TCP address must be a literal loopback IP")
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return errors.New("fixed console: invalid TCP port")
	}
	return nil
}

// ProjectID returns the project the console is bound to.
func (c *FixedConsole) ProjectID() string { return c.projectID }

// Admit implements ProjectBinding.
func (c *FixedConsole) Admit(projectID string) error {
	if projectID != c.projectID {
		return ErrProjectBindingMismatch
	}
	retired, err := markerExists(c.stateDir, c.marker)
	if err != nil {
		return fmt.Errorf("fixed console: read retirement state: %w", err)
	}
	if retired {
		return ErrBindingRetired
	}
	return nil
}

// Retire implements ProjectBinding by durably writing the retirement marker.
func (c *FixedConsole) Retire() error {
	body, _ := json.Marshal(map[string]string{
		"console_id": c.consoleID,
		"project_id": c.projectID,
		"retired_at": time.Now().UTC().Format(time.RFC3339),
	})
	if err := writeMarker(c.stateDir, c.marker, body); err != nil {
		return fmt.Errorf("fixed console: persist retirement: %w", err)
	}
	return nil
}

// SourceFactory returns the SourceFactory for the console. It ignores the
// desktop and allocation identifiers: the dial target is the operator's fixed
// address and nothing else. It re-checks the retirement state and, for a Unix
// socket, the socket node's ownership immediately before each attach.
func (c *FixedConsole) SourceFactory() SourceFactory {
	return func(_ context.Context, _, _ string) (CaptureSource, error) {
		// Refuse before any state check or dial.
		if !c.SourceVerified() {
			return nil, ErrUnverifiedSource
		}
		if err := c.Admit(c.projectID); err != nil {
			return nil, err
		}
		if p, ok := strings.CutPrefix(c.address, "unix://"); ok {
			if err := checkPrivateDir(filepath.Dir(p)); err != nil {
				return nil, fmt.Errorf("fixed console: socket directory: %w", err)
			}
			if err := checkOwnedSocket(p); err != nil {
				return nil, fmt.Errorf("fixed console: socket: %w", err)
			}
		}
		src := NewRFBCaptureSource(c.address, 1)
		if err := src.RequireVNCAuth(c.password); err != nil {
			return nil, err
		}
		src.SetWatchOnly()
		return src, nil
	}
}

// LoadFixedConsolePassword reads a view-only credential from a regular file
// that is owned by the broker user and not accessible to group or others. A
// single trailing newline is removed.
func LoadFixedConsolePassword(path string) ([]byte, error) {
	b, err := readPrivateFile(path, maxFixedConsolePasswordFile)
	if err != nil {
		return nil, fmt.Errorf("fixed console password file: %w", err)
	}
	b = []byte(strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r"))
	if len(b) == 0 {
		return nil, errors.New("fixed console password file is empty")
	}
	return b, nil
}
