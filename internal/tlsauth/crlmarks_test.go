package tlsauth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/voxpupuli/vx-muro/internal/metrics"
	"github.com/voxpupuli/vx-muro/internal/testpki"
)

// numberedCRL returns a PEM CRL from ca with the given CRL number.
func numberedCRL(ca *testpki.CA, number int64, thisUpdate time.Time, revoked ...*x509.Certificate) []byte {
	GinkgoHelper()
	entries := make([]x509.RevocationListEntry, len(revoked))
	for i, c := range revoked {
		entries[i] = x509.RevocationListEntry{SerialNumber: c.SerialNumber, RevocationTime: thisUpdate}
	}
	der, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number: big.NewInt(number), ThisUpdate: thisUpdate, NextUpdate: thisUpdate.Add(24 * time.Hour),
		RevokedCertificateEntries: entries,
	}, ca.Cert, ca.Key)
	Expect(err).NotTo(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: der})
}

var _ = Describe("CRL marks", func() {
	const olderThanMarks = "older than the newest one vx-muro has accepted"
	var (
		ca, other  *testpki.CA
		victim     testpki.Leaf
		now        time.Time
		dir, marks string
		source     string
		logs       *bytes.Buffer
	)

	BeforeEach(func() {
		t := GinkgoTB()
		ca, other = testpki.NewCA(t, "first ca"), testpki.NewCA(t, "second ca")
		victim = ca.Leaf(t, "victim")
		now = time.Now()
		dir = t.TempDir()
		marks = filepath.Join(dir, MarksFile)
		source = filepath.Join(t.TempDir(), "crl.pem")
		logs = &bytes.Buffer{}
	})

	open := func(trust ...*testpki.CA) (*CRLStore, error) {
		certs := make([]*x509.Certificate, len(trust))
		for i, c := range trust {
			certs[i] = c.Cert
		}
		return NewCRLStore(source, time.Hour, marks, certs, nil, tls.VersionTLS13,
			metrics.New(prometheus.NewRegistry()), slog.New(slog.NewTextHandler(logs, nil)))
	}
	// restart returns a new store on the same marks, as a restart makes.
	restart := func(trust ...*testpki.CA) *CRLStore {
		GinkgoHelper()
		s, err := open(trust...)
		Expect(err).NotTo(HaveOccurred())
		return s
	}
	refresh := func(s *CRLStore, crls ...[]byte) error {
		GinkgoHelper()
		Expect(os.WriteFile(source, bytes.Join(crls, nil), 0o600)).To(Succeed())
		return s.Refresh(context.Background())
	}

	Describe("after a restart", func() {
		It("refuses an older CRL number, whatever its ThisUpdate", func() {
			Expect(refresh(restart(ca), numberedCRL(ca, 9, now, victim.Cert))).To(Succeed())
			s := restart(ca)
			Expect(refresh(s, numberedCRL(ca, 8, now.Add(time.Hour)))).To(MatchError(And(
				ContainSubstring("first ca"), ContainSubstring(olderThanMarks),
				ContainSubstring(marks), ContainSubstring("see docs/user/recovery.md"))))
			_, err := s.Revoked(victim.Cert, ca.Cert)
			Expect(err).To(HaveOccurred(), "answered from a refused CRL")
		})

		It("accepts the same and a newer CRL, and then refuses the one before", func() {
			Expect(refresh(restart(ca), numberedCRL(ca, 9, now))).To(Succeed())
			s := restart(ca)
			Expect(refresh(s, numberedCRL(ca, 9, now))).To(Succeed())
			Expect(refresh(s, numberedCRL(ca, 10, now))).To(Succeed())
			Expect(refresh(s, numberedCRL(ca, 9, now))).NotTo(Succeed(), "while running")
			Expect(refresh(restart(ca), numberedCRL(ca, 9, now))).To(MatchError(ContainSubstring(olderThanMarks)))
		})

		It("compares ThisUpdate without CRL numbers", func() {
			Expect(refresh(restart(ca), crlWithoutAKI(ca, now))).To(Succeed())
			s := restart(ca)
			Expect(refresh(s, crlWithoutAKI(ca, now.Add(-time.Minute)))).To(MatchError(ContainSubstring(olderThanMarks)))
			Expect(refresh(s, crlWithoutAKI(ca, now))).To(Succeed())
			Expect(refresh(s, crlWithoutAKI(ca, now.Add(time.Minute)))).To(Succeed())
			Expect(refresh(restart(ca), crlWithoutAKI(ca, now))).To(MatchError(ContainSubstring(olderThanMarks)))
		})

		It("keeps the later ThisUpdate of two CRLs with one number", func() {
			Expect(refresh(restart(ca), numberedCRL(ca, 9, now))).To(Succeed())
			s := restart(ca)
			Expect(refresh(s, numberedCRL(ca, 9, now.Add(-time.Hour)))).To(Succeed())
			// Without a number, only the time tells that this one is older.
			between := crlWithoutAKI(ca, now.Add(-time.Minute))
			Expect(refresh(s, between)).To(MatchError(ContainSubstring(olderThanMarks)))
			Expect(refresh(restart(ca), between)).To(MatchError(ContainSubstring(olderThanMarks)))
		})

		DescribeTable("with two CAs refuses when one is older, and names it",
			func(first, second int64, older, fine string) {
				Expect(refresh(restart(ca, other), numberedCRL(ca, 9, now), numberedCRL(other, 9, now))).To(Succeed())
				err := refresh(restart(ca, other), numberedCRL(ca, first, now), numberedCRL(other, second, now))
				Expect(err).To(MatchError(And(ContainSubstring(olderThanMarks), ContainSubstring(older))))
				Expect(err.Error()).NotTo(ContainSubstring(fine))
			},
			Entry("the first", int64(8), int64(10), "first ca", "second ca"),
			Entry("the second", int64(10), int64(8), "second ca", "first ca"),
		)

		It("accepts a CA the marks do not know, and keeps the mark of one that is gone", func() {
			Expect(refresh(restart(ca), numberedCRL(ca, 9, now))).To(Succeed())
			Expect(refresh(restart(other), numberedCRL(other, 3, now))).To(Succeed(), "unknown CA")
			// The first CA comes back while vx-muro runs, then after a restart.
			s := restart(ca, other)
			Expect(refresh(s, numberedCRL(other, 3, now))).To(Succeed())
			Expect(refresh(s, numberedCRL(other, 3, now), numberedCRL(ca, 8, now))).To(MatchError(And(
				ContainSubstring(olderThanMarks), ContainSubstring("first ca"))))
			Expect(refresh(restart(ca), numberedCRL(ca, 8, now))).To(MatchError(ContainSubstring(olderThanMarks)))
			Expect(refresh(restart(other), numberedCRL(other, 2, now))).To(MatchError(ContainSubstring(olderThanMarks)))
		})
	})

	Describe("the file", func() {
		edit := func(pattern, replacement string) func(string) string {
			return func(valid string) string {
				return regexp.MustCompile(pattern).ReplaceAllString(valid, replacement)
			}
		}

		It("is created with mode 0600 in the documented format", func() {
			Expect(refresh(restart(ca, other), numberedCRL(ca, 9, now), crlWithoutAKI(other, now))).To(Succeed())
			info, err := os.Lstat(marks)
			Expect(err).NotTo(HaveOccurred())
			Expect(info.Mode()).To(Equal(os.FileMode(0o600)))
			data, err := os.ReadFile(marks)
			Expect(err).NotTo(HaveOccurred())
			var got struct {
				Format  int
				Issuers []map[string]string
			}
			Expect(json.Unmarshal(data, &got)).To(Succeed())
			Expect(got.Format).To(Equal(1))
			mark := func(ca *testpki.CA) map[string]string {
				return map[string]string{
					"subject": base64.StdEncoding.EncodeToString(ca.Cert.RawSubject),
					"key_id":  hex.EncodeToString(ca.Cert.SubjectKeyId), "name": issuerName(ca.Cert),
					"this_update": now.UTC().Truncate(time.Second).Format(time.RFC3339),
				}
			}
			first := mark(ca)
			first["number"] = "9"
			Expect(got.Issuers).To(ConsistOf(first, mark(other)))
			Expect(os.ReadDir(dir)).To(HaveLen(1), "a temporary file is left")
		})

		DescribeTable("is refused, naming it, when it is",
			func(content func(valid string) string, cause string) {
				Expect(refresh(restart(ca), numberedCRL(ca, 9, now))).To(Succeed())
				valid, err := os.ReadFile(marks)
				Expect(err).NotTo(HaveOccurred())
				bad := content(string(valid))
				Expect(bad).NotTo(Equal(string(valid)))
				Expect(os.WriteFile(marks, []byte(bad), 0o600)).To(Succeed())
				_, err = open(ca)
				Expect(err).To(MatchError(And(ContainSubstring(marks), ContainSubstring(cause),
					ContainSubstring("see docs/user/recovery.md"))))
				Expect(os.ReadFile(marks)).To(BeEquivalentTo(bad), "the refused file was changed")
			},
			Entry("empty", func(string) string { return "" }, "JSON"),
			Entry("truncated", func(v string) string { return v[:len(v)/2] }, "JSON"),
			Entry("not JSON", func(string) string { return "marks" }, "invalid character"),
			Entry("followed by more", func(v string) string { return v + "{}" }, "after top-level value"),
			Entry("of an unknown format", edit(`"format":1`, `"format":2,"new":1`), "format 2"),
			Entry("without a format", func(string) string { return "{}" }, "format 0"),
			Entry("without issuers", func(string) string { return `{"format":1}` }, "no issuers"),
			Entry("holding an unknown field", edit(`"number"`, `"numbr"`), "numbr"),
			Entry("missing a subject", edit(`"subject":"[^"]*"`, `"subject":""`), "no subject"),
			Entry("holding a bad key id", edit(`"key_id":"`, `"key_id":"x`), "key_id"),
			Entry("holding a bad number", edit(`"number":"9"`, `"number":""`), "number"),
			Entry("missing a time", edit(`,"this_update":"[^"]*"`, ""), "no this_update"),
			Entry("naming a CA twice", edit(`\[(.*)\]`, "[$1,$1]"), "twice"),
		)

		DescribeTable("is refused when it is a symbolic link",
			func(target func() string) {
				Expect(os.Symlink(target(), marks)).To(Succeed())
				_, err := open(ca)
				Expect(err).To(MatchError(And(ContainSubstring(marks), ContainSubstring("symbolic link"))))
			},
			Entry("to nothing", func() string { return filepath.Join(dir, "absent") }),
			Entry("to a valid file", func() string {
				Expect(refresh(restart(ca), numberedCRL(ca, 9, now))).To(Succeed())
				moved := filepath.Join(dir, "moved")
				Expect(os.Rename(marks, moved)).To(Succeed())
				return moved
			}),
		)

		It("is refused when it cannot be read", func() {
			if os.Geteuid() == 0 {
				Skip("root may read any file")
			}
			Expect(refresh(restart(ca), numberedCRL(ca, 9, now))).To(Succeed())
			Expect(os.Chmod(marks, 0)).To(Succeed())
			_, err := open(ca)
			Expect(err).To(MatchError(And(ContainSubstring(marks), ContainSubstring("permission denied"),
				ContainSubstring("see docs/user/recovery.md"))))
		})

		It("is refused when it is a directory", func() {
			Expect(os.Mkdir(marks, 0o700)).To(Succeed())
			_, err := open(ca)
			Expect(err).To(MatchError(And(ContainSubstring(marks), ContainSubstring("is a directory"),
				ContainSubstring("see docs/user/recovery.md"))))
		})

		It("is not rewritten while the marks are unchanged", func() {
			s := restart(ca)
			Expect(refresh(s, numberedCRL(ca, 9, now))).To(Succeed())
			before, err := os.Stat(marks)
			Expect(err).NotTo(HaveOccurred())
			Expect(refresh(s, numberedCRL(ca, 9, now))).To(Succeed())
			Expect(refresh(restart(ca), numberedCRL(ca, 9, now))).To(Succeed())
			after, err := os.Stat(marks)
			Expect(err).NotTo(HaveOccurred())
			Expect(os.SameFile(before, after)).To(BeTrue(), "the file was replaced")
			Expect(after.ModTime()).To(Equal(before.ModTime()))
		})

		It("that cannot be saved never holds up a revocation, and is retried", func() {
			if os.Geteuid() == 0 {
				Skip("root may write any directory")
			}
			s := restart(ca)
			Expect(refresh(s, numberedCRL(ca, 9, now))).To(Succeed())
			Expect(os.Chmod(dir, 0o500)).To(Succeed())
			DeferCleanup(os.Chmod, dir, os.FileMode(0o700))

			newer := numberedCRL(ca, 10, now, victim.Cert)
			for want := 1; want <= 2; want++ { // the second CRL is unchanged
				Expect(refresh(s, newer)).To(Succeed())
				wantStillRevoked(s, victim.Cert, ca.Cert)
				Expect(strings.Count(logs.String(), "level=WARN")).To(Equal(want), logs.String())
				Expect(strings.Count(logs.String(), "CRL rollback protection not saved")).To(Equal(want), logs.String())
			}

			Expect(os.Chmod(dir, 0o700)).To(Succeed())
			Expect(refresh(s, newer)).To(Succeed())
			Expect(strings.Count(logs.String(), "level=WARN")).To(Equal(2), logs.String())
			Expect(refresh(restart(ca), numberedCRL(ca, 9, now))).To(MatchError(ContainSubstring(olderThanMarks)))
		})

		It("is written over a temporary file a crash left, but not through a link there", func() {
			tmp := marks + ".tmp"
			Expect(os.WriteFile(tmp, bytes.Repeat([]byte("x"), 4096), 0o644)).To(Succeed())
			s := restart(ca)
			Expect(refresh(s, numberedCRL(ca, 9, now))).To(Succeed())
			info, err := os.Lstat(marks)
			Expect(err).NotTo(HaveOccurred())
			Expect(info.Mode()).To(Equal(os.FileMode(0o600)))
			restart(ca) // reads it

			target := testpki.WriteFile(GinkgoTB(), GinkgoTB().TempDir(), "target", []byte("keep"))
			Expect(os.Symlink(target, tmp)).To(Succeed())
			Expect(refresh(s, numberedCRL(ca, 10, now))).To(Succeed())
			Expect(logs.String()).To(ContainSubstring("CRL rollback protection not saved"))
			Expect(os.ReadFile(target)).To(BeEquivalentTo("keep"))
		})
	})

	// Closing the connections a new CRL revokes must not wait for the disk.
	It("Run saves the marks only after onRefresh", func() {
		Expect(os.WriteFile(source, numberedCRL(ca, 9, now), 0o600)).To(Succeed())
		s := restart(ca)
		s.refresh = 10 * time.Millisecond
		ctx, cancel := context.WithCancel(context.Background())
		DeferCleanup(cancel)
		done, saved := make(chan struct{}), make(chan bool, 1)
		go func() {
			defer GinkgoRecover()
			defer close(done)
			s.Run(ctx, func() {
				_, err := os.Lstat(marks)
				select {
				case saved <- err == nil:
				default:
				}
			})
		}()
		var first bool
		Eventually(saved).Should(Receive(&first))
		Expect(first).To(BeFalse(), "marks saved before onRefresh")
		Eventually(marks).Should(BeAnExistingFile())
		cancel()
		Eventually(done).Should(BeClosed())
	})
})
