package wire

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// The catalog decoder reads the document once, token by token
// (encoding/json/jsontext), straight into what it validates: no generic
// map of the whole document is built, only each resource's parameters,
// which are generic values by nature and are kept as canonical text
// (Params). It accepts what encoding/json with
// UseNumber accepts (invalid UTF-8 replaced by U+FFFD, the last of
// duplicate names kept, numbers kept as their literal text) and checks the
// document in the same order as a decode-then-validate pass would, so a
// document is refused with the same message whichever field is wrong
// first. Syntax errors carry the "invalid JSON" prefix.

// MaxCatalogOverhead is the most memory the items of one catalog may take
// beyond their text: a parameter or tag of a few bytes takes ten times that
// or more once decoded and prepared. Each item is charged what it was
// measured to take at most; text is bounded by max_request_bytes. A catalog of
// 50,000 resources, each with an edge, five tags and five parameters, is
// charged under a third of it.
const MaxCatalogOverhead = 256 << 20

// What an item of a catalog is charged beyond its text, decoded and prepared
// for the store (measured: docs/maintainer/architecture.md, "Bounded
// expansion"). A member is one of any object in a resource's parameters.
const (
	resourceOverhead = 480
	edgeOverhead     = 384
	tagOverhead      = 64
	memberOverhead   = 96
)

var errCatalogTooLarge = fmt.Errorf("too large: its resources, edges, tags and parameters take more than %d bytes besides their text", MaxCatalogOverhead)

// minGrow is the least a full resources or edges slice grows by.
const minGrow = 16

// maxPooledRaw is the largest capacity, in elements, of a raw slice kept for
// reuse; a larger one (a huge catalog) is dropped so it does not stay pinned.
const maxPooledRaw = 1 << 16

// maxFreeRaw is the largest capacity, in elements, of a raw slice kept on a
// rawPool's free list.
const maxFreeRaw = 1 << 13

// A rawPool keeps the backing arrays of the transient resource and edge
// slices between catalogs. Under load the GC empties a sync.Pool between most
// decodes (19% hits in a 1,000-host load), so slices of up to maxFreeRaw
// elements go first to a free list the GC does not clear, holding at most
// GOMAXPROCS of them. That pins up to GOMAXPROCS x maxFreeRaw x element size
// for good: 24 cores is 19 MB of Resource (96 B) plus 16 MB of Edge
// (80 B). Larger slices, up to maxPooledRaw, and the overflow go to the
// sync.Pool. On a miss, hint (the length of the last catalog) lets the slice
// be allocated once instead of regrown by doubling; one large catalog (up to
// maxPooledRaw elements) makes concurrent misses over-allocate to its size
// until the next catalog replaces the hint.
type rawPool[T any] struct {
	mu   sync.Mutex
	free [][]T     // each emptied, of capacity at most maxFreeRaw
	pool sync.Pool // holds *[]T
	hint atomic.Int64
}

var (
	rawResources rawPool[Resource]
	rawEdges     rawPool[Edge]
)

// take returns an empty slice: a free-list or pooled one if any, else one
// sized by the last catalog.
func (p *rawPool[T]) take() []T {
	p.mu.Lock()
	if n := len(p.free); n > 0 {
		s := p.free[n-1]
		p.free[n-1] = nil
		p.free = p.free[:n-1]
		p.mu.Unlock()
		return s
	}
	p.mu.Unlock()
	if s, ok := p.pool.Get().(*[]T); ok {
		return (*s)[:0]
	}
	return make([]T, 0, p.hint.Load())
}

// give clears s, so nothing from its catalog stays reachable, and keeps it
// unless it is oversized.
func (p *rawPool[T]) give(s []T) {
	if cap(s) == 0 || cap(s) > maxPooledRaw {
		return
	}
	p.hint.Store(int64(len(s)))
	clear(s)
	s = s[:0]
	if cap(s) <= maxFreeRaw {
		p.mu.Lock()
		if len(p.free) < runtime.GOMAXPROCS(0) {
			p.free = append(p.free, s)
			p.mu.Unlock()
			return
		}
		p.mu.Unlock()
	}
	p.pool.Put(&s)
}

// jfield is one JSON value as the decoder kept it: its kind (0 when the key
// was absent) and, for strings and numbers, its text; for booleans, kind
// 't' or 'f'.
type jfield struct {
	kind jsontext.Kind
	text string
}

