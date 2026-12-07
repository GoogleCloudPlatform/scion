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

package main

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"

	smpb "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
)

func TestSecretPayloadData(t *testing.T) {
	tests := []struct {
		name    string
		resp    *smpb.AccessSecretVersionResponse
		want    string
		wantErr bool
	}{
		{name: "nil response", resp: nil, wantErr: true},
		{name: "nil payload", resp: &smpb.AccessSecretVersionResponse{Name: "projects/p/secrets/s/versions/1"}, wantErr: true},
		{name: "payload with data", resp: &smpb.AccessSecretVersionResponse{Payload: &smpb.SecretPayload{Data: []byte("FAKE-value")}}, want: "FAKE-value"},
		{name: "payload with empty data", resp: &smpb.AccessSecretVersionResponse{Payload: &smpb.SecretPayload{}}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := secretPayloadData(tt.resp)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("secretPayloadData() = %q, nil; want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("secretPayloadData() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("secretPayloadData() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDecodeSigningKey(t *testing.T) {
	validKey := bytes.Repeat([]byte{0x42}, 32)
	validB64 := base64.StdEncoding.EncodeToString(validKey)
	invalidSentinel := "not-valid-base64-payload!!!"

	tests := []struct {
		name      string
		raw       string
		want      []byte
		wantErr   bool
		errSubstr string
	}{
		{
			name:      "empty payload",
			raw:       "",
			wantErr:   true,
			errSubstr: "empty",
		},
		{
			name:      "whitespace-only payload",
			raw:       "  \t\r\n  ",
			wantErr:   true,
			errSubstr: "empty",
		},
		{
			name:      "newline-only payload",
			raw:       "\r\n",
			wantErr:   true,
			errSubstr: "empty",
		},
		{
			name:      "invalid base64",
			raw:       invalidSentinel,
			wantErr:   true,
			errSubstr: "base64",
		},
		{
			name: "valid base64 key",
			raw:  validB64,
			want: validKey,
		},
		{
			name: "valid base64 key with surrounding whitespace",
			raw:  " \n" + validB64 + "\r\n\t ",
			want: validKey,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := decodeSigningKey(tt.raw)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("decodeSigningKey() returned len=%d, nil; want error", len(got))
				}
				if tt.errSubstr != "" && !strings.Contains(err.Error(), tt.errSubstr) {
					t.Fatalf("decodeSigningKey() error = %q, want substring %q", err.Error(), tt.errSubstr)
				}
				if tt.raw == invalidSentinel && strings.Contains(err.Error(), invalidSentinel) {
					t.Fatalf("decodeSigningKey() error leaked input payload")
				}
				return
			}
			if err != nil {
				t.Fatalf("decodeSigningKey() unexpected error: %v", err)
			}
			if !bytes.Equal(got, tt.want) {
				t.Fatalf("decodeSigningKey() decoded key mismatch (got len=%d, want len=%d)", len(got), len(tt.want))
			}
		})
	}
}
