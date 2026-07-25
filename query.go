package pstate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"reflect"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Query is a compiled deterministic predicate over an entry. Queries are safe
// for concurrent use.
type Query struct {
	source string
	root   expression
}

// ParseQuery compiles an expression. An empty expression matches every entry.
//
// Selectors are key, value, .field, value.field, and array/object paths such as
// .runs[0].status or value["odd key"]. Operators are ==, !=, <, <=, >, >=,
// ^= (prefix), $= (suffix), and *= (substring). Combine predicates with !, &&,
// ||, and parentheses. Literals use JSON syntax.
func ParseQuery(source string) (Query, error) {
	if strings.TrimSpace(source) == "" {
		return Query{source: source, root: boolExpr(true)}, nil
	}
	p := queryParser{source: source}
	root, err := p.parseOr()
	if err != nil {
		return Query{}, err
	}
	p.space()
	if p.pos != len(source) {
		return Query{}, p.fail("unexpected token")
	}
	return Query{source: source, root: root}, nil
}

// String returns the original expression.
func (q Query) String() string { return q.source }

// Match reports whether the entry satisfies q.
func (q Query) Match(key string, value Value) (bool, error) {
	if q.root == nil {
		return true, nil
	}
	decoded, err := value.interfaceValue()
	if err != nil {
		return false, fmt.Errorf("pstate: decode value for query: %w", err)
	}
	return q.root.eval(evalContext{key: key, value: decoded}), nil
}

type evalContext struct {
	key   string
	value any
}
type expression interface{ eval(evalContext) bool }
type boolExpr bool

func (e boolExpr) eval(evalContext) bool { return bool(e) }

type notExpr struct{ child expression }

func (e notExpr) eval(c evalContext) bool { return !e.child.eval(c) }

type andExpr struct{ left, right expression }

func (e andExpr) eval(c evalContext) bool { return e.left.eval(c) && e.right.eval(c) }

type orExpr struct{ left, right expression }

func (e orExpr) eval(c evalContext) bool { return e.left.eval(c) || e.right.eval(c) }

type pathPart struct {
	field *string
	index int
}
type selector struct {
	key  bool
	path []pathPart
}
type predicate struct {
	selector selector
	operator string
	literal  any
}

func (p predicate) eval(c evalContext) bool {
	actual, found := p.selector.resolve(c)
	if p.operator == "" {
		return found
	}
	if !found {
		return false
	}
	return compareJSON(actual, p.literal, p.operator)
}

func (s selector) resolve(c evalContext) (any, bool) {
	var current any
	if s.key {
		current = c.key
	} else {
		current = c.value
	}
	for _, part := range s.path {
		if part.field != nil {
			object, ok := current.(map[string]any)
			if !ok {
				return nil, false
			}
			current, ok = object[*part.field]
			if !ok {
				return nil, false
			}
		} else {
			array, ok := current.([]any)
			if !ok || part.index < 0 || part.index >= len(array) {
				return nil, false
			}
			current = array[part.index]
		}
	}
	return current, true
}

func compareJSON(a, b any, operator string) bool {
	if operator == "^=" || operator == "$=" || operator == "*=" {
		left, lok := a.(string)
		right, rok := b.(string)
		if !lok || !rok {
			return false
		}
		switch operator {
		case "^=":
			return strings.HasPrefix(left, right)
		case "$=":
			return strings.HasSuffix(left, right)
		default:
			return strings.Contains(left, right)
		}
	}
	comparison, comparable := orderedCompare(a, b)
	switch operator {
	case "==":
		return jsonEqual(a, b)
	case "!=":
		return !jsonEqual(a, b)
	case "<":
		return comparable && comparison < 0
	case "<=":
		return comparable && comparison <= 0
	case ">":
		return comparable && comparison > 0
	case ">=":
		return comparable && comparison >= 0
	default:
		return false
	}
}

func jsonEqual(a, b any) bool {
	an, aok := a.(json.Number)
	bn, bok := b.(json.Number)
	if aok || bok {
		if !aok || !bok {
			return false
		}
		ar, aok := new(big.Rat).SetString(an.String())
		br, bok := new(big.Rat).SetString(bn.String())
		return aok && bok && ar.Cmp(br) == 0
	}
	return reflect.DeepEqual(a, b)
}

func orderedCompare(a, b any) (int, bool) {
	if left, ok := a.(string); ok {
		right, ok := b.(string)
		if !ok {
			return 0, false
		}
		return strings.Compare(left, right), true
	}
	left, ok := a.(json.Number)
	if !ok {
		return 0, false
	}
	right, ok := b.(json.Number)
	if !ok {
		return 0, false
	}
	lr, lok := new(big.Rat).SetString(left.String())
	rr, rok := new(big.Rat).SetString(right.String())
	if !lok || !rok {
		return 0, false
	}
	return lr.Cmp(rr), true
}

