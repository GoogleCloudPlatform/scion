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

// Package linkcipher implements envelope encryption for artifact share-link
// capability tokens using a dedicated Key Encryption Key (KEK).
package linkcipher

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
)

const (
	envelopePrefix  = "alt"
	envelopeVersion = "v1"
	dekBytes        = 32
	kekBytes        = 32
	maxKeyIDLen     = 32
)

// KeyWrapper wraps and unwraps per-link 32-byte DEKs using a dedicated KEK
// (local AES-256-GCM keyset today; Cloud KMS drop-in tomorrow).
type KeyWrapper interface {
	Wrap(dek, aad []byte) (kid string, wrapped []byte, err error)
	Unwrap(kid string, wrapped, aad []byte) (dek []byte, err error)
}

// Cipher implements artifacts.LinkTokenCipher using per-link 256-bit DEKs
// wrapped by a KeyWrapper.
type Cipher struct {
	wrapper KeyWrapper
}

var _ artifacts.LinkTokenCipher = (*Cipher)(nil)

// New returns a Cipher backed by wrapper.
func New(wrapper KeyWrapper) (*Cipher, error) {
	if wrapper == nil {
		return nil, errors.New("linkcipher: key wrapper is required")
	}
	return &Cipher{wrapper: wrapper}, nil
}

// Seal encrypts plaintextToken under a fresh 256-bit DEK wrapped by the KEK,
// binding both layers to (artifactID, linkID).
func (c *Cipher) Seal(artifactID, linkID, plaintextToken string) (string, error) {
	if c == nil || c.wrapper == nil {
		return "", errors.New("linkcipher: cipher not configured")
	}
	if artifactID == "" || linkID == "" || plaintextToken == "" {
		return "", errors.New("linkcipher: artifactID, linkID, and token are required")
	}

	dek := make([]byte, dekBytes)
	defer clear(dek)
	if _, err := rand.Read(dek); err != nil {
		return "", fmt.Errorf("linkcipher: generate DEK: %w", err)
	}

	sealedToken, err := aesGCMSeal(dek, []byte(plaintextToken), dataAAD(artifactID, linkID))
	if err != nil {
		return "", fmt.Errorf("linkcipher: seal token: %w", err)
	}

	kid, wrappedDEK, err := c.wrapper.Wrap(dek, dekAAD(artifactID, linkID))
	if err != nil {
		return "", fmt.Errorf("linkcipher: wrap DEK: %w", err)
	}
	if !validKeyID(kid) {
		return "", errors.New("linkcipher: key wrapper returned invalid key id")
	}

	return envelopePrefix + ":" + envelopeVersion + ":" + kid + ":" +
		base64.RawURLEncoding.EncodeToString(wrappedDEK) + ":" +
		base64.RawURLEncoding.EncodeToString(sealedToken), nil
}

// Open verifies and decrypts an alt:v1 envelope bound to (artifactID, linkID).
// It fails closed on malformed envelopes, unknown key IDs, or authentication
// failures, and never accepts or returns raw plaintext.
func (c *Cipher) Open(artifactID, linkID, envelope string) (string, error) {
	if c == nil || c.wrapper == nil {
		return "", errors.New("linkcipher: cipher not configured")
	}
	if artifactID == "" || linkID == "" {
		return "", artifacts.ErrInvalidLinkEnvelope
	}

	parts := strings.Split(envelope, ":")
	if len(parts) != 5 || parts[0] != envelopePrefix || parts[1] != envelopeVersion || !validKeyID(parts[2]) || parts[3] == "" || parts[4] == "" {
		return "", artifacts.ErrInvalidLinkEnvelope
	}
	kid := parts[2]

	wrappedDEK, err := base64.RawURLEncoding.DecodeString(parts[3])
	if err != nil {
		return "", artifacts.ErrInvalidLinkEnvelope
	}
	sealedToken, err := base64.RawURLEncoding.DecodeString(parts[4])
	if err != nil {
		return "", artifacts.ErrInvalidLinkEnvelope
	}

	dek, err := c.wrapper.Unwrap(kid, wrappedDEK, dekAAD(artifactID, linkID))
	if err != nil {
		return "", err
	}
	defer clear(dek)
	if len(dek) != dekBytes {
		return "", artifacts.ErrInvalidLinkEnvelope
	}

	plain, err := aesGCMOpen(dek, sealedToken, dataAAD(artifactID, linkID))
	if err != nil {
		return "", fmt.Errorf("%w: authentication failed", artifacts.ErrInvalidLinkEnvelope)
	}
	defer clear(plain)
	return string(plain), nil
}

