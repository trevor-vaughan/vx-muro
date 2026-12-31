// Package collect answers exported-resource collection (<<| |>>) from an
// in-memory index, in the one query form the openvoxdb-termini resource
// terminus builds (puppet/lib/puppet/indirector/resource/puppetdb.rb).
package collect

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

// Query is a parsed collection query: exported resources of Type, not from
// ExcludeHost (the collecting host), matching Filter (nil when absent).
type Query struct {
	Type, ExcludeHost string
	Filter            Expr
}

// Expr is a collection filter expression.
type Expr interface {
	// Match reports whether r satisfies the expression.
	Match(r wire.Resource) bool
	// eval is Match with r's parameters already in canonical JSON. A nil
	// params means not precomputed: parameters are canonicalised on demand.
	eval(r wire.Resource, params map[string]string) bool
	// appendCanon appends the expression's canonical JSON form to dst.
	appendCanon(dst []byte) []byte
	// mayMatch is false only when no row whose tags all lie in s can match.
	// It must never be false for a set holding a matching row's tags: a
	// block or chunk it rejects is skipped without evaluating its rows.
	mayMatch(s tagSet) bool
}

// FilterString is e's canonical JSON form, for recording; "" for nil.
func FilterString(e Expr) string {
	if e == nil {
		return ""
	}
	return string(e.appendCanon(nil))
}

// ParseFilter parses a filter recorded with FilterString back into an
// expression; "" gives nil (no filter). It accepts exactly the filter forms
// Parse accepts.
func ParseFilter(s string) (Expr, error) {
	if s == "" {
		return nil, nil
	}
	v, err := decodeOne([]byte(s), "collection filter")
	if err != nil {
		return nil, err
	}
	return parseExpr(v)
}

// decodeOne decodes exactly one JSON value, keeping numbers as json.Number.
func decodeOne(raw []byte, what string) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("%s is not JSON: %w", what, wire.ClipError(err))
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s has trailing data after the JSON value", what)
	}
	return v, nil
}

type tagExpr struct{ value, json string }

func (e tagExpr) Match(r wire.Resource) bool { return e.eval(r, nil) }
func (e tagExpr) eval(r wire.Resource, _ map[string]string) bool {
	return slices.Contains(r.Tags, e.value)
}
func (e tagExpr) appendCanon(dst []byte) []byte {
	return append(append(append(dst, `["=","tag",`...), e.json...), ']')
}

func (e tagExpr) mayMatch(s tagSet) bool { return s.has(e.value) }

type titleExpr struct{ value, json string }

func (e titleExpr) Match(r wire.Resource) bool { return e.eval(r, nil) }
func (e titleExpr) eval(r wire.Resource, _ map[string]string) bool {
	return r.Title == e.value
}
func (e titleExpr) appendCanon(dst []byte) []byte {
	return append(append(append(dst, `["=","title",`...), e.json...), ']')
}

func (titleExpr) mayMatch(tagSet) bool { return true }

// paramExpr is exact canonical-JSON equality of one parameter's value, as
// OpenVoxDB compares db-serialize(value). A missing parameter never matches.
type paramExpr struct{ name, nameJSON, value string }

func (e paramExpr) Match(r wire.Resource) bool { return e.eval(r, nil) }
func (e paramExpr) eval(r wire.Resource, params map[string]string) bool {
	if params != nil {
		c, ok := params[e.name]
		return ok && c == e.value
	}
	c, ok := r.Parameters.Get(e.name)
	return ok && string(c) == e.value
}
func (e paramExpr) appendCanon(dst []byte) []byte {
	dst = append(append(dst, `["=",["parameter",`...), e.nameJSON...)
	return append(append(append(dst, `],`...), e.value...), ']')
}

func (paramExpr) mayMatch(tagSet) bool { return true }

type notExpr struct{ x Expr }

func (e notExpr) Match(r wire.Resource) bool { return e.eval(r, nil) }
func (e notExpr) eval(r wire.Resource, params map[string]string) bool {
	return !e.x.eval(r, params)
}
func (e notExpr) appendCanon(dst []byte) []byte {
	return append(e.x.appendCanon(append(dst, `["not",`...)), ']')
}

// mayMatch is true: a row lacking a tag matches its negation, so a tag set
// cannot rule a negation out.
func (notExpr) mayMatch(tagSet) bool { return true }

// joinExpr is "and" or "or" over two or more operands. The terminus builds
// binary joins, but nests them, and a flat n-ary form is equally valid.
type joinExpr struct {
	op string
	xs []Expr
}

func (e joinExpr) Match(r wire.Resource) bool { return e.eval(r, nil) }
func (e joinExpr) eval(r wire.Resource, params map[string]string) bool {
	for _, x := range e.xs {
		if x.eval(r, params) != (e.op == "and") {
			return e.op == "or"
		}
	}
	return e.op == "and"
}
func (e joinExpr) appendCanon(dst []byte) []byte {
	dst = append(append(append(dst, `["`...), e.op...), '"')
	for _, x := range e.xs {
		dst = x.appendCanon(append(dst, ','))
	}
	return append(dst, ']')
}

