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

package entc

import (
	"slices"
	"strings"
	"unicode"

	"ariga.io/atlas/sql/postgres"
	atlasschema "ariga.io/atlas/sql/schema"
	entschema "entgo.io/ent/dialect/sql/schema"
)

// normalizePostgresIndexPredicates is an Ent schema DiffHook for Postgres that
// prevents spurious DROP+CREATE index plans caused by Postgres storing partial
// index predicates in pg_get_expr normalized form (extra grouping parentheses
// and implicit ::text casts on varchar/text columns and string literals) while
// Ent declares them in portable SQL.
//
// Before delegating to next.Diff, any inspected index in current whose
// IndexPredicate is structurally equivalent to the desired index's predicate
// has its current IndexPredicate aligned to desired's string (on a cloned
// Attrs slice; desired is never mutated). All other index attributes (Unique,
// Parts, IndexType, Include, storage params, etc.) and genuine predicate
// changes continue to be diffed normally by Atlas.
func normalizePostgresIndexPredicates(next entschema.Differ) entschema.Differ {
	return entschema.DiffFunc(func(current, desired *atlasschema.Schema) ([]atlasschema.Change, error) {
		if current != nil && desired != nil {
			for _, desTable := range desired.Tables {
				curTable, ok := current.Table(desTable.Name)
				if !ok {
					continue
				}
				textCols := sharedTextCastableColumns(curTable, desTable)
				for _, desIdx := range desTable.Indexes {
					desPred, ok := indexPredicateValue(desIdx.Attrs)
					if !ok {
						continue
					}
					curIdx, ok := curTable.Index(desIdx.Name)
					if !ok {
						continue
					}
					curPred, ok := indexPredicateValue(curIdx.Attrs)
					if !ok || curPred == desPred {
						continue
					}
					if postgresPredicatesEquivalent(curPred, desPred, textCols) {
						curIdx.Attrs = replaceIndexPredicate(curIdx.Attrs, desPred)
					}
				}
			}
		}
		return next.Diff(current, desired)
	})
}

// sharedTextCastableColumns returns the column names that are varchar /
// character varying / text in both curTable and desTable. Postgres pg_get_expr
// emits implicit ::text casts on these columns in string comparisons, where
// ::text is an identity coercion. Non-string columns (integer, boolean, etc.)
// and blank-padded char/bpchar columns are excluded so casts on them are never
// stripped.
func sharedTextCastableColumns(curTable, desTable *atlasschema.Table) map[string]bool {
	desText := textCastableColumns(desTable)
	if len(desText) == 0 {
		return nil
	}
	curText := textCastableColumns(curTable)
	shared := make(map[string]bool, len(desText))
	for name := range desText {
		if curText[name] {
			shared[name] = true
		}
	}
	return shared
}

func textCastableColumns(t *atlasschema.Table) map[string]bool {
	if t == nil {
		return nil
	}
	cols := make(map[string]bool)
	for _, c := range t.Columns {
		if c == nil || c.Type == nil {
			continue
		}
		st, ok := c.Type.Type.(*atlasschema.StringType)
		if !ok {
			continue
		}
		switch strings.ToLower(st.T) {
		case "varchar", "character varying", "text":
			cols[c.Name] = true
		}
	}
	return cols
}

func indexPredicateValue(attrs []atlasschema.Attr) (string, bool) {
	for _, a := range attrs {
		switch p := a.(type) {
		case *postgres.IndexPredicate:
			if p != nil {
				return p.P, true
			}
		case postgres.IndexPredicate:
			return p.P, true
		}
	}
	return "", false
}

func replaceIndexPredicate(attrs []atlasschema.Attr, pred string) []atlasschema.Attr {
	cloned := slices.Clone(attrs)
	for i, a := range cloned {
		switch a.(type) {
		case *postgres.IndexPredicate, postgres.IndexPredicate:
			cloned[i] = &postgres.IndexPredicate{P: pred}
		}
	}
	return cloned
}

// postgresPredicatesEquivalent reports whether two SQL partial-index WHERE
// predicates are structurally equivalent after stripping only the conservative
// Postgres pg_get_expr formatting artifacts observed on our schema:
//   - redundant grouping parentheses
//   - implicit ::text casts on single-quoted string literals ('...'::text) and
//     on columns listed in textCols (varchar / character varying / text)
//   - != vs <> spelling, unquoted keyword/identifier casing, and whitespace
//
// Comparison uses direct structural AST equality (never flattened string
// comparison), preserves string literal contents and casing, distinguishes
// quoted identifiers from SQL keywords, and fails closed (returns false) for
// any other cast (including ::bpchar, ::varchar, ::integer, or ::text on
// non-string columns, numbers, booleans, NULL, or compound expressions) and
// for any syntax it cannot parse.
func postgresPredicatesEquivalent(a, b string, textCols map[string]bool) bool {
	if a == b {
		return true
	}
	ea, ok := parsePostgresPredicate(a, textCols)
	if !ok {
		return false
	}
	eb, ok := parsePostgresPredicate(b, textCols)
	if !ok {
		return false
	}
	return ea.equal(eb)
}

type predTokKind int