func (f jfield) present() bool { return f.kind != 0 }

// strList is a JSON value that should be an array of strings.
type strList struct {
	kind    jsontext.Kind // 0 when absent
	strs    []string      // only if asked for (strings); valid until its next call
	allStrs bool
}

// unknownName is the first, in sorted order, of the names read that a closed
// object does not allow.
type unknownName struct {
	name  string
	found bool
}

func (u *unknownName) add(name []byte) {
	if !u.found || string(name) < u.name {
		u.name, u.found = string(name), true
	}
}

type rawResource struct {
	object                       bool
	unknown                      unknownName
	typ, title, kind, file, line jfield
	exported                     jfield
	aliases, tags                strList
	paramsKind                   jsontext.Kind
	params                       Params
}

type rawRef struct {
	object     bool
	unknown    unknownName
	typ, title jfield
	keyPresent bool
}

type rawEdge struct {
	object         bool
	unknown        unknownName
	source, target rawRef
	relationship   jfield
}

// errSyntax is the "invalid JSON" refusal of a jsontext error. It keeps only
// the text, which jsontext bounds: the error itself holds the names of all
// that encloses it.
func errSyntax(err error) error {
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return fmt.Errorf("invalid JSON: %v", err)
}

// catalogDecoder holds the token reader for one document.
type catalogDecoder struct {
	dec     *jsontext.Decoder
	scratch *[]byte       // unquoted member name being read; reused
	params  *paramBuilder // scratch for the parameters being read
	tags    *[]string     // scratch for the array of strings being read
	// left is what may still be charged of MaxCatalogOverhead, and
	// maxNesting how deep a parameter value may nest; nil and 0 are no limit.
	left       *int64
	maxNesting int
}

func newCatalogDecoder(dec *jsontext.Decoder) catalogDecoder {
	return catalogDecoder{dec: dec, scratch: new([]byte), params: new(paramBuilder), tags: new([]string)}
}

// charge counts an item of a catalog against MaxCatalogOverhead.
func (d catalogDecoder) charge(overhead int64) error {
	if d.left == nil {
		return nil
	}
	if *d.left -= overhead; *d.left < 0 {
		return errCatalogTooLarge
	}
	return nil
}

func newJSONDecoder(r io.Reader) *jsontext.Decoder {
	return jsontext.NewDecoder(r, jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))
}

// DecodeCatalog decodes and validates a replace_catalog v9 body. The top-level
// key set is closed: what the terminus sends plus the optional "inputs".
func DecodeCatalog(r io.Reader) (Catalog, error) {
	c, err := decodeCatalog(newJSONDecoder(r))
	if err != nil {
		return Catalog{}, fmt.Errorf("catalog: %w", err)
	}
	return c, nil
}

