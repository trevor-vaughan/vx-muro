// Package httperr writes the error body every vx-muro HTTP endpoint uses.
package httperr

import (
	"encoding/json"
	"net/http"
)

// Write sends status with the one-line JSON body {"error":msg}. HTML
// characters in msg are not escaped. A write error means the client has
// gone; there is no one left to tell.
func Write(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]string{"error": msg})
}