const (
	tokEOF predTokKind = iota
	tokIdent
	tokString
	tokNumber
	tokLParen
	tokRParen
	tokOp   // =, <>, <, <=, >, >=
	tokCast // ::
)

type predTok struct {
	kind   predTokKind
	val    string
	quoted bool // true when tokIdent came from a double-quoted identifier
}

func tokenizePredicate(s string) ([]predTok, bool) {
	var toks []predTok
	i := 0
	n := len(s)
	for i < n {
		c := s[i]
		if unicode.IsSpace(rune(c)) {
			i++
			continue
		}
		switch c {
		case '(':
			toks = append(toks, predTok{kind: tokLParen, val: "("})
			i++
		case ')':
			toks = append(toks, predTok{kind: tokRParen, val: ")"})
			i++
		case '\'':
			// SQL single-quoted string literal with '' escape.
			start := i
			i++
			closed := false
			for i < n {
				if s[i] == '\'' {
					if i+1 < n && s[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, false
			}
			toks = append(toks, predTok{kind: tokString, val: s[start:i]})
		case '"':
			// Double-quoted SQL identifier with "" escape.
			i++
			var b strings.Builder
			closed := false
			for i < n {
				if s[i] == '"' {
					if i+1 < n && s[i+1] == '"' {
						b.WriteByte('"')
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				b.WriteByte(s[i])
				i++
			}
			if !closed || b.Len() == 0 {
				return nil, false
			}
			toks = append(toks, predTok{kind: tokIdent, val: b.String(), quoted: true})
		case ':':
			if i+1 < n && s[i+1] == ':' {
				toks = append(toks, predTok{kind: tokCast, val: "::"})
				i += 2
				continue
			}
			return nil, false
		case '=':
			toks = append(toks, predTok{kind: tokOp, val: "="})
			i++
		case '!':
			if i+1 < n && s[i+1] == '=' {
				toks = append(toks, predTok{kind: tokOp, val: "<>"})
				i += 2
				continue
			}
			return nil, false
		case '<':
			if i+1 < n && (s[i+1] == '>' || s[i+1] == '=') {
				toks = append(toks, predTok{kind: tokOp, val: s[i : i+2]})
				i += 2
			} else {
				toks = append(toks, predTok{kind: tokOp, val: "<"})
				i++
			}
		case '>':
			if i+1 < n && s[i+1] == '=' {
				toks = append(toks, predTok{kind: tokOp, val: ">="})
				i += 2
			} else {
				toks = append(toks, predTok{kind: tokOp, val: ">"})
				i++
			}
		default:
			if c >= '0' && c <= '9' {
				start := i
				for i < n && ((s[i] >= '0' && s[i] <= '9') || s[i] == '.') {
					i++
				}
				toks = append(toks, predTok{kind: tokNumber, val: s[start:i]})
			} else if isIdentStart(c) {
				start := i
				for i < n && isIdentPart(s[i]) {
					i++
				}
				toks = append(toks, predTok{kind: tokIdent, val: s[start:i]})
			} else {
				return nil, false
			}
		}
	}
	toks = append(toks, predTok{kind: tokEOF})
	return toks, true
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9') || c == '$'
}

type predExprKind int

const (
	exprAtom predExprKind = iota
	exprCmp
	exprIs
	exprNot
	exprAnd
	exprOr
)

type predAtomKind int

const (
	atomNone predAtomKind = iota
	atomIdent
	atomKeyword // TRUE, FALSE, NULL (unquoted only)
	atomString
	atomNumber
)

type predExpr struct {
	kind     predExprKind
	atomKind predAtomKind // populated when kind == exprAtom
	val      string       // for exprAtom, exprCmp (op), exprIs ("IS NULL", "IS NOT NULL", etc.)
	children []*predExpr  // for exprCmp (lhs, rhs), exprIs (lhs), exprNot (child), exprAnd/exprOr (terms)
}

func (e *predExpr) equal(other *predExpr) bool {
	if e == other {
		return true
	}
	if e == nil || other == nil {
		return false
	}
	if e.kind != other.kind || e.atomKind != other.atomKind || e.val != other.val || len(e.children) != len(other.children) {
		return false
	}
	for i := range e.children {
		if !e.children[i].equal(other.children[i]) {
			return false
		}
	}
	return true
}

type predParser struct {
	toks     []predTok
	pos      int
	textCols map[string]bool
}

func parsePostgresPredicate(s string, textCols map[string]bool) (*predExpr, bool) {
	toks, ok := tokenizePredicate(s)
	if !ok {
		return nil, false
	}
	p := &predParser{toks: toks, textCols: textCols}
	expr, ok := p.parseOr()
	if !ok || p.peek().kind != tokEOF {
		return nil, false
	}
	return expr, true
}

func (p *predParser) peek() predTok {
	return p.toks[p.pos]
}

func (p *predParser) next() predTok {
	t := p.toks[p.pos]
	if p.pos < len(p.toks)-1 {
		p.pos++
	}
	return t
}

func (p *predParser) matchKeyword(kw string) bool {
	t := p.peek()
	if t.kind == tokIdent && !t.quoted && strings.EqualFold(t.val, kw) {
		p.next()
		return true
	}
	return false
}

func (p *predParser) parseOr() (*predExpr, bool) {
	first, ok := p.parseAnd()
	if !ok {
		return nil, false
	}
	terms := flattenKind(exprOr, first)
	for p.matchKeyword("OR") {
		rhs, ok := p.parseAnd()
		if !ok {
			return nil, false
		}
		terms = append(terms, flattenKind(exprOr, rhs)...)
	}
	if len(terms) == 1 {
		return terms[0], true
	}
	return &predExpr{kind: exprOr, children: terms}, true
}

func (p *predParser) parseAnd() (*predExpr, bool) {
	first, ok := p.parseNot()
	if !ok {
		return nil, false
	}
	terms := flattenKind(exprAnd, first)
	for p.matchKeyword("AND") {
		rhs, ok := p.parseNot()
		if !ok {
			return nil, false
		}
		terms = append(terms, flattenKind(exprAnd, rhs)...)
	}
	if len(terms) == 1 {
		return terms[0], true
	}
	return &predExpr{kind: exprAnd, children: terms}, true
}

func flattenKind(kind predExprKind, e *predExpr) []*predExpr {
	if e.kind == kind {
		return e.children
	}
	return []*predExpr{e}
}

func (p *predParser) parseNot() (*predExpr, bool) {
	if p.matchKeyword("NOT") {
		child, ok := p.parseNot()
		if !ok {
			return nil, false
		}
		return &predExpr{kind: exprNot, children: []*predExpr{child}}, true
	}
	return p.parseCmp()
}

func (p *predParser) parseCmp() (*predExpr, bool) {
	lhs, ok := p.parsePrimary()
	if !ok {
		return nil, false
	}
	if p.matchKeyword("IS") {
		neg := p.matchKeyword("NOT")
		var rhsKw string
		switch {
		case p.matchKeyword("NULL"):
			rhsKw = "NULL"
		case p.matchKeyword("TRUE"):
			rhsKw = "TRUE"
		case p.matchKeyword("FALSE"):
			rhsKw = "FALSE"
		default:
			return nil, false
		}
		op := "IS " + rhsKw
		if neg {
			op = "IS NOT " + rhsKw
		}
		return &predExpr{kind: exprIs, val: op, children: []*predExpr{lhs}}, true
	}
	if p.peek().kind == tokOp {
		op := p.next().val
		rhs, ok := p.parsePrimary()
		if !ok {
			return nil, false
		}
		return &predExpr{kind: exprCmp, val: op, children: []*predExpr{lhs, rhs}}, true
	}
	return lhs, true
}

func (p *predParser) parsePrimary() (*predExpr, bool) {
	var expr *predExpr
	switch t := p.peek(); t.kind {
	case tokLParen:
		p.next()
		inner, ok := p.parseOr()
		if !ok || p.peek().kind != tokRParen {
			return nil, false
		}
		p.next()
		expr = inner
	case tokString:
		p.next()
		expr = &predExpr{kind: exprAtom, atomKind: atomString, val: t.val}
	case tokNumber:
		p.next()
		expr = &predExpr{kind: exprAtom, atomKind: atomNumber, val: t.val}
	case tokIdent:
		p.next()
		if !t.quoted {
			switch strings.ToUpper(t.val) {
			case "AND", "OR", "IS", "NOT":
				// Reject unquoted reserved keywords in atom position so they
				// cannot be conflated with quoted identifiers like "and" / "is".
				return nil, false
			case "TRUE", "FALSE", "NULL":
				expr = &predExpr{kind: exprAtom, atomKind: atomKeyword, val: strings.ToUpper(t.val)}
			default:
				// Postgres folds unquoted identifiers to lowercase.
				expr = &predExpr{kind: exprAtom, atomKind: atomIdent, val: strings.ToLower(t.val)}
			}
		} else {
			expr = &predExpr{kind: exprAtom, atomKind: atomIdent, val: t.val}
		}
	default:
		return nil, false
	}
	// Conservatively strip only the exact ::text cast Postgres pg_get_expr
	// adds to single-quoted string literals ('...'::text) and varchar/text
	// columns ((col)::text). Any other cast — or ::text on a non-string
	// column, number, boolean, NULL, or compound expression — fails closed.
	if p.peek().kind == tokCast {
		if !p.canStripTextCast(expr) || !p.consumeTextCast() {
			return nil, false
		}
		// Reject chained casts (e.g. col::text::bpchar or col::text::integer).
		if p.peek().kind == tokCast {
			return nil, false
		}
	}
	return expr, true
}

func (p *predParser) canStripTextCast(expr *predExpr) bool {
	if expr == nil || expr.kind != exprAtom {
		return false
	}
	switch expr.atomKind {
	case atomString:
		return true
	case atomIdent:
		return p.textCols[expr.val]
	default:
		return false
	}
}

func (p *predParser) consumeTextCast() bool {
	if p.peek().kind != tokCast {
		return false
	}
	p.next()
	t := p.peek()
	if t.kind != tokIdent || t.quoted || !strings.EqualFold(t.val, "text") {
		return false
	}
	p.next()
	return true
}