func decodeCatalog(dec *jsontext.Decoder) (Catalog, error) {
	d := newCatalogDecoder(dec)
	left := int64(MaxCatalogOverhead)
	d.left, d.maxNesting = &left, MaxNesting
	var c Catalog
	if err := d.document(); err != nil {
		return c, err
	}
	var (
		unknown                                          unknownName
		certname, version, environment, producerTS, prod jfield
		txUUID, catUUID, codeID, jobID                   jfield
		resKind, edgeKind                                jsontext.Kind
		resources                                        = rawResources.take()
		edges                                            = rawEdges.take()
		resErr, edgeErr                                  error // of the element after the last of resources, edges
	)
	defer func() {
		rawResources.give(resources)
		rawEdges.give(edges)
	}()
	err := d.object(func(name []byte) error {
		var err error
		switch string(name) {
		case "certname":
			certname, err = d.scalar()
		case "version":
			version, err = d.scalar()
		case "environment":
			environment, err = d.scalar()
		case "producer_timestamp":
			producerTS, err = d.scalar()
		case "producer":
			prod, err = d.scalar()
		case "transaction_uuid":
			txUUID, err = d.scalar()
		case "catalog_uuid":
			catUUID, err = d.scalar()
		case "code_id":
			codeID, err = d.scalar()
		case "job_id":
			jobID, err = d.scalar()
		case "inputs":
			_, err = d.scalar()
		case "resources":
			clear(resources) // a repeated key: the last wins
			resKind, resources, resErr = d.dec.PeekKind(), resources[:0], nil
			if resKind == '[' {
				err = d.array(func() error {
					if resErr != nil { // refused: only the syntax still matters
						return d.skip()
					}
					if err := d.charge(resourceOverhead); err != nil {
						return err
					}
					raw, err := d.resource()
					if err != nil {
						return err
					}
					r, err := raw.resource()
					if err != nil {
						resErr = fmt.Errorf("resources[%d]: %w", len(resources), err)
						return nil
					}
					if len(resources) == cap(resources) {
						resources = slices.Grow(resources, max(len(resources), minGrow)) // double: append's 1.25x regrowth discards several copies
					}
					resources = append(resources, r)
					return nil
				})
			} else {
				_, err = d.scalar()
			}
		case "edges":
			clear(edges)
			edgeKind, edges, edgeErr = d.dec.PeekKind(), edges[:0], nil
			if edgeKind == '[' {
				err = d.array(func() error {
					if edgeErr != nil {
						return d.skip()
					}
					if err := d.charge(edgeOverhead); err != nil {
						return err
					}
					raw, err := d.edge()
					if err != nil {
						return err
					}
					e, err := raw.edge()
					if err != nil {
						edgeErr = fmt.Errorf("edges[%d]: %w", len(edges), err)
						return nil
					}
					if len(edges) == cap(edges) {
						edges = slices.Grow(edges, max(len(edges), minGrow))
					}
					edges = append(edges, e)
					return nil
				})
			} else {
				_, err = d.scalar()
			}
		default:
			unknown.add(name)
			_, err = d.scalar()
		}
		return err
	})
	if err != nil {
		return c, err
	}
	if err := d.end(); err != nil {
		return c, err
	}

	if err := unknownKey(unknown); err != nil {
		return c, err
	}
	if c.Certname, err = nonEmptyField(certname, "certname"); err != nil {
		return c, err
	}
	if c.Version, err = reqField(version, "version"); err != nil {
		return c, err
	}
	if c.Environment, err = reqField(environment, "environment"); err != nil {
		return c, err
	}
	if c.ProducerTimestamp, err = timeField(producerTS, "producer_timestamp"); err != nil {
		return c, err
	}
	if c.Producer, err = optField(prod, "producer"); err != nil {
		return c, err
	}
	for _, o := range []struct {
		f   jfield
		key string
		dst *string
	}{{txUUID, "transaction_uuid", &c.TransactionUUID}, {catUUID, "catalog_uuid", &c.CatalogUUID},
		{codeID, "code_id", &c.CodeID}, {jobID, "job_id", &c.JobID}} {
		if *o.dst, err = optField(o.f, o.key); err != nil {
			return c, err
		}
	}

	if resKind != '[' {
		return c, errors.New(`"resources" must be an array`)
	}
	seen := make(map[Ref]bool, len(resources))
	for _, res := range resources {
		if seen[res.Ref()] {
			return c, fmt.Errorf("duplicate resource %s", Clip(res.Ref().String()))
		}
		seen[res.Ref()] = true
	}
	if resErr != nil {
		return c, resErr
	}
	c.Resources = append(make([]Resource, 0, len(resources)), resources...)

	if edgeKind != '[' {
		return c, errors.New(`"edges" must be an array`)
	}
	for i, e := range edges {
		for _, ref := range []Ref{e.Source, e.Target} {
			if !seen[ref] {
				return c, fmt.Errorf("edges[%d]: refers to absent resource %s", i, Clip(ref.String()))
			}
		}
	}
	if edgeErr != nil {
		return c, edgeErr
	}
	c.Edges = append(make([]Edge, 0, len(edges)), edges...)
	return c, nil
}

// document checks that the document is an object, positioned at its start. If
// not, it is read for a syntax error or trailing data, reported first.
func (d catalogDecoder) document() error {
	if d.dec.PeekKind() == '{' {
		return nil
	}
	if err := d.skip(); err != nil {
		return err
	}
	if err := d.end(); err != nil {
		return err
	}
	return errors.New("document must be a JSON object")
}

// end checks that the document is followed by nothing but whitespace.
func (d catalogDecoder) end() error {
	if _, err := d.dec.ReadToken(); !errors.Is(err, io.EOF) {
		return errors.New("invalid JSON: trailing data after document")
	}
	return nil
}

