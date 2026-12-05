package ci

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// EvalContext supplies all GitHub Actions expression contexts and job status state.
type EvalContext struct {
	Data      map[string]any
	WorkDir   string
	JobStatus string // "success", "failure", "cancelled"
	Cancelled bool
}

// EvalString interpolates every `${{ ... }}` expression inside s.
func EvalString(s string, ctx *EvalContext) (string, error) {
	if !strings.Contains(s, "${{") {
		return s, nil
	}
	var out strings.Builder
	i := 0
	for i < len(s) {
		start := strings.Index(s[i:], "${{")
		if start < 0 {
			out.WriteString(s[i:])
			break
		}
		out.WriteString(s[i : i+start])
		exprStart := i + start + 3
		end := findExprEnd(s, exprStart)
		if end < 0 {
			out.WriteString(s[i+start:])
			break
		}
		exprSrc := strings.TrimSpace(s[exprStart:end])
		val, err := EvalExpr(exprSrc, ctx)
		if err != nil {
			return "", fmt.Errorf("eval %q: %w", exprSrc, err)
		}
		out.WriteString(toString(val))
		i = end + 2
	}
	return out.String(), nil
}

// EvalCondition evaluates a GitHub Actions `if:` condition.
func EvalCondition(cond string, ctx *EvalContext) (bool, error) {
	trimmed := strings.TrimSpace(cond)
	if trimmed == "" {
		return ctx.JobStatus != "failure" && !ctx.Cancelled, nil
	}
	if strings.HasPrefix(trimmed, "${{") && strings.HasSuffix(trimmed, "}}") {
		trimmed = strings.TrimSpace(trimmed[3 : len(trimmed)-2])
	}
	lower := strings.ToLower(trimmed)
	hasStatusFn := strings.Contains(lower, "always(") ||
		strings.Contains(lower, "failure(") ||
		strings.Contains(lower, "cancelled(") ||
		strings.Contains(lower, "success(")
	if !hasStatusFn && (ctx.JobStatus == "failure" || ctx.Cancelled) {
		return false, nil
	}
	val, err := EvalExpr(trimmed, ctx)
	if err != nil {
		return false, err
	}
	return isTruthy(val), nil
}

// EvalExpr parses and evaluates a single GitHub Actions expression.
func EvalExpr(src string, ctx *EvalContext) (any, error) {
	if ctx == nil {
		ctx = &EvalContext{Data: map[string]any{}, JobStatus: "success"}
	}
	tokens, err := tokenize(src)
	if err != nil {
		return nil, err
	}
	p := &exprParser{tokens: tokens, ctx: ctx}
	val, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if p.peek().kind != tokEOF {
		return nil, fmt.Errorf("unexpected token %q", p.peek().text)
	}
	return val, nil
}

func findExprEnd(s string, from int) int {
	inStr := false
	for i := from; i < len(s)-1; i++ {
		if s[i] == '\'' {
			if inStr && i+1 < len(s) && s[i+1] == '\'' {
				i++
				continue
			}
			inStr = !inStr
			continue
		}
		if !inStr && s[i] == '}' && s[i+1] == '}' {
			return i
		}
	}
	return -1
}

type tokKind int

const (
	tokEOF tokKind = iota
	tokIdent
	tokString
	tokNumber
	tokLParen
	tokRParen
	tokLBracket
	tokRBracket
	tokDot
	tokComma
	tokStar
	tokBang
	tokAnd
	tokOr
	tokEq
	tokNeq
	tokLt
	tokLte
	tokGt
	tokGte
)

type token struct {
	kind tokKind
	text string
}

