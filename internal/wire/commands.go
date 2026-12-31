package wire

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"sort"
	"strconv"
	"time"
)

// Facts is a decoded replace_facts v5 payload. package_inventory is accepted
// (validated as an array) and dropped.
type Facts struct {
	Certname, Environment, Producer string
	ProducerTimestamp               time.Time
	// Leaves holds each fact value that is not a non-empty object or array:
	// canonical JSON path (an array of names and indices) -> canonical JSON
	// value.
	Leaves map[string]string
}

// Ref names a resource.
type Ref struct{ Type, Title string }

// String renders the reference as Type[title].
func (r Ref) String() string { return r.Type + "[" + r.Title + "]" }

// Resource is one catalog resource. Tags are sorted and deduplicated. File is
// empty and Line is 0 when the wire value is absent or null. Aliases are not
// kept: edges are matched on (type, title) as sent.
type Resource struct {
	Type, Title string
	Tags        []string
	Exported    bool
	File        string
	Line        int
	Parameters  Params
}

// Ref returns the resource's reference.
func (r Resource) Ref() Ref { return Ref{r.Type, r.Title} }

// Collected is the resource OpenVox adds to a collecting host's catalog when
// it collects r without an override (exported_collector.rb): a new resource
// from r's type, title and parameters, so exported is false and file and
// line are absent. Tags are kept: Puppet derives them again from the type,
// title, explicit tags and the collecting scope, which equal r's when the
// collector is declared in the exporter's class. It shares Tags and
// Parameters with r.
func (r Resource) Collected() Resource {
	r.Exported, r.File, r.Line = false, "", 0
	return r
}

// WriteBody appends to buf the canonical JSON of every Resource field (as
// Body returns it): the object Canonical would give for them, keys in
// sorted order, written without building it.
func (r Resource) WriteBody(buf *bytes.Buffer) {
	buf.WriteString(`{"exported":`)
	buf.WriteString(strconv.FormatBool(r.Exported))
	buf.WriteString(`,"file":`)
	writeString(buf, r.File)
	buf.WriteString(`,"line":`)
	buf.WriteString(strconv.Itoa(r.Line))
	buf.WriteString(`,"parameters":`)
	if r.Parameters.d == nil {
		buf.WriteString("{}")
	} else {
		buf.Write(r.Parameters.d.data)
	}
	buf.WriteString(`,"tags":`)
	buf.WriteByte('[')
	for i, t := range r.Tags {
		if i > 0 {
			buf.WriteByte(',')
		}
		writeString(buf, t)
	}
	buf.WriteString(`],"title":`)
	writeString(buf, r.Title)
	buf.WriteString(`,"type":`)
	writeString(buf, r.Type)
	buf.WriteByte('}')
}

// BodySum is the sha256 of Body, written through buf (reset first) so that
// a caller digesting many resources reuses one buffer instead of keeping
// each body.
func (r Resource) BodySum(buf *bytes.Buffer) [32]byte {
	buf.Reset()
	r.WriteBody(buf)
	return sha256.Sum256(buf.Bytes())
}

// BodyDigest is the digest over all fields.
func (r Resource) BodyDigest() string {
	_, d := r.Body()
	return d
}

// Body returns the canonical JSON of every Resource field and its digest
// (equal to BodyDigest), for callers that need both. DecodeResourceBody
// reverses it.
func (r Resource) Body() (body []byte, digest string) {
	var buf bytes.Buffer
	buf.Grow(256)
	r.WriteBody(&buf)
	body = buf.Bytes()
	sum := sha256.Sum256(body)
	return body, hex.EncodeToString(sum[:])
}

// DecodeResourceBody parses a body produced by Resource.Body, validating it
// as a catalog resource. MaxNesting does not apply: a stored body must stay
// readable whatever limit it was accepted under.
func DecodeResourceBody(body []byte) (Resource, error) {
	d := newCatalogDecoder(newJSONDecoder(bytes.NewReader(body)))
	if err := d.document(); err != nil {
		return Resource{}, err
	}
	raw, err := d.resource()
	if err != nil {
		return Resource{}, err
	}
	if err := d.end(); err != nil {
		return Resource{}, err
	}
	return raw.resource()
}

// Edge is a directed relationship: Source is managed before Target.
type Edge struct {
	Source, Target Ref
	Relationship   string
}

// relationships is the closed set from catalog_format_v9 "<relationship>".
var relationships = map[string]bool{
	"contains": true, "before": true, "required-by": true, "notifies": true, "subscription-of": true,
}