// mayMatch is every operand's for and, any operand's for or.
func (e joinExpr) mayMatch(s tagSet) bool {
	for _, x := range e.xs {
		if x.mayMatch(s) != (e.op == "and") {
			return e.op == "or"
		}
	}
	return e.op == "and"
}

// Parse accepts exactly
//
//	["and", ["=","type",T], ["=","exported",true], ["not",["=","certname",H]], FILTER?]
//
// where FILTER is built from ["=","tag",s], ["=","title",s],
// ["=",["parameter",name],v], ["not",X], and ["and"|"or",X,Y,...]. Any other
// form is an error quoting the offending fragment.
//
// FILTER may nest as deeply as encoding/json reads (10,000 levels): Puppet
// nests a chain of "or" once for each term. So whatever walks an expression
// must not copy the text below it at each level.
func Parse(raw []byte) (Query, error) {
	v, err := decodeOne(raw, "collection query")
	if err != nil {
		return Query{}, err
	}
	top, ok := v.([]any)
	if !ok || len(top) < 4 || len(top) > 5 || top[0] != "and" {
		return Query{}, fmt.Errorf(`unsupported collection query %s: want ["and",["=","type",T],["=","exported",true],["not",["=","certname",H]],FILTER?]`, quote(v))
	}
	var q Query
	if q.Type, err = stringClause(top[1], "type"); err != nil {
		return Query{}, err
	}
	if c, ok := top[2].([]any); !ok || len(c) != 3 || c[0] != "=" || c[1] != "exported" || c[2] != true {
		return Query{}, fmt.Errorf(`unsupported collection clause %s: want ["=","exported",true]`, quote(top[2]))
	}
	n, ok := top[3].([]any)
	if !ok || len(n) != 2 || n[0] != "not" {
		return Query{}, fmt.Errorf(`unsupported collection clause %s: want ["not",["=","certname",HOST]]`, quote(top[3]))
	}
	if q.ExcludeHost, err = stringClause(n[1], "certname"); err != nil {
		return Query{}, err
	}
	if len(top) == 5 {
		if q.Filter, err = parseExpr(top[4]); err != nil {
			return Query{}, err
		}
	}
	return q, nil
}

// stringClause parses ["=",field,S] with S a non-empty string.
func stringClause(v any, field string) (string, error) {
	if c, ok := v.([]any); ok && len(c) == 3 && c[0] == "=" && c[1] == field {
		if s, ok := c[2].(string); ok && s != "" {
			return s, nil
		}
	}
	return "", fmt.Errorf(`unsupported collection clause %s: want ["=",%q,NON-EMPTY-STRING]`, quote(v), field)
}

func parseExpr(v any) (Expr, error) {
	bad := func() (Expr, error) {
		return nil, fmt.Errorf("unsupported collection filter %s", quote(v))
	}
	a, ok := v.([]any)
	if !ok || len(a) == 0 {
		return bad()
	}
	switch a[0] {
	case "=":
		if len(a) != 3 {
			return bad()
		}
		valueJSON, err := wire.Canonical(a[2])
		if err != nil {
			return bad()
		}
		if p, ok := a[1].([]any); ok {
			if len(p) != 2 || p[0] != "parameter" {
				return bad()
			}
			name, isStr := p[1].(string)
			if !isStr {
				return bad()
			}
			nameJSON, err := wire.Canonical(name)
			if err != nil {
				return bad()
			}
			return paramExpr{name: name, nameJSON: string(nameJSON), value: string(valueJSON)}, nil
		}
		s, isStr := a[2].(string)
		if !isStr {
			return bad()
		}
		switch a[1] {
		case "tag":
			// Tags are lower case; OpenVoxDB lower-cases the queried tag
			// (query_eng/engine.clj), so tag equality ignores case.
			s = strings.ToLower(s)
			if valueJSON, err = wire.Canonical(s); err != nil {
				return bad()
			}
			return tagExpr{value: s, json: string(valueJSON)}, nil
		case "title":
			return titleExpr{value: s, json: string(valueJSON)}, nil
		}
		return bad()
	case "not":
		if len(a) != 2 {
			return bad()
		}
		x, err := parseExpr(a[1])
		if err != nil {
			return nil, err
		}
		return notExpr{x}, nil
	case "and", "or":
		if len(a) < 3 {
			return bad()
		}
		j := joinExpr{op: a[0].(string), xs: make([]Expr, 0, len(a)-1)}
		for _, operand := range a[1:] {
			x, err := parseExpr(operand)
			if err != nil {
				return nil, err
			}
			j.xs = append(j.xs, x)
		}
		return j, nil
	}
	return bad()
}

// quote renders a decoded query fragment for an error message.
func quote(v any) string {
	b, err := wire.Canonical(v)
	if err != nil {
		return wire.Clip(fmt.Sprintf("%v", v))
	}
	return wire.Clip(string(b))
}
