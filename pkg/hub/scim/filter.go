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

package scim

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Bounds enforced by ParseFilter to prevent algorithmic or memory DoS.
const (
	MaxFilterBytes = 4096
	MaxFilterDepth = 8
	MaxFilterNodes = 32
)

// LogicalOp represents an RFC 7644 logical combinator ("and" or "or").
type LogicalOp string

const (
	LogicalAnd LogicalOp = "and"
	LogicalOr  LogicalOp = "or"
)

// CompareOp represents an RFC 7644 §3.4.2.2 attribute comparison operator.
type CompareOp string

const (
	OpEq CompareOp = "eq"
	OpNe CompareOp = "ne"
	OpCo CompareOp = "co"
	OpSw CompareOp = "sw"
	OpEw CompareOp = "ew"
	OpPr CompareOp = "pr"
	OpGt CompareOp = "gt"
	OpGe CompareOp = "ge"
	OpLt CompareOp = "lt"
	OpLe CompareOp = "le"
)

// FilterValueKind classifies the literal type of a FilterValue.
type FilterValueKind int

const (
	ValueNull FilterValueKind = iota
	ValueString
	ValueBool
	ValueNumber
)

// FilterValue represents a comparison literal in a SCIM filter expression.
type FilterValue struct {
	Kind   FilterValueKind
	String string
	Bool   bool
	Number float64
	Raw    string
}

// AttrPath represents an RFC 7644 attribute path with optional schema URN
// prefix and optional sub-attribute name.
type AttrPath struct {
	URI     string
	Name    string
	SubAttr string
}

// String renders the AttrPath in canonical SCIM notation.
func (a AttrPath) String() string {
	var b strings.Builder
	if a.URI != "" {
		b.WriteString(a.URI)
		b.WriteByte(':')
	}
	b.WriteString(a.Name)
	if a.SubAttr != "" {
		b.WriteByte('.')
		b.WriteString(a.SubAttr)
	}
	return b.String()
}

// FilterExpr is the sealed AST node interface returned by ParseFilter.
type FilterExpr interface {
	filterExpr()
}

// LogicalExpr represents a binary logical expression ("and" or "or").
type LogicalExpr struct {
	Op    LogicalOp
	Left  FilterExpr
	Right FilterExpr
}

func (*LogicalExpr) filterExpr() {}

// NotExpr represents a logical negation ("not (expr)").
type NotExpr struct {
	Expr FilterExpr
}

func (*NotExpr) filterExpr() {}

// CompareExpr represents an attribute comparison ("path op value" or "path pr").
type CompareExpr struct {
	Path  AttrPath
	Op    CompareOp
	Value FilterValue
}

func (*CompareExpr) filterExpr() {}

// ValuePathExpr represents a complex multi-valued attribute filter such as
// `members[value eq "u1"]` or `emails[type eq "work"].value eq "alice@example.com"`.
type ValuePathExpr struct {
	Path    AttrPath
	Filter  FilterExpr
	SubAttr string
	Op      CompareOp
	Value   FilterValue
}

func (*ValuePathExpr) filterExpr() {}

// AttrCaseExact reports whether an RFC 7643 attribute uses case-exact matching.
// Per RFC 7643, id, externalId, and member/group ID references are case-exact,
// while userName, emails.value, displayName, and name.* are case-insensitive.
func AttrCaseExact(resourceType, attrPath string) bool {
	s := strings.ToLower(strings.TrimSpace(attrPath))
	if idx := strings.LastIndexByte(s, ':'); idx >= 0 {
		s = s[idx+1:]
	}
	rt := strings.ToLower(strings.TrimSpace(resourceType))
	switch s {
	case "id", "externalid":
		return true
	case "members.value", "members.$ref":
		return rt == "" || rt == "group"
	case "groups.value", "groups.$ref":
		return rt == "" || rt == "user"
	default:
		return false
	}
}

// ParseFilter parses an RFC 7644 §3.4.2.2 SCIM filter string into a bounded
// AST. Returns HTTP 400 invalidFilter on empty input, syntax errors, trailing
// tokens, unsupported escapes, or exceeded byte/depth/node limits.
func ParseFilter(raw string) (FilterExpr, *ProtocolError) {
	return parseFilter(raw, false)
}

// parseValueFilter parses an RFC 7644 §3.4.2.2 valFilter (the expression inside
// a valuePath's "[...]" brackets), disallowing nested valuePath brackets while
// enforcing the same byte, depth, node, and EOF checks as ParseFilter.
func parseValueFilter(raw string) (FilterExpr, *ProtocolError) {
	return parseFilter(raw, true)
}

