package machines

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// DecisionKind is the static policy outcome for a shell command.
type DecisionKind string

const (
	DecisionAllow  DecisionKind = "allow"
	DecisionPrompt DecisionKind = "prompt"
	DecisionDeny   DecisionKind = "deny"
)

var decisionRank = map[DecisionKind]int{
	DecisionAllow:  0,
	DecisionPrompt: 1,
	DecisionDeny:   2,
}

// ExecPolicyDecision is the verdict returned by EvaluateCommand.
type ExecPolicyDecision struct {
	Kind   DecisionKind
	Reason string
}

// PatternToken matches either a single exact argv token or one of several alternatives.
type PatternToken struct {
	Single string
	Alts   []string
}

func (t PatternToken) matches(actual string) bool {
	if len(t.Alts) > 0 {
		for _, a := range t.Alts {
			if a == actual {
				return true
			}
		}
		return false
	}
	return t.Single == actual
}

// PrefixRuleSpec describes one parsed prefix_rule entry.
type PrefixRuleSpec struct {
	First         string
	Rest          []PatternToken
	Decision      DecisionKind
	Justification string
}

// RuleMatchExample holds match/not_match self-test examples declared on a prefix_rule.
type RuleMatchExample struct {
	Rules      []PrefixRuleSpec
	Matches    [][]string
	NotMatches [][]string
}

// RulesParseError reports a syntax or semantic error in a rules file.
type RulesParseError struct {
	Line    int
	Message string
}

func (e *RulesParseError) Error() string {
	return fmt.Sprintf("line %d: %s", e.Line, e.Message)
}

// ExecPolicy evaluates commands against a set of static prefix rules.
type ExecPolicy struct {
	rulesByProgram map[string][]PrefixRuleSpec
}

// NewEmptyExecPolicy returns a policy with no rules (all commands prompt).
func NewEmptyExecPolicy() *ExecPolicy {
	return &ExecPolicy{rulesByProgram: make(map[string][]PrefixRuleSpec)}
}

// NewExecPolicyFromSpecs builds an ExecPolicy from parsed rule specs.
func NewExecPolicyFromSpecs(specs []PrefixRuleSpec) *ExecPolicy {
	m := make(map[string][]PrefixRuleSpec, len(specs))
	for _, s := range specs {
		m[s.First] = append(m[s.First], s)
	}
	return &ExecPolicy{rulesByProgram: m}
}

