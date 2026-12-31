package store

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

var _ = Describe("what a command reports of itself", func() {
	var s *Store
	BeforeEach(func() { s = openTest(GinkgoTB(), GinkgoT().TempDir()) })

	at := func(minutes int) time.Time { return t0.Add(time.Duration(minutes) * time.Minute) }
	sendFacts := func(minutes int) CommandResult {
		GinkgoHelper()
		r, err := s.ReplaceFacts(context.Background(), soon(), facts(GinkgoTB(), "h", at(minutes), `{}`), nil)
		Expect(err).NotTo(HaveOccurred())
		return r
	}
	sendCatalog := func(minutes int) CommandResult {
		GinkgoHelper()
		r, err := s.ReplaceCatalog(context.Background(), soon(), catalog("h", at(minutes), nil, nil), nil, nil)
		Expect(err).NotTo(HaveOccurred())
		return r.CommandResult
	}
	sendDeactivate := func(minutes int) CommandResult {
		GinkgoHelper()
		r, err := s.Deactivate(context.Background(), soon(), wire.Deactivate{Certname: "h", ProducerTimestamp: at(minutes)}, nil)
		Expect(err).NotTo(HaveOccurred())
		return r
	}
	applied := func(minutes int, inserted bool) CommandResult {
		return CommandResult{Applied: true, Inserted: inserted, ProducerTimestamp: at(minutes)}
	}
	ignored := func(minutes, stored int) CommandResult {
		return CommandResult{ProducerTimestamp: at(minutes), StoredProducerTimestamp: at(stored)}
	}

	It("says facts older than the stored ones were ignored, and for which", func() {
		Expect(sendFacts(10)).To(Equal(applied(10, true)))
		Expect(sendFacts(9)).To(Equal(ignored(9, 10)))
		Expect(sendFacts(10)).To(Equal(applied(10, false)), "redelivery")
	})

	It("says a catalog older than the stored one was ignored, and for which", func() {
		Expect(sendCatalog(10)).To(Equal(applied(10, true)))
		Expect(sendCatalog(9)).To(Equal(ignored(9, 10)))
		Expect(sendCatalog(11)).To(Equal(applied(11, false)))
	})

	It("says a deactivation older than the host's facts or catalog was ignored, naming the newest", func() {
		sendFacts(10)
		Expect(sendDeactivate(9)).To(Equal(ignored(9, 10)))
		sendCatalog(12)
		Expect(sendDeactivate(9)).To(Equal(ignored(9, 12)))
		Expect(sendDeactivate(11)).To(Equal(ignored(11, 12)))
		Expect(sendDeactivate(12)).To(Equal(applied(12, false)))
	})

	// The command committed: the caller still has to hear of a new host.
	It("reports a deactivation whose after hook panicked", func() {
		r, err := s.Deactivate(context.Background(), soon(), wire.Deactivate{Certname: "h", ProducerTimestamp: at(1)},
			func(string) { panic("boom") })
		Expect(err).To(MatchError(ErrAfterPanicked))
		Expect(r).To(Equal(applied(1, true)))
	})

	It("counts an equal deactivation as applied and an older one as ignored", func() {
		Expect(sendDeactivate(10)).To(Equal(applied(10, true)), "a host never seen")
		Expect(sendDeactivate(10)).To(Equal(applied(10, false)), "redelivery")
		Expect(sendDeactivate(9)).To(Equal(ignored(9, 10)))
		Expect(sendDeactivate(11)).To(Equal(applied(11, false)))
	})
})