func parseFilter(raw string, inValFilter bool) (FilterExpr, *ProtocolError) {
	if len(raw) > MaxFilterBytes {
		return nil, invalidFilterf("filter exceeds maximum length of %d bytes", MaxFilterBytes)
	}
	if !utf8.ValidString(raw) {
		return nil, invalidFilter("filter must be valid UTF-8")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, invalidFilter("filter must not be empty")
	}

	tokens, perr := lexFilter(raw)
	if perr != nil {
		return nil, perr
	}
	p := &filterParser{tokens: tokens}
	expr, perr := p.parseOr(inValFilter)
	if perr != nil {
		return nil, perr
	}
	if p.peek().kind != tokEOF {
		return nil, invalidFilterf("unexpected trailing token %q", p.peek().raw)
	}
	return expr, nil
}

func invalidFilter(detail string) *ProtocolError {
	return &ProtocolError{
		Status:   http.StatusBadRequest,
		ScimType: ScimTypeInvalidFilter,
		Detail:   detail,
	}
}

func invalidFilterf(format string, args ...any) *ProtocolError {
	return invalidFilter(fmt.Sprintf(format, args...))
}

type filterTokKind int

const (
	tokEOF filterTokKind = iota
	tokLParen
	tokRParen
	tokLBracket
	tokRBracket
	tokDot
	tokString
	tokNumber
	tokWord
)

type filterToken struct {
	kind  filterTokKind
	val   string
	raw   string
	num   float64
	start int
	end   int
}

func lexFilter(s string) ([]filterToken, *ProtocolError) {
	var tokens []filterToken
	n := len(s)
	i := 0
	for i < n {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			i++
			continue
		}
		start := i
		switch c {
		case '(':
			tokens = append(tokens, filterToken{kind: tokLParen, raw: "(", start: start, end: i + 1})
			i++
		case ')':
			tokens = append(tokens, filterToken{kind: tokRParen, raw: ")", start: start, end: i + 1})
			i++
		case '[':
			tokens = append(tokens, filterToken{kind: tokLBracket, raw: "[", start: start, end: i + 1})
			i++
		case ']':
			tokens = append(tokens, filterToken{kind: tokRBracket, raw: "]", start: start, end: i + 1})
			i++
		case '.':
			tokens = append(tokens, filterToken{kind: tokDot, raw: ".", start: start, end: i + 1})
			i++
		case '"':
			if len(tokens) > 0 {
				prev := tokens[len(tokens)-1]
				if prev.end == start && (prev.kind == tokWord || prev.kind == tokNumber || prev.kind == tokString) {
					return nil, invalidFilter("missing whitespace before string literal")
				}
			}
			decoded, end, perr := scanJSONString(s, start)
			if perr != nil {
				return nil, perr
			}
			tokens = append(tokens, filterToken{
				kind:  tokString,
				val:   decoded,
				raw:   s[start:end],
				start: start,
				end:   end,
			})
			i = end
		default:
			if c == '-' || (c >= '0' && c <= '9') {
				if len(tokens) > 0 && tokens[len(tokens)-1].end == start && tokens[len(tokens)-1].kind == tokString {
					return nil, invalidFilter("missing whitespace after string literal")
				}
				end := i
				for end < n && !isFilterDelim(s[end]) {
					end++
				}
				rawNum := s[start:end]
				if !isValidJSONNumber(rawNum) {
					return nil, invalidFilterf("invalid number literal %q", rawNum)
				}
				f, err := strconv.ParseFloat(rawNum, 64)
				if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
					return nil, invalidFilterf("number literal out of range: %q", rawNum)
				}
				tokens = append(tokens, filterToken{
					kind:  tokNumber,
					raw:   rawNum,
					num:   f,
					start: start,
					end:   end,
				})
				i = end
			} else if isASCIIAlpha(c) || c == '$' {
				if len(tokens) > 0 && tokens[len(tokens)-1].end == start && tokens[len(tokens)-1].kind == tokString {
					return nil, invalidFilter("missing whitespace after string literal")
				}
				end := i
				for end < n && !isFilterDelim(s[end]) {
					end++
				}
				word := s[start:end]
				tokens = append(tokens, filterToken{
					kind:  tokWord,
					val:   word,
					raw:   word,
					start: start,
					end:   end,
				})
				i = end
			} else {
				return nil, invalidFilterf("unexpected character %q at offset %d", c, i)
			}
		}
	}
	tokens = append(tokens, filterToken{kind: tokEOF, start: n, end: n})
	return tokens, nil
}

