package pdbapi

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/voxpupuli/vx-muro/internal/collect"
	"github.com/voxpupuli/vx-muro/internal/config"
	"github.com/voxpupuli/vx-muro/internal/metrics"
	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/testenv"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

type record struct {
	certname, typ, filter, digest string
	rows                          []collect.Row
	matched                       map[wire.Ref]string
}

type fakeRecorder struct {
	mu   sync.Mutex
	recs []record
}

// Record keeps the rows: those the host was sent.
func (f *fakeRecorder) Record(q collect.Query, digest string, _ collect.View, rows []collect.Row) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recs = append(f.recs, record{q.ExcludeHost, q.Type, collect.FilterString(q.Filter), digest, rows, nil})
	return true
}

// stage stages a collection by certname of typ with the canonical filter
// filter and digest, as if answered from an empty index.
func (f *fakeRecorder) stage(certname, typ, filter, digest string) {
	f.stageMatched(certname, typ, filter, digest, nil)
}

// stageMatched is stage with the matched set Take gives the record.
func (f *fakeRecorder) stageMatched(certname, typ, filter, digest string, matched map[wire.Ref]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recs = append(f.recs, record{certname, typ, filter, digest, nil, matched})
}

// Staged says nothing of the records' size; the specs of that use the real
// collect.Staging.
func (f *fakeRecorder) Staged(certname string) collect.Staged {
	return collect.Staged{Take: func() []store.CollectionRecord { return f.Take(certname) }}
}

// Take removes what it returns, as collect.Staged.Take does.
func (f *fakeRecorder) Take(certname string) []store.CollectionRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []store.CollectionRecord{}
	f.recs = slices.DeleteFunc(f.recs, func(r record) bool {
		if r.certname != certname {
			return false
		}
		out = append(out, store.CollectionRecord{Certname: r.certname, Type: r.typ, Filter: r.filter, Digest: r.digest, Matched: r.matched})
		return true
	})
	return out
}

type env struct {
	h   http.Handler
	api *api
	st  *store.Store
	idx *collect.Index
	rec *fakeRecorder
	m   *metrics.Metrics
	q   *Queue // nil unless command_ack is queued
}

const testMax = 64 << 10