// LoadExecPolicy loads base rules from rulesPath and merges an optional sibling
// exec_policy_local.rules file. Missing or invalid base rules return an error;
// a broken local layer degrades to base-only with a warning.
func LoadExecPolicy(rulesPath string, logger *slog.Logger) (*ExecPolicy, error) {
	if logger == nil {
		logger = slog.Default()
	}
	baseBytes, err := os.ReadFile(rulesPath)
	if err != nil {
		return nil, fmt.Errorf("read exec policy rules %s: %w", rulesPath, err)
	}
	baseSpecs, baseVals, err := ParseRulesFile(string(baseBytes))
	if err != nil {
		return nil, fmt.Errorf("parse exec policy rules %s: %w", rulesPath, err)
	}
	rules := append([]PrefixRuleSpec(nil), baseSpecs...)
	validations := append([]RuleMatchExample(nil), baseVals...)

	localPath := filepath.Join(filepath.Dir(rulesPath), "exec_policy_local.rules")
	if localBytes, readErr := os.ReadFile(localPath); readErr == nil {
		localSpecs, localVals, parseErr := ParseRulesFile(string(localBytes))
		if parseErr != nil {
			logger.Warn("local exec policy rules failed to parse; using base rules only", "path", localPath, "err", parseErr)
		} else {
			rules = append(rules, localSpecs...)
			validations = append(validations, localVals...)
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return nil, fmt.Errorf("read local exec policy rules %s: %w", localPath, readErr)
	}

	if err := validateExamples(validations, rulesPath); err != nil {
		return nil, err
	}
	return NewExecPolicyFromSpecs(rules), nil
}

// ParseRulesFile parses a Starlark-subset rules source into PrefixRuleSpecs.
func ParseRulesFile(src string) ([]PrefixRuleSpec, []RuleMatchExample, error) {
	calls, err := scanCalls(src)
	if err != nil {
		return nil, nil, err
	}
	var rules []PrefixRuleSpec
	var validations []RuleMatchExample
	for _, call := range calls {
		switch call.name {
		case "prefix_rule":
			kwargs, err := parseKeywordArgs(call.args, call.line)
			if err != nil {
				return nil, nil, err
			}
			patRaw, ok := kwargs["pattern"]
			if !ok {
				return nil, nil, &RulesParseError{Line: call.line, Message: "missing pattern"}
			}
			tokens, err := parsePatternList(patRaw, call.line)
			if err != nil {
				return nil, nil, err
			}
			decision, err := parseDecision(kwargs["decision"], kwargsHas(kwargs, "decision"), call.line)
			if err != nil {
				return nil, nil, err
			}
			var justification string
			if jRaw, ok := kwargs["justification"]; ok {
				j, err := unquoteStarlark(jRaw, call.line)
				if err != nil {
					return nil, nil, err
				}
				if strings.TrimSpace(j) == "" {
					return nil, nil, &RulesParseError{Line: call.line, Message: "justification cannot be empty"}
				}
				justification = j
			}
			head := tokens[0]
			rest := tokens[1:]
			var heads []string
			if len(head.Alts) > 0 {
				heads = head.Alts
			} else {
				heads = []string{head.Single}
			}
			specs := make([]PrefixRuleSpec, 0, len(heads))
			for _, h := range heads {
				specs = append(specs, PrefixRuleSpec{
					First:         h,
					Rest:          rest,
					Decision:      decision,
					Justification: justification,
				})
			}
			rules = append(rules, specs...)

			matchRaw, hasMatch := kwargs["match"]
			notMatchRaw, hasNotMatch := kwargs["not_match"]
			if hasMatch || hasNotMatch {
				var matches, notMatches [][]string
				if hasMatch {
					matches, err = parseExampleLists(matchRaw, call.line)
					if err != nil {
						return nil, nil, err
					}
				}
				if hasNotMatch {
					notMatches, err = parseExampleLists(notMatchRaw, call.line)
					if err != nil {
						return nil, nil, err
					}
				}
				validations = append(validations, RuleMatchExample{
					Rules:      specs,
					Matches:    matches,
					NotMatches: notMatches,
				})
			}
		case "network_rule", "host_executable":
			continue
		default:
			return nil, nil, &RulesParseError{Line: call.line, Message: "unknown policy builtin " + call.name}
		}
	}
	return rules, validations, nil
}

func kwargsHas(m map[string]string, k string) bool {
	_, ok := m[k]
	return ok
}

type rawCall struct {
	line int
	name string
	args string
}

func scanCalls(src string) ([]rawCall, error) {
	var calls []rawCall
	i := 0
	line := 1
	n := len(src)
	for i < n {
		c := src[i]
		if c == '\n' {
			line++
			i++
			continue
		}
		if c == '#' {
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' {
			i++
			continue
		}
		if !isIdentStart(c) {
			return nil, &RulesParseError{Line: line, Message: fmt.Sprintf("unexpected character %q", c)}
		}
		startLine := line
		j := i
		for j < n && isIdentPart(src[j]) {
			j++
		}
		name := src[i:j]
		k := j
		for k < n && (src[k] == ' ' || src[k] == '\t' || src[k] == '\r' || src[k] == '\n') {
			if src[k] == '\n' {
				line++
			}
			k++
		}
		if k >= n || src[k] != '(' {
			return nil, &RulesParseError{Line: line, Message: "expected ( after " + name}
		}
		depth := 0
		var inStr byte
		closed := -1
		for p := k; p < n; p++ {
			ch := src[p]
			if ch == '\n' {
				line++
			}
			if inStr != 0 {
				if ch == '\\' {
					p++
					if p < n && src[p] == '\n' {
						line++
					}
				} else if ch == inStr {
					inStr = 0
				}
				continue
			}
			if ch == '"' || ch == '\'' {
				inStr = ch
			} else if ch == '(' {
				depth++
			} else if ch == ')' {
				depth--
				if depth == 0 {
					closed = p
					break
				}
			}
		}
		if closed == -1 {
			return nil, &RulesParseError{Line: startLine, Message: "unterminated call " + name}
		}
		calls = append(calls, rawCall{line: startLine, name: name, args: src[k+1 : closed]})
		i = closed + 1
	}
	return calls, nil
}

func isIdentStart(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

func splitTopLevelArgs(text string) []string {
	var out []string
	depth := 0
	var inStr byte
	var cur strings.Builder
	for i := 0; i < len(text); i++ {
		ch := text[i]
		if inStr != 0 {
			cur.WriteByte(ch)
			if ch == '\\' && i+1 < len(text) {
				i++
				cur.WriteByte(text[i])
			} else if ch == inStr {
				inStr = 0
			}
			continue
		}
		switch ch {
		case '"', '\'':
			inStr = ch
			cur.WriteByte(ch)
		case '[', '(':
			depth++
			cur.WriteByte(ch)
		case ']', ')':
			depth--
			cur.WriteByte(ch)
		case ',':
			if depth == 0 {
				out = append(out, cur.String())
				cur.Reset()
			} else {
				cur.WriteByte(ch)
			}
		default:
			cur.WriteByte(ch)
		}
	}
	if strings.TrimSpace(cur.String()) != "" {
		out = append(out, cur.String())
	}
	return out
}

func indexOfTopLevelEq(text string) int {
	depth := 0
	var inStr byte
	for i := 0; i < len(text); i++ {
		ch := text[i]
		if inStr != 0 {
			if ch == '\\' {
				i++
			} else if ch == inStr {
				inStr = 0
			}
			continue
		}
		switch ch {
		case '"', '\'':
			inStr = ch
		case '[', '(':
			depth++
		case ']', ')':
			depth--
		case '=':
			if depth == 0 && (i+1 >= len(text) || text[i+1] != '=') {
				return i
			}
		}
	}
	return -1
}

func parseKeywordArgs(args string, line int) (map[string]string, error) {
	out := make(map[string]string)
	for _, part := range splitTopLevelArgs(args) {
		eq := indexOfTopLevelEq(part)
		if eq == -1 {
			return nil, &RulesParseError{Line: line, Message: "positional arguments are not supported: " + strings.TrimSpace(part)}
		}
		name := strings.TrimSpace(part[:eq])
		out[name] = strings.TrimSpace(part[eq+1:])
	}
	return out, nil
}

func unquoteStarlark(raw string, line int) (string, error) {
	s := strings.TrimSpace(raw)
	if len(s) < 2 || (s[0] != '"' && s[0] != '\'') || s[len(s)-1] != s[0] {
		return "", &RulesParseError{Line: line, Message: "expected a quoted string, got " + s}
	}
	body := s[1 : len(s)-1]
	var out strings.Builder
	for i := 0; i < len(body); i++ {
		if body[i] == '\\' && i+1 < len(body) {
			i++
			switch body[i] {
			case 'n':
				out.WriteByte('\n')
			case 't':
				out.WriteByte('\t')
			case 'r':
				out.WriteByte('\r')
			case '\\', '"', '\'':
				out.WriteByte(body[i])
			default:
				out.WriteByte(body[i])
			}
			continue
		}
		out.WriteByte(body[i])
	}
	return out.String(), nil
}

func parsePatternElement(raw string, line int) (PatternToken, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "[") {
		if !strings.HasSuffix(s, "]") {
			return PatternToken{}, &RulesParseError{Line: line, Message: "unterminated alternatives list"}
		}
		parts := splitTopLevelArgs(s[1 : len(s)-1])
		if len(parts) == 0 {
			return PatternToken{}, &RulesParseError{Line: line, Message: "pattern alternatives cannot be empty"}
		}
		alts := make([]string, 0, len(parts))
		for _, p := range parts {
			u, err := unquoteStarlark(p, line)
			if err != nil {
				return PatternToken{}, err
			}
			alts = append(alts, u)
		}
		return PatternToken{Alts: alts}, nil
	}
	u, err := unquoteStarlark(s, line)
	if err != nil {
		return PatternToken{}, err
	}
	return PatternToken{Single: u}, nil
}

func parsePatternList(raw string, line int) ([]PatternToken, error) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "[") || !strings.HasSuffix(s, "]") {
		return nil, &RulesParseError{Line: line, Message: "pattern must be a list"}
	}
	parts := splitTopLevelArgs(s[1 : len(s)-1])
	if len(parts) == 0 {
		return nil, &RulesParseError{Line: line, Message: "pattern cannot be empty"}
	}
	out := make([]PatternToken, 0, len(parts))
	for _, p := range parts {
		tok, err := parsePatternElement(p, line)
		if err != nil {
			return nil, err
		}
		out = append(out, tok)
	}
	return out, nil
}