func isFilterDelim(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' ||
		c == '(' || c == ')' || c == '[' || c == ']' || c == '"'
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isASCIIDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

func isHexDigit(c byte) bool {
	return isASCIIDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func scanJSONString(s string, start int) (string, int, *ProtocolError) {
	n := len(s)
	i := start + 1
	for i < n {
		c := s[i]
		if c == '"' {
			raw := s[start : i+1]
			var decoded string
			if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
				return "", 0, invalidFilter("invalid JSON string literal")
			}
			return decoded, i + 1, nil
		}
		if c < 0x20 {
			return "", 0, invalidFilter("unescaped control character in string literal")
		}
		if c == '\\' {
			i++
			if i >= n {
				return "", 0, invalidFilter("unterminated escape sequence in string literal")
			}
			switch s[i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i++
			case 'u':
				if i+4 >= n || !isHexDigit(s[i+1]) || !isHexDigit(s[i+2]) || !isHexDigit(s[i+3]) || !isHexDigit(s[i+4]) {
					return "", 0, invalidFilter("invalid unicode escape sequence in string literal")
				}
				codeUnit, err := strconv.ParseUint(s[i+1:i+5], 16, 16)
				if err != nil {
					return "", 0, invalidFilter("invalid unicode escape sequence in string literal")
				}
				switch {
				case codeUnit >= 0xDC00 && codeUnit <= 0xDFFF:
					return "", 0, invalidFilter("unexpected lone low surrogate in string literal")
				case codeUnit >= 0xD800 && codeUnit <= 0xDBFF:
					if i+10 >= n || s[i+5] != '\\' || s[i+6] != 'u' ||
						!isHexDigit(s[i+7]) || !isHexDigit(s[i+8]) || !isHexDigit(s[i+9]) || !isHexDigit(s[i+10]) {
						return "", 0, invalidFilter("unpaired high surrogate in string literal")
					}
					low, err := strconv.ParseUint(s[i+7:i+11], 16, 16)
					if err != nil || low < 0xDC00 || low > 0xDFFF {
						return "", 0, invalidFilter("unpaired high surrogate in string literal")
					}
					i += 11
				default:
					i += 5
				}
			default:
				r, _ := utf8.DecodeRuneInString(s[i:])
				return "", 0, invalidFilterf("unsupported escape sequence %q in string literal", "\\"+string(r))
			}
			continue
		}
		i++
	}
	return "", 0, invalidFilter("unterminated string literal")
}

func isValidJSONNumber(s string) bool {
	n := len(s)
	if n == 0 {
		return false
	}
	i := 0
	if s[i] == '-' {
		i++
		if i >= n {
			return false
		}
	}
	if s[i] == '0' {
		i++
	} else if s[i] >= '1' && s[i] <= '9' {
		i++
		for i < n && isASCIIDigit(s[i]) {
			i++
		}
	} else {
		return false
	}
	if i < n && s[i] == '.' {
		i++
		if i >= n || !isASCIIDigit(s[i]) {
			return false
		}
		for i < n && isASCIIDigit(s[i]) {
			i++
		}
	}
	if i < n && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < n && (s[i] == '+' || s[i] == '-') {
			i++
		}
		if i >= n || !isASCIIDigit(s[i]) {
			return false
		}
		for i < n && isASCIIDigit(s[i]) {
			i++
		}
	}
	return i == n
}

type filterParser struct {
	tokens []filterToken
	pos    int
	depth  int
	nodes  int
}

func (p *filterParser) peek() filterToken {
	if p.pos >= len(p.tokens) {
		return filterToken{kind: tokEOF}
	}
	return p.tokens[p.pos]
}

func (p *filterParser) next() filterToken {
	tok := p.peek()
	if p.pos < len(p.tokens) {
		p.pos++
	}
	return tok
}

func (p *filterParser) addNode() *ProtocolError {
	p.nodes++
	if p.nodes > MaxFilterNodes {
		return invalidFilterf("filter exceeds maximum complexity of %d nodes", MaxFilterNodes)
	}
	return nil
}

func (p *filterParser) enterDepth() *ProtocolError {
	p.depth++
	if p.depth > MaxFilterDepth {
		return invalidFilterf("filter exceeds maximum nesting depth of %d", MaxFilterDepth)
	}
	return nil
}

func (p *filterParser) leaveDepth() {
	p.depth--
}