func newEnv(t testing.TB) *env {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := store.Open(t.TempDir(), 4, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	e := &env{st: st, idx: collect.NewIndex(), rec: &fakeRecorder{}, m: metrics.New(prometheus.NewRegistry())}
	cfg := config.Config{WriteTimeout: testenv.Patience, MaxRequestBytes: testMax}
	var err2 error
	if e.h, e.q, err2 = New(st, e.idx, e.rec, cfg, e.m, log); err2 != nil {
		t.Fatal(err2)
	}
	e.api = e.h.(*api)
	return e
}

func gz(b []byte) []byte {
	GinkgoHelper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := zw.Write(b)
	Expect(err).NotTo(HaveOccurred())
	Expect(zw.Close()).To(Succeed())
	return buf.Bytes()
}

// cmdRequest builds a command POST as the terminus does: underscores in the
// command name, gzip body, X-Uncompressed-Length.
func cmdRequest(command, version, certname string, body []byte) *http.Request {
	GinkgoHelper()
	q := url.Values{"command": {command}, "version": {version}, "certname": {certname},
		"producer-timestamp": {"2026-12-16T10:00:00.000Z"}}
	r := httptest.NewRequest(http.MethodPost, "/pdb/cmd/v1?"+q.Encode(), bytes.NewReader(gz(body)))
	r.Header.Set("Content-Encoding", "gzip")
	r.Header.Set("Content-Type", "application/json; charset=utf-8")
	r.Header.Set("X-Uncompressed-Length", fmt.Sprint(len(body)))
	return r
}

// negativeLength is a valid facts command that declares a negative size.
func negativeLength(certname string) *http.Request {
	GinkgoHelper()
	r := cmdRequest("replace_facts", "5", certname, factsBody(certname, 0, `{}`))
	r.Header.Set("X-Uncompressed-Length", "-1")
	return r
}

// gzipBomb is a small facts command that inflates far past testMax: valid
// JSON, then whitespace. A hostile client would not announce its size.
func gzipBomb(certname string) *http.Request {
	GinkgoHelper()
	r := cmdRequest("replace_facts", "5", certname, append(factsBody(certname, 0, `{}`), bytes.Repeat([]byte(" "), 10*testMax)...))
	r.Header.Del("X-Uncompressed-Length")
	Expect(r.ContentLength).To(BeNumerically("<=", 2048), "bomb compressed size")
	return r
}

func (e *env) do(r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	return w
}

func (e *env) send(command, version, certname string, body []byte) *httptest.ResponseRecorder {
	GinkgoHelper()
	return e.do(cmdRequest(command, version, certname, body))
}

func (e *env) mustSend(command, version, certname string, body []byte) {
	GinkgoHelper()
	w := e.send(command, version, certname, body)
	Expect(w.Code).To(Equal(http.StatusOK), "%s %s: %s", command, certname, w.Body)
}

func (e *env) get(path string) *httptest.ResponseRecorder {
	return e.do(httptest.NewRequest(http.MethodGet, path, nil))
}

func ts(minutes int) string {
	return time.Date(2026, 12, 16, 10, minutes, 0, 0, time.UTC).Format("2006-01-02T15:04:05.000Z")
}

func factsBody(certname string, minutes int, values string) []byte {
	return fmt.Appendf(nil, `{"certname":%q,"environment":"production","producer_timestamp":%q,"producer":"puppet","values":%s}`,
		certname, ts(minutes), values)
}

// expandingFacts are values well within testMax whose leaves, each under the
// one long name, would take several hundred megabytes.
func expandingFacts() string {
	return fmt.Sprintf(`{%q:[0%s]}`, strings.Repeat("k", testMax/2), strings.Repeat(",0", testMax/5))
}

// leafyFacts is a facts document of about 32 MB, the default
// max_request_bytes, that is one array of element.
func leafyFacts(certname, element string) []byte {
	return factsBody(certname, 0, `{"a":[`+strings.Repeat(element+",", 32_000_000/(len(element)+1)-100)+element+`]}`)
}

// fill repeats element, comma separated, to a little under 32 MB.
func fill(element string) string {
	return strings.Repeat(element+",", 32_000_000/(len(element)+1)-100) + element
}

// The hostile documents: 32 MB each, and a few kilobytes of gzip.
var hostile = map[string]func() (command, version string, body []byte){
	"resources that are not objects": func() (string, string, []byte) {
		return "replace_catalog", "9", catalogBody("a", 0, fill(`0`))
	},
	"edges that are not objects": func() (string, string, []byte) {
		return "replace_catalog", "9", bytes.Replace(catalogBody("a", 0), []byte(`"edges":[]`), []byte(`"edges":[`+fill(`0`)+`]`), 1)
	},
	"tags": func() (string, string, []byte) {
		return "replace_catalog", "9", catalogBody("a", 0, `{"type":"A","title":"t","tags":[`+fill(`"a"`)+`],"exported":false,"parameters":{}}`)
	},
	"parameters": func() (string, string, []byte) {
		return "replace_catalog", "9", catalogBody("a", 0, `{"type":"A","title":"t","tags":[],"exported":false,"parameters":{`+fill(`"":0`)+`}}`)
	},
	"objects of one number": func() (string, string, []byte) {
		return "replace_catalog", "9", catalogBody("a", 0, `{"type":"A","title":"t","tags":[],"exported":false,"parameters":{"p":[`+fill(`{"":0}`)+`]}}`)
	},
	"a deactivation that is an array": func() (string, string, []byte) {
		return "deactivate_node", "3", []byte(`{"certname":[` + fill(`0`) + `]}`)
	},
	"a deactivation of a long name": func() (string, string, []byte) {
		return "deactivate_node", "3", []byte(`{"certname":"` + strings.Repeat("a", 32_000_000) + `"}`)
	},
}

// deepFacts is a fact nested one level deeper than accepted.
func deepFacts() string {
	return `{"deep":` + strings.Repeat("[", wire.MaxNesting+1) + strings.Repeat("]", wire.MaxNesting+1) + `}`
}

func catalogBody(certname string, minutes int, resources ...string) []byte {
	return fmt.Appendf(nil, `{"certname":%q,"version":"1","environment":"production","producer_timestamp":%q,"producer":"puppet",`+
		`"transaction_uuid":null,"catalog_uuid":null,"code_id":null,"job_id":null,"edges":[],"resources":[%s]}`,
		certname, ts(minutes), strings.Join(resources, ","))
}

func deactivateBody(certname string, minutes int) []byte {
	return fmt.Appendf(nil, `{"certname":%q,"producer_timestamp":%q}`, certname, ts(minutes))
}

// wantError checks code, JSON content type and a one-line {"error":...} body
// containing every fragment.
func wantError(w *httptest.ResponseRecorder, code int, fragments ...string) {
	GinkgoHelper()
	Expect(w.Code).To(Equal(code), "status (body %s)", w.Body)
	Expect(w.Header().Get("Content-Type")).To(Equal("application/json"))
	body := strings.TrimSuffix(w.Body.String(), "\n")
	Expect(body).NotTo(ContainSubstring("\n"), "error body is not one line")
	var m map[string]string
	err := json.Unmarshal([]byte(body), &m)
	Expect(err).NotTo(HaveOccurred(), "error body = %q, want {\"error\":...}", body)
	Expect(m).To(HaveLen(1), "error body = %q, want {\"error\":...}", body)
	Expect(m["error"]).NotTo(BeEmpty(), "error body = %q, want {\"error\":...}", body)
	for _, f := range fragments {
		Expect(m["error"]).To(ContainSubstring(f))
	}
}

var uuidV4 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func wantUUID(w *httptest.ResponseRecorder) string {
	GinkgoHelper()
	Expect(w.Code).To(Equal(http.StatusOK), "body %s", w.Body)
	var resp map[string]string
	err := json.Unmarshal(w.Body.Bytes(), &resp)
	Expect(err).NotTo(HaveOccurred(), "body = %s, want {\"uuid\":<v4>}", w.Body)
	Expect(resp).To(HaveLen(1), "body = %s, want {\"uuid\":<v4>}", w.Body)
	Expect(resp["uuid"]).To(MatchRegexp(uuidV4.String()), "body = %s, want {\"uuid\":<v4>}", w.Body)
	return resp["uuid"]
}

// blockWriter occupies the store's writer until the returned func is called.
func blockWriter(st *store.Store) (release func()) {
	started, unblock, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		_ = st.Submit(context.Background(), time.Now().Add(time.Minute), func(context.Context, *sql.Tx) (func(), error) {
			close(started)
			<-unblock
			return nil, nil
		})
	}()
	<-started
	var once sync.Once
	release = func() { once.Do(func() { close(unblock); <-done }) }
	DeferCleanup(release)
	return release
}

const commandURL = "/pdb/cmd/v1?command=replace_facts&version=5&certname=a"