// memberName reads an object member name and returns it unquoted, in a
// buffer that the next call overwrites. Converting it with string(name)
// copies it; a switch or map lookup on string(name) does not allocate.
func (d catalogDecoder) memberName() ([]byte, error) {
	raw, err := d.dec.ReadValue() // valid only until the next read: unquote it now
	if err != nil {
		return nil, errSyntax(err)
	}
	// ReadValue has checked the syntax, so the only error AppendUnquote can
	// report is invalid UTF-8, which the decoder accepts (replaced by U+FFFD).
	*d.scratch, _ = jsontext.AppendUnquote((*d.scratch)[:0], raw)
	return *d.scratch, nil
}

// object reads an object, calling member for each name with the decoder
// positioned at its value; member must read the value. The name is valid
// only until member returns.
func (d catalogDecoder) object(member func(name []byte) error) error {
	if _, err := d.dec.ReadToken(); err != nil {
		return errSyntax(err)
	}
	for d.dec.PeekKind() != '}' {
		name, err := d.memberName()
		if err != nil {
			return err
		}
		if err := member(name); err != nil {
			return err
		}
	}
	if _, err := d.dec.ReadToken(); err != nil {
		return errSyntax(err)
	}
	return nil
}

// array reads an array, calling elem with the decoder positioned at each
// element; elem must read it.
func (d catalogDecoder) array(elem func() error) error {
	if _, err := d.dec.ReadToken(); err != nil {
		return errSyntax(err)
	}
	for d.dec.PeekKind() != ']' {
		if err := elem(); err != nil {
			return err
		}
	}
	if _, err := d.dec.ReadToken(); err != nil {
		return errSyntax(err)
	}
	return nil
}

// scalar reads any value, keeping the text of a string or number and the
// kind of everything else.
func (d catalogDecoder) scalar() (jfield, error) {
	switch k := d.dec.PeekKind(); k {
	case '{', '[':
		if err := d.dec.SkipValue(); err != nil { // unlike ReadValue, holds one token at a time
			return jfield{}, errSyntax(err)
		}
		return jfield{kind: k}, nil
	default:
		tok, err := d.dec.ReadToken()
		if err != nil {
			return jfield{}, errSyntax(err)
		}
		f := jfield{kind: tok.Kind()}
		if f.kind == '"' || f.kind == '0' {
			f.text = tok.String()
		}
		return f, nil
	}
}

// strings reads a value that should be an array of strings, keeping them if
// keep is set, each charged as a tag.
func (d catalogDecoder) strings(keep bool) (strList, error) {
	l := strList{kind: d.dec.PeekKind()}
	if l.kind != '[' {
		_, err := d.scalar()
		return l, err
	}
	l.allStrs = true
	*d.tags = (*d.tags)[:0]
	err := d.array(func() error {
		if !keep || !l.allStrs {
			l.allStrs = l.allStrs && d.dec.PeekKind() == '"'
			return d.skip()
		}
		f, err := d.scalar()
		if err != nil {
			return err
		}
		if f.kind != '"' {
			l.allStrs = false
			return nil
		}
		*d.tags = append(*d.tags, f.text)
		return d.charge(tagOverhead)
	})
	l.strs = *d.tags
	return l, err
}

// skip reads any value, keeping nothing.
func (d catalogDecoder) skip() error {
	if err := d.dec.SkipValue(); err != nil {
		return errSyntax(err)
	}
	return nil
}

func (d catalogDecoder) resource() (rawResource, error) {
	var r rawResource
	if d.dec.PeekKind() != '{' {
		_, err := d.scalar()
		return r, err
	}
	r.object = true
	err := d.object(func(name []byte) error {
		var err error
		switch string(name) {
		case "type":
			r.typ, err = d.scalar()
		case "title":
			r.title, err = d.scalar()
		case "kind":
			r.kind, err = d.scalar()
		case "file":
			r.file, err = d.scalar()
		case "line":
			r.line, err = d.scalar()
		case "exported":
			r.exported, err = d.scalar()
		case "aliases":
			r.aliases, err = d.strings(false)
		case "tags":
			r.tags, err = d.strings(true)
		case "parameters":
			r.paramsKind, r.params = d.dec.PeekKind(), Params{}
			if r.paramsKind == '{' {
				r.params, err = d.parameters()
			} else {
				_, err = d.scalar()
			}
		default:
			r.unknown.add(name)
			_, err = d.scalar()
		}
		return err
	})
	return r, err
}