func tokenize(src string) ([]token, error) {
	var out []token
	i := 0
	for i < len(src) {
		ch := src[i]
		if unicode.IsSpace(rune(ch)) {
			i++
			continue
		}
		switch ch {
		case '(':
			out = append(out, token{tokLParen, "("})
			i++
		case ')':
			out = append(out, token{tokRParen, ")"})
			i++
		case '[':
			out = append(out, token{tokLBracket, "["})
			i++
		case ']':
			out = append(out, token{tokRBracket, "]"})
			i++
		case '.':
			out = append(out, token{tokDot, "."})
			i++
		case ',':
			out = append(out, token{tokComma, ","})
			i++
		case '*':
			out = append(out, token{tokStar, "*"})
			i++
		case '!':
			if i+1 < len(src) && src[i+1] == '=' {
				out = append(out, token{tokNeq, "!="})
				i += 2
			} else {
				out = append(out, token{tokBang, "!"})
				i++
			}
		case '=':
			if i+1 < len(src) && src[i+1] == '=' {
				out = append(out, token{tokEq, "=="})
				i += 2
			} else {
				return nil, fmt.Errorf("unexpected '=' at pos %d", i)
			}
		case '&':
			if i+1 < len(src) && src[i+1] == '&' {
				out = append(out, token{tokAnd, "&&"})
				i += 2
			} else {
				return nil, fmt.Errorf("unexpected '&' at pos %d", i)
			}
		case '|':
			if i+1 < len(src) && src[i+1] == '|' {
				out = append(out, token{tokOr, "||"})
				i += 2
			} else {
				return nil, fmt.Errorf("unexpected '|' at pos %d", i)
			}
		case '<':
			if i+1 < len(src) && src[i+1] == '=' {
				out = append(out, token{tokLte, "<="})
				i += 2
			} else {
				out = append(out, token{tokLt, "<"})
				i++
			}
		case '>':
			if i+1 < len(src) && src[i+1] == '=' {
				out = append(out, token{tokGte, ">="})
				i += 2
			} else {
				out = append(out, token{tokGt, ">"})
				i++
			}
		case '\'':
			i++
			var sb strings.Builder
			closed := false
			for i < len(src) {
				if src[i] == '\'' {
					if i+1 < len(src) && src[i+1] == '\'' {
						sb.WriteByte('\'')
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				sb.WriteByte(src[i])
				i++
			}
			if !closed {
				return nil, fmt.Errorf("unterminated string literal")
			}
			out = append(out, token{tokString, sb.String()})
		default:
			if unicode.IsDigit(rune(ch)) || (ch == '-' && i+1 < len(src) && unicode.IsDigit(rune(src[i+1]))) {
				start := i
				if ch == '-' {
					i++
				}
				for i < len(src) && (unicode.IsDigit(rune(src[i])) || src[i] == '.' || src[i] == 'x' || src[i] == 'X' || (src[i] >= 'a' && src[i] <= 'f') || (src[i] >= 'A' && src[i] <= 'F')) {
					i++
				}
				out = append(out, token{tokNumber, src[start:i]})
			} else if isIdentStart(ch) {
				start := i
				for i < len(src) && isIdentPart(src[i]) {
					i++
				}
				out = append(out, token{tokIdent, src[start:i]})
			} else {
				return nil, fmt.Errorf("unexpected char %q at pos %d", ch, i)
			}
		}
	}
	out = append(out, token{kind: tokEOF})
	return out, nil
}

func isIdentStart(b byte) bool { return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' }
func isIdentPart(b byte) bool  { return isIdentStart(b) || (b >= '0' && b <= '9') || b == '-' }

type exprParser struct {
	tokens []token
	pos    int
	ctx    *EvalContext
}

func (p *exprParser) peek() token {
	if p.pos >= len(p.tokens) {
		return token{kind: tokEOF}
	}
	return p.tokens[p.pos]
}

func (p *exprParser) next() token {
	t := p.peek()
	if p.pos < len(p.tokens) {
		p.pos++
	}
	return t
}

func (p *exprParser) parseOr() (any, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == tokOr {
		p.next()
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		if isTruthy(left) {
			continue
		}
		left = right
	}
	return left, nil
}

func (p *exprParser) parseAnd() (any, error) {
	left, err := p.parseEquality()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == tokAnd {
		p.next()
		right, err := p.parseEquality()
		if err != nil {
			return nil, err
		}
		if !isTruthy(left) {
			continue
		}
		left = right
	}
	return left, nil
}

func (p *exprParser) parseEquality() (any, error) {
	left, err := p.parseRelational()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == tokEq || p.peek().kind == tokNeq {
		op := p.next().kind
		right, err := p.parseRelational()
		if err != nil {
			return nil, err
		}
		eq := valuesEqual(left, right)
		if op == tokNeq {
			eq = !eq
		}
		left = eq
	}
	return left, nil
}

func (p *exprParser) parseRelational() (any, error) {
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == tokLt || p.peek().kind == tokLte || p.peek().kind == tokGt || p.peek().kind == tokGte {
		op := p.next().kind
		right, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		cmp := compareValues(left, right)
		switch op {
		case tokLt:
			left = cmp < 0
		case tokLte:
			left = cmp <= 0
		case tokGt:
			left = cmp > 0
		case tokGte:
			left = cmp >= 0
		}
	}
	return left, nil
}

func (p *exprParser) parseUnary() (any, error) {
	if p.peek().kind == tokBang {
		p.next()
		val, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return !isTruthy(val), nil
	}
	return p.parsePostfix()
}

func (p *exprParser) parsePostfix() (any, error) {
	val, err := p.parsePrimary()
	if err != nil {
		return nil, err
	}
	for {
		switch p.peek().kind {
		case tokDot:
			p.next()
			if p.peek().kind == tokStar {
				p.next()
				val = derefWildcard(val)
			} else if p.peek().kind == tokIdent {
				val = derefField(val, p.next().text)
			} else {
				return nil, fmt.Errorf("expected property name after '.'")
			}
		case tokLBracket:
			p.next()
			idxVal, err := p.parseOr()
			if err != nil {
				return nil, err
			}
			if p.peek().kind != tokRBracket {
				return nil, fmt.Errorf("expected ']'")
			}
			p.next()
			val = derefIndex(val, idxVal)
		default:
			return val, nil
		}
	}
}

func (p *exprParser) parsePrimary() (any, error) {
	t := p.peek()
	switch t.kind {
	case tokLParen:
		p.next()
		val, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		if p.peek().kind != tokRParen {
			return nil, fmt.Errorf("expected ')'")
		}
		p.next()
		return val, nil
	case tokString:
		p.next()
		return t.text, nil
	case tokNumber:
		p.next()
		if strings.HasPrefix(t.text, "0x") || strings.HasPrefix(t.text, "0X") {
			n, err := strconv.ParseInt(t.text[2:], 16, 64)
			if err != nil {
				return nil, err
			}
			return float64(n), nil
		}
		return strconv.ParseFloat(t.text, 64)
	case tokIdent:
		p.next()
		lower := strings.ToLower(t.text)
		if p.peek().kind == tokLParen {
			p.next()
			var args []any
			if p.peek().kind != tokRParen {
				for {
					arg, err := p.parseOr()
					if err != nil {
						return nil, err
					}
					args = append(args, arg)
					if p.peek().kind == tokComma {
						p.next()
						continue
					}
					break
				}
			}
			if p.peek().kind != tokRParen {
				return nil, fmt.Errorf("expected ')' after arguments to %s", t.text)
			}
			p.next()
			return p.callBuiltin(lower, args)
		}
		switch lower {
		case "true":
			return true, nil
		case "false":
			return false, nil
		case "null":
			return nil, nil
		default:
			return lookupCaseInsensitive(p.ctx.Data, t.text), nil
		}
	default:
		return nil, fmt.Errorf("unexpected token %q", t.text)
	}
}

func (p *exprParser) callBuiltin(name string, args []any) (any, error) {
	switch name {
	case "always":
		return true, nil
	case "success":
		return p.ctx.JobStatus != "failure" && !p.ctx.Cancelled, nil
	case "failure":
		return p.ctx.JobStatus == "failure" && !p.ctx.Cancelled, nil
	case "cancelled":
		return p.ctx.Cancelled || p.ctx.JobStatus == "cancelled", nil
	case "contains":
		if len(args) != 2 {
			return false, fmt.Errorf("contains expects 2 arguments")
		}
		if arr, ok := args[0].([]any); ok {
			for _, item := range arr {
				if valuesEqual(item, args[1]) {
					return true, nil
				}
			}
			return false, nil
		}
		if arr, ok := args[0].([]string); ok {
			needle := strings.ToLower(toString(args[1]))
			for _, item := range arr {
				if strings.ToLower(item) == needle {
					return true, nil
				}
			}
			return false, nil
		}
		return strings.Contains(strings.ToLower(toString(args[0])), strings.ToLower(toString(args[1]))), nil
	case "startswith":
		if len(args) != 2 {
			return false, fmt.Errorf("startsWith expects 2 arguments")
		}
		return strings.HasPrefix(strings.ToLower(toString(args[0])), strings.ToLower(toString(args[1]))), nil
	case "endswith":
		if len(args) != 2 {
			return false, fmt.Errorf("endsWith expects 2 arguments")
		}
		return strings.HasSuffix(strings.ToLower(toString(args[0])), strings.ToLower(toString(args[1]))), nil
	case "format":
		if len(args) < 1 {
			return "", fmt.Errorf("format expects at least 1 argument")
		}
		tpl := toString(args[0])
		for i, a := range args[1:] {
			tpl = strings.ReplaceAll(tpl, fmt.Sprintf("{%d}", i), toString(a))
		}
		tpl = strings.ReplaceAll(tpl, "{{", "{")
		tpl = strings.ReplaceAll(tpl, "}}", "}")
		return tpl, nil
	case "join":
		if len(args) < 1 {
			return "", nil
		}
		sep := ","
		if len(args) >= 2 {
			sep = toString(args[1])
		}
		switch arr := args[0].(type) {
		case []any:
			parts := make([]string, len(arr))
			for i, v := range arr {
				parts[i] = toString(v)
			}
			return strings.Join(parts, sep), nil
		case []string:
			return strings.Join(arr, sep), nil
		default:
			return toString(args[0]), nil
		}
	case "tojson":
		if len(args) < 1 {
			return "null", nil
		}
		b, err := json.MarshalIndent(args[0], "", "  ")
		if err != nil {
			return "", err
		}
		return string(b), nil
	case "fromjson":
		if len(args) < 1 {
			return nil, nil
		}
		var out any
		if err := json.Unmarshal([]byte(toString(args[0])), &out); err != nil {
			return nil, err
		}
		return out, nil
	case "hashfiles":
		patterns := make([]string, 0, len(args))
		for _, a := range args {
			patterns = append(patterns, toString(a))
		}
		return computeHashFiles(p.ctx.WorkDir, patterns), nil
	default:
		return nil, fmt.Errorf("unknown function %q", name)
	}
}

func computeHashFiles(workDir string, patterns []string) string {
	if workDir == "" {
		workDir = "."
	}
	seen := map[string]struct{}{}
	var matched []string
	for _, pat := range patterns {
		if strings.HasPrefix(pat, "!") {
			continue
		}
		if strings.Contains(pat, "**") {
			suffix := strings.TrimPrefix(strings.TrimPrefix(pat, "**/"), "**")
			_ = filepath.Walk(workDir, func(path string, info os.FileInfo, err error) error {
				if err != nil || info == nil || info.IsDir() {
					return nil
				}
				rel, err := filepath.Rel(workDir, path)
				if err != nil {
					return nil
				}
				if globMatch(pat, rel) || (suffix != "" && (filepath.Base(rel) == suffix || strings.HasSuffix(rel, suffix))) {
					if _, ok := seen[path]; !ok {
						seen[path] = struct{}{}
						matched = append(matched, path)
					}
				}
				return nil
			})
			continue
		}
		glob := pat
		if !filepath.IsAbs(glob) {
			glob = filepath.Join(workDir, pat)
		}
		hits, _ := filepath.Glob(glob)
		for _, h := range hits {
			info, err := os.Stat(h)
			if err != nil || info.IsDir() {
				continue
			}
			if _, ok := seen[h]; !ok {
				seen[h] = struct{}{}
				matched = append(matched, h)
			}
		}
	}
	if len(matched) == 0 {
		return ""
	}
	sort.Strings(matched)
	outer := sha256.New()
	for _, file := range matched {
		f, err := os.Open(file)
		if err != nil {
			continue
		}
		fh := sha256.New()
		_, _ = io.Copy(fh, f)
		_ = f.Close()
		outer.Write(fh.Sum(nil))
	}
	return hex.EncodeToString(outer.Sum(nil))
}

func derefField(v any, field string) any {
	switch t := v.(type) {
	case map[string]any:
		return lookupCaseInsensitive(t, field)
	case map[string]string:
		for k, val := range t {
			if strings.EqualFold(k, field) {
				return val
			}
		}
		return nil
	case []any:
		var res []any
		for _, item := range t {
			res = append(res, derefField(item, field))
		}
		return res
	default:
		return nil
	}
}

func derefWildcard(v any) any {
	switch t := v.(type) {
	case []any:
		return t
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make([]any, 0, len(keys))
		for _, k := range keys {
			out = append(out, t[k])
		}
		return out
	default:
		return nil
	}
}

func derefIndex(v, idx any) any {
	switch t := v.(type) {
	case map[string]any:
		return lookupCaseInsensitive(t, toString(idx))
	case map[string]string:
		key := toString(idx)
		for k, val := range t {
			if strings.EqualFold(k, key) {
				return val
			}
		}
		return nil
	case []any:
		n := int(toNumber(idx))
		if n >= 0 && n < len(t) {
			return t[n]
		}
		return nil
	case []string:
		n := int(toNumber(idx))
		if n >= 0 && n < len(t) {
			return t[n]
		}
		return nil
	default:
		return nil
	}
}

func lookupCaseInsensitive(m map[string]any, key string) any {
	if m == nil {
		return nil
	}
	if v, ok := m[key]; ok {
		return v
	}
	for k, v := range m {
		if strings.EqualFold(k, key) {
			return v
		}
	}
	return nil
}

func isTruthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case float64:
		return t != 0 && !math.IsNaN(t)
	case int:
		return t != 0
	case int64:
		return t != 0
	default:
		return true
	}
}

func toString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		if t {
			return "true"
		}
		return "false"
	case float64:
		if t == math.Trunc(t) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	default:
		b, err := json.Marshal(t)
		if err != nil {
			return fmt.Sprint(t)
		}
		return string(b)
	}
}