var _ = Describe("commands", func() {
	var e *env
	BeforeEach(func() { e = newEnv(GinkgoTB()) })

	It("stores replace_facts over gzip and identity, and ignores older facts", func() {
		u1 := wantUUID(e.send("replace_facts", "5", "a", factsBody("a", 0, `{"kernel":"Linux","big":18446744073709551616}`)))

		vals, envName, found, err := e.st.Facts(context.Background(), "a")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(envName).To(Equal("production"))
		Expect(vals["kernel"]).To(Equal("Linux"))
		Expect(fmt.Sprint(vals["big"])).To(Equal("18446744073709551616"))

		// Identity encoding and the space form of the command name are accepted too.
		r := httptest.NewRequest(http.MethodPost, "/pdb/cmd/v1?command=replace+facts&version=5&certname=a",
			bytes.NewReader(factsBody("a", 1, `{"kernel":"BSD"}`)))
		u2 := wantUUID(e.do(r))
		Expect(u2).NotTo(Equal(u1), "uuids repeat")
		vals, _, _, _ = e.st.Facts(context.Background(), "a")
		Expect(vals["kernel"]).To(Equal("BSD"), "identity-encoded facts not stored")

		// Older facts: answered 200, not applied.
		wantUUID(e.send("replace_facts", "5", "a", factsBody("a", 0, `{"kernel":"Old"}`)))
		vals, _, _, _ = e.st.Facts(context.Background(), "a")
		Expect(vals["kernel"]).To(Equal("BSD"), "older facts applied")
		Expect(testutil.CollectAndCount(e.m.CommandDuration)).To(Equal(1), "command duration series")
	})

	DescribeTable("refuses an unsupported command or version with 400",
		func(command, version string) {
			w := e.send(command, version, "a", factsBody("a", 0, `{}`))
			wantError(w, http.StatusBadRequest, command, "version "+fmt.Sprintf("%q", version))
			Expect(testutil.ToFloat64(e.m.CommandsRefused.WithLabelValues("unsupported"))).To(Equal(1.0), "refused{unsupported}")
		},
		Entry("replace_catalog version 8", "replace_catalog", "8"),
		Entry("replace_facts version 4", "replace_facts", "4"),
		Entry("replace_facts empty version", "replace_facts", ""),
		Entry("unknown command frobnicate", "frobnicate", "1"),
		Entry("empty command and version", "", ""),
	)

	DescribeTable("refuses store_report with 400",
		func(version string) {
			w := e.send("store_report", version, "a", []byte(`{}`))
			wantError(w, http.StatusBadRequest)
			Expect(strings.TrimSpace(w.Body.String())).To(Equal(`{"error":"store report is not supported: vx-muro does not keep reports"}`))
			Expect(testutil.ToFloat64(e.m.CommandsRefused.WithLabelValues(refusedStoreReport))).To(Equal(1.0), "refused{store_report}")
		},
		Entry("version 8", "8"),
		Entry("version 5", "5"),
		Entry("version x", "x"),
	)

	It("refuses the space form of store report with 400", func() {
		r := httptest.NewRequest(http.MethodPost, "/pdb/cmd/v1?command=store%20report&version=8&certname=a", strings.NewReader(`{}`))
		wantError(e.do(r), http.StatusBadRequest, "store report is not supported")
	})

	It("accepts replace_catalog_inputs without storing it, and refuses bad documents", func() {
		wantUUID(e.send("replace_catalog_inputs", "1", "a",
			[]byte(`{"certname":"a","catalog_uuid":"x","producer_timestamp":"2026-12-16T10:00:00.000Z","inputs":[["hiera","k"]]}`)))
		_, found, _ := e.st.Host(context.Background(), "a")
		Expect(found).To(BeFalse(), "catalog inputs were stored")
		wantError(e.send("replace_catalog_inputs", "1", "a", []byte(`{"certname":"b"}`)), http.StatusBadRequest, "certname")
		wantError(e.send("replace_catalog_inputs", "1", "a", []byte(`{"certname":"a"`)), http.StatusBadRequest, "replace_catalog_inputs")
		wantError(e.send("replace_catalog_inputs", "1", "a", []byte(`{"certname":"a"} {}`)), http.StatusBadRequest, "replace_catalog_inputs")
	})

	DescribeTable("refuses an invalid document with 400",
		func(build func() *http.Request, fragments ...string) {
			wantError(e.do(build()), http.StatusBadRequest, fragments...)
			_, found, _ := e.st.Host(context.Background(), "a")
			Expect(found).To(BeFalse(), "an invalid command was stored")
			Expect(testutil.ToFloat64(e.m.CommandsRefused.WithLabelValues("invalid"))).To(Equal(1.0), "refused{invalid}")
		},
		Entry("replace_facts without values", func() *http.Request {
			return cmdRequest("replace_facts", "5", "a", []byte(`{"certname":"a"}`))
		}, "replace_facts"),
		Entry("replace_catalog that is an array", func() *http.Request {
			return cmdRequest("replace_catalog", "9", "a", []byte(`[]`))
		}, "replace_catalog"),
		Entry("deactivate_node that is not JSON", func() *http.Request {
			return cmdRequest("deactivate_node", "3", "a", []byte(`nope`))
		}, "deactivate_node"),
		Entry("certname in the query string differs from the payload's", func() *http.Request {
			return cmdRequest("replace_facts", "5", "b", factsBody("a", 0, `{}`))
		}, `"b"`, `"a"`),
		Entry("certname missing from the query string", func() *http.Request {
			return cmdRequest("replace_facts", "5", "", factsBody("a", 0, `{}`))
		}, "certname"),
		Entry("Content-Encoding br", func() *http.Request {
			r := cmdRequest("replace_facts", "5", "a", factsBody("a", 0, `{}`))
			r.Header.Set("Content-Encoding", "br")
			return r
		}, "br"),
		Entry("gzip encoding over a body that is not gzip", func() *http.Request {
			r := httptest.NewRequest(http.MethodPost, commandURL, strings.NewReader("not gzip"))
			r.Header.Set("Content-Encoding", "gzip")
			return r
		}, "gzip"),
		Entry("X-Uncompressed-Length that is not a number", func() *http.Request {
			r := cmdRequest("replace_facts", "5", "a", factsBody("a", 0, `{}`))
			r.Header.Set("X-Uncompressed-Length", "lots")
			return r
		}, "X-Uncompressed-Length"),
		Entry("X-Uncompressed-Length that is negative", func() *http.Request {
			return negativeLength("a")
		}, "X-Uncompressed-Length"),
	)

	// The name of a file Puppet keeps for the host holds its certname, so
	// none is longer than a file name.
	DescribeTable("refuses a certname longer than any real one, in both modes",
		func(queued bool) {
			if queued {
				e = newQueuedEnv(1<<20, testenv.Patience, nil)
			}
			longest := strings.Repeat("h", maxCertname)
			wantUUID(e.send("replace_facts", "5", longest, factsBody(longest, 0, `{}`)))
			eventually("the longest stored", func() bool { return e.hasHost(longest) })
			wantError(e.send("replace_facts", "5", longest+"h", factsBody(longest+"h", 0, `{}`)),
				http.StatusBadRequest, "certname", "256 bytes", "255")
			Expect(testutil.ToFloat64(e.m.CommandsRefused.WithLabelValues(refusedInvalid))).To(Equal(1.0), "refused{invalid}")
			if queued {
				eventually("nothing left in the spool", queueEmpty(e.q))
			}
			Expect(e.hasHost(longest+"h")).To(BeFalse(), "stored")
		},
		Entry("committed", false),
		Entry("queued", true),
	)

	Describe("a body over max_request_bytes", func() {
		var noise []byte
		BeforeEach(func() {
			// Random bytes do not compress.
			noise = make([]byte, testMax+1)
			_, err := rand.Read(noise)
			Expect(err).NotTo(HaveOccurred())
		})

		DescribeTable("is refused with 413",
			func(build func() *http.Request, fragments ...string) {
				wantError(e.do(build()), http.StatusRequestEntityTooLarge, fragments...)
				Expect(testutil.ToFloat64(e.m.CommandsRefused.WithLabelValues("too_large"))).To(Equal(1.0), "refused{too_large}")
			},
			Entry("identity body over the limit", func() *http.Request {
				big := factsBody("a", 0, fmt.Sprintf(`{"x":%q}`, strings.Repeat("y", testMax)))
				return httptest.NewRequest(http.MethodPost, commandURL, bytes.NewReader(big))
			}),
			Entry("compressed body over the limit", func() *http.Request {
				Expect(len(gz(noise))).To(BeNumerically(">", testMax), "test body does not compress over the limit")
				r := httptest.NewRequest(http.MethodPost, commandURL, bytes.NewReader(gz(noise)))
				r.Header.Set("Content-Encoding", "gzip")
				return r
			}),
			Entry("identity body over the limit, without a Content-Length", func() *http.Request {
				big := factsBody("a", 0, fmt.Sprintf(`{"x":%q}`, strings.Repeat("y", testMax)))
				r := httptest.NewRequest(http.MethodPost, commandURL, bytes.NewReader(big))
				r.ContentLength = -1
				return r
			}),
			Entry("compressed body over the limit, without a Content-Length", func() *http.Request {
				r := httptest.NewRequest(http.MethodPost, commandURL,
					bytes.NewReader(gz(factsBody("a", 0, fmt.Sprintf(`{"x":%q}`, base64.StdEncoding.EncodeToString(noise))))))
				r.Header.Set("Content-Encoding", "gzip")
				r.ContentLength = -1
				return r
			}),
			Entry("announced X-Uncompressed-Length over the limit, refused before reading", func() *http.Request {
				r := cmdRequest("replace_facts", "5", "a", factsBody("a", 0, `{}`))
				r.Header.Set("X-Uncompressed-Length", fmt.Sprint(testMax+1))
				return r
			}, "X-Uncompressed-Length"),
		)
	})

	It("accepts a body exactly at max_request_bytes", func() {
		pad := testMax - len(factsBody("a", 0, `{"x":""}`))
		wantUUID(e.send("replace_facts", "5", "a", factsBody("a", 0, fmt.Sprintf(`{"x":%q}`, strings.Repeat("y", pad)))))
		Expect(testutil.ToFloat64(e.m.CommandsRefused.WithLabelValues("too_large"))).To(Equal(0.0), "refused{too_large}")
	})

	DescribeTable("refuses facts over the store's limits with 400",
		func(values func() string, fragment string) {
			e := newEnv(GinkgoTB())
			wantError(e.send("replace_facts", "5", "a", factsBody("a", 0, values())),
				http.StatusBadRequest, "invalid replace_facts v5 document", fragment)
			Expect(e.hasHost("a")).To(BeFalse(), "a stored")
			Expect(testutil.ToFloat64(e.m.CommandsRefused.WithLabelValues(refusedInvalid))).To(Equal(1.0), "refused invalid")
		},
		Entry("leaves that expand hugely", expandingFacts, "too large"),
		Entry("nested too deeply", deepFacts, "nested"),
	)

	// Tiny elements take far more memory than text, so a document within
	// max_request_bytes is to be refused while it is read, not once it has
	// been decoded. Decoded whole these took 1.8 to 3.1 GB.
	DescribeTable("refuses facts of many small leaves in bounded memory",
		func(element string) {
			e := newEnv(GinkgoTB())
			e.api.cfg.MaxRequestBytes = 32 << 20
			entry := spooled("replace_facts", "5", "a", leafyFacts("a", element))
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			_, _, err := e.api.prepareQueued(entry, false)
			runtime.ReadMemStats(&after)
			allocated := after.TotalAlloc - before.TotalAlloc
			GinkgoWriter.Printf("allocated %d MB in all\n", allocated/1e6)
			Expect(allocated).To(BeNumerically("<", 512<<20), "bytes allocated")
			var rej *rejection
			Expect(errors.As(err, &rej)).To(BeTrue(), "error %v", err)
			Expect(rej.reason).To(Equal(refusedInvalid))
			Expect(rej).To(MatchError(ContainSubstring("too large")))
		},
		Entry("numbers", `0`),
		Entry("empty objects", `{}`),
		Entry("objects of one number", `{"":0}`),
	)

	// The first refused element or item ends the work, not the document.
	// Decoded whole these took up to 11 GB.
	DescribeTable("refuses a hostile document in bounded memory, in both modes",
		func(shape, message string) {
			command, version, body := hostile[shape]()
			allocated := func(run func()) uint64 {
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				run()
				runtime.ReadMemStats(&after)
				return after.TotalAlloc - before.TotalAlloc
			}
			e.api.cfg.MaxRequestBytes = 32 << 20
			r := cmdRequest(command, version, "a", body)
			var w *httptest.ResponseRecorder
			n := allocated(func() { w = e.do(r) })
			GinkgoWriter.Printf("committed: allocated %d MB in all\n", n/1e6)
			Expect(n).To(BeNumerically("<", 640<<20), "bytes allocated, committed")
			wantError(w, http.StatusBadRequest, message)

			entry := spooled(command, version, "a", body)
			var err error
			n = allocated(func() { _, _, err = e.api.prepareQueued(entry, false) })
			GinkgoWriter.Printf("queued: allocated %d MB in all\n", n/1e6)
			Expect(n).To(BeNumerically("<", 640<<20), "bytes allocated, queued")
			var rej *rejection
			Expect(errors.As(err, &rej)).To(BeTrue(), "error %v", err)
			Expect(rej.reason).To(Equal(refusedInvalid))
			Expect(rej).To(MatchError(ContainSubstring(message)))
		},
		Entry("resources that are not objects", "resources that are not objects", "resources[0]: must be an object"),
		Entry("edges that are not objects", "edges that are not objects", "edges[0]: must be an object"),
		Entry("tags", "tags", "too large"),
		Entry("parameters", "parameters", "too large"),
		Entry("objects of one number", "objects of one number", "too large"),
		Entry("a deactivation that is an array", "a deactivation that is an array", "too large"),
		Entry("a deactivation of a long name", "a deactivation of a long name", "too large"),
	)

	// The reply and the log record repeat the client's text, not all of it.
	DescribeTable("refuses a document with a very long string briefly",
		func(command, version, certname, body string) {
			w := e.do(cmdRequest(command, version, certname, []byte(body)))
			Expect(w.Code).To(Equal(http.StatusBadRequest))
			Expect(w.Body.Len()).To(BeNumerically("<", 16<<10), "bytes of reply")
		},
		Entry("certname mismatch", "replace_catalog_inputs", "1", "a", `{"certname":"`+strings.Repeat("b", testMax-100)+`"}`),
		Entry("certname mismatch, long in the query", "replace_catalog_inputs", "1", strings.Repeat("b", 100_000), `{"certname":"a"}`),
		Entry("certname that is a number", "replace_catalog_inputs", "1", "a", `{"certname":`+strings.Repeat("1", testMax-100)+`}`),
		Entry("version", "replace_facts", strings.Repeat("5", 100_000), "a", `{}`),
	)

	It("refuses a gzip bomb with 413", func() {
		wantError(e.do(gzipBomb("a")), http.StatusRequestEntityTooLarge)
		_, found, _ := e.st.Host(context.Background(), "a")
		Expect(found).To(BeFalse(), "bomb was stored")
	})

	It("answers 503 when the write times out, logging the timeout as an operator writes it", func() {
		var buf syncBuffer
		log := slog.New(slog.NewJSONHandler(&buf, nil))
		var err error
		e.h, _, err = New(e.st, e.idx, e.rec, config.Config{WriteTimeout: 50 * time.Millisecond, MaxRequestBytes: testMax}, e.m, log)
		Expect(err).NotTo(HaveOccurred())
		blockWriter(e.st)

		wantError(e.send("replace_facts", "5", "a", factsBody("a", 0, `{}`)), http.StatusServiceUnavailable, "write_timeout")
		Expect(testutil.ToFloat64(e.m.WriteTimeouts)).To(Equal(1.0), "write timeouts")
		// The WARN names the timeout as an operator writes it, not in nanoseconds.
		var warned bool
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			var rec map[string]any
			if err := json.Unmarshal([]byte(line), &rec); err != nil || rec["msg"] != "command not committed within write_timeout" {
				continue
			}
			warned = true
			Expect(rec["write_timeout"]).To(Equal("50ms"), "write_timeout attribute")
		}
		Expect(warned).To(BeTrue(), "no write_timeout warning logged; log:\n%s", buf.String())
	})

	// Whoever still reads must not take it for stored: net/http answers 200
	// when the handler has written nothing.
	It("does not answer 200 when the client is gone", func() {
		release := blockWriter(e.st)
		ctx, cancel := context.WithCancel(context.Background())
		queued := make(chan struct{})
		ctx = store.OnQueued(ctx, func() { close(queued) })
		r := cmdRequest("replace_facts", "5", "a", factsBody("a", 0, `{}`)).WithContext(ctx)
		w := httptest.NewRecorder()
		done := make(chan struct{})
		go func() { e.h.ServeHTTP(w, r); close(done) }()
		Eventually(queued).Should(BeClosed(), "never reached the writer's queue")
		cancel()
		<-done
		release()
		wantError(w, http.StatusServiceUnavailable, "not stored")
		_, found, _ := e.st.Host(context.Background(), "a")
		Expect(found).To(BeFalse(), "abandoned command was stored")
	})

	It("answers 503 once the store is closed", func() {
		Expect(e.st.Close()).To(Succeed())
		wantError(e.send("replace_facts", "5", "a", factsBody("a", 0, `{}`)), http.StatusServiceUnavailable, "shutting down")
	})

	// A client that got a 200, or no rows, would go on as if the data were
	// stored, or did not exist.
	It("answers 500 when the store fails", func() {
		e.mustSend("replace_facts", "5", "a", factsBody("a", 0, `{}`))
		db, err := sql.Open(sql.Drivers()[0], e.st.Files()[0])
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(db.Close()).To(Succeed()) })
		_, err = db.Exec(`ALTER TABLE hosts RENAME TO hosts_away`)
		Expect(err).NotTo(HaveOccurred())
		wantError(e.send("replace_facts", "5", "a", factsBody("a", 1, `{}`)), http.StatusInternalServerError, "replace_facts", "internal error")
		wantError(e.get("/pdb/query/v4/nodes/a/facts"), http.StatusInternalServerError, "facts", "internal error")
		wantError(e.get(query("/pdb/query/v4/nodes", `["and",["=",["fact","kernel"],"Linux"]]`)), http.StatusInternalServerError, "nodes", "internal error")
	})

	// The hosts are still found, so these reach the reading of their facts.
	It("answers 500 when only the facts cannot be read", func() {
		e.mustSend("replace_facts", "5", "a", factsBody("a", 0, `{"kernel":"Linux"}`))
		db, err := sql.Open(sql.Drivers()[0], e.st.Files()[0])
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(db.Close()).To(Succeed()) })
		_, err = db.Exec(`ALTER TABLE facts RENAME TO facts_away`)
		Expect(err).NotTo(HaveOccurred())
		wantError(e.get("/pdb/query/v4/nodes/a/facts"), http.StatusInternalServerError, "facts", "internal error")
		wantError(e.get(query("/pdb/query/v4/nodes", `["and",["=",["fact","kernel"],"Linux"]]`)), http.StatusInternalServerError, "nodes", "internal error")
	})

	It("keeps the export index in step with catalog, deactivation and facts", func() {
		exp := `{"type":"Sshkey","title":"a","exported":true,"tags":["ssh"],"parameters":{"key":"k"}}`
		e.mustSend("replace_catalog", "9", "a", catalogBody("a", 0, exp))
		collected := func() int {
			q, err := collect.Parse([]byte(`["and",["=","type","Sshkey"],["=","exported",true],["not",["=","certname","z"]]]`))
			Expect(err).NotTo(HaveOccurred())
			rows, _, err := e.idx.View(q.Type).Collect(context.Background(), q)
			Expect(err).NotTo(HaveOccurred())
			return len(rows)
		}
		Expect(collected()).To(Equal(1), "rows after catalog")

		e.mustSend("replace_catalog", "9", "a", catalogBody("a", 1, exp))
		Expect(testutil.ToFloat64(e.m.CatalogsUnchanged)).To(Equal(1.0), "catalogs unchanged")

		e.mustSend("deactivate_node", "3", "a", deactivateBody("a", 2))
		Expect(collected()).To(Equal(0), "rows after deactivate")

		// Newer facts reactivate the host, restoring its exports.
		e.mustSend("replace_facts", "5", "a", factsBody("a", 3, `{}`))
		Expect(collected()).To(Equal(1), "rows after reactivating facts")
	})

	It("does not count a client that disconnects mid-body as refused", func() {
		ctx, cancel := context.WithCancel(context.Background())
		r := httptest.NewRequest(http.MethodPost, commandURL, cancelingReader{cancel}).WithContext(ctx)
		w := e.do(r)
		wantError(w, http.StatusServiceUnavailable, "not stored")
		Expect(testutil.ToFloat64(e.m.CommandsRefused.WithLabelValues("invalid"))).To(Equal(0.0), "refused{invalid}")
	})

	It("stores only the collections staged for the catalog's host", func() {
		// Digests are hex sha256, as collect.View.Collect gives them.
		d1, d2 := strings.Repeat("d1", 32), strings.Repeat("d2", 32)
		e.rec.stage("a", "Sshkey", `["f"]`, d1)
		e.rec.stage("b", "Sshkey", `["f"]`, d2)
		e.mustSend("replace_catalog", "9", "a", catalogBody("a", 0))
		got, err := e.st.Collections(context.Background(), "a")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(HaveLen(1))
		Expect(got[0].Digest).To(Equal(d1))
		got, _ = e.st.Collections(context.Background(), "b")
		Expect(got).To(BeEmpty(), "b's staged record stored by a's catalog")
	})

	It("counts a wrong method on the command path, and not on a query path", func() {
		for _, m := range []string{http.MethodGet, http.MethodPut} {
			w := e.do(httptest.NewRequest(m, commandPath+"?command=replace_facts&version=5&certname=a", nil))
			wantError(w, http.StatusBadRequest, "method "+m)
		}
		Expect(testutil.ToFloat64(e.m.CommandsRefused.WithLabelValues("unsupported"))).To(Equal(2.0), "refused{unsupported}")
		// A wrong method on a query path is not a command refusal.
		e.do(httptest.NewRequest(http.MethodPost, nodesPath, nil))
		Expect(testutil.ToFloat64(e.m.CommandsRefused.WithLabelValues("unsupported"))).To(Equal(2.0), "query wrong method counted: refused{unsupported}")
	})

	// increase() does not see the refusal that creates a series.
	It("starts every refusal reason at 0", func() {
		reasons := func(c prometheus.Collector) map[string]float64 {
			reg := prometheus.NewRegistry()
			Expect(reg.Register(c)).To(Succeed())
			families, err := reg.Gather()
			Expect(err).NotTo(HaveOccurred())
			got := map[string]float64{}
			for _, f := range families {
				for _, s := range f.GetMetric() {
					got[s.GetLabel()[0].GetValue()] = s.GetCounter().GetValue()
				}
			}
			return got
		}
		Expect(reasons(e.m.CommandsRefused)).To(Equal(map[string]float64{"store_report": 0, "unsupported": 0, "invalid": 0, "too_large": 0}))
		Expect(reasons(e.m.QueuedCommandsRejected)).To(Equal(map[string]float64{
			"invalid": 0, "too_large": 0, "unreadable": 0, "internal": 0, "write_timeout": 0}))
	})

	DescribeTable("logs a refused command with its host and reason",
		func(build func() *http.Request, level, command, certname, reason, says string) {
			var buf syncBuffer
			e.api.log = slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			w := e.do(build())
			Expect(w.Code).To(BeElementOf(http.StatusBadRequest, http.StatusRequestEntityTooLarge))
			var rec map[string]any
			Expect(json.Unmarshal([]byte(buf.String()), &rec)).To(Succeed(), "want one record, got:\n%s", buf.String())
			Expect(rec).To(And(HaveKeyWithValue("level", level), HaveKeyWithValue("msg", "command refused"),
				HaveKeyWithValue("command", command), HaveKeyWithValue("certname", certname), HaveKeyWithValue("reason", reason),
				HaveKeyWithValue("error", ContainSubstring(says))))
		},
		Entry("an unsupported version", func() *http.Request { return cmdRequest("replace_facts", "4", "a", []byte(`{}`)) },
			"WARN", "replace_facts", "a", "unsupported", `version "4" is not supported`),
		Entry("a wrong method", func() *http.Request {
			return httptest.NewRequest(http.MethodGet, commandPath+"?command=replace_facts&version=5&certname=a", nil)
		}, "WARN", "replace_facts", "a", "unsupported", "method GET"),
		Entry("no certname", func() *http.Request { return cmdRequest("replace_facts", "5", "", []byte(`{}`)) },
			"WARN", "replace_facts", "", "invalid", "certname is required"),
		Entry("an invalid document", func() *http.Request { return cmdRequest("replace_facts", "5", "a", []byte(`{"certname":"a"}`)) },
			"WARN", "replace_facts", "a", "invalid", "invalid replace_facts v5 document"),
		Entry("another host's document", func() *http.Request { return cmdRequest("replace_facts", "5", "a", factsBody("b", 0, `{}`)) },
			"WARN", "replace_facts", "a", "invalid", "does not match"),
		Entry("a document too large", func() *http.Request { return gzipBomb("a") },
			"WARN", "replace_facts", "a", "too_large", "too large"),
		// Beside OpenVoxDB every run sends one.
		Entry("a report", func() *http.Request { return cmdRequest("store_report", "8", "a", []byte(`{}`)) },
			"DEBUG", "store_report", "a", "store_report", "does not keep reports"),
	)

	It("clips what a refused command's client chose in the log", func() {
		var buf syncBuffer
		e.api.log = slog.New(slog.NewJSONHandler(&buf, nil))
		long := strings.Repeat("x", 5000)
		wantError(e.do(cmdRequest(long, "1", long, []byte(`{}`))), http.StatusBadRequest)
		Expect(buf.String()).To(ContainSubstring("command refused"))
		Expect(len(buf.String())).To(BeNumerically("<", 4000))
	})

	// In committed mode a write that committed is answered 200 even when
	// keeping the export index in step failed after the commit (here its
	// after hook panics): the data is stored, and the ERROR and the
	// index-stale marker report the rest, as queued mode counts such a
	// command stored.
	It("answers a committed write stored when the index fails", func() {
		e.api.idx = nil // Apply panics in the after hook
		exp := `{"type":"Sshkey","title":"a","exported":true,"tags":["ssh"],"parameters":{"key":"k"}}`
		wantUUID(e.send("replace_catalog", "9", "a", catalogBody("a", 0, exp)))
		h, found, err := e.st.Host(context.Background(), "a")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(h.CatalogAt.IsZero()).To(BeFalse(), "host a = %+v; want its catalog stored", h)
	})
})