func (d catalogDecoder) ref() (rawRef, error) {
	r := rawRef{keyPresent: true}
	if d.dec.PeekKind() != '{' {
		_, err := d.scalar()
		return r, err
	}
	r.object = true
	err := d.object(func(name []byte) error {
		var err error
		switch string(name) {
		case "type":
			r.typ, err = d.scalar()
		case "title":
			r.title, err = d.scalar()
		default:
			r.unknown.add(name)
			_, err = d.scalar()
		}
		return err
	})
	return r, err
}

func (d catalogDecoder) edge() (rawEdge, error) {
	var e rawEdge
	if d.dec.PeekKind() != '{' {
		_, err := d.scalar()
		return e, err
	}
	e.object = true
	err := d.object(func(name []byte) error {
		var err error
		switch string(name) {
		case "source":
			e.source, err = d.ref()
		case "target":
			e.target, err = d.ref()
		case "relationship":
			e.relationship, err = d.scalar()
		default:
			e.unknown.add(name)
			_, err = d.scalar()
		}
		return err
	})
	return e, err
}

// parameters reads an object as the Params of a resource.
func (d catalogDecoder) parameters() (Params, error) {
	d.params.reset()
	if err := d.members(0); err != nil {
		return Params{}, err
	}
	return d.params.finish()
}

// members reads an object, adding its members to the builder. depth is how
// many objects and arrays enclose its values within one parameter.
func (d catalogDecoder) members(depth int) error {
	b := d.params
	if _, err := d.dec.ReadToken(); err != nil {
		return errSyntax(err)
	}
	for d.dec.PeekKind() != '}' {
		name, err := d.memberName()
		if err != nil {
			return err
		}
		n0, v0 := len(b.names), len(b.w)
		b.names = append(b.names, name...)
		if err := d.charge(memberOverhead); err != nil {
			return err
		}
		if err := d.value(depth); err != nil {
			return err
		}
		b.members = append(b.members, member{n0, len(b.names), v0, len(b.w)})
	}
	if _, err := d.dec.ReadToken(); err != nil {
		return errSyntax(err)
	}
	return nil
}

// value reads any value and appends its canonical text to the builder's w.
// Strings and numbers are written from the token's bytes, which are not kept
// past the next read. A nested object is canonicalised where it stands: its
// members are read above its parent's, sorted, written after them, and the
// result moved down over them. That copies it once per enclosing object, so
// a value nested deeper than maxNesting is refused before it is read; depth
// is how many objects and arrays enclose this one within the parameter.
func (d catalogDecoder) value(depth int) error {
	b := d.params
	kind := d.dec.PeekKind()
	if (kind == '{' || kind == '[') && d.maxNesting > 0 && depth >= d.maxNesting {
		return fmt.Errorf("parameter nested more than %d levels deep", d.maxNesting)
	}
	switch kind {
	case '{':
		start, first, nameBase := len(b.w), len(b.members), len(b.names)
		if err := d.members(depth + 1); err != nil {
			return err
		}
		mem := b.sorted(b.members[first:])
		emitted := len(b.w)
		b.emit(mem)
		b.w = b.w[:start+copy(b.w[start:], b.w[emitted:])]
		b.members, b.names = b.members[:first], b.names[:nameBase]
	case '[':
		if _, err := d.dec.ReadToken(); err != nil {
			return errSyntax(err)
		}
		b.w = append(b.w, '[')
		for n := 0; d.dec.PeekKind() != ']'; n++ {
			if n > 0 {
				b.w = append(b.w, ',')
			}
			if err := d.value(depth + 1); err != nil {
				return err
			}
		}
		if _, err := d.dec.ReadToken(); err != nil {
			return errSyntax(err)
		}
		b.w = append(b.w, ']')
	case '"':
		raw, err := d.dec.ReadValue()
		if err != nil {
			return errSyntax(err)
		}
		// As in memberName: only invalid UTF-8 can fail, and it is accepted.
		*d.scratch, _ = jsontext.AppendUnquote((*d.scratch)[:0], raw)
		b.w = appendString(b.w, *d.scratch)
	default:
		// null, true, false or a number: the literal is already canonical.
		raw, err := d.dec.ReadValue()
		if err != nil {
			return errSyntax(err)
		}
		b.w = append(b.w, raw...)
	}
	return nil
}

