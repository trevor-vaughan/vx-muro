package pdbapi

import (
	"encoding/json"
	"io"
	"net/http"
)

// writeJSON sends v as the whole response. Write errors mean the client has
// gone; there is no one left to tell.
func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// Refusals use httperr.Write. The terminus treats a 404 or 5xx as a broken
// server (failover), so an unsupported or invalid request must get 400, or 413
// when it is too large; 503 is for one that cannot be served just now.

// writePlainError sends msg as a one-line text/plain body. It is the one
// refusal that must not be JSON: puppetdb_query (the PQL endpoint) parses the
// body as JSON without checking the status, so a JSON error would be returned
// to the manifest as data and the compile would go on. A body that does not
// parse fails the compile with msg in the parser's error, as OpenVoxDB's
// plain-text query errors do.
func writePlainError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, msg+"\n")
}
