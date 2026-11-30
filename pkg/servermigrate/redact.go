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

package servermigrate

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

var (
	urlPassRe        = regexp.MustCompile(`(://[^/\s:@]*):[^/\s]+@`)
	schemelessPassRe = regexp.MustCompile(`(^|[\s/])([^/\s:@]*):[^/\s]+@`)
	queryPassRe      = regexp.MustCompile(`(?i)([?&]password=)([^&#\s]*)`)
	kvPassRe         = regexp.MustCompile(`(?i)(\bpassword\s*=\s*)('(?:\\.|[^'])*'|"(?:\\.|[^"])*"|\S+)`)
)

// RedactError sanitizes an error returned by the migration orchestrator so no
// sensitive row values or key values leak into operator output or logs.
//
// For *pgconn.PgError, Code, Severity, TableName, ColumnName, ConstraintName,
// and Message are preserved while Detail, Where, and InternalQuery are
// stripped.
func RedactError(err error) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}

	sanitized := &pgconn.PgError{
		Severity:       pgErr.Severity,
		Code:           pgErr.Code,
		Message:        pgErr.Message,
		TableName:      pgErr.TableName,
		ColumnName:     pgErr.ColumnName,
		ConstraintName: pgErr.ConstraintName,
	}

	// Preserve any outer context prefix added before the PgError, stripping
	// Detail/Where if a caller interpolated them into the wrapper string.
	rawMsg := err.Error()
	pgMsg := pgErr.Error()
	prefix := ""
	if idx := strings.Index(rawMsg, pgMsg); idx > 0 {
		prefix = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rawMsg[:idx]), ":"))
	}
	if pgErr.Detail != "" {
		prefix = strings.ReplaceAll(prefix, pgErr.Detail, "<redacted>")
	}
	if pgErr.Where != "" {
		prefix = strings.ReplaceAll(prefix, pgErr.Where, "<redacted>")
	}

	return &redactedPgError{
		prefix: prefix,
		pg:     sanitized,
	}
}

type redactedPgError struct {
	prefix string
	pg     *pgconn.PgError
}

func (e *redactedPgError) Error() string {
	var parts []string
	if e.pg.TableName != "" {
		parts = append(parts, "table="+e.pg.TableName)
	}
	if e.pg.ColumnName != "" {
		parts = append(parts, "column="+e.pg.ColumnName)
	}
	if e.pg.ConstraintName != "" {
		parts = append(parts, "constraint="+e.pg.ConstraintName)
	}
	base := e.pg.Error()
	if len(parts) > 0 {
		base = fmt.Sprintf("%s (%s)", base, strings.Join(parts, ", "))
	}
	if e.prefix != "" {
		return fmt.Sprintf("%s: %s", e.prefix, base)
	}
	return base
}

func (e *redactedPgError) Unwrap() error {
	return e.pg
}

// RedactDSN returns raw with any embedded password replaced by "<redacted>".
// It handles URL-style DSNs (including query-parameter passwords and malformed
// URLs), schemeless user:pass@ strings (including passwords containing '@'),
// and libpq keyword/value DSNs.
func RedactDSN(raw string) string {
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "://") {
		out := raw
		if u, err := url.Parse(raw); err == nil {
			if u.User != nil {
				if _, hasPass := u.User.Password(); hasPass {
					out = strings.Replace(u.Redacted(), ":xxxxx@", ":<redacted>@", 1)
				}
			}
		} else {
			out = urlPassRe.ReplaceAllString(out, "$1:<redacted>@")
		}
		return queryPassRe.ReplaceAllString(out, "${1}<redacted>")
	}
	out := kvPassRe.ReplaceAllString(raw, "$1<redacted>")
	out = queryPassRe.ReplaceAllString(out, "${1}<redacted>")
	return schemelessPassRe.ReplaceAllString(out, "$1$2:<redacted>@")
}
