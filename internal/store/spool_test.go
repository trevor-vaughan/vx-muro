package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

// spoolRow is NewSpoolRow(e), failing the test on an error.
func spoolRow(t testing.TB, e SpoolEntry) SpoolRow {
	t.Helper()
	r, err := NewSpoolRow(e)
	Expect(err).NotTo(HaveOccurred())
	return r
}

func openSpoolTest(t testing.TB, path string) *Spool {
	t.Helper()
	s, err := OpenSpool(path, testLogger())
	Expect(err).NotTo(HaveOccurred())
	t.Cleanup(func() {
		err2 := s.Close()
		Expect(err2).NotTo(HaveOccurred())
	})
	return s
}

var _ = Describe("spool", func() {
	// Checks that spooled commands, staged collection records included, come back
	// in the order added, after the file is closed and reopened, until deleted.
	It("Spool Keeps Entries In Order Across Reopen", func() {
		t := GinkgoTB()
		path := filepath.Join(t.TempDir(), "sub", "spool.db")
		ctx := context.Background()
		s, err := OpenSpool(path, testLogger())
		Expect(err).NotTo(HaveOccurred())
		recs := []CollectionRecord{{Certname: "a", Type: "Sshkey", Filter: "f", Digest: "d", At: t0,
			Matched: map[wire.Ref]string{{Type: "Sshkey", Title: "b"}: "x"}}}
		var seqs []int64
		var bytes int64
		for i, cmd := range []string{"replace_facts", "replace_catalog", "deactivate_node"} {
			row := spoolRow(t, SpoolEntry{ReceivedAt: t0.Add(time.Duration(i) * time.Second), Command: cmd, Version: "1",
				Certname: "a", Encoding: "gzip", Size: int64(10 + i), Records: recs, Body: []byte(cmd)})
			bytes += row.Size()
			seq, err := s.Add(ctx, row)
			Expect(err).NotTo(HaveOccurred())
			seqs = append(seqs, seq)
		}
		Expect(seqs[0]).To(BeNumerically("<", seqs[1]), "sequence numbers %v not increasing", seqs)
		Expect(seqs[1]).To(BeNumerically("<", seqs[2]), "sequence numbers %v not increasing", seqs)
		Expect(s.Close()).To(Succeed())
		fi, err2 := os.Stat(path)
		Expect(err2).NotTo(HaveOccurred(), "spool file mode: %v, %v", fi, err2)
		Expect(fi.Mode().Perm()).To(BeEquivalentTo(0o600), "spool file mode: %v, %v", fi, err2)
		s = openSpoolTest(t, path)
		st, err := s.Stats(ctx)
		Expect(err).NotTo(HaveOccurred(), "stats %+v, %v", st, err)
		Expect(st.Rows).To(BeEquivalentTo(3), "stats %+v, %v", st, err)
		Expect(st.Bytes).To(BeEquivalentTo(bytes), "stats %+v, %v", st, err)
		Expect(st.Oldest.Equal(t0)).To(BeTrue(), "stats %+v, %v", st, err)
		got, err := s.After(ctx, 0, 10)
		Expect(err).NotTo(HaveOccurred(), "After: %d entries, %v", len(got), err)
		Expect(got).To(HaveLen(3), "After: %d entries, %v", len(got), err)
		Expect(got[1].Command).To(BeEquivalentTo("replace_catalog"), "entry read back as %+v", got[1])
		Expect(got[1].Size).To(BeEquivalentTo(11), "entry read back as %+v", got[1])
		Expect(got[1].Encoding).To(BeEquivalentTo("gzip"), "entry read back as %+v", got[1])
		Expect(string(got[1].Body)).To(BeEquivalentTo("replace_catalog"), "entry read back as %+v", got[1])
		Expect(got[1].Records[0].Matched).To(Equal(recs[0].Matched), "entry read back as %+v", got[1])
		Expect(got[1].Records[0].At.Equal(t0)).To(BeTrue(), "entry read back as %+v", got[1])
		Expect(got[1].Records[0].Filter).To(BeEquivalentTo("f"), "entry read back as %+v", got[1])
		_, err3 := s.Delete(ctx, got[0].Seq)
		Expect(err3).NotTo(HaveOccurred())
		rest, err := s.After(ctx, 0, 10)
		Expect(err).NotTo(HaveOccurred(), "after delete: %+v, %v", rest, err)
		Expect(rest).To(HaveLen(2), "after delete: %+v, %v", rest, err)
		Expect(rest[0].Seq).To(BeEquivalentTo(seqs[1]), "after delete: %+v, %v", rest, err)
		later, _ := s.After(ctx, seqs[1], 10)
		Expect(later).To(HaveLen(1), "After(%d) = %+v", seqs[1], later)
		Expect(later[0].Seq).To(BeEquivalentTo(seqs[2]), "After(%d) = %+v", seqs[1], later)
	})

	// Checks that a row that cannot be read back is returned with its error, not
	// fatal to reading the others.
	It("Spool Unreadable Row Reported", func() {
		t := GinkgoTB()
		s := openSpoolTest(t, filepath.Join(t.TempDir(), "spool.db"))
		ctx := context.Background()
		for range 2 {
			_, err2 := s.Add(ctx, spoolRow(t, SpoolEntry{ReceivedAt: t0, Command: "replace_facts", Version: "5", Certname: "a", Body: []byte("{}")}))
			Expect(err2).NotTo(HaveOccurred())
		}
		_, err2 := s.db.Exec(`UPDATE spool SET records = 'not json' WHERE seq = (SELECT min(seq) FROM spool)`)
		Expect(err2).NotTo(HaveOccurred())
		got, err := s.After(ctx, 0, 10)
		Expect(err).NotTo(HaveOccurred(), "After = %+v, %v; want the first unreadable, the second read", got, err)
		Expect(got).To(HaveLen(2), "After = %+v, %v; want the first unreadable, the second read", got, err)
		Expect(got[0].Err).To(HaveOccurred(), "After = %+v, %v; want the first unreadable, the second read", got, err)
		Expect(got[1].Err).ToNot(HaveOccurred(), "After = %+v, %v; want the first unreadable, the second read", got, err)
	})

	// Checks that a row with a column of the wrong type is returned with its
	// sequence number, which removing it needs, and does not stop later rows.
	It("Spool Wrongly Typed Row Reported", func() {
		t := GinkgoTB()
		s := openSpoolTest(t, filepath.Join(t.TempDir(), "spool.db"))
		ctx := context.Background()
		var seqs []int64
		for range 3 {
			seq, err := s.Add(ctx, spoolRow(t, SpoolEntry{ReceivedAt: t0, Command: "replace_facts", Version: "5", Certname: "a", Body: []byte("{}")}))
			Expect(err).NotTo(HaveOccurred())
			seqs = append(seqs, seq)
		}
		_, err := s.db.Exec(`UPDATE spool SET size = 'not a number' WHERE seq = ?`, seqs[1])
		Expect(err).NotTo(HaveOccurred())
		got, err := s.After(ctx, 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(HaveLen(3))
		Expect(got[1].Err).To(MatchError(ContainSubstring("size")))
		Expect(got[1].Seq).To(Equal(seqs[1]))
		Expect(got[2].Err).ToNot(HaveOccurred())
		Expect(got[2].Seq).To(Equal(seqs[2]))
		Expect(got[2].Certname).To(Equal("a"))
	})

	// Checks that the spool's connection keeps a small page cache of its own,
	// not the store writer's.
	It("Spool Page Cache Is Small", func() {
		t := GinkgoTB()
		s := openSpoolTest(t, filepath.Join(t.TempDir(), "spool.db"))
		var cache int
		Expect(s.db.QueryRow(`PRAGMA cache_size`).Scan(&cache)).To(Succeed())
		Expect(cache).To(Equal(-8192), "spool cache_size, want 8 MiB")
	})

	It("Spool Refuses Other Format", func() {
		t := GinkgoTB()
		path := filepath.Join(t.TempDir(), "spool.db")
		s, err := OpenSpool(path, testLogger())
		Expect(err).NotTo(HaveOccurred())
		_, err2 := s.db.Exec(`PRAGMA user_version = 3`)
		Expect(err2).NotTo(HaveOccurred())
		Expect(s.Close()).To(Succeed())
		_, err3 := OpenSpool(path, testLogger())
		Expect(err3).To(HaveOccurred(), "OpenSpool of another format: %v, want an error naming the file", err3)
		Expect(err3.Error()).To(ContainSubstring("spool "+path+": format 3, this vx-muro uses 2; stop vx-muro and delete the file"),
			"OpenSpool of another format: %v, want an error naming the file", err3)
		// Nothing resends a lost deactivation; the error must not say otherwise.
		_, err4 := OpenSpool(path, testLogger())
		Expect(err4).To(HaveOccurred(), "OpenSpool of another format: %v, want it to say lost deactivations are not resent", err4)
		Expect(err4.Error()).To(ContainSubstring("not deactivations"), "OpenSpool of another format: %v, want it to say lost deactivations are not resent", err4)
		Expect(err4.Error()).To(ContainSubstring(`"A stuck spool" in docs/user/recovery.md`))
	})

	It("keeps each command's sender and counts its bytes", func() {
		t := GinkgoTB()
		s := openSpoolTest(t, filepath.Join(t.TempDir(), "spool.db"))
		ctx := context.Background()
		row := spoolRow(t, SpoolEntry{ReceivedAt: t0, Command: "replace_facts", Version: "5", Certname: "a",
			Sender: "c\u00f6mpiler", Body: []byte("12345")})
		want := int64(len("a") + len("c\u00f6mpiler") + len("12345") + len("[]"))
		Expect(row.Size()).To(Equal(want))
		seq, err := s.Add(ctx, row)
		Expect(err).NotTo(HaveOccurred())
		got, err := s.After(ctx, 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(HaveLen(1))
		Expect(got[0].Sender).To(Equal("c\u00f6mpiler"))
		st, err := s.Stats(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Bytes).To(Equal(want))
		n, err := s.Delete(ctx, seq)
		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(Equal(want))
	})

	// A format-1 spool holds commands answered 200: they must survive the
	// upgrade. Format 1 made its table before it set user_version, so a crash
	// between the two left version 0.
	DescribeTable("migrates a format 1 spool, keeping its commands", func(version int) {
		path := filepath.Join(GinkgoT().TempDir(), "spool.db")
		ctx := context.Background()
		db, err := sql.Open(driverName, dsn(path, false, spoolCacheKiB))
		Expect(err).NotTo(HaveOccurred())
		_, err = db.Exec(`CREATE TABLE spool (
			seq         INTEGER PRIMARY KEY AUTOINCREMENT,
			received_at INTEGER NOT NULL,
			command     TEXT NOT NULL,
			version     TEXT NOT NULL,
			certname    TEXT NOT NULL,
			encoding    TEXT NOT NULL,
			size        INTEGER NOT NULL,
			records     TEXT NOT NULL,
			body        BLOB NOT NULL
		)`)
		Expect(err).NotTo(HaveOccurred())
		_, err = db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, version))
		Expect(err).NotTo(HaveOccurred())
		_, err = db.Exec(`INSERT INTO spool (received_at, command, version, certname, encoding, size, records, body)
			VALUES (?, 'deactivate_node', '3', 'a', 'gzip', 7, '[]', ?)`, t0.UnixMilli(), []byte("body"))
		Expect(err).NotTo(HaveOccurred())
		Expect(db.Close()).To(Succeed())

		for range 2 { // migrated, then opened again
			s, err := OpenSpool(path, testLogger())
			Expect(err).NotTo(HaveOccurred())
			var v int
			Expect(s.db.QueryRow(`PRAGMA user_version`).Scan(&v)).To(Succeed())
			Expect(v).To(Equal(2))
			got, err := s.After(ctx, 0, 10)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(HaveLen(1))
			Expect(got[0].ReceivedAt.Equal(t0)).To(BeTrue())
			got[0].ReceivedAt = time.Time{}
			Expect(got[0]).To(Equal(SpoolEntry{Seq: 1, Command: "deactivate_node", Version: "3", Certname: "a", Encoding: "gzip",
				Size: 7, Records: []CollectionRecord{}, RecordsSize: 2, Body: []byte("body")}))
			Expect(s.Close()).To(Succeed())
		}
		s := openSpoolTest(GinkgoTB(), path)
		_, err = s.Add(ctx, spoolRow(GinkgoTB(), SpoolEntry{ReceivedAt: t0, Command: "replace_facts", Version: "5", Certname: "b",
			Sender: "compiler", Body: []byte("{}")}))
		Expect(err).NotTo(HaveOccurred())
		got, err := s.After(ctx, 1, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(HaveLen(1))
		Expect(got[0].Sender).To(Equal("compiler"))
	},
		Entry("at version 1", 1),
		Entry("at version 0, its version never set", 0),
	)

	// Checks that a spool emptied of a burst gives its disk space back when it is
	// closed empty.
	It("Spool Shrinks When Closed Empty", func() {
		t := GinkgoTB()
		path := filepath.Join(t.TempDir(), "spool.db")
		s, err := OpenSpool(path, testLogger())
		Expect(err).NotTo(HaveOccurred())
		ctx := context.Background()
		body := []byte(strings.Repeat("x", 100<<10))
		var seqs []int64
		for range 50 {
			seq, err := s.Add(ctx, spoolRow(t, SpoolEntry{ReceivedAt: t0, Command: "replace_catalog", Version: "9", Certname: "a", Body: body}))
			Expect(err).NotTo(HaveOccurred())
			seqs = append(seqs, seq)
		}
		for _, seq := range seqs {
			_, err2 := s.Delete(ctx, seq)
			Expect(err2).NotTo(HaveOccurred())
		}
		Expect(s.Close()).To(Succeed())
		fi, err := os.Stat(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(fi.Size()).To(BeNumerically("<=", 256<<10), "empty spool file is %d bytes after close, want its space given back", fi.Size())
	})

	// Checks that Delete returns the size of the row it removed, certname (in
	// bytes, not characters), body and records
	// (0 when the row was already gone), which is what the queue gives back to
	// command_queue_size.
	It("Spool Delete Reports Row Size", func() {
		t := GinkgoTB()
		s := openSpoolTest(t, filepath.Join(t.TempDir(), "spool.db"))
		ctx := context.Background()
		row := spoolRow(t, SpoolEntry{ReceivedAt: t0, Command: "replace_facts", Version: "5", Certname: "h\u00f6st", Body: []byte("12345")})
		seq, err := s.Add(ctx, row)
		Expect(err).NotTo(HaveOccurred())
		n2, err2 := s.Delete(ctx, seq)
		Expect(err2).NotTo(HaveOccurred(), "Delete = %d, %v; want %d (certname, body and no records)", n2, err2, row.Size())
		Expect(n2).To(BeEquivalentTo(row.Size()), "Delete = %d, %v; want %d (certname, body and no records)", n2, err2, row.Size())
		Expect(n2).To(BeEquivalentTo(int64(len("h\u00f6st")+len("12345")+len("[]"))), "Delete = %d, %v; want %d (certname, body and no records)", n2, err2, row.Size())
		n, err3 := s.Delete(ctx, seq)
		Expect(err3).NotTo(HaveOccurred(), "second Delete = %d, %v; want 0", n, err3)
		Expect(n).To(BeEquivalentTo(0), "second Delete = %d, %v; want 0", n, err3)
	})

	// Checks that the spool is never opened through a symbolic link, nor on one
	// of the store's files under another name (a hard link), which would write
	// the spool's table into the store.
	It("Spool Refuses Symlink And Store File", func() {
		t := GinkgoTB()
		dir := t.TempDir()
		st := openTest(t, filepath.Join(dir, "data"))
		target := filepath.Join(dir, "real.db")
		Expect(os.WriteFile(target, nil, 0o600)).To(Succeed())
		link := filepath.Join(dir, "link.db")
		Expect(os.Symlink(target, link)).To(Succeed())
		_, err2 := OpenSpool(link, testLogger(), st.Files()...)
		Expect(err2).To(HaveOccurred(), "spool through a symlink: %v", err2)
		Expect(err2.Error()).To(ContainSubstring("symbolic link"), "spool through a symlink: %v", err2)
		hard := filepath.Join(dir, "hard.db")
		Expect(os.Link(st.Files()[0], hard)).To(Succeed())
		_, err3 := OpenSpool(hard, testLogger(), st.Files()...)
		Expect(err3).To(HaveOccurred(), "spool on the store's file: %v", err3)
		Expect(err3.Error()).To(ContainSubstring("store"), "spool on the store's file: %v", err3)
	})

	DescribeTable("OpenSpool refuses a symlink planted at a spool file and leaves its target alone",
		func(suffix string) {
			t := GinkgoTB()
			path := filepath.Join(t.TempDir(), "spool.db")
			existing := filepath.Join(t.TempDir(), "existing")
			Expect(os.WriteFile(existing, []byte("keep"), 0o644)).To(Succeed())
			Expect(os.Chmod(existing, 0o644)).To(Succeed())
			missing := filepath.Join(t.TempDir(), "missing")
			for _, target := range []string{existing, missing} {
				Expect(os.Symlink(target, path+suffix)).To(Succeed())
				s, err := OpenSpool(path, testLogger())
				if err == nil {
					Expect(s.Close()).To(Succeed())
				}
				Expect(err).To(HaveOccurred(), "OpenSpool followed a symlink at spool.db%s", suffix)
				Expect(err.Error()).To(ContainSubstring(path+suffix), "the refusal does not name the symlink")
				Expect(os.Remove(path + suffix)).To(Succeed())
			}
			fi, err := os.Stat(existing)
			Expect(err).NotTo(HaveOccurred())
			Expect(fi.Mode().Perm()).To(BeEquivalentTo(0o644), "symlink target mode = %o, want unchanged 644", fi.Mode().Perm())
			b, err := os.ReadFile(existing)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(b)).To(Equal("keep"), "symlink target rewritten")
			Expect(missing).NotTo(BeAnExistingFile(), "symlink was followed and its target created")
			// With the links gone the same path opens: nothing else was refused.
			openSpoolTest(t, path)
		},
		Entry("spool", ""),
		Entry("write-ahead log", "-wal"),
		Entry("shared memory", "-shm"),
		Entry("lock file", ".lock"),
	)

	// What a row takes in the spool, as Stats and Delete count it, is its
	// certname, its body and its staged collection records, which for an all-collect-all host are
	// larger than a gzipped catalog.
	It("Spool Counts Records", func() {
		t := GinkgoTB()
		s := openSpoolTest(t, filepath.Join(t.TempDir(), "spool.db"))
		ctx := context.Background()
		rec := CollectionRecord{Certname: "a", Type: "Sshkey", Digest: "d", At: t0, Matched: map[wire.Ref]string{}}
		for i := range 100 {
			rec.Matched[wire.Ref{Type: "Sshkey", Title: fmt.Sprint("k", i)}] = strings.Repeat("0", 64)
		}
		body := []byte("12345")
		seq, err := s.Add(ctx, spoolRow(t, SpoolEntry{ReceivedAt: t0, Command: "replace_catalog", Version: "9", Certname: "a",
			Records: []CollectionRecord{rec}, Body: body}))
		Expect(err).NotTo(HaveOccurred())
		min := int64(len(body) + 100*64)
		st, err := s.Stats(ctx)
		Expect(err).NotTo(HaveOccurred(), "Stats = %+v, %v; want at least %d bytes (body and records)", st, err, min)
		Expect(st.Bytes).To(BeNumerically(">=", min), "Stats = %+v, %v; want at least %d bytes (body and records)", st, err, min)
		n, err2 := s.Delete(ctx, seq)
		Expect(err2).NotTo(HaveOccurred(), "Delete = %d, %v; want %d, as Stats counted it", n, err2, st.Bytes)
		Expect(n).To(BeEquivalentTo(st.Bytes), "Delete = %d, %v; want %d, as Stats counted it", n, err2, st.Bytes)
	})
})

var _ = Describe("SpoolRowSize", func() {
	// All that encoding allocates, garbage included, is about 8 times the
	// text, of which at most 5 is live at once.
	It("covers what encoding staged records takes", func() {
		const queries, refs = 20, 5000
		var recs []CollectionRecord
		for range queries {
			r := CollectionRecord{Certname: "a", Type: "Sshkey", At: t0, Matched: map[wire.Ref]string{}}
			for i := range refs {
				r.Matched[wire.Ref{Type: "Sshkey", Title: fmt.Sprint("key", i)}] = strings.Repeat("0", 64)
			}
			recs = append(recs, r)
		}
		runtime.GC()
		runtime.GC() // empties encoding/json's pool of buffers
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		row := spoolRow(GinkgoTB(), SpoolEntry{Records: recs})
		runtime.ReadMemStats(&after)
		allocated := int64(after.TotalAlloc - before.TotalAlloc)
		const maps = queries * refs * 128 // collect.Staged.Size, about
		besides := SpoolRowSize(maps, row.Size()) - maps
		GinkgoWriter.Printf("%d allocated, %d charged besides the records\n", allocated, besides)
		Expect(allocated).To(BeNumerically("<=", 2*besides))
	})
})