// Catalog is a decoded replace_catalog v9 payload. Empty CodeID, JobID,
// CatalogUUID and TransactionUUID mean absent or null on the wire.
type Catalog struct {
	Certname, Environment, Producer, Version, TransactionUUID, CatalogUUID, CodeID, JobID string
	ProducerTimestamp                                                                     time.Time
	Resources                                                                             []Resource
	Edges                                                                                 []Edge
}

// ContentDigest digests what the catalog says about the node: environment, the
// resources sorted by (type, title) and the edges sorted. certname, producer and
// the volatile per-compile fields (producer_timestamp, transaction_uuid,
// catalog_uuid, version, code_id, job_id) are excluded.
//
// The digest is that of the canonical JSON of {"edges": [{"relationship",
// "source", "target"}...], "environment": ..., "resources": [body...]},
// written piece by piece into the hash rather than built.
func (c Catalog) ContentDigest() string {
	rs := make([]int, len(c.Resources))
	for i := range rs {
		rs[i] = i
	}
	sort.Slice(rs, func(i, j int) bool { return RefLess(c.Resources[rs[i]].Ref(), c.Resources[rs[j]].Ref()) })
	es := make([]int, len(c.Edges))
	for i := range es {
		es[i] = i
	}
	sort.Slice(es, func(i, j int) bool { return EdgeLess(c.Edges[es[i]], c.Edges[es[j]]) })

	h := sha256.New()
	var buf bytes.Buffer
	flush := func() {
		h.Write(buf.Bytes())
		buf.Reset()
	}
	buf.WriteString(`{"edges":[`)
	for i, k := range es {
		e := c.Edges[k]
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteString(`{"relationship":`)
		writeString(&buf, e.Relationship)
		buf.WriteString(`,"source":`)
		writeString(&buf, e.Source.String())
		buf.WriteString(`,"target":`)
		writeString(&buf, e.Target.String())
		buf.WriteByte('}')
		flush()
	}
	buf.WriteString(`],"environment":`)
	writeString(&buf, c.Environment)
	buf.WriteString(`,"resources":[`)
	for i, k := range rs {
		if i > 0 {
			buf.WriteByte(',')
		}
		c.Resources[k].WriteBody(&buf)
		flush()
	}
	buf.WriteString(`]}`)
	flush()
	return hex.EncodeToString(h.Sum(nil))
}

// RefLess orders references by (type, title).
func RefLess(a, b Ref) bool {
	if a.Type != b.Type {
		return a.Type < b.Type
	}
	return a.Title < b.Title
}

// EdgeLess orders edges by (source, target, relationship).
func EdgeLess(a, b Edge) bool {
	if a.Source != b.Source {
		return RefLess(a.Source, b.Source)
	}
	if a.Target != b.Target {
		return RefLess(a.Target, b.Target)
	}
	return a.Relationship < b.Relationship
}

// Deactivate is a decoded deactivate_node v3 payload.
type Deactivate struct {
	Certname          string
	ProducerTimestamp time.Time
}

// MaxDeactivateBytes is the most a deactivate_node document may take: it
// carries a certname and a timestamp.
const MaxDeactivateBytes = 64 << 10

// DecodeDeactivate decodes and validates a deactivate_node v3 body. It reads
// no more of r than MaxDeactivateBytes and a byte.
func DecodeDeactivate(r io.Reader) (Deactivate, error) {
	lr := &io.LimitedReader{R: r, N: MaxDeactivateBytes + 1}
	d, err := newCatalogDecoder(newJSONDecoder(lr)).deactivate()
	if lr.N == 0 {
		err = fmt.Errorf("too large: more than %d bytes", MaxDeactivateBytes)
	}
	if err != nil {
		return Deactivate{}, fmt.Errorf("deactivate: %w", err)
	}
	return d, nil
}

func (d catalogDecoder) deactivate() (Deactivate, error) {
	var out Deactivate
	if err := d.document(); err != nil {
		return out, err
	}
	var unknown unknownName
	var certname, producerTS jfield
	err := d.object(func(name []byte) error {
		var err error
		switch string(name) {
		case "certname":
			certname, err = d.scalar()
		case "producer_timestamp":
			producerTS, err = d.scalar()
		default:
			unknown.add(name)
			err = d.skip()
		}
		return err
	})
	if err != nil {
		return out, err
	}
	if err := d.end(); err != nil {
		return out, err
	}
	if err := unknownKey(unknown); err != nil {
		return out, err
	}
	if out.Certname, err = nonEmptyField(certname, "certname"); err != nil {
		return out, err
	}
	out.ProducerTimestamp, err = timeField(producerTS, "producer_timestamp")
	return out, err
}

// parseTimestamp parses s, the value of the document's member key.
func parseTimestamp(key, s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%q is not an RFC 3339 timestamp: %w", key, ClipError(err))
	}
	return t, nil
}
