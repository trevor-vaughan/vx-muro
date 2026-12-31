package httperr

import (
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Write", func() {
	It("writes a JSON error body with the status and content type", func() {
		rec := httptest.NewRecorder()
		Write(rec, http.StatusForbidden, `certificate "a" <b> & c is not allowed`)
		Expect(rec.Code).To(Equal(http.StatusForbidden))
		Expect(rec.Header().Get("Content-Type")).To(Equal("application/json"))
		Expect(rec.Body.String()).To(Equal(`{"error":"certificate \"a\" <b> & c is not allowed"}` + "\n"))
	})
})