func (r *rawResource) resource() (Resource, error) {
	var res Resource
	if !r.object {
		return res, errors.New("must be an object")
	}
	// "kind" is Puppet's resource kind (compilable_type, defined_type, ...),
	// sent on every resource; OpenVoxDB discards it too.
	if err := unknownKey(r.unknown); err != nil {
		return res, err
	}
	if r.kind.present() && r.kind.kind != '"' {
		return res, errors.New(`"kind" must be a string`)
	}
	var err error
	if res.Type, err = nonEmptyField(r.typ, "type"); err != nil {
		return res, err
	}
	if res.Title, err = nonEmptyField(r.title, "title"); err != nil {
		return res, err
	}
	switch r.exported.kind {
	case 't':
		res.Exported = true
	case 'f':
	default:
		return res, errors.New(`"exported" must be a boolean`)
	}
	if res.File, err = optField(r.file, "file"); err != nil {
		return res, err
	}
	switch r.line.kind {
	case 0, 'n':
	case '0':
		line, err := strconv.Atoi(r.line.text)
		if err != nil || line < 0 {
			return res, fmt.Errorf(`"line" must be a non-negative integer, got %s`, Clip(r.line.text))
		}
		res.Line = line
	default:
		return res, errors.New(`"line" must be an integer or null`)
	}
	if r.aliases.kind != 0 && (r.aliases.kind != '[' || !r.aliases.allStrs) {
		return res, errors.New(`"aliases": must be an array of strings`)
	}
	if r.tags.kind == 0 {
		return res, errors.New(`"tags" is required`)
	}
	if r.tags.kind != '[' || !r.tags.allStrs {
		return res, errors.New(`"tags": must be an array of strings`)
	}
	sort.Strings(r.tags.strs)
	tags := slices.Compact(r.tags.strs)
	res.Tags = append(make([]string, 0, len(tags)), tags...)
	if r.paramsKind != '{' {
		return res, errors.New(`"parameters" must be an object`)
	}
	res.Parameters = r.params
	return res, nil
}

func (e *rawEdge) edge() (Edge, error) {
	var out Edge
	if !e.object {
		return out, errors.New("must be an object")
	}
	if err := unknownKey(e.unknown); err != nil {
		return out, err
	}
	var err error
	if out.Source, err = e.source.ref("source"); err != nil {
		return out, err
	}
	if out.Target, err = e.target.ref("target"); err != nil {
		return out, err
	}
	if out.Relationship, err = reqField(e.relationship, "relationship"); err != nil {
		return out, err
	}
	if !relationships[out.Relationship] {
		return out, fmt.Errorf("unknown relationship %q", Clip(out.Relationship))
	}
	return out, nil
}

func (r *rawRef) ref(key string) (Ref, error) {
	var ref Ref
	if !r.keyPresent || !r.object {
		return ref, fmt.Errorf("%q must be an object", key)
	}
	if err := unknownKey(r.unknown); err != nil {
		return ref, fmt.Errorf("%q: %w", key, err)
	}
	var err error
	if ref.Type, err = nonEmptyField(r.typ, "type"); err != nil {
		return ref, fmt.Errorf("%q: %w", key, err)
	}
	if ref.Title, err = nonEmptyField(r.title, "title"); err != nil {
		return ref, fmt.Errorf("%q: %w", key, err)
	}
	return ref, nil
}

// unknownKey refuses the names a closed object does not allow, by the first.
func unknownKey(u unknownName) error {
	if !u.found {
		return nil
	}
	return fmt.Errorf("unknown key %q", Clip(u.name))
}

func reqField(f jfield, key string) (string, error) {
	if !f.present() {
		return "", fmt.Errorf("%q is required", key)
	}
	if f.kind != '"' {
		return "", fmt.Errorf("%q must be a string", key)
	}
	return f.text, nil
}

func nonEmptyField(f jfield, key string) (string, error) {
	s, err := reqField(f, key)
	if err != nil {
		return "", err
	}
	if s == "" {
		return "", fmt.Errorf("%q must not be empty", key)
	}
	return s, nil
}

// optField accepts an absent key, null, or a string; absent and null give "".
func optField(f jfield, key string) (string, error) {
	switch f.kind {
	case 0, 'n':
		return "", nil
	case '"':
		return f.text, nil
	default:
		return "", fmt.Errorf("%q must be a string or null", key)
	}
}

func timeField(f jfield, key string) (time.Time, error) {
	s, err := reqField(f, key)
	if err != nil {
		return time.Time{}, err
	}
	return parseTimestamp(key, s)
}
