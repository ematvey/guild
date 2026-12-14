package scim

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

const (
	maxFilterLen   = 4096
	maxFilterDepth = 16
)

type tokenKind int

const (
	tokEOF tokenKind = iota
	tokIdent
	tokString
	tokNumber
	tokLParen
	tokRParen
	tokLBracket
	tokRBracket
	tokDot
)

type token struct {
	kind tokenKind
	val  string
	pos  int
}

func tokenizeFilter(input string) ([]token, error) {
	if len(input) > maxFilterLen {
		return nil, errInvalidFilter("filter expression exceeds maximum length")
	}
	var out []token
	i := 0
	n := len(input)
	for i < n {
		c := input[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		switch c {
		case '(':
			out = append(out, token{kind: tokLParen, val: "(", pos: i})
			i++
		case ')':
			out = append(out, token{kind: tokRParen, val: ")", pos: i})
			i++
		case '[':
			out = append(out, token{kind: tokLBracket, val: "[", pos: i})
			i++
		case ']':
			out = append(out, token{kind: tokRBracket, val: "]", pos: i})
			i++
		case '.':
			out = append(out, token{kind: tokDot, val: ".", pos: i})
			i++
		case '"':
			start := i
			i++
			var sb strings.Builder
			closed := false
			for i < n {
				ch := input[i]
				if ch == '\\' {
					if i+1 >= n {
						return nil, errInvalidFilter("unterminated escape sequence in string literal")
					}
					next := input[i+1]
					switch next {
					case '"', '\\', '/':
						sb.WriteByte(next)
						i += 2
					case 'b':
						sb.WriteByte('\b')
						i += 2
					case 'f':
						sb.WriteByte('\f')
						i += 2
					case 'n':
						sb.WriteByte('\n')
						i += 2
					case 'r':
						sb.WriteByte('\r')
						i += 2
					case 't':
						sb.WriteByte('\t')
						i += 2
					case 'u':
						if i+6 > n {
							return nil, errInvalidFilter("invalid unicode escape in string literal")
						}
						code, err := strconv.ParseUint(input[i+2:i+6], 16, 16)
						if err != nil || code > unicode.MaxRune {
							return nil, errInvalidFilter("invalid unicode escape in string literal")
						}
						sb.WriteRune(rune(code))
						i += 6
					default:
						return nil, errInvalidFilter(fmt.Sprintf("unsupported escape \\%c in string literal", next))
					}
					continue
				}
				if ch == '"' {
					i++
					closed = true
					break
				}
				if ch < 0x20 {
					return nil, errInvalidFilter("unescaped control character in string literal")
				}
				sb.WriteByte(ch)
				i++
			}
			if !closed {
				return nil, errInvalidFilter("unterminated string literal in filter")
			}
			out = append(out, token{kind: tokString, val: sb.String(), pos: start})
		default:
			if c == '-' || (c >= '0' && c <= '9') {
				start := i
				if c == '-' {
					i++
				}
				digits := 0
				for i < n && input[i] >= '0' && input[i] <= '9' {
					i++
					digits++
				}
				if digits == 0 {
					return nil, errInvalidFilter(fmt.Sprintf("unexpected character %q at position %d", c, start))
				}
				if i < n && input[i] == '.' {
					i++
					frac := 0
					for i < n && input[i] >= '0' && input[i] <= '9' {
						i++
						frac++
					}
					if frac == 0 {
						return nil, errInvalidFilter(fmt.Sprintf("invalid number at position %d", start))
					}
				}
				if i < n && (input[i] == 'e' || input[i] == 'E') {
					i++
					if i < n && (input[i] == '+' || input[i] == '-') {
						i++
					}
					exp := 0
					for i < n && input[i] >= '0' && input[i] <= '9' {
						i++
						exp++
					}
					if exp == 0 {
						return nil, errInvalidFilter(fmt.Sprintf("invalid exponent in number at position %d", start))
					}
				}
				out = append(out, token{kind: tokNumber, val: input[start:i], pos: start})
				continue
			}
			if isIdentStart(c) {
				start := i
				for i < n && isIdentPart(input[i]) {
					i++
				}
				out = append(out, token{kind: tokIdent, val: input[start:i], pos: start})
				continue
			}
			return nil, errInvalidFilter(fmt.Sprintf("unexpected character %q at position %d", c, i))
		}
	}
	out = append(out, token{kind: tokEOF, pos: n})
	return out, nil
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9') || c == '-' || c == '.' || c == ':'
}

// Filter AST nodes.
type filterNode interface {
	filterNodeMarker()
}

type logicalNode struct {
	op    string // "and" or "or"
	left  filterNode
	right filterNode
}

func (*logicalNode) filterNodeMarker() {}

type notNode struct {
	inner filterNode
}

func (*notNode) filterNodeMarker() {}

type valueKind int

const (
	valNone valueKind = iota
	valString
	valBool
	valNull
	valNumber
)

type compValue struct {
	kind    valueKind
	strVal  string
	boolVal bool
	numVal  string
}

type attrExprNode struct {
	attr     string     // e.g. "userName", "emails.value", "urn:...:department"
	valPath  filterNode // non-nil when form is attr[valFilter] or attr[valFilter].subAttr
	subAttr  string     // optional sub-attribute after "]"
	op       string     // "eq", "ne", "co", "sw", "ew", "pr" (empty for bare attr[valFilter])
	value    compValue
	hasValue bool
}

func (*attrExprNode) filterNodeMarker() {}

type filterParser struct {
	tokens []token
	pos    int
	depth  int
}

func parseFilterAST(input string) (filterNode, error) {
	tokens, err := tokenizeFilter(input)
	if err != nil {
		return nil, err
	}
	p := &filterParser{tokens: tokens}
	if p.peek().kind == tokEOF {
		return nil, errInvalidFilter("empty filter expression")
	}
	node, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if p.peek().kind != tokEOF {
		return nil, errInvalidFilter(fmt.Sprintf("unexpected token %q at position %d", p.peek().val, p.peek().pos))
	}
	return node, nil
}

func (p *filterParser) peek() token {
	return p.tokens[p.pos]
}

func (p *filterParser) next() token {
	t := p.tokens[p.pos]
	if p.pos < len(p.tokens)-1 {
		p.pos++
	}
	return t
}

func (p *filterParser) parseOr() (filterNode, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == tokIdent && strings.EqualFold(p.peek().val, "or") {
		p.next()
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		left = &logicalNode{op: "or", left: left, right: right}
	}
	return left, nil
}

func (p *filterParser) parseAnd() (filterNode, error) {
	left, err := p.parseNot()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == tokIdent && strings.EqualFold(p.peek().val, "and") {
		p.next()
		right, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		left = &logicalNode{op: "and", left: left, right: right}
	}
	return left, nil
}

func (p *filterParser) parseNot() (filterNode, error) {
	if p.peek().kind == tokIdent && strings.EqualFold(p.peek().val, "not") {
		p.next()
		p.depth++
		if p.depth > maxFilterDepth {
			return nil, errInvalidFilter("filter nesting exceeds maximum depth")
		}
		defer func() { p.depth-- }()
		inner, err := p.parsePrimary()
		if err != nil {
			return nil, err
		}
		return &notNode{inner: inner}, nil
	}
	return p.parsePrimary()
}

func (p *filterParser) parsePrimary() (filterNode, error) {
	if p.peek().kind == tokLParen {
		p.next()
		p.depth++
		if p.depth > maxFilterDepth {
			return nil, errInvalidFilter("filter nesting exceeds maximum depth")
		}
		defer func() { p.depth-- }()
		node, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		if p.peek().kind != tokRParen {
			return nil, errInvalidFilter("missing closing ')' in filter expression")
		}
		p.next()
		return node, nil
	}
	return p.parseAttrExpr()
}

func (p *filterParser) parseAttrExpr() (filterNode, error) {
	tok := p.peek()
	if tok.kind != tokIdent {
		return nil, errInvalidFilter(fmt.Sprintf("expected attribute name at position %d", tok.pos))
	}
	low := strings.ToLower(tok.val)
	if low == "and" || low == "or" || low == "not" {
		return nil, errInvalidFilter(fmt.Sprintf("unexpected keyword %q at position %d", tok.val, tok.pos))
	}
	p.next()
	node := &attrExprNode{attr: tok.val}

	// Optional valuePath bracket: attr[valFilter] optionally followed by .subAttr
	if p.peek().kind == tokLBracket {
		p.next()
		p.depth++
		if p.depth > maxFilterDepth {
			return nil, errInvalidFilter("filter nesting exceeds maximum depth")
		}
		inner, err := p.parseOr()
		p.depth--
		if err != nil {
			return nil, err
		}
		if p.peek().kind != tokRBracket {
			return nil, errInvalidFilter("missing closing ']' in valuePath filter")
		}
		p.next()
		node.valPath = inner

		// Bare valuePath (e.g. emails[value eq "alice@example.com"]) when not followed by .subAttr
		if p.peek().kind != tokDot {
			return node, nil
		}
		p.next()
		sub := p.peek()
		if sub.kind != tokIdent {
			return nil, errInvalidFilter(fmt.Sprintf("expected sub-attribute after '.' at position %d", sub.pos))
		}
		p.next()
		node.subAttr = sub.val
	}

	opTok := p.peek()
	if opTok.kind != tokIdent {
		return nil, errInvalidFilter(fmt.Sprintf("expected comparison operator at position %d", opTok.pos))
	}
	op := strings.ToLower(opTok.val)
	switch op {
	case "pr":
		p.next()
		node.op = "pr"
		return node, nil
	case "eq", "ne", "co", "sw", "ew":
		p.next()
		val, err := p.parseCompValue()
		if err != nil {
			return nil, err
		}
		node.op = op
		node.value = val
		node.hasValue = true
		return node, nil
	default:
		return nil, errInvalidFilter(fmt.Sprintf("unsupported filter operator %q", opTok.val))
	}
}

func (p *filterParser) parseCompValue() (compValue, error) {
	tok := p.peek()
	switch tok.kind {
	case tokString:
		p.next()
		return compValue{kind: valString, strVal: tok.val}, nil
	case tokNumber:
		p.next()
		return compValue{kind: valNumber, numVal: tok.val}, nil
	case tokIdent:
		low := strings.ToLower(tok.val)
		switch low {
		case "true":
			p.next()
			return compValue{kind: valBool, boolVal: true}, nil
		case "false":
			p.next()
			return compValue{kind: valBool, boolVal: false}, nil
		case "null":
			p.next()
			return compValue{kind: valNull}, nil
		default:
			return compValue{}, errInvalidFilter(fmt.Sprintf("invalid comparison value %q at position %d", tok.val, tok.pos))
		}
	default:
		return compValue{}, errInvalidFilter(fmt.Sprintf("expected comparison value at position %d", tok.pos))
	}
}

type colKind int

const (
	colStringCI colKind = iota
	colStringCS
	colBool
	colConstStringCI
	colConstBool
)

type colSpec struct {
	kind      colKind
	sqlExpr   string
	constStr  string
	constBool bool
}

var userFilterCols = map[string]colSpec{
	"id":                       {kind: colStringCS, sqlExpr: "u.id::text"},
	"username":                 {kind: colStringCI, sqlExpr: "u.email"},
	"externalid":               {kind: colStringCS, sqlExpr: "u.external_id"},
	"emails.value":             {kind: colStringCI, sqlExpr: "u.email"},
	"displayname":              {kind: colStringCI, sqlExpr: "u.display_name"},
	"name.givenname":           {kind: colStringCI, sqlExpr: "u.given_name"},
	"name.familyname":          {kind: colStringCI, sqlExpr: "u.family_name"},
	"name.formatted":           {kind: colStringCI, sqlExpr: "COALESCE(NULLIF(u.display_name, ''), NULLIF(TRIM(CONCAT_WS(' ', u.given_name, u.family_name)), ''))"},
	"title":                    {kind: colStringCI, sqlExpr: "u.title"},
	"active":                   {kind: colBool, sqlExpr: "u.active"},
	"department":               {kind: colStringCI, sqlExpr: "u.department"},
	"urn:ietf:params:scim:schemas:extension:enterprise:2.0:user:department": {kind: colStringCI, sqlExpr: "u.department"},
}

var userEmailSubCols = map[string]colSpec{
	"value":   {kind: colStringCI, sqlExpr: "u.email"},
	"type":    {kind: colConstStringCI, constStr: "work"},
	"primary": {kind: colConstBool, constBool: true},
}

var groupFilterCols = map[string]colSpec{
	"id":          {kind: colStringCS, sqlExpr: "t.id::text"},
	"displayname": {kind: colStringCI, sqlExpr: "t.name"},
	"externalid":  {kind: colStringCS, sqlExpr: "t.external_id"},
}

// CompileUserFilter parses a SCIM 2.0 User filter expression and compiles it into
// a safe parameterized PostgreSQL WHERE predicate referencing table alias `u`.
// argStart is the 1-based index of the first `$N` placeholder to emit.
func CompileUserFilter(filter string, argStart int) (string, []any, error) {
	filter = strings.TrimSpace(filter)
	if filter == "" {
		return "", nil, nil
	}
	ast, err := parseFilterAST(filter)
	if err != nil {
		return "", nil, err
	}
	c := &sqlCompiler{
		argIdx:  argStart,
		cols:    userFilterCols,
		coreURN: strings.ToLower(SchemaUser) + ":",
		allowVP: true,
	}
	sqlStr, err := c.compile(ast)
	if err != nil {
		return "", nil, err
	}
	return sqlStr, c.args, nil
}

// CompileGroupFilter parses a SCIM 2.0 Group filter expression and compiles it into
// a safe parameterized PostgreSQL WHERE predicate referencing table alias `t`.
func CompileGroupFilter(filter string, argStart int) (string, []any, error) {
	filter = strings.TrimSpace(filter)
	if filter == "" {
		return "", nil, nil
	}
	ast, err := parseFilterAST(filter)
	if err != nil {
		return "", nil, err
	}
	c := &sqlCompiler{
		argIdx:  argStart,
		cols:    groupFilterCols,
		coreURN: strings.ToLower(SchemaGroup) + ":",
		allowVP: false,
	}
	sqlStr, err := c.compile(ast)
	if err != nil {
		return "", nil, err
	}
	return sqlStr, c.args, nil
}

type sqlCompiler struct {
	argIdx  int
	args    []any
	cols    map[string]colSpec
	coreURN string
	allowVP bool
}

func (c *sqlCompiler) addArg(v any) string {
	placeholder := fmt.Sprintf("$%d", c.argIdx)
	c.argIdx++
	c.args = append(c.args, v)
	return placeholder
}

func (c *sqlCompiler) normalizeAttr(attr string) string {
	low := strings.ToLower(strings.TrimSpace(attr))
	if c.coreURN != "" {
		low = strings.TrimPrefix(low, c.coreURN)
	}
	return low
}

func (c *sqlCompiler) compile(node filterNode) (string, error) {
	switch n := node.(type) {
	case *logicalNode:
		left, err := c.compile(n.left)
		if err != nil {
			return "", err
		}
		right, err := c.compile(n.right)
		if err != nil {
			return "", err
		}
		kw := "AND"
		if n.op == "or" {
			kw = "OR"
		}
		return fmt.Sprintf("(%s %s %s)", left, kw, right), nil

	case *notNode:
		inner, err := c.compile(n.inner)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("(NOT (%s))", inner), nil

	case *attrExprNode:
		return c.compileAttrExpr(n)

	default:
		return "", errInvalidFilter("invalid filter node")
	}
}

func (c *sqlCompiler) compileAttrExpr(n *attrExprNode) (string, error) {
	attr := c.normalizeAttr(n.attr)

	if n.valPath != nil {
		if !c.allowVP || attr != "emails" {
			return "", errInvalidFilter(fmt.Sprintf("unsupported valuePath attribute %q", n.attr))
		}
		subCompiler := &sqlCompiler{
			argIdx:  c.argIdx,
			args:    c.args,
			cols:    userEmailSubCols,
			coreURN: "",
			allowVP: false,
		}
		vpSQL, err := subCompiler.compile(n.valPath)
		if err != nil {
			return "", err
		}
		c.argIdx = subCompiler.argIdx
		c.args = subCompiler.args

		if n.subAttr == "" {
			return vpSQL, nil
		}
		subName := strings.ToLower(n.subAttr)
		col, ok := userEmailSubCols[subName]
		if !ok {
			return "", errInvalidFilter(fmt.Sprintf("unsupported emails sub-attribute %q", n.subAttr))
		}
		outerSQL, err := c.compileColOp(col, n.op, n.value)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("((%s) AND (%s))", vpSQL, outerSQL), nil
	}

	col, ok := c.cols[attr]
	if !ok {
		return "", errInvalidFilter(fmt.Sprintf("unsupported filter attribute %q", n.attr))
	}
	return c.compileColOp(col, n.op, n.value)
}

func (c *sqlCompiler) compileColOp(col colSpec, op string, val compValue) (string, error) {
	switch col.kind {
	case colConstStringCI:
		return evalConstString(col.constStr, op, val)
	case colConstBool:
		return evalConstBool(col.constBool, op, val)
	case colBool:
		return c.compileBoolOp(col.sqlExpr, op, val)
	case colStringCI:
		return c.compileStringOp(col.sqlExpr, op, val, true)
	case colStringCS:
		return c.compileStringOp(col.sqlExpr, op, val, false)
	default:
		return "", errInvalidFilter("unsupported attribute type")
	}
}

func (c *sqlCompiler) compileBoolOp(expr, op string, val compValue) (string, error) {
	if op == "pr" {
		return fmt.Sprintf("(%s IS NOT NULL)", expr), nil
	}
	if op != "eq" && op != "ne" {
		return "", errInvalidFilter(fmt.Sprintf("operator %q is not valid for boolean attribute", op))
	}
	b, err := compValueAsBool(val)
	if err != nil {
		return "", err
	}
	ph := c.addArg(b)
	if op == "eq" {
		return fmt.Sprintf("(%s = %s)", expr, ph), nil
	}
	return fmt.Sprintf("(%s <> %s)", expr, ph), nil
}

func (c *sqlCompiler) compileStringOp(expr, op string, val compValue, caseInsensitive bool) (string, error) {
	if op == "pr" {
		return fmt.Sprintf("(%s IS NOT NULL AND %s <> '')", expr, expr), nil
	}
	if val.kind == valNull {
		switch op {
		case "eq":
			return fmt.Sprintf("(%s IS NULL OR %s = '')", expr, expr), nil
		case "ne":
			return fmt.Sprintf("(%s IS NOT NULL AND %s <> '')", expr, expr), nil
		default:
			return "", errInvalidFilter(fmt.Sprintf("operator %q cannot be used with null", op))
		}
	}
	if val.kind != valString {
		return "", errInvalidFilter(fmt.Sprintf("operator %q requires a string value", op))
	}

	switch op {
	case "eq":
		ph := c.addArg(val.strVal)
		if caseInsensitive {
			return fmt.Sprintf("(LOWER(%s) = LOWER(%s))", expr, ph), nil
		}
		return fmt.Sprintf("(%s = %s)", expr, ph), nil
	case "ne":
		ph := c.addArg(val.strVal)
		if caseInsensitive {
			return fmt.Sprintf("(%s IS NULL OR LOWER(%s) <> LOWER(%s))", expr, expr, ph), nil
		}
		return fmt.Sprintf("(%s IS NULL OR %s <> %s)", expr, expr, ph), nil
	case "co":
		ph := c.addArg("%" + escapeLike(val.strVal) + "%")
		if caseInsensitive {
			return fmt.Sprintf("(LOWER(%s) LIKE LOWER(%s) ESCAPE '\\')", expr, ph), nil
		}
		return fmt.Sprintf("(%s LIKE %s ESCAPE '\\')", expr, ph), nil
	case "sw":
		ph := c.addArg(escapeLike(val.strVal) + "%")
		if caseInsensitive {
			return fmt.Sprintf("(LOWER(%s) LIKE LOWER(%s) ESCAPE '\\')", expr, ph), nil
		}
		return fmt.Sprintf("(%s LIKE %s ESCAPE '\\')", expr, ph), nil
	case "ew":
		ph := c.addArg("%" + escapeLike(val.strVal))
		if caseInsensitive {
			return fmt.Sprintf("(LOWER(%s) LIKE LOWER(%s) ESCAPE '\\')", expr, ph), nil
		}
		return fmt.Sprintf("(%s LIKE %s ESCAPE '\\')", expr, ph), nil
	default:
		return "", errInvalidFilter(fmt.Sprintf("unsupported string operator %q", op))
	}
}

func evalConstString(actual, op string, val compValue) (string, error) {
	if op == "pr" {
		if actual != "" {
			return "TRUE", nil
		}
		return "FALSE", nil
	}
	if val.kind == valNull {
		switch op {
		case "eq":
			return boolSQL(actual == ""), nil
		case "ne":
			return boolSQL(actual != ""), nil
		default:
			return "", errInvalidFilter(fmt.Sprintf("operator %q cannot be used with null", op))
		}
	}
	if val.kind != valString {
		return "", errInvalidFilter(fmt.Sprintf("operator %q requires a string value", op))
	}
	a := strings.ToLower(actual)
	b := strings.ToLower(val.strVal)
	switch op {
	case "eq":
		return boolSQL(a == b), nil
	case "ne":
		return boolSQL(a != b), nil
	case "co":
		return boolSQL(strings.Contains(a, b)), nil
	case "sw":
		return boolSQL(strings.HasPrefix(a, b)), nil
	case "ew":
		return boolSQL(strings.HasSuffix(a, b)), nil
	default:
		return "", errInvalidFilter(fmt.Sprintf("unsupported operator %q", op))
	}
}

func evalConstBool(actual bool, op string, val compValue) (string, error) {
	if op == "pr" {
		return "TRUE", nil
	}
	if op != "eq" && op != "ne" {
		return "", errInvalidFilter(fmt.Sprintf("operator %q is not valid for boolean attribute", op))
	}
	want, err := compValueAsBool(val)
	if err != nil {
		return "", err
	}
	if op == "eq" {
		return boolSQL(actual == want), nil
	}
	return boolSQL(actual != want), nil
}

func boolSQL(b bool) string {
	if b {
		return "TRUE"
	}
	return "FALSE"
}

func compValueAsBool(val compValue) (bool, error) {
	switch val.kind {
	case valBool:
		return val.boolVal, nil
	case valString:
		switch strings.ToLower(strings.TrimSpace(val.strVal)) {
		case "true":
			return true, nil
		case "false":
			return false, nil
		}
	}
	return false, errInvalidFilter("expected boolean value (true or false)")
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// ParseMemberPathFilter parses an RFC 7644 Group PATCH path targeting a single member
// such as `members[value eq "<uuid>"]` (case-insensitive attribute/operator names).
// Returns (memberID, true, nil) when matched, ("", false, nil) when path is not a
// bracketed members path, or a SCIM invalidPath error if the bracketed filter is malformed.
func ParseMemberPathFilter(path string) (string, bool, error) {
	trimmed := strings.TrimSpace(path)
	low := strings.ToLower(trimmed)
	low = strings.TrimPrefix(low, strings.ToLower(SchemaGroup)+":")
	if !strings.HasPrefix(low, "members[") {
		return "", false, nil
	}
	idx := strings.IndexByte(trimmed, '[')
	if idx < 0 || !strings.HasSuffix(trimmed, "]") {
		return "", false, errInvalidPath(fmt.Sprintf("malformed member path filter %q", path))
	}
	inner := strings.TrimSpace(trimmed[idx+1 : len(trimmed)-1])
	ast, err := parseFilterAST(inner)
	if err != nil {
		return "", false, errInvalidPath(fmt.Sprintf("invalid member path filter %q: %v", path, err))
	}
	expr, ok := ast.(*attrExprNode)
	if !ok || expr.valPath != nil || !strings.EqualFold(expr.attr, "value") || expr.op != "eq" || expr.value.kind != valString {
		return "", false, errInvalidPath(fmt.Sprintf("member path filter %q must have form members[value eq \"<id>\"]", path))
	}
	memberID := strings.TrimSpace(expr.value.strVal)
	if memberID == "" {
		return "", false, errInvalidPath("member path filter value must not be empty")
	}
	return memberID, true, nil
}

// parseBracketedAttrPath parses a User PATCH valuePath such as
// `emails[type eq "work"].value` or `photos[type eq "photo"].value`.
// Returns (baseAttr, filterNode, subAttr, isBracketed, err).
func parseBracketedAttrPath(path string) (string, filterNode, string, bool, error) {
	trimmed := strings.TrimSpace(path)
	idx := strings.IndexByte(trimmed, '[')
	if idx < 0 {
		return "", nil, "", false, nil
	}
	closeIdx := strings.LastIndexByte(trimmed, ']')
	if closeIdx <= idx {
		return "", nil, "", false, errInvalidPath(fmt.Sprintf("malformed path %q", path))
	}
	base := strings.TrimSpace(trimmed[:idx])
	if base == "" {
		return "", nil, "", false, errInvalidPath(fmt.Sprintf("missing attribute before '[' in path %q", path))
	}
	for _, r := range base {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' && r != ':' && r != '.' {
			return "", nil, "", false, errInvalidPath(fmt.Sprintf("invalid attribute %q in path", base))
		}
	}
	inner := strings.TrimSpace(trimmed[idx+1 : closeIdx])
	ast, err := parseFilterAST(inner)
	if err != nil {
		return "", nil, "", false, errInvalidPath(fmt.Sprintf("invalid path filter in %q: %v", path, err))
	}
	rest := strings.TrimSpace(trimmed[closeIdx+1:])
	subAttr := ""
	if rest != "" {
		if !strings.HasPrefix(rest, ".") || len(rest) == 1 {
			return "", nil, "", false, errInvalidPath(fmt.Sprintf("invalid sub-attribute in path %q", path))
		}
		subAttr = strings.TrimSpace(rest[1:])
	}
	return base, ast, subAttr, true, nil
}

// evalStaticValuePath evaluates a parsed valuePath filter against static key/value
// metadata (e.g. type="work", primary=true) to decide whether a PATCH targets Guild's
// primary email or photo slot.
func evalStaticValuePath(node filterNode, attrs map[string]any) (bool, error) {
	switch n := node.(type) {
	case *logicalNode:
		l, err := evalStaticValuePath(n.left, attrs)
		if err != nil {
			return false, err
		}
		r, err := evalStaticValuePath(n.right, attrs)
		if err != nil {
			return false, err
		}
		if n.op == "and" {
			return l && r, nil
		}
		return l || r, nil
	case *notNode:
		v, err := evalStaticValuePath(n.inner, attrs)
		if err != nil {
			return false, err
		}
		return !v, nil
	case *attrExprNode:
		key := strings.ToLower(strings.TrimSpace(n.attr))
		actual, ok := attrs[key]
		if !ok {
			if n.op == "ne" {
				return true, nil
			}
			return false, nil
		}
		switch v := actual.(type) {
		case string:
			res, err := evalConstString(v, n.op, n.value)
			if err != nil {
				return false, err
			}
			return res == "TRUE", nil
		case bool:
			res, err := evalConstBool(v, n.op, n.value)
			if err != nil {
				return false, err
			}
			return res == "TRUE", nil
		default:
			return false, nil
		}
	default:
		return false, errInvalidPath("invalid path filter")
	}
}