func parseDecision(raw string, present bool, line int) (DecisionKind, error) {
	if !present {
		return DecisionAllow, nil
	}
	s, err := unquoteStarlark(raw, line)
	if err != nil {
		return "", err
	}
	switch s {
	case "allow":
		return DecisionAllow, nil
	case "prompt":
		return DecisionPrompt, nil
	case "forbidden":
		return DecisionDeny, nil
	default:
		return "", &RulesParseError{Line: line, Message: "invalid decision " + s}
	}
}

func parseExampleLists(raw string, line int) ([][]string, error) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "[") || !strings.HasSuffix(s, "]") {
		return nil, &RulesParseError{Line: line, Message: "match examples must be a list"}
	}
	parts := splitTopLevelArgs(s[1 : len(s)-1])
	out := make([][]string, 0, len(parts))
	for _, ex := range parts {
		t := strings.TrimSpace(ex)
		if !strings.HasPrefix(t, "[") || !strings.HasSuffix(t, "]") {
			return nil, &RulesParseError{Line: line, Message: "an example must be an argv list"}
		}
		items := splitTopLevelArgs(t[1 : len(t)-1])
		argv := make([]string, 0, len(items))
		for _, item := range items {
			u, err := unquoteStarlark(item, line)
			if err != nil {
				return nil, err
			}
			argv = append(argv, u)
		}
		out = append(out, argv)
	}
	return out, nil
}

