package store

import (
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"runtime"
	"slices"
	"time"
	"unsafe"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// holderRow is one host_resources row as the index sees it.
type holderRow struct{ body, host int64 }

// eachCertnames collects what each yields; each must not fail.
func eachCertnames(h *holders, body int64, after string, activeOnly bool) []string {
	var got []string
	err := h.each(body, after, activeOnly, func(c string) bool {
		got = append(got, c)
		return true
	})
	Expect(err).NotTo(HaveOccurred())
	return got
}

// seqHosts and seqRows adapt slices to the iterators load takes.
func seqHosts(names map[int64]string, inactive ...int64) func(func(int64, string, bool) bool) error {
	return func(yield func(int64, string, bool) bool) error {
		for id, name := range names {
			if !yield(id, name, !slices.Contains(inactive, id)) {
				return nil
			}
		}
		return nil
	}
}

func seqRows(rows []holderRow) func(func(int64, int64) bool) error {
	return func(yield func(int64, int64) bool) error {
		for _, r := range rows {
			if !yield(r.body, r.host) {
				return nil
			}
		}
		return nil
	}
}

// committed returns an index with hosts 1..3 (c, a, b: ids out of certname
// order) active and the rows added and committed.
func committed(rows ...holderRow) *holders {
	h := newHolders()
	h.setHost(1, "c.example", true)
	h.setHost(2, "a.example", true)
	h.setHost(3, "b.example", true)
	for _, r := range rows {
		h.add(r.body, r.host)
	}
	h.commit()
	return h
}

// bytes estimates the heap the committed index holds, to check the
// per-row cost: each holder list at its capacity, not its length, each
// certname's bytes, and the slots of the lists and hosts maps (mapBytes),
// sized for their live entries. A lists slot is 32 bytes: the int64 body id
// takes 8, the same as the uint32 host id's 4 plus padding for the slice
// header's alignment, so keying bodies by int64 costs no more. It leaves out
// the changes staged for the next commit and the Go runtime's map bookkeeping
// beyond the slots. Go maps do not shrink, so after a peak the heap holds more
// than bytes reports.
func (h *holders) bytes() int64 {
	h.mu.RLock()
	defer h.mu.RUnlock()
	total := mapBytes(len(h.lists), unsafe.Sizeof(struct {
		k int64
		v []uint32
	}{}))
	for _, l := range h.lists {
		total += int64(cap(l)) * int64(unsafe.Sizeof(uint32(0)))
	}
	total += mapBytes(len(h.hosts), unsafe.Sizeof(struct {
		k uint32
		v holderHost
	}{}))
	for _, host := range h.hosts {
		total += int64(len(host.name))
	}
	return total
}

// mapBytes estimates the slots of a Go map of n entries whose key and value
// take slot bytes together: Go's maps keep slots in groups of 8 behind an
// 8-byte control word, fill at most 7/8 of them, and grow by doubling, so
// the slot count is taken as the power of two at or above n·8/7. A map
// does not shrink when entries go, so after a peak this is an
// underestimate; deleted slots are reused by later inserts.
func mapBytes(n int, slot uintptr) int64 {
	slots := int64(8)
	for slots*7 < int64(n)*8 {
		slots *= 2
	}
	return slots/8*8 + slots*int64(slot)
}

var _ = Describe("holders", func() {
	DescribeTable("each yields holders in certname order",
		func(h *holders, body int64, after string, activeOnly bool, want []string) {
			Expect(eachCertnames(h, body, after, activeOnly)).To(Equal(want))
		},
		Entry("an empty body", committed(), int64(1), "", false, []string(nil)),
		Entry("a body the index never saw", committed(holderRow{1, 1}), int64(99), "", false, []string(nil)),
		Entry("one host", committed(holderRow{1, 1}), int64(1), "", false, []string{"c.example"}),
		Entry("hosts added out of certname order",
			committed(holderRow{1, 1}, holderRow{1, 3}, holderRow{1, 2}), int64(1), "", false,
			[]string{"a.example", "b.example", "c.example"}),
		Entry("an afterCertname in the middle",
			committed(holderRow{1, 1}, holderRow{1, 2}, holderRow{1, 3}), int64(1), "a.example", false,
			[]string{"b.example", "c.example"}),
		Entry("an afterCertname between two holders",
			committed(holderRow{1, 1}, holderRow{1, 2}, holderRow{1, 3}), int64(1), "b", false,
			[]string{"b.example", "c.example"}),
		Entry("an afterCertname past the end",
			committed(holderRow{1, 1}, holderRow{1, 2}), int64(1), "z", false, []string(nil)),
		Entry("activeOnly skipping an inactive host", func() *holders {
			h := committed(holderRow{1, 1}, holderRow{1, 2}, holderRow{1, 3})
			h.setHost(3, "b.example", false)
			h.commit()
			return h
		}(), int64(1), "", true, []string{"a.example", "c.example"}),
		Entry("an inactive host without activeOnly", func() *holders {
			h := committed(holderRow{1, 1}, holderRow{1, 3})
			h.setHost(3, "b.example", false)
			h.commit()
			return h
		}(), int64(1), "", false, []string{"b.example", "c.example"}),
		Entry("a host that moved from body 1 to body 2, old body", func() *holders {
			h := committed(holderRow{1, 1}, holderRow{1, 2})
			h.remove(1, 1)
			h.add(2, 1)
			h.commit()
			return h
		}(), int64(1), "", false, []string{"a.example"}),
		Entry("a host that moved from body 1 to body 2, new body", func() *holders {
			h := committed(holderRow{1, 1}, holderRow{2, 2})
			h.remove(1, 1)
			h.add(2, 1)
			h.commit()
			return h
		}(), int64(2), "", false, []string{"a.example", "c.example"}),
		Entry("a row added twice", committed(holderRow{1, 1}, holderRow{1, 1}), int64(1), "", false,
			[]string{"c.example"}),
		Entry("activeOnly combined with afterCertname", func() *holders {
			h := committed(holderRow{1, 1}, holderRow{1, 2}, holderRow{1, 3})
			h.setHost(3, "b.example", false)
			h.commit()
			return h
		}(), int64(1), "a.example", true, []string{"c.example"}),
		Entry("a host reactivated by setHost", func() *holders {
			h := committed(holderRow{1, 1}, holderRow{1, 3})
			h.setHost(3, "b.example", false)
			h.commit()
			h.setHost(3, "b.example", true)
			h.commit()
			return h
		}(), int64(1), "", true, []string{"b.example", "c.example"}),
		Entry("activeOnly with afterCertname naming an inactive holder", func() *holders {
			h := committed(holderRow{1, 1}, holderRow{1, 2}, holderRow{1, 3})
			h.setHost(3, "b.example", false)
			h.commit()
			return h
		}(), int64(1), "b.example", true, []string{"c.example"}),
		Entry("afterCertname naming a holder that was purged", func() *holders {
			h := committed(holderRow{1, 1}, holderRow{1, 2}, holderRow{1, 3})
			h.dropHost(3, []int64{1})
			h.commit()
			return h
		}(), int64(1), "b.example", false, []string{"c.example"}),
		Entry("a host purged then added again under the same id", func() *holders {
			h := committed(holderRow{1, 1}, holderRow{1, 3})
			h.dropHost(3, []int64{1})
			h.commit()
			h.setHost(3, "b.example", true)
			h.add(1, 3)
			h.commit()
			return h
		}(), int64(1), "", false, []string{"b.example", "c.example"}),
		Entry("a host purged then reused for another certname", func() *holders {
			h := committed(holderRow{1, 1}, holderRow{1, 3})
			h.dropHost(3, []int64{1})
			h.commit()
			h.setHost(3, "d.example", true)
			h.add(1, 3)
			h.commit()
			return h
		}(), int64(1), "", false, []string{"c.example", "d.example"}),
	)

	It("stops when yield returns false", func() {
		h := committed(holderRow{1, 1}, holderRow{1, 2}, holderRow{1, 3})
		var got []string
		Expect(h.each(1, "", false, func(c string) bool {
			got = append(got, c)
			return false
		})).To(Succeed())
		Expect(got).To(Equal([]string{"a.example"}))
	})

	It("reports count and certnames in any state", func() {
		h := committed(holderRow{1, 1}, holderRow{1, 2}, holderRow{1, 3})
		h.setHost(2, "a.example", false)
		h.commit()
		Expect(h.count(1)).To(Equal(3))
		Expect(h.certnames(1)).To(Equal([]string{"a.example", "b.example", "c.example"}))
		Expect(h.count(5)).To(BeZero())
		Expect(h.certnames(5)).To(BeEmpty())
	})

	It("staged changes are invisible until commit and gone after begin", func() {
		h := committed(holderRow{1, 1})
		h.add(1, 2)
		h.setHost(1, "c.example", false)
		h.remove(1, 1)
		Expect(h.certnames(1)).To(Equal([]string{"c.example"}))
		Expect(eachCertnames(h, 1, "", true)).To(Equal([]string{"c.example"}))

		h.begin()
		h.commit()
		Expect(h.certnames(1)).To(Equal([]string{"c.example"}))
		Expect(eachCertnames(h, 1, "", true)).To(Equal([]string{"c.example"}))

		h.add(1, 2)
		h.commit()
		Expect(h.certnames(1)).To(Equal([]string{"a.example", "c.example"}))
	})

	It("dropHost staged then begin leaves the host in place", func() {
		h := committed(holderRow{1, 1}, holderRow{1, 2})
		h.dropHost(1, []int64{1})
		h.begin()
		h.commit()
		Expect(h.certnames(1)).To(Equal([]string{"a.example", "c.example"}))
	})

	It("a host whose purge was dropped by begin still takes new rows", func() {
		h := committed(holderRow{1, 1})
		h.dropHost(2, nil)
		h.begin()
		h.add(1, 2)
		h.commit()
		Expect(h.certnames(1)).To(Equal([]string{"a.example", "c.example"}))
	})

	DescribeTable("commit panics when the index would no longer match the database",
		func(stage func(h *holders), message string) {
			h := committed(holderRow{1, 1})
			stage(h)
			Expect(h.commit).To(PanicWith(message))
		},
		Entry("a host id of zero", func(h *holders) { h.setHost(0, "x", true) },
			"holders: host id 0 does not fit the index"),
		Entry("a host id past uint32", func(h *holders) { h.setHost(math.MaxUint32+1, "x", true) },
			"holders: host id 4294967296 does not fit the index"),
		Entry("a row's body id of zero", func(h *holders) { h.add(0, 1) },
			"holders: body id 0 does not fit the index"),
		Entry("a row's body id negative", func(h *holders) { h.add(-1, 1) },
			"holders: body id -1 does not fit the index"),
		Entry("a row's host id negative", func(h *holders) { h.add(1, -1) },
			"holders: host id -1 does not fit the index"),
		Entry("a purged host id of zero", func(h *holders) { h.dropHost(0, nil) },
			"holders: host id 0 does not fit the index"),
		Entry("a remove of a row that is not there", func(h *holders) { h.remove(1, 2) },
			"holders: host 2 is not a holder of body 1"),
		Entry("a remove from a body the index never saw", func(h *holders) { h.remove(7, 1) },
			"holders: host 1 is not a holder of body 7"),
		Entry("an add colliding with another host's certname", func(h *holders) {
			h.setHost(9, "c.example", true)
			h.add(1, 9)
		}, `holders: hosts 9 and 1 of body 1 share certname "c.example"`),
		Entry("a host's certname changing", func(h *holders) { h.setHost(1, "other.example", true) },
			`holders: host 1 changed certname from "c.example" to "other.example"`),
	)

	It("applies staged hosts before staged rows", func() {
		h := newHolders()
		h.add(1, 5)
		h.setHost(5, "new.example", true)
		h.commit()
		Expect(h.certnames(1)).To(Equal([]string{"new.example"}))
	})

	It("keeps a body's list sorted while hosts move between bodies", func() {
		h := committed(holderRow{1, 1}, holderRow{1, 2}, holderRow{1, 3})
		h.remove(1, 2)
		h.add(2, 2)
		h.commit()
		h.add(1, 2)
		h.remove(2, 2)
		h.commit()
		Expect(h.certnames(1)).To(Equal([]string{"a.example", "b.example", "c.example"}))
		Expect(h.certnames(2)).To(BeEmpty())
	})

	Describe("after a commit panics", func() {
		// panicked is an index whose last commit panicked half-applied: c left
		// body 1 before the remove of a row that is not there.
		panicked := func() *holders {
			h := committed(holderRow{1, 1}, holderRow{1, 2})
			h.remove(1, 1)
			h.remove(1, 3)
			Expect(h.commit).To(PanicWith("holders: host 3 is not a holder of body 1"))
			return h
		}

		DescribeTable("readers refuse instead of answering from it",
			func(read func(h *holders) error) {
				Expect(read(panicked())).To(MatchError(ErrHoldersUnavailable))
			},
			Entry("each", func(h *holders) error {
				return h.each(1, "", false, func(string) bool {
					Fail("each yielded from an unusable index")
					return false
				})
			}),
			Entry("certnames", func(h *holders) error {
				got, err := h.certnames(1)
				Expect(got).To(BeNil())
				return err
			}),
			Entry("count", func(h *holders) error {
				n, err := h.count(1)
				Expect(n).To(BeZero())
				return err
			}),
		)

		It("stays unusable through a later commit", func() {
			h := panicked()
			Expect(h.unusable()).To(BeTrue())
			h.begin() // as the writer does before each transaction
			h.add(1, 3)
			h.commit()
			Expect(h.unusable()).To(BeTrue())
			_, err := h.certnames(1)
			Expect(err).To(MatchError(ErrHoldersUnavailable))
		})

		It("is usable again once loaded", func() {
			h := panicked()
			Expect(h.load(seqHosts(map[int64]string{1: "c.example", 2: "a.example"}), seqRows([]holderRow{{1, 1}, {1, 2}}))).To(Succeed())
			Expect(h.unusable()).To(BeFalse())
			Expect(h.certnames(1)).To(Equal([]string{"a.example", "c.example"}))
			Expect(h.count(1)).To(Equal(2))
		})

		It("stays unusable when a load fails", func() {
			h := panicked()
			Expect(h.load(seqHosts(map[int64]string{0: "a"}), seqRows(nil))).To(HaveOccurred())
			Expect(h.unusable()).To(BeTrue())
		})
	})

	It("dropHost removes the host from every body it held", func() {
		h := committed(holderRow{1, 1}, holderRow{1, 2}, holderRow{2, 1}, holderRow{3, 1}, holderRow{3, 3})
		h.dropHost(1, []int64{1, 2, 3})
		h.commit()
		Expect(h.certnames(1)).To(Equal([]string{"a.example"}))
		Expect(h.certnames(2)).To(BeEmpty())
		Expect(h.certnames(3)).To(Equal([]string{"b.example"}))
	})

	Describe("load", func() {
		It("equals the same rows added and committed one by one", func() {
			const hosts, bodies, rows = 40, 60, 1000
			rng := rand.New(rand.NewPCG(1, 2))
			names := map[int64]string{}
			for id := int64(1); id <= hosts; id++ {
				names[id] = fmt.Sprintf("host-%03d.example", rng.IntN(1000)*hosts+int(id))
			}
			var data []holderRow
			for range rows {
				data = append(data, holderRow{int64(rng.IntN(bodies) + 1), int64(rng.IntN(hosts) + 1)})
			}
			inactive := []int64{3, 17, 30}

			loaded := newHolders()
			Expect(loaded.load(seqHosts(names, inactive...), seqRows(data))).To(Succeed())

			stepped := newHolders()
			for id, name := range names {
				stepped.setHost(id, name, !slices.Contains(inactive, id))
			}
			for _, r := range data {
				stepped.add(r.body, r.host)
				stepped.commit()
			}
			for body := int64(0); body <= bodies+1; body++ {
				for _, activeOnly := range []bool{false, true} {
					Expect(eachCertnames(loaded, body, "", activeOnly)).To(Equal(eachCertnames(stepped, body, "", activeOnly)), "body %d", body)
				}
				n, err := stepped.count(body)
				Expect(err).NotTo(HaveOccurred())
				Expect(loaded.count(body)).To(Equal(n))
			}
		})

		It("replaces what was there and discards what was staged", func() {
			h := committed(holderRow{1, 1})
			h.add(1, 2)
			Expect(h.load(seqHosts(map[int64]string{9: "n.example"}), seqRows([]holderRow{{4, 9}}))).To(Succeed())
			h.commit()
			Expect(h.certnames(1)).To(BeEmpty())
			Expect(h.certnames(4)).To(Equal([]string{"n.example"}))
		})

		It("sorts holders by certname, not by host id", func() {
			h := newHolders()
			names := map[int64]string{1: "z", 2: "m", 3: "a"}
			Expect(h.load(seqHosts(names), seqRows([]holderRow{{1, 1}, {1, 2}, {1, 3}}))).To(Succeed())
			Expect(h.certnames(1)).To(Equal([]string{"a", "m", "z"}))
		})

		It("holds a body id past uint32", func() {
			h := newHolders()
			body := int64(math.MaxUint32) + 7
			Expect(h.load(seqHosts(map[int64]string{1: "a", 2: "b"}), seqRows([]holderRow{{body, 2}, {body, 1}}))).To(Succeed())
			Expect(h.certnames(body)).To(Equal([]string{"a", "b"}))
			h.add(body, 3)
			h.setHost(3, "c", true)
			h.commit()
			Expect(h.count(body)).To(Equal(3))
			h.remove(body, 3)
			h.commit()
			Expect(h.certnames(body)).To(Equal([]string{"a", "b"}))
		})

		It("collapses a repeated row", func() {
			h := newHolders()
			Expect(h.load(seqHosts(map[int64]string{1: "a"}), seqRows([]holderRow{{1, 1}, {1, 1}}))).To(Succeed())
			Expect(h.count(1)).To(Equal(1))
		})

		DescribeTable("refuses what it cannot hold and keeps the old index",
			func(names map[int64]string, rows []holderRow) {
				h := committed(holderRow{1, 1})
				Expect(h.load(seqHosts(names), seqRows(rows))).To(HaveOccurred())
				Expect(h.certnames(1)).To(Equal([]string{"c.example"}))
			},
			Entry("a host id past uint32", map[int64]string{math.MaxUint32 + 1: "a"}, nil),
			Entry("a host id of zero", map[int64]string{0: "a"}, nil),
			Entry("a negative host id", map[int64]string{-1: "a"}, nil),
			Entry("a negative body id", map[int64]string{1: "a"}, []holderRow{{-1, 1}}),
			Entry("a body id of zero", map[int64]string{1: "a"}, []holderRow{{0, 1}}),
			Entry("a row naming a host that is not in hosts", map[int64]string{1: "a"}, []holderRow{{1, 2}}),
		)

		It("returns what the iterators fail with", func() {
			boom := errors.New("scan failed")
			h := committed(holderRow{1, 1})
			err := h.load(
				func(func(int64, string, bool) bool) error { return nil },
				func(yield func(int64, int64) bool) error { yield(1, 1); return boom })
			Expect(err).To(MatchError(boom))
			err = h.load(func(func(int64, string, bool) bool) error { return boom }, seqRows(nil))
			Expect(err).To(MatchError(boom))
			Expect(h.certnames(1)).To(Equal([]string{"c.example"}))
		})
	})

	It("costs what its live bodies cost, however many bodies came and went", func() {
		// A fixed estate of hosts × perHost bodies, then churn bodies: one
		// host at a time leaves a body (its only holder, so the body goes,
		// as the sweep would delete it) for a new one with a new, larger id.
		const hosts, perHost, churn = 10, 20, 100_000
		h := newHolders()
		for id := int64(1); id <= hosts; id++ {
			h.setHost(id, fmt.Sprintf("node-%02d.example", id), true)
		}
		held := make([][]int64, hosts+1) // held[host][k]: the body in host's slot k
		next := int64(1)
		for host := int64(1); host <= hosts; host++ {
			held[host] = make([]int64, perHost)
			for k := range perHost {
				held[host][k] = next
				h.add(next, host)
				next++
			}
		}
		h.commit()
		steady := h.bytes()
		// Two collections, so memory freed by the first (finalizers, sweeping)
		// is out of both samples.
		runtime.GC()
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)

		for i := range churn {
			host, k := int64(i%hosts)+1, (i/hosts)%perHost
			h.remove(held[host][k], host)
			held[host][k] = next
			h.add(next, host)
			next++
			h.commit()
		}
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&after)

		GinkgoWriter.Printf("steady %d bytes, after churning %d bodies %d bytes, heap %+d bytes\n",
			steady, churn, h.bytes(), int64(after.HeapAlloc)-int64(before.HeapAlloc))
		Expect(h.bytes()).To(BeNumerically("<=", steady+steady/4))
		Expect(int64(after.HeapAlloc)-int64(before.HeapAlloc)).To(BeNumerically("<", 256<<10),
			"the heap grew with the bodies that came and went")
		Expect(h.count(held[1][0])).To(Equal(1))
		Expect(h.count(1)).To(BeZero(), "the first body left long ago")
	})

	Describe("bytes", func() {
		It("leaves staged changes out until they commit", func() {
			h := committed(holderRow{1, 1})
			before := h.bytes()
			h.setHost(4, "a-much-longer-certname.example", true)
			h.add(1, 4)
			Expect(h.bytes()).To(Equal(before))
			h.commit()
			Expect(h.bytes()).To(BeNumerically(">", before))
		})

		It("counts live entries only: a purged host's name and a body's list go", func() {
			h := committed(holderRow{1, 1}, holderRow{2, 1})
			full := h.bytes()
			h.dropHost(1, []int64{1, 2})
			h.commit()
			Expect(h.bytes()).To(BeNumerically("<", full))
		})
	})

	It("costs at most 10 bytes per row", func() {
		const hosts, bodies, target = 3000, 44769, 4_500_000
		const single, few, wide, all = 21014, 14992, 8760, 3
		rng := rand.New(rand.NewPCG(7, 8))

		counts := make([]int, 0, bodies)
		sum := 0
		add := func(n, lo, hi int) {
			for range n {
				c := lo + rng.IntN(hi-lo+1)
				counts = append(counts, c)
				sum += c
			}
		}
		add(single, 1, 1)
		add(few, 2, 30)
		add(all, hosts, hosts)
		// The rest of the rows go to the widely shared bodies, spread
		// uniformly around their mean share.
		mean := (target - sum) / wide
		add(wide, 31, 2*mean-31)
		Expect(counts).To(HaveLen(bodies))
		Expect(slices.Max(counts)).To(BeNumerically("<=", hosts))

		names := make(map[int64]string, hosts)
		for id := int64(1); id <= hosts; id++ {
			names[id] = fmt.Sprintf("node-%04d.prod.example.com", id)
		}
		perm := make([]int64, hosts)
		for i := range perm {
			perm[i] = int64(i + 1)
		}
		var rows int64
		rowSeq := func(yield func(body, host int64) bool) error {
			for i, c := range counts {
				for j := range c { // partial Fisher-Yates: c distinct hosts
					k := j + rng.IntN(hosts-j)
					perm[j], perm[k] = perm[k], perm[j]
					rows++
					if !yield(int64(i+1), perm[j]) {
						return nil
					}
				}
			}
			return nil
		}

		h := newHolders()
		start := time.Now()
		Expect(h.load(seqHosts(names), rowSeq)).To(Succeed())
		GinkgoWriter.Printf("loaded %d rows in %s, %d bytes\n", rows, time.Since(start), h.bytes())

		Expect(rows).To(BeNumerically(">=", 4_400_000))
		Expect(float64(h.bytes()) / float64(rows)).To(BeNumerically("<=", 10))
	})
})