type queryParser struct {
	source string
	pos    int
}

func (p *queryParser) parseOr() (expression, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for {
		if !p.consume("||") {
			return left, nil
		}
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		left = orExpr{left, right}
	}
}
func (p *queryParser) parseAnd() (expression, error) {
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for {
		if !p.consume("&&") {
			return left, nil
		}
		right, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		left = andExpr{left, right}
	}
}
func (p *queryParser) parseUnary() (expression, error) {
	p.space()
	if p.consume("!") {
		child, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return notExpr{child}, nil
	}
	if p.consume("(") {
		child, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		if !p.consume(")") {
			return nil, p.fail("expected )")
		}
		return child, nil
	}
	return p.parsePredicate()
}
func (p *queryParser) parsePredicate() (expression, error) {
	sel, err := p.parseSelector()
	if err != nil {
		return nil, err
	}
	p.space()
	op := ""
	for _, candidate := range []string{"==", "!=", "<=", ">=", "^=", "$=", "*=", "<", ">"} {
		if strings.HasPrefix(p.source[p.pos:], candidate) {
			op = candidate
			p.pos += len(candidate)
			break
		}
	}
	if op == "" {
		return predicate{selector: sel}, nil
	}
	literal, err := p.parseLiteral()
	if err != nil {
		return nil, err
	}
	return predicate{selector: sel, operator: op, literal: literal}, nil
}
func (p *queryParser) parseSelector() (selector, error) {
	p.space()
	var result selector
	switch {
	case p.word("key"):
		result.key = true
	case p.word("value"):
		result.key = false
	case p.pos < len(p.source) && p.source[p.pos] == '.':
		result.key = false
	default:
		return selector{}, p.fail("expected selector (key, value, or .field)")
	}
	for p.pos < len(p.source) {
		switch p.source[p.pos] {
		case '.':
			p.pos++
			name := p.identifier()
			if name == "" {
				return selector{}, p.fail("expected field name after .")
			}
			field := name
			result.path = append(result.path, pathPart{field: &field})
		case '[':
			p.pos++
			p.space()
			if p.pos < len(p.source) && p.source[p.pos] == '"' {
				value, consumed, err := decodeLiteral(p.source[p.pos:])
				if err != nil {
					return selector{}, p.fail("invalid quoted field")
				}
				field, ok := value.(string)
				if !ok {
					return selector{}, p.fail("field must be a string")
				}
				p.pos += consumed
				p.space()
				if !p.consume("]") {
					return selector{}, p.fail("expected ]")
				}
				result.path = append(result.path, pathPart{field: &field})
			} else {
				start := p.pos
				for p.pos < len(p.source) && p.source[p.pos] >= '0' && p.source[p.pos] <= '9' {
					p.pos++
				}
				if start == p.pos {
					return selector{}, p.fail("expected array index")
				}
				index, err := strconv.Atoi(p.source[start:p.pos])
				if err != nil {
					return selector{}, p.fail("invalid array index")
				}
				p.space()
				if !p.consume("]") {
					return selector{}, p.fail("expected ]")
				}
				result.path = append(result.path, pathPart{index: index})
			}
		default:
			return result, nil
		}
	}
	return result, nil
}
func (p *queryParser) parseLiteral() (any, error) {
	p.space()
	if p.pos == len(p.source) {
		return nil, p.fail("expected JSON literal")
	}
	value, consumed, err := decodeLiteral(p.source[p.pos:])
	if err != nil {
		return nil, p.fail("invalid JSON literal")
	}
	p.pos += consumed
	return value, nil
}
func decodeLiteral(source string) (any, int, error) {
	decoder := json.NewDecoder(bytes.NewBufferString(source))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, 0, err
	}
	return value, int(decoder.InputOffset()), nil
}
func (p *queryParser) word(word string) bool {
	if !strings.HasPrefix(p.source[p.pos:], word) {
		return false
	}
	end := p.pos + len(word)
	if end < len(p.source) {
		r, _ := utf8.DecodeRuneInString(p.source[end:])
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			return false
		}
	}
	p.pos = end
	return true
}
func (p *queryParser) identifier() string {
	start := p.pos
	for p.pos < len(p.source) {
		r, size := utf8.DecodeRuneInString(p.source[p.pos:])
		if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-') {
			break
		}
		p.pos += size
	}
	return p.source[start:p.pos]
}
func (p *queryParser) consume(token string) bool {
	p.space()
	if strings.HasPrefix(p.source[p.pos:], token) {
		p.pos += len(token)
		return true
	}
	return false
}
func (p *queryParser) space() {
	for p.pos < len(p.source) {
		r, size := utf8.DecodeRuneInString(p.source[p.pos:])
		if !unicode.IsSpace(r) {
			return
		}
		p.pos += size
	}
}
func (p *queryParser) fail(message string) error {
	return fmt.Errorf("pstate: query at byte %d: %s", p.pos+1, message)
}
