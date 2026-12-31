package collect

import (
	"bytes"
	"encoding/json"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

// resourceRow is one row of /pdb/query/v4/resources. file and line are null
// when the catalog did not give them.
type resourceRow struct {
	Certname    string      `json:"certname"`
	Resource    string      `json:"resource"`
	Type        string      `json:"type"`
	Title       string      `json:"title"`
	Exported    bool        `json:"exported"`
	Tags        []string    `json:"tags"`
	File        *string     `json:"file"`
	Line        *int        `json:"line"`
	Environment string      `json:"environment"`
	Parameters  wire.Params `json:"parameters"`
}

// encodeRow returns r's /pdb/query/v4/resources row as exported by certname
// in environment env, digest being r's body digest: the bytes
// json.Encoder (SetEscapeHTML(false)) writes, trailing newline included.
// Nil tags encode as [], and no parameters as {}.
func encodeRow(certname, env, digest string, r wire.Resource) []byte {
	out := resourceRow{
		Certname: certname, Resource: digest, Type: r.Type, Title: r.Title,
		Exported: true, Tags: r.Tags, Environment: env, Parameters: r.Parameters,
	}
	if out.Tags == nil {
		out.Tags = []string{}
	}
	if r.File != "" {
		out.File = &r.File
	}
	if r.Line != 0 {
		out.Line = &r.Line
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	// Encode cannot fail for a row of strings, a number and canonical bytes.
	_ = enc.Encode(out)
	// A copy, so the row holds len, not the buffer's spare capacity.
	return bytes.Clone(buf.Bytes())
}
