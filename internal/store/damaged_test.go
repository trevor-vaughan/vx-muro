package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Deleting the store loses data, so the advice to do it is for the errors
// by which SQLite says the store file itself is damaged, and no others.
var _ = Describe("a store that does not open", func() {
	// closedStore is a directory holding a store with rows in it, closed (so
	// that all of it is in vx-muro.db), and the database's page size and the
	// first page of host_resources.
	closedStore := func() (dir string, pageSize, holdersPage int) {
		GinkgoHelper()
		dir = GinkgoT().TempDir()
		s, err := Open(dir, 4, testLogger())
		Expect(err).NotTo(HaveOccurred())
		replace(GinkgoTB(), s, facts(GinkgoTB(), "h", t0, `{"v":1}`))
		Expect(s.Submit(context.Background(), soon(), func(_ context.Context, tx *sql.Tx) (func(), error) {
			if err := tx.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil {
				return nil, err
			}
			return nil, tx.QueryRow(`SELECT rootpage FROM sqlite_master WHERE name = 'host_resources'`).Scan(&holdersPage)
		})).To(Succeed())
		Expect(s.Close()).To(Succeed())
		return dir, pageSize, holdersPage
	}
	// scribble overwrites n bytes of path (to its end when n is 0) from off.
	scribble := func(path string, off, n int) {
		GinkgoHelper()
		b, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		if n == 0 {
			n = len(b) - off
		}
		Expect(off + n).To(BeNumerically("<=", len(b)))
		copy(b[off:off+n], strings.Repeat("\xa5", n))
		Expect(os.WriteFile(path, b, 0o600)).To(Succeed())
	}
	refusal := func(dir string) string {
		GinkgoHelper()
		s, err := Open(dir, 4, testLogger())
		if err == nil {
			Expect(s.Close()).To(Succeed())
		}
		Expect(err).To(HaveOccurred())
		return err.Error()
	}

	DescribeTable("says what to delete when SQLite finds the file damaged",
		func(damage func(db string, pageSize, holdersPage int)) {
			dir, pageSize, holdersPage := closedStore()
			db := filepath.Join(dir, DBFile)
			damage(db, pageSize, holdersPage)
			msg := refusal(dir)
			Expect(msg).To(MatchRegexp(`file is not a database|malformed`), "the SQLite cause is lost")
			Expect(msg).To(ContainSubstring("delete " + db + ", " + db + "-wal and " + db + "-shm (not the spool)"))
			Expect(msg).To(ContainSubstring("docs/user/recovery.md"))
			Expect(msg).NotTo(ContainSubstring("\n"))
		},
		Entry("not a database", func(db string, _, _ int) {
			Expect(os.WriteFile(db, []byte(strings.Repeat("garbage\n", 1024)), 0o600)).To(Succeed())
		}),
		Entry("pages damaged behind a valid header", func(db string, pageSize, _ int) {
			scribble(db, pageSize, 0)
		}),
		Entry("damage met only while building the holders index", func(db string, pageSize, holdersPage int) {
			scribble(db, (holdersPage-1)*pageSize, pageSize)
		}),
	)

	// Each holders-index worker scans its own range of hosts; more than one
	// meeting damage must not put each one's error on a line of its own.
	It("reports damage met by several holders-index workers on one line", func() {
		dir := GinkgoT().TempDir()
		s, err := Open(dir, 4, testLogger())
		Expect(err).NotTo(HaveOccurred())
		var pageSize, root int
		Expect(s.Submit(context.Background(), soon(), func(_ context.Context, tx *sql.Tx) (func(), error) {
			// 100 hosts of 100 resources each: some thirty leaf pages.
			for _, q := range []string{
				`WITH RECURSIVE n(i) AS (VALUES (1) UNION ALL SELECT i+1 FROM n WHERE i < 100)
					INSERT INTO hosts(id, certname, last_seen) SELECT i, 'h' || i, 0 FROM n`,
				`WITH RECURSIVE n(i) AS (VALUES (1) UNION ALL SELECT i+1 FROM n WHERE i < 100)
					INSERT INTO host_resources(host_id, ref_id, body_id) SELECT h.id, n.i, n.i FROM hosts h, n`,
			} {
				if _, err := tx.Exec(q); err != nil {
					return nil, err
				}
			}
			if err := tx.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil {
				return nil, err
			}
			return nil, tx.QueryRow(`SELECT rootpage FROM sqlite_master WHERE name = 'host_resources'`).Scan(&root)
		})).To(Succeed())
		Expect(s.Close()).To(Succeed())

		// SQLite reads every row for the min(host_id), max(host_id) that the
		// scan starts with, so a destroyed page would fail there, before any
		// worker runs. It decodes only host_id, though, and the workers also
		// body_id: each damaged row claims an 8-byte body_id it does not hold.
		//
		// The root of host_resources (a WITHOUT ROWID table) is an interior
		// index page (type 2): the number of cells at offset 3, then from
		// offset 12 a pointer to each cell, which starts with the number of a
		// leaf page. A leaf (type 10) has its cell pointers from offset 8, and
		// each cell is the payload's size, the record header's size and then
		// the types of host_id, ref_id and body_id, a byte each for values
		// this small.
		db := filepath.Join(dir, DBFile)
		b, err := os.ReadFile(db)
		Expect(err).NotTo(HaveOccurred())
		page := func(n int) []byte { return b[(n-1)*pageSize : n*pageSize] }
		pointer := func(p []byte, at int) int { return int(binary.BigEndian.Uint16(p[at:])) }
		interior := page(root)
		Expect(interior[0]).To(BeEquivalentTo(2), "the root is not an interior index page")
		leaves := pointer(interior, 3)
		Expect(leaves).To(BeNumerically(">=", 8), "too few leaf pages for several workers")
		for i := range leaves {
			leaf := page(int(binary.BigEndian.Uint32(interior[pointer(interior, 12+2*i):])))
			Expect(leaf[0]).To(BeEquivalentTo(10), "not a leaf index page")
			cell := pointer(leaf, 8)
			Expect(leaf[cell+1]).To(BeEquivalentTo(4), "not a record of three one-byte types")
			leaf[cell+4] = 6 // body_id's type: an 8-byte integer
		}
		Expect(os.WriteFile(db, b, 0o600)).To(Succeed())

		msg := refusal(dir)
		Expect(msg).To(ContainSubstring("building the holders index"))
		Expect(msg).To(ContainSubstring("malformed"))
		Expect(msg).NotTo(ContainSubstring("\n"))
	})

	It("does not advise deleting a store it may not write", func() {
		if os.Geteuid() == 0 {
			Skip("root may write any file")
		}
		dir, _, _ := closedStore()
		Expect(os.Chmod(filepath.Join(dir, DBFile), 0o400)).To(Succeed())
		msg := refusal(dir)
		Expect(msg).To(ContainSubstring("permission denied"))
		Expect(msg).NotTo(ContainSubstring("delete"))
	})

	It("does not advise deleting a store another process has locked", func() {
		dir, _, _ := closedStore()
		other, err := sql.Open(driverName, dsn(filepath.Join(dir, DBFile), false, spoolCacheKiB))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(other.Close)
		other.SetMaxOpenConns(1)
		_, err = other.Exec(`PRAGMA locking_mode = EXCLUSIVE; UPDATE meta SET value = value`)
		Expect(err).NotTo(HaveOccurred())
		msg := refusal(dir)
		Expect(msg).To(ContainSubstring("locked"))
		Expect(msg).NotTo(ContainSubstring("delete"))
	})

	// The spool can hold deactivations, which nothing sends again: they are to
	// be listed first.
	DescribeTable("says which guide to follow for a damaged spool, not to delete it",
		func(damage func(spool string)) {
			path := filepath.Join(GinkgoT().TempDir(), "spool.db")
			s, err := OpenSpool(path, testLogger())
			Expect(err).NotTo(HaveOccurred())
			Expect(s.Close()).To(Succeed())
			damage(path)
			s, err = OpenSpool(path, testLogger())
			if err == nil {
				Expect(s.Close()).To(Succeed())
			}
			Expect(err).To(MatchError(MatchRegexp(`file is not a database|malformed`)), "the SQLite cause is lost")
			Expect(err).To(MatchError(ContainSubstring("the command spool " + path + ` is damaged: follow "A damaged spool" in docs/user/recovery.md`)))
			Expect(err.Error()).NotTo(Or(ContainSubstring("delete"), ContainSubstring("\n")))
		},
		Entry("not a database", func(spool string) {
			Expect(os.WriteFile(spool, []byte(strings.Repeat("garbage\n", 1024)), 0o600)).To(Succeed())
		}),
		Entry("a damaged schema behind a valid header", func(spool string) {
			scribble(spool, 100, 1000)
		}),
	)

	It("does not call a spool another process has locked damaged", func() {
		path := filepath.Join(GinkgoT().TempDir(), "spool.db")
		other, err := sql.Open(driverName, dsn(path, false, spoolCacheKiB))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(other.Close)
		other.SetMaxOpenConns(1)
		_, err = other.Exec(`PRAGMA locking_mode = EXCLUSIVE; CREATE TABLE t (x)`)
		Expect(err).NotTo(HaveOccurred())
		_, err = OpenSpool(path, testLogger())
		Expect(err).To(MatchError(ContainSubstring("locked")))
		Expect(err.Error()).NotTo(ContainSubstring("damaged"))
	})
})