// senderCN is the certname of the compiler in the sender specs; the commands
// are for another host.
const senderCN = "compiler.example.com"

// from is r as sent with a client certificate of common name cn.
func from(cn string, r *http.Request) *http.Request {
	r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{Subject: pkix.Name{CommonName: cn}}}}
	return r
}

// logged is the records of msg in buf's JSON log.
func logged(buf *syncBuffer, msg string) []map[string]any {
	GinkgoHelper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var rec map[string]any
		if line == "" {
			continue
		}
		Expect(json.Unmarshal([]byte(line), &rec)).To(Succeed(), "log line %s", line)
		if rec["msg"] == msg {
			out = append(out, rec)
		}
	}
	return out
}

// debugLog is a JSON logger of every level and what it writes.
func debugLog() (*slog.Logger, *syncBuffer) {
	buf := &syncBuffer{}
	return slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})), buf
}

// wantSent checks that buf has one record of msg, at level, naming the sender
// and the host.
func wantSent(buf *syncBuffer, msg, level, sender, certname string) {
	GinkgoHelper()
	recs := logged(buf, msg)
	Expect(recs).To(HaveLen(1), "%q records in:\n%s", msg, buf.String())
	Expect(recs[0]).To(And(HaveKeyWithValue("level", level), HaveKeyWithValue("sender", sender),
		HaveKeyWithValue("certname", certname)), "%q", msg)
}

