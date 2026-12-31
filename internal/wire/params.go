package wire

import (
	"bytes"
	"encoding/json"
	"errors"
	"iter"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
)

// Params is a resource's parameter object in canonical form: the bytes
// Canonical writes for the equivalent map[string]any, and an index of each
// name and value in them. It is immutable; the zero value is the empty
// object.
//
// Whatever the parameters contain, it is four allocations: a header, which
// is all the collector must scan, and the bytes, the names and the offsets
// it points to, none of which hold pointers. Decoding a catalog into a tree
// of maps and interfaces cost an allocation per value and kept all of them
// reachable for as long as the resource lived.
//
// It is one pointer, as the map it replaced was, because a Resource is
// copied wherever a row or an index entry is: an inline representation of
// three slices made every one of those copies 56 bytes larger, and the
// benchmarks that build or sort rows slower and hungrier for it.
//
// Names are kept unquoted and sorted bytewise as Canonical sorts map keys.
// The decoder unquotes with jsontext.AppendUnquote, which replaces invalid
// UTF-8 with U+FFFD, so decoded names that differ only in invalid bytes
// merge into one entry and the last wins, as with Token.String(). Raw
// invalid bytes survive only in names given through ParamsOf.
type Params struct{ d *paramsData } // nil when there are no parameters

type paramsData struct {
	data  []byte   // the canonical object: {"name":value,...}
	names string   // the names, unquoted, concatenated in sorted order
	idx   []uint32 // per entry: value start and end in data, name end in names
}

const idxStride = 3

// Len returns the number of parameters.
func (p Params) Len() int {
	if p.d == nil {
		return 0
	}
	return len(p.d.idx) / idxStride
}

// entry returns the i'th name and the start and end of its value in data.
func (p Params) entry(i int) (name string, start, end int) {
	nameStart := 0
	if i > 0 {
		nameStart = int(p.d.idx[(i-1)*idxStride+2])
	}
	e := p.d.idx[i*idxStride:]
	return p.d.names[nameStart:e[2]], int(e[0]), int(e[1])
}

// Get returns the canonical JSON of the value of the parameter called name.
// The bytes belong to p: do not modify them. It does not allocate.
func (p Params) Get(name string) (canonical []byte, ok bool) {
	i := sort.Search(p.Len(), func(i int) bool {
		n, _, _ := p.entry(i)
		return n >= name
	})
	if i == p.Len() {
		return nil, false
	}
	n, start, end := p.entry(i)
	if n != name {
		return nil, false
	}
	return p.d.data[start:end:end], true
}

// All yields each parameter's name and the canonical JSON of its value, in
// bytewise name order. The bytes belong to p: do not modify them.
func (p Params) All() iter.Seq2[string, []byte] {
	return func(yield func(string, []byte) bool) {
		for i := range p.Len() {
			name, start, end := p.entry(i)
			if !yield(name, p.d.data[start:end:end]) {
				return
			}
		}
	}
}

// AppendCanonical appends to dst the bytes Canonical writes for the
// parameters as a map[string]any: {} when there are none.
func (p Params) AppendCanonical(dst []byte) []byte {
	if p.d == nil {
		return append(dst, "{}"...)
	}
	return append(dst, p.d.data...)
}

// MarshalJSON returns the canonical object, so that encoding/json writes
// what it wrote for the map[string]any this replaced: it compacts the result
// and, when HTML escaping is on, escapes it as it does a map's strings.
func (p Params) MarshalJSON() ([]byte, error) {
	return p.AppendCanonical(nil), nil
}

// Map decodes the parameters to a tree as encoding/json does with UseNumber:
// objects as map[string]any, arrays as []any, numbers as json.Number.
func (p Params) Map() (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(p.AppendCanonical(nil)))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

// ParamsOf returns the Params of m, for callers that have a tree (tests and
// the load model; the decoder builds Params from the token stream). It fails
// exactly when Canonical(m) does, with the same error.
func ParamsOf(m map[string]any) (Params, error) {
	var b paramBuilder
	for _, name := range slices.Sorted(maps.Keys(m)) {
		c, err := Canonical(m[name])
		if err != nil {
			return Params{}, err
		}
		b.addMember(name, c)
	}
	return b.finish()
}

// member is one name and value under construction: where they are in the
// builder's names and w.
type member struct{ name0, name1, val0, val1 int }

// paramBuilder assembles canonical parameter objects from members. Its
// buffers are scratch, reused from one object to the next; a Params it
// returns shares none of them.
type paramBuilder struct {
	w       []byte   // canonical text of the values read so far
	names   []byte   // raw names of the members in progress
	members []member // members in progress; a nested object's sit above its parent's
	idx     []int    // what emit records
}

func (b *paramBuilder) reset() {
	b.w, b.names, b.members = b.w[:0], b.names[:0], b.members[:0]
}

// addMember appends a member whose canonical value text is v.
func (b *paramBuilder) addMember(name string, v []byte) {
	n0, v0 := len(b.names), len(b.w)
	b.names = append(b.names, name...)
	b.w = append(b.w, v...)
	b.members = append(b.members, member{n0, len(b.names), v0, len(b.w)})
}

// sorted orders mem by name, bytewise, and drops all but the last of equal
// names, as a map assignment would. It returns the kept prefix of mem.
func (b *paramBuilder) sorted(mem []member) []member {
	name := func(m member) []byte { return b.names[m.name0:m.name1] }
	slices.SortStableFunc(mem, func(x, y member) int { return bytes.Compare(name(x), name(y)) })
	kept := mem[:0]
	for i, m := range mem {
		if i+1 < len(mem) && bytes.Equal(name(m), name(mem[i+1])) {
			continue
		}
		kept = append(kept, m)
	}
	return kept
}

// emit appends to w the canonical object of mem, which sorted has returned,
// and records in idx, for each member, where its value starts and ends in
// that object and where its name ends in the names of mem joined.
func (b *paramBuilder) emit(mem []member) {
	b.idx = b.idx[:0]
	base, nameEnd := len(b.w), 0
	b.w = append(b.w, '{')
	for i, m := range mem {
		if i > 0 {
			b.w = append(b.w, ',')
		}
		b.w = appendString(b.w, b.names[m.name0:m.name1])
		b.w = append(b.w, ':')
		v0 := len(b.w) - base
		b.w = append(b.w, b.w[m.val0:m.val1]...)
		nameEnd += m.name1 - m.name0
		b.idx = append(b.idx, v0, len(b.w)-base, nameEnd)
	}
	b.w = append(b.w, '}')
}

var errParamsTooLarge = errors.New("parameters too large")

// finish returns the Params of the members added so far, then resets b.
func (b *paramBuilder) finish() (Params, error) {
	mem := b.sorted(b.members)
	if len(mem) == 0 {
		b.reset()
		return Params{}, nil
	}
	start := len(b.w)
	b.emit(mem)
	data := b.w[start:]
	if len(data) > math.MaxUint32 || b.idx[len(b.idx)-1] > math.MaxUint32 {
		b.reset()
		return Params{}, errParamsTooLarge
	}
	var names strings.Builder
	names.Grow(b.idx[len(b.idx)-1])
	for _, m := range mem {
		names.Write(b.names[m.name0:m.name1])
	}
	d := &paramsData{data: bytes.Clone(data), names: names.String(), idx: make([]uint32, len(b.idx))}
	for i, v := range b.idx {
		d.idx[i] = uint32(v) // at most MaxUint32, checked above
	}
	b.reset()
	return Params{d}, nil
}
