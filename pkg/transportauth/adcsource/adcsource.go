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

// Package adcsource provides a transportauth.TokenSource backed by Application
// Default Credentials via google.golang.org/api/idtoken. It lives in a
// subpackage so the lean sciontool binary never links the Google API client
// libraries.
package adcsource

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/idtoken"
)

const (
	cloudPlatformScope    = "https://www.googleapis.com/auth/cloud-platform"
	defaultADCHTTPTimeout = 15 * time.Second
)

func init() {
	if transportauth.DefaultAccessTokenProvider == nil {
		transportauth.DefaultAccessTokenProvider = NewAccessTokenProvider
	}
}

// defaultAccessTokenSourceFunc is overridable for testing.
var defaultAccessTokenSourceFunc = google.DefaultTokenSource

// ADCAccessTokenProvider implements transportauth.AccessTokenProvider using
// Application Default Credentials (cloud-platform scope). Unlike
// idtoken.NewTokenSource, this works with plain user ADC ('gcloud auth
// application-default login'), service account keys, impersonated ADC, and
// GCE/GKE workload identity.
type ADCAccessTokenProvider struct {
	mu sync.Mutex
	ts oauth2.TokenSource
}

// NewAccessTokenProvider creates an AccessTokenProvider backed by Application
// Default Credentials for calling the IAM Credentials API (signJwt /
// generateIdToken).
func NewAccessTokenProvider() (transportauth.AccessTokenProvider, error) {
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, &http.Client{Timeout: defaultADCHTTPTimeout})
	ts, err := defaultAccessTokenSourceFunc(ctx, cloudPlatformScope)
	if err != nil {
		return nil, fmt.Errorf("ADC access token not available: %w", err)
	}
	return &ADCAccessTokenProvider{ts: ts}, nil
}

// AccessToken returns a valid OAuth2 access token from ADC. Thread-safe.
func (p *ADCAccessTokenProvider) AccessToken() (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	tok, err := p.ts.Token()
	if err != nil {
		return "", fmt.Errorf("ADC access token fetch: %w", err)
	}
	if tok.AccessToken == "" {
		return "", fmt.Errorf("ADC access token source returned an empty access token")
	}
	return tok.AccessToken, nil
}

// ADCSource implements transportauth.TokenSource using Application Default
// Credentials via google.golang.org/api/idtoken. Supported ADC types are
// service_account, impersonated_service_account (e.g. 'gcloud auth
// application-default login --impersonate-service-account=<sa>'), and
// external_account, plus the GCE metadata server when no ADC file is set.
// Plain user ADC (authorized_user) is not supported by google.golang.org/api/idtoken.
type ADCSource struct {
	audience string

	mu     sync.RWMutex
	token  string
	expiry time.Time
	ts     oauth2.TokenSource
}

// New creates an ADCSource that mints OIDC ID tokens for the given audience.
// It validates that ADC is available by creating a token source upfront.
func New(audience string) (transportauth.TokenSource, error) {
	ts, err := idtoken.NewTokenSource(context.Background(), audience)
	if err != nil {
		return nil, fmt.Errorf("ADC not available: %w", err)
	}
	return &ADCSource{audience: audience, ts: ts}, nil
}

// newTokenSourceFunc is overridable for testing.
var newTokenSourceFunc func(ctx context.Context, audience string, opts ...idtoken.ClientOption) (oauth2.TokenSource, error) = idtoken.NewTokenSource

func (s *ADCSource) Token() (string, error) {
	s.mu.RLock()
	if s.token != "" && time.Now().Before(s.expiry.Add(-transportauth.RefreshMargin)) {
		tok := s.token
		s.mu.RUnlock()
		return tok, nil
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	// Double-check after acquiring write lock.
	if s.token != "" && time.Now().Before(s.expiry.Add(-transportauth.RefreshMargin)) {
		return s.token, nil
	}

	if s.ts == nil {
		ts, err := newTokenSourceFunc(context.Background(), s.audience)
		if err != nil {
			return "", fmt.Errorf("oidc: ADC token source: %w", err)
		}
		s.ts = ts
	}

	tok, err := s.ts.Token()
	if err != nil {
		return "", fmt.Errorf("oidc: ADC token fetch: %w", err)
	}

	idToken, ok := tok.Extra("id_token").(string)
	if !ok || idToken == "" {
		return "", fmt.Errorf("oidc: ADC token source returned no id_token")
	}

	expiry, err := transportauth.ParseTokenExpiry(idToken)
	if err != nil {
		expiry = time.Now().Add(transportauth.DefaultTTL)
	}

	s.token = idToken
	s.expiry = expiry
	return idToken, nil
}

func (s *ADCSource) SetToken(token string, expiry time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = token
	s.expiry = expiry
}

func (s *ADCSource) Expiry() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.expiry
}

// Audience returns the OIDC audience this source requests tokens for.
func (s *ADCSource) Audience() string {
	return s.audience
}
