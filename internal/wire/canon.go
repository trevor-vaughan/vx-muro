// Package wire decodes the PuppetDB command payloads sent by openvoxdb-termini
// and computes canonical JSON digests over them.
package wire

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"unicode/utf8"
)

// MaxNesting is how many objects and arrays may enclose one another in one
// resource parameter or fact value. Puppet data nests a handful of levels;
// the limit bounds the work a document can cause, which grows with depth
// times size.
const MaxNesting = 100

// Canonical renders v as JSON with object keys sorted bytewise, no
// insignificant whitespace, no HTML escaping, and json.Number emitted verbatim.
// Supported types are those produced by json.Decoder with UseNumber (nil, bool,
// string, json.Number, []any, map[string]any) plus []string, int, int64 and
// float64.
func Canonical(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := writeCanonical(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Digest returns the hex sha256 of Canonical(v). It is the reference form of
// the canonical digest, which tests compare against: the digests in use are
// hashed without building v (Resource.BodySum, Catalog.ContentDigest,
// collect's View.Collect), so changing Digest changes none of them.
func Digest(v any) (string, error) {
	b, err := Canonical(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func writeCanonical(buf *bytes.Buffer, v any) error {
	switch t := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool, string, int, int64, float64:
		return writeScalar(buf, t)
	case json.Number:
		if s := string(t); !validNumber(s) {
			return fmt.Errorf("canonical json: invalid number %q", Clip(s))
		}
		buf.WriteString(string(t))
	case []string:
		buf.WriteByte('[')
		for i, s := range t {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeScalar(buf, s); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case []any:
		buf.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonical(buf, e); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeScalar(buf, k); err != nil {
				return err
			}
			buf.WriteByte(':')
			if err := writeCanonical(buf, t[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	default:
		return fmt.Errorf("canonical json: unsupported type %T", v)
	}
	return nil
}

// writeScalar writes a bool, string or Go number. Strings are escaped as
// encoding/json does with SetEscapeHTML(false); the others use json.Marshal.
func writeScalar(buf *bytes.Buffer, v any) error {
	switch t := v.(type) {
	case string:
		writeString(buf, t)
		return nil
	case bool:
		buf.WriteString(strconv.FormatBool(t))
		return nil
	case int:
		buf.WriteString(strconv.Itoa(t))
		return nil
	case int64:
		buf.WriteString(strconv.FormatInt(t, 10))
		return nil
	}
	b, err := json.Marshal(v) // float64: shortest form, errors on NaN and Inf
	if err != nil {
		return fmt.Errorf("canonical json: %w", err)
	}
	buf.Write(b)
	return nil
}

const hexDigits = "0123456789abcdef"

// writeString writes appendString(s) to buf. The room for s and its quotes is
// made first, so that appending to the buffer's spare capacity does not
// reallocate unless escapes need more.
func writeString(buf *bytes.Buffer, s string) {
	buf.Grow(len(s) + 2)
	buf.Write(appendString(buf.AvailableBuffer(), s))
}

// appendString appends s to dst, quoted exactly as encoding/json does with
// SetEscapeHTML(false): control characters, '"' and '\\' are escaped, U+2028
// and U+2029 become \u2028 and \u2029, and each invalid UTF-8 byte becomes a
// literal U+FFFD. It takes a string or a byte slice, so the decoder can quote
// an unquoted token without converting it to a string first.
func appendString[S ~string | ~[]byte](dst []byte, s S) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b >= ' ' && b != '"' && b != '\\' {
				i++
				continue
			}
			dst = append(dst, s[start:i]...)
			switch b {
			case '"', '\\':
				dst = append(dst, '\\', b)
			case '\b':
				dst = append(dst, `\b`...)
			case '\f':
				dst = append(dst, `\f`...)
			case '\n':
				dst = append(dst, `\n`...)
			case '\r':
				dst = append(dst, `\r`...)
			case '\t':
				dst = append(dst, `\t`...)
			default:
				dst = append(dst, `\u00`...)
				dst = append(dst, hexDigits[b>>4], hexDigits[b&0xF])
			}
			i++
			start = i
			continue
		}
		// A window of at most UTFMax bytes: converting it does not allocate.
		c, size := utf8.DecodeRuneInString(string(s[i:min(i+utf8.UTFMax, len(s))]))
		if c == utf8.RuneError && size == 1 {
			dst = append(dst, s[start:i]...)
			dst = append(dst, "\uFFFD"...)
			i += size
			start = i
			continue
		}
		if c == '\u2028' || c == '\u2029' {
			dst = append(dst, s[start:i]...)
			dst = append(dst, `\u202`...)
			dst = append(dst, hexDigits[c&0xF])
			i += size
			start = i
			continue
		}
		i += size
	}
	dst = append(dst, s[start:]...)
	return append(dst, '"')
}

// validNumber reports whether s is a complete JSON number literal per RFC 8259:
// an optional '-', an integer part without leading zeros, an optional fraction
// and an optional exponent, with nothing before or after.
func validNumber(s string) bool {
	i := 0
	if i < len(s) && s[i] == '-' {
		i++
	}
	switch {
	case i >= len(s):
		return false
	case s[i] == '0':
		i++
	case s[i] >= '1' && s[i] <= '9':
		i = skipDigits(s, i)
	default:
		return false
	}
	if i < len(s) && s[i] == '.' {
		j := skipDigits(s, i+1)
		if j == i+1 {
			return false
		}
		i = j
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		j := skipDigits(s, i)
		if j == i {
			return false
		}
		i = j
	}
	return i == len(s)
}

// skipDigits returns the index of the first non-digit of s at or after i.
func skipDigits(s string, i int) int {
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return i
}
