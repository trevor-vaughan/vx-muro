package wire

import (
	"errors"
	"fmt"
	"io"
	"strconv"
)

// MaxFactsBytes is the most memory the leaves of one facts document may
// take, each counted as its path, its value and factLeafOverhead: four times
// the default max_request_bytes. A leaf's path repeats the names of all that
// encloses it, and a leaf of two bytes takes a hundred, so max_request_bytes
// alone does not bound what a document expands to.
const MaxFactsBytes = 128 << 20

// factLeafOverhead is what a leaf is charged beyond its text. Its entries in
// factsDecoder.leaves and order and allocation rounding measured at most 108
// bytes (amd64, 440,000 to 900,000 short leaves); the rest is for an entry
// in factMembers' nested, held while its object is read.
const factLeafOverhead = 160

var (
	errFactsTooLarge = fmt.Errorf("too large: its fact values and their paths take more than %d bytes", MaxFactsBytes)
	errFactsNested   = fmt.Errorf("a fact is nested more than %d levels deep", MaxNesting)
)

// factsDecoder flattens the values of a facts document as they are read, so
// that a document over a limit is refused before the memory is used.
type factsDecoder struct {
	catalogDecoder
	countOnly bool // add up size, keep no leaves
	leaves    map[string]string
	order     []string // every path added to leaves, in document order
	path      []byte   // the canonical path being read, a comma for its closing bracket
	size      int64    // charged against MaxFactsBytes
	// For FactsSize only: what factMembers' nested take, and the longest path.
	names, longestPath int64
}

// DecodeFacts decodes and validates a replace_facts v5 body. It accepts the
// JSON encoding/json does, as DecodeCatalog, and refuses facts whose leaves
// take over MaxFactsBytes or that nest deeper than MaxNesting.
func DecodeFacts(r io.Reader) (Facts, error) {
	d := factsDecoder{catalogDecoder: newCatalogDecoder(newJSONDecoder(r))}
	f, err := d.decode()
	if err != nil {
		return Facts{}, fmt.Errorf("facts: %w", err)
	}
	return f, nil
}

func (d *factsDecoder) decode() (Facts, error) {
	var f Facts
	if err := d.document(); err != nil {
		return f, err
	}
	var (
		unknown                                                       unknownName
		certname, environment, producer, producerTS, values, packages jfield
	)
	err := d.object(func(name []byte) error {
		var err error
		switch string(name) {
		case "certname":
			certname, err = d.scalar()
		case "environment":
			environment, err = d.scalar()
		case "producer":
			producer, err = d.scalar()
		case "producer_timestamp":
			producerTS, err = d.scalar()
		case "values":
			d.leaves, d.order = map[string]string{}, nil // a repeated key: the last wins
			values = jfield{kind: d.dec.PeekKind()}
			if values.kind == '{' {
				d.path = append(d.path[:0], '[')
				_, err = d.fact(0)
			} else {
				_, err = d.scalar()
			}
		case "package_inventory":
			packages, err = d.scalar()
		default:
			unknown.add(name)
			_, err = d.scalar()
		}
		return err
	})
	if err != nil {
		return f, err
	}
	if err := d.end(); err != nil {
		return f, err
	}

	if err := unknownKey(unknown); err != nil {
		return f, err
	}
	if f.Certname, err = nonEmptyField(certname, "certname"); err != nil {
		return f, err
	}
	if f.Environment, err = reqField(environment, "environment"); err != nil {
		return f, err
	}
	if f.Producer, err = reqField(producer, "producer"); err != nil {
		return f, err
	}
	if f.ProducerTimestamp, err = timeField(producerTS, "producer_timestamp"); err != nil {
		return f, err
	}
	if values.kind != '{' {
		return f, errors.New(`"values" must be an object`)
	}
	f.Leaves = d.leaves
	if packages.present() && packages.kind != '[' {
		return f, errors.New(`"package_inventory" must be an array`)
	}
	return f, nil
}

// fact reads the value at d.path, which has depth steps (0: the object of
// all facts), adding its leaves. An empty object or array is a leaf, except
// at depth 0. nested reports a value that was not itself a leaf.
func (d *factsDecoder) fact(depth int) (nested bool, err error) {
	kind := d.dec.PeekKind()
	if kind != '{' && kind != '[' {
		d.params.reset()
		if err := d.value(0); err != nil {
			return false, err
		}
		return false, d.leaf(d.params.w)
	}
	if depth > MaxNesting {
		return false, errFactsNested
	}
	if _, err := d.dec.ReadToken(); err != nil {
		return false, errSyntax(err)
	}
	end, empty := byte('}'), "{}"
	if kind == '[' {
		end, empty = ']', "[]"
	}
	if byte(d.dec.PeekKind()) != end {
		nested = true
		if kind == '{' {
			err = d.factMembers(depth)
		} else {
			err = d.factElements(depth)
		}
	} else if depth > 0 {
		err = d.leaf([]byte(empty))
	}
	if err != nil {
		return false, err
	}
	if _, err := d.dec.ReadToken(); err != nil {
		return false, errSyntax(err)
	}
	return nested, nil
}

func (d *factsDecoder) factElements(depth int) error {
	n := len(d.path)
	for i := int64(0); d.dec.PeekKind() != ']'; i++ {
		d.path = append(strconv.AppendInt(d.path[:n], i, 10), ',')
		if _, err := d.fact(depth + 1); err != nil {
			return err
		}
	}
	return nil
}

// factMembers reads the members of an object. The last of repeated names
// wins, whole: the leaves of the earlier ones are dropped, though not
// refunded, so that size bounds the work and is known without keeping them.
func (d *factsDecoder) factMembers(depth int) error {
	n := len(d.path)
	// The leaves of each member that is not one itself, as a range of
	// d.order. A member that is a leaf is found in d.leaves.
	var nested map[string][2]int32
	for d.dec.PeekKind() != '}' {
		name, err := d.memberName()
		if err != nil {
			return err
		}
		d.path = append(appendString(d.path[:n], name), ',')
		last := len(d.path) - 1
		d.longestPath = max(d.longestPath, int64(last))
		key := d.path[n:last] // stays valid: what follows is written after it
		if old, ok := nested[string(key)]; ok {
			for _, p := range d.order[old[0]:old[1]] {
				delete(d.leaves, p)
			}
			delete(nested, string(key))
		}
		first := len(d.order)
		isNested, err := d.fact(depth + 1)
		if err != nil {
			return err
		}
		if !isNested {
			continue
		}
		d.names += int64(last - n)
		if !d.countOnly {
			d.path[last] = ']'
			delete(d.leaves, string(d.path[:last+1]))
			if nested == nil {
				nested = map[string][2]int32{}
			}
			nested[string(key)] = [2]int32{int32(first), int32(len(d.order))} // MaxFactsBytes keeps order far shorter
		}
	}
	return nil
}

// leaf adds the leaf at d.path with canonical value v.
func (d *factsDecoder) leaf(v []byte) error {
	if d.size += int64(len(d.path)+len(v)) + factLeafOverhead; d.size > MaxFactsBytes {
		return errFactsTooLarge
	}
	if d.countOnly {
		return nil
	}
	d.path[len(d.path)-1] = ']'
	p := string(d.path)
	d.leaves[p] = string(v)
	d.order = append(d.order, p)
	return nil
}
