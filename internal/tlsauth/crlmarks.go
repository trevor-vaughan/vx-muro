package tlsauth

import (
	"bytes"
	"cmp"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/voxpupuli/vx-muro/internal/config"
)

// MarksFile is the name of the CRL marks file in data_dir.
const MarksFile = config.CRLMarksFile

// marksFormat is the format number of the marks file.
const marksFormat = 1

// crlMarks remembers, across restarts, the newest CRL accepted from each
// issuer, so that a CRL source rolled back while vx-muro is stopped is
// refused as it is while vx-muro runs. An issuer the source no longer has
// keeps its mark.
type crlMarks struct {
	path     string                 // "" if the marks are not kept in a file
	byIssuer map[issuerID]issuerCRL // without serials
	unsaved  bool                   // byIssuer has changes the file lacks
}

// marksJSON is the content of the marks file.
type marksJSON struct {
	Format  int        `json:"format"`
	Issuers []markJSON `json:"issuers"`
}

type markJSON struct {
	Subject    []byte    `json:"subject"`          // raw DER
	KeyID      string    `json:"key_id"`           // hexadecimal; empty if the CA has none
	Name       string    `json:"name"`             // issuerName, for people reading the file
	Number     *string   `json:"number,omitempty"` // decimal; absent if the CRL has none
	ThisUpdate time.Time `json:"this_update"`
}

// readMarks reads the marks file at path. Only a missing file means that no
// CRL was accepted yet: any other failure is an error, since treating a
// damaged file as absent would lift the protection. A symlink is refused.
func readMarks(path string) (crlMarks, error) {
	m := crlMarks{path: path, byIssuer: map[issuerID]issuerCRL{}}
	if path == "" {
		return m, nil
	}
	fail := func(err error) (crlMarks, error) {
		return crlMarks{}, fmt.Errorf("CRL marks file %s cannot be used: %w (see docs/user/recovery.md)", path, err)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return m, nil
	}
	if errors.Is(err, syscall.ELOOP) {
		return fail(errors.New("it is a symbolic link"))
	}
	if err != nil {
		return fail(err)
	}
	defer func() { _ = f.Close() }() // read-only: nothing to flush
	data, err := io.ReadAll(f)
	if err != nil {
		return fail(err)
	}
	if m.byIssuer, err = parseMarks(data); err != nil {
		return fail(err)
	}
	return m, nil
}

func parseMarks(data []byte) (map[issuerID]issuerCRL, error) {
	// The format comes first: another one may have other fields.
	var format struct {
		Format int `json:"format"`
	}
	if err := json.Unmarshal(data, &format); err != nil {
		return nil, err
	}
	if format.Format != marksFormat {
		return nil, fmt.Errorf("it has format %d, this vx-muro uses %d", format.Format, marksFormat)
	}
	var file marksJSON
	dec := json.NewDecoder(bytes.NewReader(data))
	// A misspelt number would otherwise weaken the comparison unnoticed.
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		return nil, err
	}
	if len(file.Issuers) == 0 {
		return nil, errors.New("it has no issuers")
	}
	marks := make(map[issuerID]issuerCRL, len(file.Issuers))
	for i, e := range file.Issuers {
		if len(e.Subject) == 0 {
			return nil, fmt.Errorf("issuer %d has no subject", i+1)
		}
		keyID, err := hex.DecodeString(e.KeyID)
		if err != nil {
			return nil, fmt.Errorf("issuer %d: key_id: %w", i+1, err)
		}
		if e.ThisUpdate.IsZero() {
			return nil, fmt.Errorf("issuer %d has no this_update", i+1)
		}
		c := issuerCRL{name: e.Name, thisUpdate: e.ThisUpdate}
		if e.Number != nil {
			n, ok := new(big.Int).SetString(*e.Number, 10)
			if !ok {
				return nil, fmt.Errorf("issuer %d: number %q is not a decimal number", i+1, *e.Number)
			}
			c.number = n
		}
		id := issuerID{subject: string(e.Subject), keyID: string(keyID)}
		if _, ok := marks[id]; ok {
			return nil, fmt.Errorf("issuer %d is listed twice", i+1)
		}
		marks[id] = c
	}
	return marks, nil
}

// check refuses set if it holds an older CRL than the mark of any issuer.
// An issuer missing from set is no error: the trust bundle may have changed,
// and a certificate whose issuer has no CRL is refused anyway.
func (m *crlMarks) check(set *crlSet) error {
	for id, c := range set.byIssuer {
		if mark, ok := m.byIssuer[id]; ok && c.olderThan(mark) {
			return fmt.Errorf("CRL for issuer %q is older than the newest one vx-muro has accepted, recorded in %s (see docs/user/recovery.md)", c.name, m.path)
		}
	}
	return nil
}

// advance moves the marks to the CRLs of set, which check has passed. Of two
// CRLs with one number the mark keeps the later ThisUpdate, which is what a
// CRL without a number is compared with.
func (m *crlMarks) advance(set *crlSet) {
	for id, c := range set.byIssuer {
		if mark, ok := m.byIssuer[id]; ok && sameNumber(mark.number, c.number) && !c.thisUpdate.After(mark.thisUpdate) {
			continue
		}
		m.byIssuer[id] = issuerCRL{name: c.name, number: c.number, thisUpdate: c.thisUpdate}
		m.unsaved = true
	}
}

func sameNumber(a, b *big.Int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Cmp(b) == 0
}

// save writes the marks to their file if it lacks any of them.
func (m *crlMarks) save() error {
	if m.path == "" || !m.unsaved {
		return nil
	}
	file := marksJSON{Format: marksFormat, Issuers: make([]markJSON, 0, len(m.byIssuer))}
	for id, c := range m.byIssuer {
		e := markJSON{Subject: []byte(id.subject), KeyID: hex.EncodeToString([]byte(id.keyID)), Name: c.name, ThisUpdate: c.thisUpdate.UTC()}
		if c.number != nil {
			n := c.number.String()
			e.Number = &n
		}
		file.Issuers = append(file.Issuers, e)
	}
	slices.SortFunc(file.Issuers, func(a, b markJSON) int {
		return cmp.Or(bytes.Compare(a.Subject, b.Subject), cmp.Compare(a.KeyID, b.KeyID))
	})
	data, err := json.Marshal(file)
	if err != nil {
		return err
	}
	if err := replaceFile(m.path, append(data, '\n')); err != nil {
		return err
	}
	m.unsaved = false
	return nil
}

// replaceFile replaces the file at path with data, mode 0600, so that a
// crash or a full disk leaves either the old file or the new one, whole. It
// writes <path>.tmp first, reusing one a crash left and refusing a symlink
// there. The caller must be the only writer of path.
func replaceFile(path string, data []byte) error {
	tmp := path + config.CRLMarksTempSuffix
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(0o600) // one a crash left may have another mode
	}
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		return errors.Join(err, os.Remove(tmp))
	}
	// The rename survives a power loss only once the directory is synced.
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
