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

// Package brokercredentials manages Runtime Broker credentials for Hub authentication.
// This package is separate from pkg/credentials which handles CLI user credentials.
package brokercredentials

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	// DefaultFileName is the default name of the broker credentials file.
	DefaultFileName = "broker-credentials.json"
	// FileMode is the file permissions for the credentials file (owner read/write only).
	FileMode = 0600
	// DirMode is the directory permissions (owner rwx only).
	DirMode = 0700
)

// AuthMode represents the authentication mode used for a hub connection.
type AuthMode string

const (
	// AuthModeHMAC is the standard HMAC-based authentication mode.
	AuthModeHMAC AuthMode = "hmac"
	// AuthModeDevAuth is the development authentication mode (no signature verification).
	AuthModeDevAuth AuthMode = "dev-auth"
	// AuthModeBearer is bearer token authentication mode.
	AuthModeBearer AuthMode = "bearer"
)

var (
	// ErrNotFound is returned when no credentials are found.
	ErrNotFound = errors.New("broker credentials not found")
	// ErrInvalidCredentials is returned when credentials are malformed.
	ErrInvalidCredentials = errors.New("invalid broker credentials")
)

// BrokerCredentials contains the credentials for a Runtime Broker.
type BrokerCredentials struct {
	// Name is the human-readable name for this hub connection (used as filename in MultiStore).
	Name string `json:"name,omitempty"`
	// BrokerID is the unique identifier for this broker.
	BrokerID string `json:"brokerId"`
	// SecretKey is the base64-encoded shared secret for HMAC authentication.
	SecretKey string `json:"secretKey"`
	// HubEndpoint is the URL of the Hub API.
	HubEndpoint string `json:"hubEndpoint"`
	// AuthMode is the authentication mode used for this hub connection.
	AuthMode AuthMode `json:"authMode,omitempty"`
	// RegisteredAt is when this broker was registered with the Hub.
	RegisteredAt time.Time `json:"registeredAt"`
	// TransportMode is the transport-layer auth mode ("iap" or "cloudrun_invoker").
	TransportMode string `json:"transportMode,omitempty"`
	// TransportAudience is the OIDC audience for transport-layer auth.
	TransportAudience string `json:"transportAudience,omitempty"`
	// TransportSA is the service account email used to mint in-memory transport
	// tokens through the IAM Credentials API (signJwt or generateIdToken).
	TransportSA string `json:"transportSA,omitempty"`
	// TransportIAPMethod selects how IAM Credentials transport tokens are minted
	// when TransportSA is configured ("signjwt" or "idtoken").
	TransportIAPMethod string `json:"transportIAPMethod,omitempty"`
}

// Store manages broker credentials on the local filesystem.
type Store struct {
	path string
	mu   sync.RWMutex
}

// NewStore creates a new credential store at the given path.
// If path is empty, DefaultPath() is used.
func NewStore(path string) *Store {
	if path == "" {
		path = DefaultPath()
	}
	return &Store{path: path}
}

// DefaultPath returns the default path to the broker credentials file.
// This is ~/.scion/broker-credentials.json
func DefaultPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		// Fallback to current directory if home is not available
		return DefaultFileName
	}
	return filepath.Join(home, ".scion", DefaultFileName)
}

// Path returns the path to the credentials file.
func (s *Store) Path() string {
	return s.path
}

// Exists checks if the credentials file exists.
func (s *Store) Exists() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	_, err := os.Stat(s.path)
	return err == nil
}

// Load reads and parses the credentials file. On Windows the file is read
// through privatefs and refused unless only the current user (and SYSTEM
// and Administrators) can access it; see readCredentialsFile.
func (s *Store) Load() (*BrokerCredentials, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	data, err := readCredentialsFile(s.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to read credentials file: %w", err)
	}

	var creds BrokerCredentials
	if err := json.Unmarshal(data, &creds); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidCredentials, err)
	}

	// Validate required fields
	if creds.BrokerID == "" {
		return nil, fmt.Errorf("%w: missing brokerId", ErrInvalidCredentials)
	}
	if creds.SecretKey == "" {
		return nil, fmt.Errorf("%w: missing secretKey", ErrInvalidCredentials)
	}

	return &creds, nil
}

// Delete removes the credentials file.
func (s *Store) Delete() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	err := os.Remove(s.path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to delete credentials file: %w", err)
	}
	return nil
}

// GetSecretKey loads the credentials and decodes the secret key.
// Returns the decoded secret key bytes.
func (s *Store) GetSecretKey() ([]byte, error) {
	creds, err := s.Load()
	if err != nil {
		return nil, err
	}

	secretKey, err := base64.StdEncoding.DecodeString(creds.SecretKey)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to decode secretKey: %v", ErrInvalidCredentials, err)
	}

	return secretKey, nil
}

// ModTime returns the modification time of the credentials file.
// Returns zero time if the file doesn't exist or can't be stat'd.
func (s *Store) ModTime() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()

	info, err := os.Stat(s.path)
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}

// LoadIfChanged loads credentials if the file has been modified since lastModTime.
// Returns the new credentials and mod time if changed, or nil if unchanged.
func (s *Store) LoadIfChanged(lastModTime time.Time) (*BrokerCredentials, time.Time, error) {
	currentModTime := s.ModTime()
	if currentModTime.IsZero() {
		return nil, time.Time{}, nil // File doesn't exist
	}

	// Check if file has been modified (including if lastModTime was zero)
	if !lastModTime.IsZero() && !currentModTime.After(lastModTime) {
		return nil, lastModTime, nil // No change
	}

	creds, err := s.Load()
	if err != nil {
		return nil, time.Time{}, err
	}

	return creds, currentModTime, nil
}
