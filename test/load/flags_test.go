package main

import (
	"os"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// A bad numeric flag is refused, by name, before the runner is made and the
// estate filled. -dir has no PKI, so a command that accepts its flags ends
// at the missing CA certificate, having sent nothing.
var _ = ginkgo.Describe("numeric flag checks", func() {
	ceiling := func(mode string, extra ...string) error {
		return ceilingCmd(append([]string{"-dir", ginkgo.GinkgoT().TempDir(), "-backend", "vx-muro", "-backend-pids", "1",
			"-client-cpus", "0", "-data-root", "/", "-mode", mode, "-log", "llm"}, extra...))
	}
	compare := func(extra ...string) error {
		return compareCmd(append([]string{"-dir", ginkgo.GinkgoT().TempDir(), "-backend", "vx-muro", "-backend-pids", "1"}, extra...))
	}
	run := func(extra ...string) error {
		return runCmd(append([]string{"-dir", ginkgo.GinkgoT().TempDir()}, extra...))
	}

	ginkgo.DescribeTable("ceiling refuses",
		func(mode, flag, value string) {
			Expect(ceiling(mode, flag, value)).To(MatchError(ContainSubstring(flag)))
		},
		ginkgo.Entry("a zero rate", "rate", "-rates", "5,0,20"),
		ginkgo.Entry("a negative rate", "rate", "-rates", "-5"),
		ginkgo.Entry("a rate with no interval", "rate", "-rates", "2e9"),
		ginkgo.Entry("a rate whose interval overflows", "rate", "-rates", "1e-300"),
		ginkgo.Entry("an infinite rate", "rate", "-rates", "Inf"),
		ginkgo.Entry("a NaN rate", "rate", "-rates", "NaN"),
		ginkgo.Entry("a zero step", "rate", "-step", "0s"),
		ginkgo.Entry("no compiles in flight", "rate", "-max-in-flight", "0"),
		ginkgo.Entry("negative compiles in flight", "rate", "-max-in-flight", "-1"),
		ginkgo.Entry("no concurrency", "rate", "-concurrency", "0"),
		ginkgo.Entry("a zero run interval", "rate", "-run-interval", "0s"),
		ginkgo.Entry("a run interval under 1ns a host", "rate", "-run-interval", "9us"),
		ginkgo.Entry("a zero paced duration", "size", "-duration", "0s"),
		ginkgo.Entry("sizes that do not grow", "size", "-sizes", "10000,10000"),
		ginkgo.Entry("a run interval under 1ns a host of the largest size", "size", "-run-interval", "100us"),
		ginkgo.Entry("a negative change percentage", "size", "-change-pct", "-1"),
		ginkgo.Entry("a change percentage over 100", "size", "-change-pct", "101"),
		ginkgo.Entry("a negative memory budget", "rate", "-memory-budget-mb", "-1"),
		ginkgo.Entry("a memory budget that overflows bytes", "rate", "-memory-budget-mb", "9000000000000"),
		ginkgo.Entry("a zero facts target", "size", "-facts-target", "0"),
		ginkgo.Entry("a zero visibility timeout", "rate", "-visible-timeout", "0s"),
		ginkgo.Entry("a negative noise limit", "rate", "-noise-max-cores", "-1"),
		ginkgo.Entry("a negative swap limit", "rate", "-noise-max-swap", "-1"),
		ginkgo.Entry("an infinite facts target", "size", "-facts-target", "Inf"),
		ginkgo.Entry("a NaN facts target", "size", "-facts-target", "NaN"),
		ginkgo.Entry("a NaN change percentage", "size", "-change-pct", "NaN"),
		ginkgo.Entry("an infinite change percentage", "size", "-change-pct", "Inf"),
		ginkgo.Entry("a NaN noise limit", "rate", "-noise-max-cores", "NaN"),
		ginkgo.Entry("an infinite noise limit", "rate", "-noise-max-cores", "Inf"),
		ginkgo.Entry("a NaN swap limit", "rate", "-noise-max-swap", "NaN"),
		ginkgo.Entry("an infinite swap limit", "rate", "-noise-max-swap", "Inf"),
	)

	ginkgo.DescribeTable("compare refuses",
		func(flag, value string) {
			Expect(compare(flag, value)).To(MatchError(ContainSubstring(flag)))
		},
		ginkgo.Entry("a zero run interval", "-run-interval", "0s"),
		ginkgo.Entry("a run interval under 1ns a host", "-run-interval", "999ns"),
		ginkgo.Entry("a zero visibility timeout", "-visible-timeout", "0s"),
		ginkgo.Entry("a negative change percentage", "-change-pct", "-1"),
		ginkgo.Entry("a change percentage over 100", "-change-pct", "101"),
		ginkgo.Entry("a NaN change percentage", "-change-pct", "NaN"),
		ginkgo.Entry("an infinite change percentage", "-change-pct", "Inf"),
		ginkgo.Entry("a negative noise limit", "-noise-max-cores", "-1"),
		ginkgo.Entry("a NaN noise limit", "-noise-max-cores", "NaN"),
		ginkgo.Entry("an infinite noise limit", "-noise-max-cores", "Inf"),
		ginkgo.Entry("a negative swap limit", "-noise-max-swap", "-1"),
		ginkgo.Entry("a NaN swap limit", "-noise-max-swap", "NaN"),
		ginkgo.Entry("an infinite swap limit", "-noise-max-swap", "Inf"),
	)

	ginkgo.DescribeTable("run refuses",
		func(flag, value string) {
			Expect(run(flag, value)).To(MatchError(ContainSubstring(flag)))
		},
		ginkgo.Entry("a trace length without -trace", "-trace-for", "1s"),
		ginkgo.Entry("a negative trace length", "-trace-for", "-1s"),
		ginkgo.Entry("a zero run interval", "-run-interval", "0s"),
		ginkgo.Entry("a run interval under 1ns a host", "-run-interval", "9us"),
		ginkgo.Entry("a zero steady duration", "-duration", "0s"),
		ginkgo.Entry("a zero mixed step", "-step", "0s"),
		ginkgo.Entry("a negative change percentage", "-change-pct", "-1"),
		ginkgo.Entry("a change percentage over 100", "-change-pct", "101"),
		ginkgo.Entry("a NaN change percentage", "-change-pct", "NaN"),
		ginkgo.Entry("an infinite change percentage", "-change-pct", "Inf"),
		ginkgo.Entry("a negative purge percentage", "-purge", "-1"),
		ginkgo.Entry("a purge of every host", "-purge", "100"),
		ginkgo.Entry("a NaN purge percentage", "-purge", "NaN"),
		ginkgo.Entry("an infinite purge percentage", "-purge", "Inf"),
		ginkgo.Entry("a negative noise limit", "-noise-max-cores", "-1"),
		ginkgo.Entry("a NaN noise limit", "-noise-max-cores", "NaN"),
		ginkgo.Entry("an infinite noise limit", "-noise-max-cores", "Inf"),
		ginkgo.Entry("a negative swap limit", "-noise-max-swap", "-1"),
		ginkgo.Entry("a NaN swap limit", "-noise-max-swap", "NaN"),
		ginkgo.Entry("an infinite swap limit", "-noise-max-swap", "Inf"),
	)

	quiet := func(extra ...string) error {
		return quietCmd(append([]string{"-max-wait", "0s"}, extra...))
	}

	ginkgo.DescribeTable("quiet refuses",
		func(flag, value string) {
			Expect(quiet(flag, value)).To(MatchError(ContainSubstring(flag)))
		},
		ginkgo.Entry("a negative noise limit", "-noise-max-cores", "-1"),
		ginkgo.Entry("a NaN noise limit", "-noise-max-cores", "NaN"),
		ginkgo.Entry("an infinite noise limit", "-noise-max-cores", "Inf"),
		ginkgo.Entry("a negative swap limit", "-noise-max-swap", "-1"),
		ginkgo.Entry("a NaN swap limit", "-noise-max-swap", "NaN"),
		ginkgo.Entry("an infinite swap limit", "-noise-max-swap", "Inf"),
	)

	ginkgo.It("accepts the defaults and the limits", func() {
		for _, err := range []error{
			ceiling("rate"), ceiling("size"),
			ceiling("rate", "-rates", "0.001,1e9", "-max-in-flight", "1", "-concurrency", "1", "-run-interval", "10us", "-change-pct", "0"),
			compare("-run-interval", "1us"), run("-run-interval", "10us"),
			compare("-change-pct", "100", "-noise-max-cores", "0", "-noise-max-swap", "0"),
			run("-change-pct", "0", "-purge", "0", "-noise-max-cores", "0", "-noise-max-swap", "0"),
		} {
			Expect(err).To(MatchError(ContainSubstring("ca.pem")))
		}
		Expect(quiet("-noise-max-cores", "0", "-noise-max-swap", "0")).To(MatchError(ContainSubstring("was not quiet")))
	})
})

// -trace signals -server-pid, and pid 0 is the generator's whole process
// group, its calling script included.
var _ = ginkgo.Describe("newRunner under -trace", func() {
	runner := func(pid int) (*runner, error) {
		o := options{dir: ginkgo.GinkgoT().TempDir(), trace: true, pid: pid}
		Expect(writeSetup(o.dir, 0)).To(Succeed())
		o.tlsDefaults()
		return newRunner(o, mustModel(20))
	}

	ginkgo.DescribeTable("refuses without a server process to signal",
		func(pid int) {
			_, err := runner(pid)
			Expect(err).To(MatchError(ContainSubstring("-server-pid")))
		},
		ginkgo.Entry("none", 0),
		ginkgo.Entry("a negative pid", -1),
	)

	ginkgo.It("accepts one", func() {
		r, err := runner(os.Getpid())
		Expect(err).NotTo(HaveOccurred())
		Expect(r.signal).NotTo(BeNil())
	})
})