func validateExamples(validations []RuleMatchExample, source string) error {
	for _, v := range validations {
		scoped := NewExecPolicyFromSpecs(v.Rules)
		for _, ex := range v.Matches {
			_, matched := scoped.checkMultiple([][]string{ex}, DecisionPrompt)
			ok := false
			for _, m := range matched {
				if m.Decision != DecisionPrompt {
					ok = true
					break
				}
			}
			if !ok {
				return fmt.Errorf("%s: rule match example did not match: %s", source, strings.Join(ex, " "))
			}
		}
		for _, ex := range v.NotMatches {
			_, matched := scoped.checkMultiple([][]string{ex}, DecisionPrompt)
			for _, m := range matched {
				if m.Decision != DecisionPrompt {
					return fmt.Errorf("%s: rule not_match example matched: %s", source, strings.Join(ex, " "))
				}
			}
		}
	}
	return nil
}

type ruleMatch struct {
	First         string
	Decision      DecisionKind
	Justification string
}

func patternMatches(rule PrefixRuleSpec, cmd []string) bool {
	patLen := len(rule.Rest) + 1
	if len(cmd) < patLen || cmd[0] != rule.First {
		return false
	}
	for i := 1; i < patLen; i++ {
		if !rule.Rest[i-1].matches(cmd[i]) {
			return false
		}
	}
	return true
}

