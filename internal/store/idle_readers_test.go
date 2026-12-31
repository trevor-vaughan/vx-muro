package store

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("read connections", func() {
	// An idle one that has read much holds pages of the cache the writer
	// shares, and the writer then reads its own from the file again and again
	// (readIdleTime).
	It("are closed once idle, and opened again for the next read", func() {
		s := openTest(GinkgoTB(), GinkgoTB().TempDir())
		ctx := context.Background()
		var done []func()
		for range 2 {
			_, release, err := s.readConn(ctx)
			Expect(err).NotTo(HaveOccurred())
			done = append(done, release)
		}
		Consistently(func() int { return s.read.Stats().OpenConnections }, readIdleTime+time.Second, "100ms").
			Should(BeNumerically(">=", 2), "a connection in use must stay open")
		for _, release := range done {
			release()
		}
		Eventually(func() int { return s.read.Stats().OpenConnections }, 5*readIdleTime, "100ms").Should(BeZero())

		_, found, err := s.Host(ctx, "nosuch.example")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeFalse())
	})
})