func toNumber(v any) float64 {
	switch t := v.(type) {
	case nil:
		return 0
	case bool:
		if t {
			return 1
		}
		return 0
	case float64:
		return t
	case int:
		return float64(t)
	case int64:
		return float64(t)
	case string:
		if strings.TrimSpace(t) == "" {
			return 0
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		if err != nil {
			return math.NaN()
		}
		return f
	default:
		return math.NaN()
	}
}

func valuesEqual(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	sa, aStr := a.(string)
	sb, bStr := b.(string)
	if aStr && bStr {
		return strings.EqualFold(sa, sb)
	}
	if _, aNum := a.(float64); aNum {
		return toNumber(a) == toNumber(b)
	}
	if _, bNum := b.(float64); bNum {
		return toNumber(a) == toNumber(b)
	}
	if ba, ok := a.(bool); ok {
		if bb, ok := b.(bool); ok {
			return ba == bb
		}
		return toNumber(ba) == toNumber(b)
	}
	return strings.EqualFold(toString(a), toString(b))
}

func compareValues(a, b any) int {
	na, nb := toNumber(a), toNumber(b)
	if !math.IsNaN(na) && !math.IsNaN(nb) {
		if na < nb {
			return -1
		}
		if na > nb {
			return 1
		}
		return 0
	}
	sa, sb := strings.ToLower(toString(a)), strings.ToLower(toString(b))
	if sa < sb {
		return -1
	}
	if sa > sb {
		return 1
	}
	return 0
}