func (p *ExecPolicy) checkMultiple(commands [][]string, heuristic DecisionKind) (DecisionKind, []ruleMatch) {
	var matched []ruleMatch
	for _, cmd := range commands {
		var hits []ruleMatch
		if len(cmd) > 0 {
			for _, rule := range p.rulesByProgram[cmd[0]] {
				if patternMatches(rule, cmd) {
					hits = append(hits, ruleMatch{
						First:         rule.First,
						Decision:      rule.Decision,
						Justification: rule.Justification,
					})
				}
			}
		}
		if len(hits) > 0 {
			matched = append(matched, hits...)
		} else {
			first := ""
			if len(cmd) > 0 {
				first = cmd[0]
			}
			matched = append(matched, ruleMatch{First: first, Decision: heuristic})
		}
	}
	best := DecisionAllow
	for _, m := range matched {
		if decisionRank[m.Decision] > decisionRank[best] {
			best = m.Decision
		}
	}
	return best, matched
}

// ShlexSplit performs POSIX shlex-style tokenization. Unterminated quotes or
// trailing backslashes return ok=false so the caller prompts.
func ShlexSplit(line string) ([]string, bool) {
	var tokens []string
	var cur strings.Builder
	sawAny := false
	i := 0
	for i < len(line) {
		c := line[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			if sawAny {
				tokens = append(tokens, cur.String())
				cur.Reset()
				sawAny = false
			}
			i++
			continue
		}
		sawAny = true
		if c == '\'' {
			closed := false
			i++
			for i < len(line) {
				if line[i] == '\'' {
					closed = true
					i++
					break
				}
				cur.WriteByte(line[i])
				i++
			}
			if !closed {
				return nil, false
			}
			continue
		}
		if c == '"' {
			closed := false
			i++
			for i < len(line) {
				ch := line[i]
				if ch == '"' {
					closed = true
					i++
					break
				}
				if ch == '\\' {
					if i+1 < len(line) {
						next := line[i+1]
						i += 2
						switch next {
						case '$', '`', '"', '\\':
							cur.WriteByte(next)
						case '\n':
							// line continuation
						default:
							cur.WriteByte('\\')
							cur.WriteByte(next)
						}
					} else {
						cur.WriteByte('\\')
						i++
					}
					continue
				}
				cur.WriteByte(ch)
				i++
			}
			if !closed {
				return nil, false
			}
			continue
		}
		if c == '\\' {
			if i+1 >= len(line) {
				return nil, false
			}
			cur.WriteByte(line[i+1])
			i += 2
			continue
		}
		cur.WriteByte(c)
		i++
	}
	if sawAny {
		tokens = append(tokens, cur.String())
	}
	return tokens, true
}

func splitGluedOperators(tokens []string) []string {
	var out []string
	for _, token := range tokens {
		var cur strings.Builder
		i := 0
		for i < len(token) {
			c := token[i]
			var sep string
			switch {
			case c == '&' && i+1 < len(token) && token[i+1] == '&':
				sep = "&&"
				i += 2
			case c == '|' && i+1 < len(token) && token[i+1] == '|':
				sep = "||"
				i += 2
			case c == '&':
				sep = "&"
				i++
			case c == ';':
				sep = ";"
				i++
			case c == '|':
				sep = "|"
				i++
			default:
				cur.WriteByte(c)
				i++
				continue
			}
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
			out = append(out, sep)
		}
		if cur.Len() > 0 {
			out = append(out, cur.String())
		}
	}
	return out
}

func isControlOperator(tok string) bool {
	switch tok {
	case "&&", "||", ";", "|", "&":
		return true
	default:
		return false
	}
}

func splitSegments(tokens []string) ([][]string, bool) {
	var segments [][]string
	var cur []string
	sawOperator := false
	for _, tok := range tokens {
		if isControlOperator(tok) {
			sawOperator = true
			if len(cur) > 0 {
				segments = append(segments, cur)
				cur = nil
			}
			continue
		}
		cur = append(cur, tok)
	}
	if len(cur) > 0 {
		segments = append(segments, cur)
	}
	return segments, sawOperator
}

func tokenCarriesShellMeta(tok string) bool {
	return strings.Contains(tok, "`") ||
		strings.Contains(tok, "$(") ||
		strings.Contains(tok, ">") ||
		strings.Contains(tok, "<") ||
		strings.Contains(tok, ";") ||
		strings.Contains(tok, "|") ||
		strings.Contains(tok, "&")
}

