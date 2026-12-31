package wire

import (
	"io"
	"unicode/utf8"
)

// A document's size here is a bound on the memory that decoding it, and
// preparing it for the store, takes: what a command is charged before
// it is decoded. It covers what is live at the peak (measured:
// docs/maintainer/architecture.md, "Bounds"), not garbage yet to be
// collected. Each function reads the document through, returns nothing of it
// and reports no error: a document that cannot be read is refused, with the
// reason, when it is decoded.

// FactsSize is the size of a replace_facts document: what DecodeFacts charges
// against MaxFactsBytes, as far as it reads, with the second copy of each name
// that encloses others and an eighth more for the allocator's rounding; and
// the working copies, of the longest string or of all the names that enclose
// one value. It is at least the bytes read, which leaves do not cover
// (package_inventory). It takes those working copies itself: see
// FactsScanSize.
func FactsSize(r io.Reader) int64 {
	s := &sizeReader{r: r}
	d := factsDecoder{catalogDecoder: newCatalogDecoder(newJSONDecoder(s)), countOnly: true}
	_, _ = d.decode() // DecodeFacts reports what is wrong with it
	leaves := d.size + d.names
	return max(s.n, leaves+leaves/8+copies*max(s.longestString(), d.longestPath))
}

// CatalogSize is the size of a replace_catalog document. Every item
// DecodeCatalog charges for is preceded by a comma or a bracket, a resource
// and an edge by several, so memberOverhead for each of those covers it. Text
// is held as parameters and as the body made of them, and copied once more
// while that is made; what is being read takes the working copies.
func CatalogSize(r io.Reader) int64 {
	s := &sizeReader{r: r}
	_, _ = io.Copy(io.Discard, s) // DecodeCatalog reports the error
	return min(s.items*memberOverhead, MaxCatalogOverhead) + 3*s.text() + copies*max(s.longestString(), s.largestElement())
}

// DocumentSize is the size of a document of any other command, of which only
// a few strings are kept; encoding/json buffers the whole of it.
func DocumentSize(r io.Reader) int64 {
	s := &sizeReader{r: r}
	_, _ = io.Copy(io.Discard, s) // decoding it reports the error
	return 4*s.text() + copies*s.longestString()
}

// FactsScanSize is a bound on what FactsSize holds while it reads the same
// document. Unlike the other sizes it takes no more than a buffer to find.
func FactsScanSize(r io.Reader) int64 {
	s := &sizeReader{r: r}
	_, _ = io.Copy(io.Discard, s) // decoding it reports the error
	return copies * s.text()
}

// copies is how many times its text a string, or a resource, takes while it
// is decoded. The decoder's buffer, the unquoted and the canonical text of a
// string are live together, and so are the names, the values and the
// canonical object of a resource's parameters, and the names that enclose a
// fact, the path made of them and the leaf's copy of it; each grows by
// doubling.
const copies = 7

// sizeReader measures the JSON read through it.
type sizeReader struct {
	r       io.Reader
	n       int64 // bytes read
	wide    int64 // those outside ASCII
	items   int64 // commas and opening brackets, those in strings included
	escaped int64 // where the byte after the last backslash is
	quote   int64 // text up to the last quote
	longest int64 // the most text between two quotes: at least the longest string

	inString bool
	depth    int   // open objects and arrays
	element  int64 // text up to the element being read: what is elementDepth deep
	largest  int64 // the text of the largest element
}

// elementDepth is how deep an element of an array of the document is: a
// resource, or an edge.
const elementDepth = 3

// measured marks the bytes sizeReader looks at; most are not.
var measured = func() (t [256]bool) {
	for _, b := range []byte(`,{}[]"\`) {
		t[b] = true
	}
	for b := utf8.RuneSelf; b < len(t); b++ {
		t[b] = true
	}
	return t
}()

func (s *sizeReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	for i, b := range p[:n] {
		if !measured[b] {
			continue
		}
		at := s.n + int64(i)
		switch {
		case b >= utf8.RuneSelf:
			s.wide++
		case b == ',' || b == '{' || b == '[':
			s.items++
			if b != ',' && !s.inString {
				if s.depth++; s.depth == elementDepth {
					s.element = at + 2*s.wide
				}
			}
		case b == '}' || b == ']':
			if !s.inString {
				if s.depth == elementDepth {
					s.largest = max(s.largest, at+2*s.wide-s.element)
				}
				s.depth--
			}
		case at == s.escaped: // a quote or backslash within a string
		case b == '\\':
			s.escaped = at + 1
		default:
			end := at + 2*s.wide
			s.longest, s.quote = max(s.longest, end-s.quote), end
			s.inString = !s.inString
		}
	}
	s.n += int64(n)
	return n, err
}

// text is the bytes read, one outside ASCII counted as three: canonical text
// escapes some such characters and replaces an invalid byte by three.
func (s *sizeReader) text() int64 { return s.n + 2*s.wide }

// longestString is at least the longest string's or number's text.
func (s *sizeReader) longestString() int64 { return max(s.longest, s.text()-s.quote) }

// largestElement is the largest element's text, one cut short included.
func (s *sizeReader) largestElement() int64 {
	if s.depth >= elementDepth {
		return max(s.largest, s.text()-s.element)
	}
	return s.largest
}
