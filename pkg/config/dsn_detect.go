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

package config

import (
	"errors"
	"fmt"
	"strings"
)

// postgresConnKeywords lists the libpq and pgx connection parameter keywords
// recognized when distinguishing a PostgreSQL keyword/value DSN from a SQLite
// file path or an unrecognized key=value string.
var postgresConnKeywords = map[string]struct{}{
	"host":                      {},
	"hostaddr":                  {},
	"port":                      {},
	"dbname":                    {},
	"user":                      {},
	"password":                  {},
	"passfile":                  {},
	"service":                   {},
	"sslmode":                   {},
	"sslrootcert":               {},
	"sslcert":                   {},
	"sslkey":                    {},
	"sslpassword":               {},
	"sslcrl":                    {},
	"sslcrldir":                 {},
	"sslsni":                    {},
	"ssl_min_protocol_version":  {},
	"ssl_max_protocol_version":  {},
	"channel_binding":           {},
	"connect_timeout":           {},
	"client_encoding":           {},
	"options":                   {},
	"application_name":          {},
	"fallback_application_name": {},
	"keepalives":                {},
	"keepalives_idle":           {},
	"keepalives_interval":       {},
	"keepalives_count":          {},
	"tcp_user_timeout":          {},
	"gssencmode":                {},
	"krbsrvname":                {},
	"gsslib":                    {},
	"target_session_attrs":      {},
	"load_balance_hosts":        {},
	"requiressl":                {},
	"sslcompression":            {},
	"requirepeer":               {},
	"search_path":               {},
}

// DetectDatabaseDriver inspects a database connection string (such as a CLI
// --db flag) and returns the database driver ("postgres" or "sqlite").
//
// PostgreSQL is recognized in both forms accepted by libpq and pgx:
//   - URL form: "postgres://..." or "postgresql://..." (case-insensitive scheme)
//   - libpq keyword/value form: space-separated "key=value" pairs (with
//     single-quoted, double-quoted, or backslash-escaped values) containing at
//     least one recognized PostgreSQL connection keyword (such as host,
//     hostaddr, port, dbname, user, password, service, or sslmode)
//
// SQLite is recognized as:
//   - a "file:" URI (including "file:///..." and "file::memory:?...")
//   - ":memory:"
//   - a filesystem path (including paths whose directories contain "=")
//
// Empty/whitespace strings, unsupported URL schemes (e.g. "mysql://..."),
// malformed PostgreSQL URLs or keyword/value strings, and keyword/value
// strings with no recognized PostgreSQL parameters return a descriptive error
// without echoing any credentials from dsn.
func DetectDatabaseDriver(dsn string) (string, error) {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" {
		return "", errors.New("database DSN is empty")
	}

	// URL-style connection strings (e.g. postgres://, postgresql://, file://).
	if prefix := connectionURLPattern.FindString(trimmed); prefix != "" {
		scheme := strings.ToLower(strings.TrimSuffix(prefix, "://"))
		switch scheme {
		case "postgres", "postgresql":
			return "postgres", nil
		case "file":
			return "sqlite", nil
		default:
			return "", fmt.Errorf("unsupported database URL scheme %q (expected postgres://, postgresql://, a PostgreSQL keyword/value DSN, or a SQLite file path)", scheme)
		}
	}

	// SQLite file: URI without "://" (e.g. "file:/path/hub.db?cache=shared",
	// "file::memory:?cache=shared"). Check before keyword/value parsing so
	// query parameters like "?cache=shared" are never misread as key=value pairs.
	if len(trimmed) >= 5 && strings.EqualFold(trimmed[:5], "file:") {
		return "sqlite", nil
	}

	// Catch common typo of a PostgreSQL URL missing "//".
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "postgres:") || strings.HasPrefix(lower, "postgresql:") {
		return "", errors.New("malformed PostgreSQL URL (expected postgres:// or postgresql://)")
	}

	if trimmed == ":memory:" {
		return "sqlite", nil
	}

	// Strings containing "=" may be a libpq keyword/value DSN or a filesystem
	// path whose directory/filename happens to include "=".
	if eqIdx := strings.IndexByte(trimmed, '='); eqIdx >= 0 {
		firstKey := strings.TrimRight(trimmed[:eqIdx], " \t\r\n\f\v")
		if !isLibpqKeywordIdent(firstKey) {
			// Prefix before "=" is not a libpq keyword (e.g. "/tmp/a=b/hub.db"
			// or "./a=b.db"), so treat it as a SQLite file path.
			return "sqlite", nil
		}

		keys, err := parseLibpqKeywordValue(trimmed)
		if err != nil {
			return "", fmt.Errorf("malformed PostgreSQL keyword/value DSN: %w", err)
		}

		for _, k := range keys {
			if _, ok := postgresConnKeywords[k]; ok {
				return "postgres", nil
			}
		}

		// A single non-Postgres "name=val" token containing a path separator
		// (e.g. "dir=1/hub.db") is a relative SQLite path.
		if len(keys) == 1 && strings.ContainsAny(trimmed, `/\`) {
			return "sqlite", nil
		}

		return "", errors.New("unrecognized database DSN: keyword/value input has no recognized PostgreSQL connection parameters")
	}

	return "sqlite", nil
}

// parseLibpqKeywordValue parses a libpq keyword/value connection string and
// returns the lowercased keyword names. Error messages intentionally omit
// input substrings so credentials in malformed DSNs are never leaked.
func parseLibpqKeywordValue(s string) ([]string, error) {
	var keys []string
	i := 0
	n := len(s)
	for i < n {
		for i < n && isASCIIWhitespace(s[i]) {
			i++
		}
		if i >= n {
			break
		}

		keyStart := i
		for i < n && s[i] != '=' && !isASCIIWhitespace(s[i]) {
			i++
		}
		key := s[keyStart:i]
		if !isLibpqKeywordIdent(key) {
			return nil, errors.New("expected keyword=value pair")
		}

		for i < n && isASCIIWhitespace(s[i]) {
			i++
		}
		if i >= n || s[i] != '=' {
			return nil, errors.New("missing '=' in keyword/value pair")
		}
		i++ // consume '='

		for i < n && isASCIIWhitespace(s[i]) {
			i++
		}
		if i >= n {
			return nil, errors.New("missing value after '='")
		}

		if s[i] == '\'' || s[i] == '"' {
			quote := s[i]
			i++
			closed := false
			for i < n {
				if s[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if s[i] == quote {
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, errors.New("unterminated quoted value")
			}
			if i < n && !isASCIIWhitespace(s[i]) {
				return nil, errors.New("unexpected characters after quoted value")
			}
		} else {
			for i < n && !isASCIIWhitespace(s[i]) {
				if s[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				i++
			}
		}

		keys = append(keys, strings.ToLower(key))
	}
	return keys, nil
}

func isLibpqKeywordIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLetter {
				return false
			}
		} else if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

func isASCIIWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}
