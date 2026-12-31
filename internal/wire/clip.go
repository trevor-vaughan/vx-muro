package wire

import (
	"errors"
	"fmt"
	"unicode/utf8"
)

// maxQuoted is the most bytes of a client's text that an error, a reply or a
// log record repeats.
const maxQuoted = 1024

// Clip returns s, or, when it is longer than maxQuoted bytes, its start and
// its length. Use it wherever client input is quoted: the text of an error is
// copied each time it is wrapped, and a queued command's outlives its charge
// while it is logged. A clipped s does not keep the original alive.
func Clip(s string) string {
	if len(s) <= maxQuoted {
		return s
	}
	n := maxQuoted
	for n > maxQuoted-utf8.UTFMax && !utf8.RuneStart(s[n]) {
		n--
	}
	return fmt.Sprintf("%s... (%d bytes)", s[:n], len(s))
}

// ClipError is err, or an error of its clipped text when that is too long:
// for errors made elsewhere that quote client input.
func ClipError(err error) error {
	if s := err.Error(); len(s) > maxQuoted {
		return errors.New(Clip(s))
	}
	return err
}
