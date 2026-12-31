// Package verdict decides whether two backends' answers to one query count as
// parity. It is apart from the replayer, which needs the integration stack, so
// that task test covers the decision.
package verdict

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// Answer is one backend's reply.
type Answer struct {
	Status int
	Body   []byte
}

// Divergence is an answer other than two matching 200s that a case expects:
// it passes only if the two backends answer exactly these status codes.
type Divergence struct {
	PDB, VXM int
	Why      string
}

// Norm renders a 200 body in comparable form and counts its rows.
type Norm func([]byte) (string, int, error)

// Result is the verdict on one pair of answers. PDB and VXM summarise what
// each backend answered, and Note explains an expected difference.
type Result struct {
	PDB, VXM     string
	OK           bool
	Detail, Note string
}

// Judge compares OpenVoxDB's answer a with vx-muro's answer b. With want set,
// only those two statuses pass: a refusal both backends are expected to make
// is such a case too (each words its refusal its own way, so bodies are not
// compared). Otherwise two 200s are compared with norm, and must have at least
// minRows rows; anything else differs.
func Judge(a, b Answer, minRows int, norm Norm, want *Divergence) Result {
	var r Result
	if want == nil && a.Status == http.StatusOK && b.Status == http.StatusOK {
		na, ca, errA := norm(a.Body)
		nb, cb, errB := norm(b.Body)
		r.PDB, r.VXM = fmt.Sprintf("200, %d rows", ca), fmt.Sprintf("200, %d rows", cb)
		switch {
		case errA != nil || errB != nil:
			r.Detail = fmt.Sprintf("decode: openvoxdb %v, vx-muro %v", errA, errB)
		case na != nb:
			r.Detail = fmt.Sprintf("openvoxdb:\n%s\nvx-muro:\n%s", na, nb)
		case ca < minRows:
			r.Detail = fmt.Sprintf("both answered %d rows; a correct answer has at least %d", ca, minRows)
		default:
			r.OK = true
		}
		return r
	}
	r.PDB, r.VXM = fmt.Sprint(a.Status), fmt.Sprint(b.Status)
	if want != nil {
		r.OK, r.Note = a.Status == want.PDB && b.Status == want.VXM, want.Why
	}
	r.Detail = fmt.Sprintf("openvoxdb %d %s / vx-muro %d %s", a.Status, OneLine(a.Body), b.Status, OneLine(b.Body))
	return r
}

// SameJSON compares OpenVoxDB's answer a with vx-muro's answer b, whatever
// their status: the statuses must match, and the bodies as JSON values
// (OpenVoxDB pretty-prints its error bodies; the terminus only parses them). A
// body that does not decode differs.
func SameJSON(a, b Answer) Result {
	ja, errA := Decode(a.Body)
	jb, errB := Decode(b.Body)
	// What Decode returns always marshals, nil from a failed decode included.
	ca, _ := json.Marshal(ja)
	cb, _ := json.Marshal(jb)
	r := Result{PDB: fmt.Sprintf("%d `%s`", a.Status, ca), VXM: fmt.Sprintf("%d `%s`", b.Status, cb)}
	r.OK = errA == nil && errB == nil && a.Status == b.Status && string(ca) == string(cb)
	if !r.OK {
		r.Detail = fmt.Sprintf("openvoxdb %d %s / vx-muro %d %s", a.Status, OneLine(a.Body), b.Status, OneLine(b.Body))
	}
	return r
}

// OneLine collapses whitespace and truncates a body for a report line.
func OneLine(b []byte) string {
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}