func dataAAD(artifactID, linkID string) []byte {
	return []byte("scion-artifact-link-v1:" + artifactID + ":" + linkID)
}

func dekAAD(artifactID, linkID string) []byte {
	return []byte("scion-artifact-link-dek-v1:" + artifactID + ":" + linkID)
}

func validKeyID(kid string) bool {
	if len(kid) == 0 || len(kid) > maxKeyIDLen {
		return false
	}
	for i := 0; i < len(kid); i++ {
		c := kid[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

func aesGCMSeal(key, plaintext, aad []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, plaintext, aad), nil
}

func aesGCMOpen(key, ciphertext, aad []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(ciphertext) < gcm.NonceSize()+gcm.Overhead() {
		return nil, artifacts.ErrInvalidLinkEnvelope
	}
	nonce := ciphertext[:gcm.NonceSize()]
	ct := ciphertext[gcm.NonceSize():]
	return gcm.Open(nil, nonce, ct, aad)
}

// keysetPayload is the JSON representation stored in the secret backend.
type keysetPayload struct {
	Version int               `json:"version"`
	Active  string            `json:"active"`
	Keys    map[string]string `json:"keys"`
}

// LocalKeyWrapper wraps and unwraps DEKs using an in-memory AES-256-GCM KEK
// keyset. Raw key bytes are kept behind closures so formatting, logging, and
// JSON marshaling never expose key material.
type LocalKeyWrapper struct {
	activeID string
	keyIDs   []string
	sealDEK  func(dek, aad []byte) (string, []byte, error)
	openDEK  func(kid string, wrapped, aad []byte) ([]byte, error)
}

var _ KeyWrapper = (*LocalKeyWrapper)(nil)

// NewLocalKeyWrapper constructs a LocalKeyWrapper from an active key ID and
// map of 32-byte KEKs. The input byte slices are copied so caller mutations
// cannot affect the wrapper.
func NewLocalKeyWrapper(activeID string, keys map[string][]byte) (*LocalKeyWrapper, error) {
	if !validKeyID(activeID) {
		return nil, errors.New("linkcipher: invalid active key id")
	}
	if len(keys) == 0 {
		return nil, errors.New("linkcipher: keyset has no keys")
	}
	copied := make(map[string][]byte, len(keys))
	ids := make([]string, 0, len(keys))
	for id, raw := range keys {
		if !validKeyID(id) {
			return nil, fmt.Errorf("linkcipher: invalid key id %q", id)
		}
		if len(raw) != kekBytes {
			return nil, fmt.Errorf("linkcipher: key %q has invalid length %d (want %d)", id, len(raw), kekBytes)
		}
		buf := make([]byte, kekBytes)
		copy(buf, raw)
		copied[id] = buf
		ids = append(ids, id)
	}
	if _, ok := copied[activeID]; !ok {
		return nil, fmt.Errorf("linkcipher: active key id %q not present in keyset", activeID)
	}
	sort.Strings(ids)

	activeKey := copied[activeID]
	return &LocalKeyWrapper{
		activeID: activeID,
		keyIDs:   ids,
		sealDEK: func(dek, aad []byte) (string, []byte, error) {
			if len(dek) != dekBytes {
				return "", nil, errors.New("linkcipher: invalid DEK length")
			}
			wrapped, err := aesGCMSeal(activeKey, dek, bindKeyIDToAAD(activeID, aad))
			if err != nil {
				return "", nil, err
			}
			return activeID, wrapped, nil
		},
		openDEK: func(kid string, wrapped, aad []byte) ([]byte, error) {
			kek, ok := copied[kid]
			if !ok {
				return nil, artifacts.ErrUnknownLinkKeyID
			}
			dek, err := aesGCMOpen(kek, wrapped, bindKeyIDToAAD(kid, aad))
			if err != nil {
				return nil, fmt.Errorf("%w: DEK unwrap failed", artifacts.ErrInvalidLinkEnvelope)
			}
			if len(dek) != dekBytes {
				clear(dek)
				return nil, artifacts.ErrInvalidLinkEnvelope
			}
			return dek, nil
		},
	}, nil
}

func bindKeyIDToAAD(kid string, aad []byte) []byte {
	out := make([]byte, 0, len(kid)+1+len(aad))
	out = append(out, kid...)
	out = append(out, ':')
	out = append(out, aad...)
	return out
}

// Wrap implements KeyWrapper.
func (w *LocalKeyWrapper) Wrap(dek, aad []byte) (string, []byte, error) {
	if w == nil || w.sealDEK == nil {
		return "", nil, errors.New("linkcipher: local key wrapper not initialized")
	}
	return w.sealDEK(dek, aad)
}

// Unwrap implements KeyWrapper.
func (w *LocalKeyWrapper) Unwrap(kid string, wrapped, aad []byte) ([]byte, error) {
	if w == nil || w.openDEK == nil {
		return nil, errors.New("linkcipher: local key wrapper not initialized")
	}
	return w.openDEK(kid, wrapped, aad)
}

// ActiveKeyID returns the ID of the active KEK (never key material).
func (w *LocalKeyWrapper) ActiveKeyID() string {
	if w == nil {
		return ""
	}
	return w.activeID
}

// String redacts key material.
func (w *LocalKeyWrapper) String() string {
	if w == nil {
		return "LocalKeyWrapper(<nil>)"
	}
	return fmt.Sprintf("LocalKeyWrapper(active=%s, keys=%v, material=[redacted])", w.activeID, w.keyIDs)
}

// GoString redacts key material.
func (w *LocalKeyWrapper) GoString() string { return w.String() }

// Format redacts key material for %v, %+v, %#v, %s.
func (w *LocalKeyWrapper) Format(s fmt.State, _ rune) {
	_, _ = io.WriteString(s, w.String())
}

// LogValue redacts key material in slog records.
func (w *LocalKeyWrapper) LogValue() slog.Value {
	return slog.StringValue(w.String())
}

// MarshalJSON redacts key material.
func (w *LocalKeyWrapper) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Active   string   `json:"active"`
		KeyIDs   []string `json:"keyIds"`
		Material string   `json:"material"`
	}{
		Active:   w.activeID,
		KeyIDs:   w.keyIDs,
		Material: "[redacted]",
	})
}