// A compiler sends commands for any host: certname is the host, sender the
// client certificate's.
var _ = Describe("the sender of a command", func() {
	const host = "a.example.com"
	var (
		e   *env
		buf *syncBuffer
	)
	BeforeEach(func() {
		e = newEnv(GinkgoTB())
		e.api.log, buf = debugLog()
	})
	facts := func() *http.Request {
		return from(senderCN, cmdRequest("replace_facts", "5", host, factsBody(host, 0, `{}`)))
	}

	DescribeTable("is logged when the command is applied, a deactivation at INFO",
		func(command, version, level string, body []byte) {
			wantUUID(e.do(from(senderCN, cmdRequest(command, version, host, body))))
			wantSent(buf, "command applied", level, senderCN, host)
		},
		Entry("facts", "replace_facts", "5", "DEBUG", factsBody(host, 0, `{}`)),
		Entry("a catalog", "replace_catalog", "9", "DEBUG", catalogBody(host, 0)),
		Entry("a deactivation", "deactivate_node", "3", "INFO", deactivateBody(host, 0)),
	)

	// Committed, so applied, though keeping the export index in step failed.
	It("is logged when a deactivation is committed and the index fails", func() {
		e.api.idx = nil // RemoveHost panics in the after hook
		wantUUID(e.do(from(senderCN, cmdRequest("deactivate_node", "3", host, deactivateBody(host, 0)))))
		wantSent(buf, "command applied", "INFO", senderCN, host)
	})

	It("is empty without TLS, and clipped when too long", func() {
		wantUUID(e.send("deactivate_node", "3", host, deactivateBody(host, 0)))
		wantSent(buf, "command applied", "INFO", "", host)
		e.api.log, buf = debugLog()
		long := strings.Repeat("c", 5000)
		wantUUID(e.do(from(long, cmdRequest("deactivate_node", "3", host, deactivateBody(host, 1)))))
		wantSent(buf, "command applied", "INFO", wire.Clip(long), host)
	})

	It("is logged when the command is refused", func() {
		wantError(e.do(from(senderCN, cmdRequest("replace_facts", "4", host, []byte(`{}`)))), http.StatusBadRequest)
		wantSent(buf, "command refused", "WARN", senderCN, host)
		e.api.log, buf = debugLog()
		wantError(e.do(from(senderCN, cmdRequest("replace_facts", "5", host, []byte(`{}`)))), http.StatusBadRequest)
		wantSent(buf, "command refused", "WARN", senderCN, host)
		e.api.log, buf = debugLog()
		r := httptest.NewRequest(http.MethodGet, commandPath+"?command=replace_facts&version=5&certname="+host, nil)
		wantError(e.do(from(senderCN, r)), http.StatusBadRequest)
		wantSent(buf, "command refused", "WARN", senderCN, host)
	})

	It("is logged when the command is not committed in time", func() {
		e.api.cfg.WriteTimeout = 50 * time.Millisecond
		blockWriter(e.st)
		wantError(e.do(facts()), http.StatusServiceUnavailable, "write_timeout")
		wantSent(buf, "command not committed within write_timeout", "WARN", senderCN, host)
	})

	It("is logged when the client goes before the command is received", func() {
		ctx, cancel := context.WithCancel(context.Background())
		r := httptest.NewRequest(http.MethodPost, "/pdb/cmd/v1?command=replace_facts&version=5&certname="+host,
			cancelingReader{cancel}).WithContext(ctx)
		wantError(e.do(from(senderCN, r)), http.StatusServiceUnavailable, "not stored")
		wantSent(buf, "client went away while sending the command", "INFO", senderCN, host)
	})

	It("is logged when the client goes before the command commits", func() {
		release := blockWriter(e.st)
		ctx, cancel := context.WithCancel(context.Background())
		queued := make(chan struct{})
		ctx = store.OnQueued(ctx, func() { close(queued) })
		r := facts().WithContext(ctx)
		done := make(chan struct{})
		go func() { e.do(r); close(done) }()
		Eventually(queued).Should(BeClosed(), "never reached the writer's queue")
		cancel()
		<-done
		release()
		wantSent(buf, "client went away before the command committed", "INFO", senderCN, host)
	})

	It("is logged when the command fails or vx-muro is stopping", func() {
		db, err := sql.Open(sql.Drivers()[0], e.st.Files()[0])
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(db.Close()).To(Succeed()) })
		_, err = db.Exec(`ALTER TABLE hosts RENAME TO hosts_away`)
		Expect(err).NotTo(HaveOccurred())
		wantError(e.do(facts()), http.StatusInternalServerError)
		wantSent(buf, "command failed", "ERROR", senderCN, host)
		Expect(e.st.Close()).To(Succeed())
		wantError(e.do(facts()), http.StatusServiceUnavailable, "shutting down")
		wantSent(buf, "command refused while shutting down", "INFO", senderCN, host)
	})

	It("is logged when there is no memory for the command", func() {
		e.api.cfg.WriteTimeout = 50 * time.Millisecond
		e.api.mem.work.limit = 1 // all of it held
		Expect(e.api.mem.work.take(1, nil)).To(Succeed())
		wantError(e.do(facts()), http.StatusServiceUnavailable, "memory")
		wantSent(buf, "command refused: the commands in progress left no memory for it within write_timeout", "WARN", senderCN, host)
	})

	It("is logged when the command is not received in time", func() {
		r := httptest.NewRequest(http.MethodPost, "/pdb/cmd/v1?command=replace_facts&version=5&certname="+host,
			iotest.ErrReader(os.ErrDeadlineExceeded))
		wantError(e.do(from(senderCN, r)), http.StatusServiceUnavailable, "not received")
		wantSent(buf, "command not received in time", "WARN", senderCN, host)
	})
})

// cancelingReader cancels the request context and fails, as a client that
// disconnects mid-body does.
type cancelingReader struct{ cancel context.CancelFunc }

func (c cancelingReader) Read([]byte) (int, error) {
	c.cancel()
	return 0, io.ErrUnexpectedEOF
}
