//go:build loadtrace

package server

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime/trace"
	"strings"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("load-test execution trace", func() {
	var (
		path string
		logs *bytes.Buffer
		tr   *tracer
	)

	BeforeEach(func() {
		path = filepath.Join(GinkgoT().TempDir(), "trace.out")
		logs = &bytes.Buffer{}
		tr = &tracer{path: path, log: slog.New(slog.NewTextHandler(logs, nil))}
		DeferCleanup(tr.stop) // never leave the process-wide trace running for other specs
	})

	servedRequest := func() {
		h := tr.wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "[]") }))
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/pdb/query/v4/resources?query=x", nil))
	}

	It("writes a trace that go tool trace reads, holding the request's task, from start to stop", func() {
		tr.start()
		servedRequest()
		tr.stop()

		info, err := os.Stat(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)))
		b, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(b).To(HavePrefix("go 1."), "Go trace header")
		Expect(bytes.Contains(b, []byte("collect"))).To(BeTrue(), "the request's task name is in the trace")

		if goBin, err := exec.LookPath("go"); err == nil {
			out, err := exec.Command(goBin, "tool", "trace", "-d=parsed", path).CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), "go tool trace -d=parsed: %s", out)
			Expect(out).NotTo(BeEmpty())
		}
		Expect(logs.String()).To(ContainSubstring("execution trace started"))
		Expect(logs.String()).To(ContainSubstring("execution trace stopped"))
	})

	It("refuses to overwrite an existing file and leaves it untouched", func() {
		Expect(os.WriteFile(path, []byte("keep"), 0o600)).To(Succeed())
		tr.start()
		tr.stop()
		b, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(b)).To(Equal("keep"))
		Expect(logs.String()).To(ContainSubstring("level=ERROR"))
		Expect(logs.String()).To(ContainSubstring("execution trace not started"))
	})

	It("logs, and is otherwise harmless, when started twice or stopped when not started", func() {
		tr.stop()
		Expect(logs.String()).To(ContainSubstring("not running"))
		tr.start()
		tr.start()
		Expect(logs.String()).To(ContainSubstring("already running"))
		tr.stop()
		tr.stop()
		b, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(b).To(HavePrefix("go 1."))
	})

	It("starts on SIGUSR1, stops on SIGUSR2 and stops when its context ends", func() {
		sigs := make(chan os.Signal)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer GinkgoRecover(); defer close(done); tr.watch(ctx, sigs) }()
		sigs <- syscall.SIGUSR1
		sigs <- syscall.SIGUSR2
		sigs <- syscall.SIGUSR1 // a second trace to file: refused, the first is there
		cancel()
		Eventually(done).Should(BeClosed())
		b, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(b).To(HavePrefix("go 1."))
		Expect(logs.String()).To(ContainSubstring("execution trace not started"))
	})

	It("logs and ignores SIGUSR1 and SIGUSR2 when no trace file is configured", func() {
		tr = &tracer{log: slog.New(slog.NewTextHandler(logs, nil))}
		sigs := make(chan os.Signal)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer GinkgoRecover(); defer close(done); tr.watch(ctx, sigs) }()
		sigs <- syscall.SIGUSR1
		sigs <- syscall.SIGUSR2
		cancel()
		Eventually(done).Should(BeClosed())
		Expect(strings.Count(logs.String(), "not configured")).To(Equal(2))
		Expect(logs.String()).NotTo(ContainSubstring("execution trace started"))
		Expect(path).NotTo(BeAnExistingFile())
	})

	It("is not installed when VX_MURO_TRACE_FILE is unset", func() {
		GinkgoT().Setenv(traceFileEnv, "")
		next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
		got, stop := traceAPI(context.Background(), next)
		Expect(reflect.ValueOf(got).Pointer()).To(Equal(reflect.ValueOf(next).Pointer()), "the handler must be returned unwrapped")
		stop()
	})

	It("leaves a complete, closed trace once stop returns, though the context never ended", func() {
		sigs := make(chan os.Signal)
		released := false
		stop := tr.serve(context.Background(), sigs, func() { released = true })
		sigs <- syscall.SIGUSR1
		Eventually(trace.IsEnabled).Should(BeTrue())
		servedRequest()
		stop()

		Expect(released).To(BeTrue())
		Expect(trace.IsEnabled()).To(BeFalse())
		b, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(b).To(HavePrefix("go 1."))
		Expect(bytes.Contains(b, []byte("collect"))).To(BeTrue())
		if goBin, err := exec.LookPath("go"); err == nil {
			out, err := exec.Command(goBin, "tool", "trace", "-d=parsed", path).CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), "go tool trace -d=parsed: %s", out)
			Expect(out).NotTo(BeEmpty())
		}
		Expect(logs.String()).To(ContainSubstring("execution trace stopped"))
	})
})

var _ = DescribeTable("traceTaskName",
	func(method, url, want string) {
		Expect(traceTaskName(httptest.NewRequest(method, url, nil))).To(Equal(want))
	},
	Entry("catalog", http.MethodPost, "/pdb/cmd/v1?command=replace_catalog&version=9&certname=a", "replace_catalog"),
	Entry("facts command", http.MethodPost, "/pdb/cmd/v1?command=replace_facts&version=5&certname=a", "replace_facts"),
	Entry("another command", http.MethodPost, "/pdb/cmd/v1?command=deactivate_node&version=3&certname=a", "command_other"),
	Entry("no command", http.MethodPost, "/pdb/cmd/v1", "command_other"),
	Entry("collection", http.MethodGet, "/pdb/query/v4/resources?query=x", "collect"),
	Entry("nodes query", http.MethodGet, "/pdb/query/v4/nodes?query=x", "nodes"),
	Entry("one node's facts", http.MethodGet, "/pdb/query/v4/nodes/a.example.com/facts", "facts"),
	Entry("one node", http.MethodGet, "/pdb/query/v4/nodes/a.example.com", "other"),
	Entry("graph", http.MethodGet, "/v1/hosts/a.example.com", "graph"),
	Entry("graph root", http.MethodGet, "/v1", "graph"),
	Entry("unknown path", http.MethodGet, "/nope", "other"),
)