func readonlyCommandHasEffects(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	switch argv[0] {
	case "hostname":
		return len(argv) > 1
	case "date":
		for _, arg := range argv[1:] {
			if strings.HasPrefix(arg, "--s") {
				return true
			}
			if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.Contains(arg[1:], "s") {
				return true
			}
			if !strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "+") {
				return true
			}
		}
		return false
	case "git":
		if len(argv) < 2 {
			return false
		}
		if argv[1] == "diff" || argv[1] == "log" || argv[1] == "show" {
			for _, arg := range argv[2:] {
				if strings.HasPrefix(arg, "--output") || arg == "--ext-diff" || arg == "--textconv" {
					return true
				}
			}
			return false
		}
		if argv[1] == "remote" {
			idx := -1
			for i, arg := range argv[2:] {
				if arg == "-v" || arg == "--verbose" {
					idx = i
					break
				}
			}
			if idx == -1 {
				return false
			}
			for _, arg := range argv[2+idx+1:] {
				if arg == "--" || !strings.HasPrefix(arg, "-") {
					return true
				}
			}
		}
		return false
	default:
		return false
	}
}

func (p *ExecPolicy) evaluateLine(line string) ExecPolicyDecision {
	tokens, ok := ShlexSplit(line)
	if !ok {
		return ExecPolicyDecision{Kind: DecisionPrompt}
	}
	split := splitGluedOperators(tokens)
	segments, sawOperator := splitSegments(split)
	if len(segments) == 0 {
		return ExecPolicyDecision{Kind: DecisionPrompt}
	}
	decision, matched := p.checkMultiple(segments, DecisionPrompt)
	if decision == DecisionDeny {
		for _, m := range matched {
			if m.Decision == DecisionDeny && m.Justification != "" {
				return ExecPolicyDecision{Kind: DecisionDeny, Reason: m.Justification}
			}
		}
		return ExecPolicyDecision{Kind: DecisionDeny, Reason: "denied by exec policy"}
	}
	// Compound shell commands never bypass the approval gate via static allow.
	// A POSIX token split cannot prove that PowerShell grouping, script
	// blocks, interpolation or escapes are literal. Check the original input
	// before accepting a static allow, preserving explicit denials above.
	if sawOperator || len(segments) > 1 || strings.ContainsAny(line, "(){}$`\r") {
		return ExecPolicyDecision{Kind: DecisionPrompt}
	}
	if decision == DecisionAllow {
		for _, seg := range segments {
			if readonlyCommandHasEffects(seg) {
				return ExecPolicyDecision{Kind: DecisionPrompt}
			}
		}
		for _, t := range split {
			if !isControlOperator(t) && tokenCarriesShellMeta(t) {
				return ExecPolicyDecision{Kind: DecisionPrompt}
			}
		}
	}
	return ExecPolicyDecision{Kind: decision}
}

// EvaluateCommand evaluates one shell command string against the static policy.
// Multi-line and compound commands never statically allow: forbidden segments
// always deny, and any multi-segment or multi-line command falls back to prompt.
func (p *ExecPolicy) EvaluateCommand(command string) ExecPolicyDecision {
	if p == nil {
		return ExecPolicyDecision{Kind: DecisionPrompt}
	}
	nonEmptyLines := 0
	allAllow := true
	var denyReason string
	for _, line := range strings.Split(command, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		nonEmptyLines++
		verdict := p.evaluateLine(line)
		if verdict.Kind == DecisionAllow {
			continue
		}
		allAllow = false
		if verdict.Kind == DecisionDeny && denyReason == "" {
			denyReason = verdict.Reason
		}
	}
	if nonEmptyLines == 0 {
		return ExecPolicyDecision{Kind: DecisionPrompt}
	}
	if denyReason != "" {
		return ExecPolicyDecision{Kind: DecisionDeny, Reason: denyReason}
	}
	if nonEmptyLines > 1 {
		return ExecPolicyDecision{Kind: DecisionPrompt}
	}
	if allAllow {
		return ExecPolicyDecision{Kind: DecisionAllow}
	}
	return ExecPolicyDecision{Kind: DecisionPrompt}
}