func (p *filterParser) parseOr(inValFilter bool) (FilterExpr, *ProtocolError) {
	left, perr := p.parseAnd(inValFilter)
	if perr != nil {
		return nil, perr
	}
	for p.peek().kind == tokWord && strings.EqualFold(p.peek().val, "or") {
		p.next()
		if perr := p.addNode(); perr != nil {
			return nil, perr
		}
		right, perr := p.parseAnd(inValFilter)
		if perr != nil {
			return nil, perr
		}
		left = &LogicalExpr{Op: LogicalOr, Left: left, Right: right}
	}
	return left, nil
}

func (p *filterParser) parseAnd(inValFilter bool) (FilterExpr, *ProtocolError) {
	left, perr := p.parsePrimary(inValFilter)
	if perr != nil {
		return nil, perr
	}
	for p.peek().kind == tokWord && strings.EqualFold(p.peek().val, "and") {
		p.next()
		if perr := p.addNode(); perr != nil {
			return nil, perr
		}
		right, perr := p.parsePrimary(inValFilter)
		if perr != nil {
			return nil, perr
		}
		left = &LogicalExpr{Op: LogicalAnd, Left: left, Right: right}
	}
	return left, nil
}

func (p *filterParser) parsePrimary(inValFilter bool) (FilterExpr, *ProtocolError) {
	tok := p.peek()
	switch tok.kind {
	case tokLParen:
		p.next()
		if perr := p.enterDepth(); perr != nil {
			return nil, perr
		}
		expr, perr := p.parseOr(inValFilter)
		if perr != nil {
			return nil, perr
		}
		if p.peek().kind != tokRParen {
			return nil, invalidFilter("expected closing ')'")
		}
		p.next()
		p.leaveDepth()
		return expr, nil

	case tokWord:
		if strings.EqualFold(tok.val, "not") {
			p.next()
			if p.peek().kind != tokLParen {
				return nil, invalidFilter("'not' operator must be followed by '('")
			}
			p.next()
			if perr := p.enterDepth(); perr != nil {
				return nil, perr
			}
			if perr := p.addNode(); perr != nil {
				return nil, perr
			}
			inner, perr := p.parseOr(inValFilter)
			if perr != nil {
				return nil, perr
			}
			if p.peek().kind != tokRParen {
				return nil, invalidFilter("expected closing ')' after 'not' expression")
			}
			p.next()
			p.leaveDepth()
			return &NotExpr{Expr: inner}, nil
		}

		p.next()
		path, perr := parseAttrPathWithContext(tok.val, inValFilter)
		if perr != nil {
			return nil, perr
		}

		if p.peek().kind == tokLBracket {
			if p.peek().start != tok.end {
				return nil, invalidFilter("unexpected whitespace before '[' in valuePath")
			}
			if inValFilter {
				return nil, invalidFilter("nested valuePath brackets are not allowed")
			}
			if path.SubAttr != "" {
				return nil, invalidFilter("valuePath cannot follow a sub-attribute")
			}
			p.next()
			if perr := p.enterDepth(); perr != nil {
				return nil, perr
			}
			if perr := p.addNode(); perr != nil {
				return nil, perr
			}
			inner, perr := p.parseOr(true)
			if perr != nil {
				return nil, perr
			}
			if p.peek().kind != tokRBracket {
				return nil, invalidFilter("expected closing ']' in valuePath")
			}
			rb := p.next()
			p.leaveDepth()

			vp := &ValuePathExpr{
				Path:   path,
				Filter: inner,
			}
			if p.peek().kind == tokDot {
				dot := p.next()
				if dot.start != rb.end {
					return nil, invalidFilter("unexpected whitespace before '.' after valuePath")
				}
				subTok := p.peek()
				if subTok.kind != tokWord || subTok.start != dot.end || !isValidSubAttrName(subTok.val) {
					return nil, invalidFilter("expected valid sub-attribute name after '.'")
				}
				p.next()
				op, val, perr := p.parseComparisonTail()
				if perr != nil {
					return nil, perr
				}
				vp.SubAttr = subTok.val
				vp.Op = op
				vp.Value = val
			}
			return vp, nil
		}

		if perr := p.addNode(); perr != nil {
			return nil, perr
		}
		op, val, perr := p.parseComparisonTail()
		if perr != nil {
			return nil, perr
		}
		return &CompareExpr{
			Path:  path,
			Op:    op,
			Value: val,
		}, nil

	default:
		if tok.kind == tokEOF {
			return nil, invalidFilter("unexpected end of filter expression")
		}
		return nil, invalidFilterf("unexpected token %q", tok.raw)
	}
}