// ParseKeyset parses and validates a stored JSON KEK keyset.
func ParseKeyset(raw string) (*LocalKeyWrapper, error) {
	var p keysetPayload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return nil, errors.New("linkcipher: invalid keyset JSON")
	}
	if p.Version != 1 {
		return nil, fmt.Errorf("linkcipher: unsupported keyset version %d", p.Version)
	}
	if len(p.Keys) == 0 {
		return nil, errors.New("linkcipher: keyset contains no keys")
	}
	keys := make(map[string][]byte, len(p.Keys))
	for id, enc := range p.Keys {
		rawKey, err := base64.StdEncoding.DecodeString(enc)
		if err != nil {
			return nil, fmt.Errorf("linkcipher: key %q is not valid base64", id)
		}
		keys[id] = rawKey
	}
	defer func() {
		for _, k := range keys {
			clear(k)
		}
	}()
	return NewLocalKeyWrapper(p.Active, keys)
}

// GenerateKeyset generates a fresh 256-bit KEK ("k1") and returns its JSON
// keyset representation alongside the ready LocalKeyWrapper.
func GenerateKeyset() (string, *LocalKeyWrapper, error) {
	const initialKeyID = "k1"
	key := make([]byte, kekBytes)
	defer clear(key)
	if _, err := rand.Read(key); err != nil {
		return "", nil, fmt.Errorf("linkcipher: generate KEK: %w", err)
	}
	wrapper, err := NewLocalKeyWrapper(initialKeyID, map[string][]byte{initialKeyID: key})
	if err != nil {
		return "", nil, err
	}
	payload := keysetPayload{
		Version: 1,
		Active:  initialKeyID,
		Keys: map[string]string{
			initialKeyID: base64.StdEncoding.EncodeToString(key),
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", nil, fmt.Errorf("linkcipher: marshal keyset: %w", err)
	}
	return string(raw), wrapper, nil
}