func (p *filterParser) parseComparisonTail() (CompareOp, FilterValue, *ProtocolError) {
	opTok := p.peek()
	if opTok.kind != tokWord {
		return "", FilterValue{}, invalidFilter("expected comparison operator")
	}
	op, ok := parseCompareOp(opTok.val)
	if !ok {
		return "", FilterValue{}, invalidFilterf("unknown comparison operator %q", opTok.val)
	}
	p.next()
	if op == OpPr {
		return OpPr, FilterValue{}, nil
	}
	val, perr := p.parseCompValue()
	if perr != nil {
		return "", FilterValue{}, perr
	}
	return op, val, nil
}

func (p *filterParser) parseCompValue() (FilterValue, *ProtocolError) {
	tok := p.peek()
	switch tok.kind {
	case tokString:
		p.next()
		return FilterValue{Kind: ValueString, String: tok.val, Raw: tok.raw}, nil
	case tokNumber:
		p.next()
		return FilterValue{Kind: ValueNumber, Number: tok.num, Raw: tok.raw}, nil
	case tokWord:
		switch tok.val {
		case "true":
			p.next()
			return FilterValue{Kind: ValueBool, Bool: true, Raw: tok.raw}, nil
		case "false":
			p.next()
			return FilterValue{Kind: ValueBool, Bool: false, Raw: tok.raw}, nil
		case "null":
			p.next()
			return FilterValue{Kind: ValueNull, Raw: tok.raw}, nil
		default:
			return FilterValue{}, invalidFilterf("expected literal comparison value, got %q", tok.raw)
		}
	default:
		if tok.kind == tokEOF {
			return FilterValue{}, invalidFilter("expected comparison value before end of filter")
		}
		return FilterValue{}, invalidFilterf("expected comparison value, got %q", tok.raw)
	}
}

func parseCompareOp(raw string) (CompareOp, bool) {
	switch strings.ToLower(raw) {
	case "eq":
		return OpEq, true
	case "ne":
		return OpNe, true
	case "co":
		return OpCo, true
	case "sw":
		return OpSw, true
	case "ew":
		return OpEw, true
	case "pr":
		return OpPr, true
	case "gt":
		return OpGt, true
	case "ge":
		return OpGe, true
	case "lt":
		return OpLt, true
	case "le":
		return OpLe, true
	default:
		return "", false
	}
}

func parseAttrPath(raw string) (AttrPath, *ProtocolError) {
	return parseAttrPathWithContext(raw, false)
}

func parseAttrPathWithContext(raw string, allowValFilterRef bool) (AttrPath, *ProtocolError) {
	if raw == "" {
		return AttrPath{}, invalidFilter("attribute path must not be empty")
	}
	var uri string
	rest := raw
	if idx := strings.LastIndexByte(raw, ':'); idx >= 0 {
		uri = raw[:idx]
		rest = raw[idx+1:]
		if !isValidSchemaURI(uri) {
			return AttrPath{}, invalidFilterf("invalid schema URI prefix %q", uri)
		}
	}
	name, subAttr, hasDot := strings.Cut(rest, ".")
	validName := isValidAttrName(name)
	if !validName && allowValFilterRef && uri == "" && !hasDot && name == "$ref" {
		validName = true
	}
	if !validName {
		return AttrPath{}, invalidFilterf("invalid attribute name %q", raw)
	}
	if uri == "" && !hasDot && isReservedFilterKeyword(name) {
		return AttrPath{}, invalidFilterf("unexpected reserved keyword %q as attribute name", name)
	}
	if hasDot {
		if !isValidSubAttrName(subAttr) {
			return AttrPath{}, invalidFilterf("invalid sub-attribute name %q", raw)
		}
	}
	return AttrPath{
		URI:     uri,
		Name:    name,
		SubAttr: subAttr,
	}, nil
}

func isReservedFilterKeyword(s string) bool {
	switch strings.ToLower(s) {
	case "and", "or", "not", "true", "false", "null":
		return true
	default:
		return false
	}
}

func isValidAttrName(s string) bool {
	if s == "" || !isASCIIAlpha(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !isASCIIAlpha(c) && !isASCIIDigit(c) && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func isValidSubAttrName(s string) bool {
	if s == "$ref" {
		return true
	}
	return isValidAttrName(s)
}

func isValidSchemaURI(uri string) bool {
	if uri == "" || !isASCIIAlpha(uri[0]) {
		return false
	}
	if strings.HasSuffix(uri, ":") || strings.Contains(uri, "::") {
		return false
	}
	for i := 0; i < len(uri); i++ {
		c := uri[i]
		if !isASCIIAlpha(c) && !isASCIIDigit(c) && c != ':' && c != '.' && c != '_' && c != '-' && c != '/' {
			return false
		}
	}
	return true
}
