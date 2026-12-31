//go:build integration

// Command parity replays the queries the stock openvoxdb-termini sends
// against vx-muro and a stock OpenVoxDB that have ingested the same agents'
// facts and catalogs, and diffs the normalised answers. The pass/fail rule is
// in the verdict package.
//
// It covers a fixed table of collector expressions (/pdb/query/v4/resources),
// facts searches (/pdb/query/v4/nodes?query=...) and facts lookups
// (/pdb/query/v4/nodes/<certname>/facts), including an unknown host and a
// host it deactivates itself. It writes a Markdown table to -report and exits
// 1 if any answer differs.
//
// Normalisation (verdict.Resources, verdict.Nodes, verdict.Facts): rows are
// sorted; each row's tags are sorted (a set); the resource row's "resource"
// field is dropped because OpenVoxDB's is a SHA-1 of its own serialisation and
// vx-muro's a SHA-256 of canonical JSON, both opaque identifiers. Facts-search
// rows are compared by certname, environments and shape (which fields are
// present and null), since timestamps are receive times on two different
// servers. Facts
// lookups compare values only for the facts that hold between two runs, and
// require each of those in both answers.
package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/voxpupuli/vx-muro/internal/config"
	"github.com/voxpupuli/vx-muro/test/integration/parity/verdict"
)

// resourceCase is one collection query: exported resources of Type not from
// Exclude, matching Filter (raw JSON, "" for none). Expr is how a manifest
// would write it. MinRows is the fewest rows a correct answer has, so two
// backends that both wrongly return nothing do not pass. Diverge, when set,
// is the statuses the two must answer instead: a known difference, or a
// refusal by both.
type resourceCase struct {
	Expr, Type, Exclude, Filter string
	MinRows                     int
	Diverge                     *verdict.Divergence
}

var resourceCases = []resourceCase{
	{"Nagios_host <<| |>>", "Nagios_host", "mon1", "", 2, nil},
	{"Sshkey <<| |>> (from mon1)", "Sshkey", "mon1", "", 2, nil},
	{"Sshkey <<| |>> (from web1)", "Sshkey", "web1", "", 2, nil},
	{"Vxmtest::Thing <<| |>>", "Vxmtest::Thing", "mon1", "", 8, nil},
	{"tag == 'web'", "Vxmtest::Thing", "mon1", `["=","tag","web"]`, 8, nil},
	{"tag == 'WEB' (sent as is; the terminus downcases)", "Vxmtest::Thing", "mon1", `["=","tag","WEB"]`, 8, nil},
	{"tag == 'tier_front'", "Vxmtest::Thing", "mon1", `["=","tag","tier_front"]`, 2, nil},
	{"title == 'port-web1'", "Vxmtest::Thing", "mon1", `["=","title","port-web1"]`, 1, nil},
	{"title != 'port-web1'", "Vxmtest::Thing", "mon1", `["not",["=","title","port-web1"]]`, 7, nil},
	{"title == 'odd [x] /srv/web1 ü'", "Vxmtest::Thing", "mon1", `["=","title","odd [x] /srv/web1 ü"]`, 1, nil},
	{"port == 80", "Vxmtest::Thing", "mon1", `["=",["parameter","port"],80]`, 2, nil},
	{"port == '80'", "Vxmtest::Thing", "mon1", `["=",["parameter","port"],"80"]`, 2, nil},
	{"port != 80", "Vxmtest::Thing", "mon1", `["not",["=",["parameter","port"],80]]`, 6, nil},
	{"members == ['a','b']", "Vxmtest::Thing", "mon1", `["=",["parameter","members"],["a","b"]]`, 2, nil},
	{"members == 'a'", "Vxmtest::Thing", "mon1", `["=",["parameter","members"],"a"]`, 2, nil},
	{"members == ['b','a']", "Vxmtest::Thing", "mon1", `["=",["parameter","members"],["b","a"]]`, 2, nil},
	{"weight == 4", "Vxmtest::Thing", "mon1", `["=",["parameter","weight"],4]`, 2, nil},
	{"weight == 4.0", "Vxmtest::Thing", "mon1", `["=",["parameter","weight"],4.0]`, 2, nil},
	{"enabled == true", "Vxmtest::Thing", "mon1", `["=",["parameter","enabled"],true]`, 2, nil},
	{"enabled == false", "Vxmtest::Thing", "mon1", `["=",["parameter","enabled"],false]`, 2, nil},
	{"label == 'secret' (sensitive parameter redacted)", "Vxmtest::Thing", "mon1", `["=",["parameter","label"],"secret"]`, 2, nil},
	{"tag == 'web' and port == 80", "Vxmtest::Thing", "mon1", `["and",["=","tag","web"],["=",["parameter","port"],80]]`, 2, nil},
	{"title == 'port-web1' or title == 'sport-web2'", "Vxmtest::Thing", "mon1", `["or",["=","title","port-web1"],["=","title","sport-web2"]]`, 2, nil},
	{"(tag == 'odd' or label == 'web') and title != 'port-web2'", "Vxmtest::Thing", "mon1", `["and",["or",["=","tag","odd"],["=",["parameter","label"],"web"]],["not",["=","title","port-web2"]]]`, 3, nil},
	{"tag == 'odd' or (label == 'secret' and title != 'secret-web2') (as in vxmtest::mon)", "Vxmtest::Thing", "mon1", `["or",["=","tag","odd"],["and",["=",["parameter","label"],"secret"],["not",["=","title","secret-web2"]]]]`, 3, nil},
	{"nosuch == 'x' (absent parameter)", "Vxmtest::Thing", "mon1", `["=",["parameter","nosuch"],"x"]`, 0, nil},
	{"nosuch != 'x' (absent parameter, negated)", "Vxmtest::Thing", "mon1", `["not",["=",["parameter","nosuch"],"x"]]`, 8, nil},
	{"not (title == 'port-web1' or tag == 'odd') (nested not)", "Vxmtest::Thing", "mon1", `["not",["or",["=","title","port-web1"],["=","tag","odd"]]]`, 5, nil},
	{"File <<| |>> (type nobody exports)", "File", "mon1", "", 0, nil},
	{"Vxmtest::Thing <<| |>> from web2 (own exports left out)", "Vxmtest::Thing", "web2", "", 4, nil},
	{"tag == 1 (non-string tag)", "Vxmtest::Thing", "mon1", `["=","tag",1]`, 0, &verdict.Divergence{PDB: 200, VXM: 400,
		Why: "the terminus cannot send it (it calls downcase on the value, which fails the compile first); vx-muro refuses it rather than answer []"}},
	{"title == 1 (non-string title)", "Vxmtest::Thing", "mon1", `["=","title",1]`, 0, &verdict.Divergence{PDB: 500, VXM: 400,
		Why: "both fail the compile; OpenVoxDB with an SQL error (text = integer), vx-muro with a 400 naming the filter"}},
}

// nodesCases are facts searches in the form the facts terminus builds, with
// the fewest rows a correct answer has and, as resourceCase, Diverge.
var nodesCases = []struct {
	Query   string
	MinRows int
	Diverge *verdict.Divergence
}{
	{`["and"]`, 0, &verdict.Divergence{PDB: 400, VXM: 400,
		Why: "an \"and\" with no term is refused by both"}},
	{`["and",["=",["fact","kernel"],"Linux"]]`, 3, nil},
	{`["and",["=",["fact","vxm_role"],"web"]]`, 2, nil},
	{`["and",["not",["=",["fact","vxm_role"],"web"]]]`, 1, nil},
	{`["and",["=",["fact","vxm_role"],"web"],[">",["fact","vxm_weight"],5]]`, 1, nil},
	{`["and",[">",["fact","vxm_weight"],4]]`, 1, nil},
	{`["and",[">=",["fact","vxm_weight"],4]]`, 3, nil},
	{`["and",["<",["fact","vxm_weight"],7]]`, 2, nil},
	{`["and",["<=",["fact","vxm_weight"],4.0]]`, 2, nil},
	{`["and",["=",["fact","vxm_weight"],4]]`, 2, nil},
	{`["and",["=",["fact","vxm_weight"],4.0]]`, 2, nil},
	{`["and",["=",["fact","vxm_weight"],"4"]]`, 0, nil},
	{`["and",["=",["fact","nosuch"],"x"]]`, 0, nil},
	{`["and",["not",["=",["fact","nosuch"],"x"]]]`, 3, nil},
}

type backend struct {
	name string
	base string
	http *http.Client
}

func (b backend) get(path string) (verdict.Answer, error) {
	resp, err := b.http.Get(b.base + path)
	if err != nil {
		return verdict.Answer{}, fmt.Errorf("%s: GET %s: %w", b.name, path, err)
	}
	defer func() { _ = resp.Body.Close() }() // read-only body, the read error is handled
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return verdict.Answer{}, fmt.Errorf("%s: GET %s: %w", b.name, path, err)
	}
	return verdict.Answer{Status: resp.StatusCode, Body: body}, nil
}

func (b backend) command(command string, version int, certname string, ts time.Time, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	q := url.Values{
		"command": {command}, "version": {fmt.Sprint(version)},
		"certname": {certname}, "producer-timestamp": {ts.Format(time.RFC3339Nano)},
	}
	resp, err := b.http.Post(b.base+"/pdb/cmd/v1?"+q.Encode(), "application/json", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%s: %s: %w", b.name, command, err)
	}
	defer func() { _ = resp.Body.Close() }() // read-only body, the read error is handled
	reply, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s: HTTP %d: %s", b.name, command, resp.StatusCode, reply)
	}
	return nil
}

// outcome is one compared request.
type outcome struct {
	section, expr string
	verdict.Result
}

// compare runs path on both backends and judges the two answers.
func compare(section, expr, path string, minRows int, pdb, vxm backend, norm verdict.Norm, want *verdict.Divergence) outcome {
	o := outcome{section: section, expr: expr}
	a, err := pdb.get(path)
	if err != nil {
		o.PDB, o.VXM, o.Detail = "error", "-", err.Error()
		return o
	}
	b, err := vxm.get(path)
	if err != nil {
		o.PDB, o.VXM, o.Detail = fmt.Sprint(a.Status), "error", err.Error()
		return o
	}
	o.Result = verdict.Judge(a, b, minRows, norm, want)
	return o
}

// sameJSON runs path on both backends and judges the two answers by
// verdict.SameJSON.
func sameJSON(section, expr, path string, pdb, vxm backend) outcome {
	o := outcome{section: section, expr: expr}
	a, errA := pdb.get(path)
	b, errB := vxm.get(path)
	if errA != nil || errB != nil {
		o.PDB, o.VXM, o.Detail = "error", "error", fmt.Sprintf("%v %v", errA, errB)
		return o
	}
	o.Result = verdict.SameJSON(a, b)
	return o
}

// deactivateGhost gives both backends a host "ghost" with facts, then
// deactivates it, and waits until OpenVoxDB (which queues commands) shows it.
func deactivateGhost(pdb, vxm backend) error {
	factsAt := time.Now().UTC()
	deactAt := factsAt.Add(time.Second)
	facts := map[string]any{
		"certname": "ghost", "environment": "production", "producer": "parity",
		"producer_timestamp": factsAt.Format(time.RFC3339Nano),
		"values":             map[string]any{"vxm_role": "ghost", "kernel": "Linux"},
	}
	deact := map[string]any{"certname": "ghost", "producer_timestamp": deactAt.Format(time.RFC3339Nano)}
	for _, b := range []backend{pdb, vxm} {
		if err := b.command("replace_facts", 5, "ghost", factsAt, facts); err != nil {
			return err
		}
		if err := b.command("deactivate_node", 3, "ghost", deactAt, deact); err != nil {
			return err
		}
	}
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		a, err := pdb.get("/pdb/query/v4/nodes/ghost")
		if err != nil {
			return err
		}
		if a.Status == http.StatusOK {
			var node struct{ Deactivated *time.Time }
			if err := json.Unmarshal(a.Body, &node); err != nil {
				return fmt.Errorf("openvoxdb: nodes/ghost: %w", err)
			}
			if node.Deactivated != nil && !node.Deactivated.Before(factsAt.Truncate(time.Millisecond)) {
				return nil
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("openvoxdb did not show ghost deactivated within 60s")
}

func client(cert, key, cacert string) (*http.Client, error) {
	pair, err := tls.LoadX509KeyPair(cert, key)
	if err != nil {
		return nil, err
	}
	pem, err := os.ReadFile(cacert)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("no certificates in %s", cacert)
	}
	return &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			Certificates: []tls.Certificate{pair}, RootCAs: pool, MinVersion: tls.VersionTLS13,
			CurvePreferences: config.DefaultTLSGroups(),
		}},
	}, nil
}

func resourcesPath(c resourceCase) string {
	q := fmt.Sprintf(`["and",["=","type",%q],["=","exported",true],["not",["=","certname",%q]]`, c.Type, c.Exclude)
	if c.Filter != "" {
		q += "," + c.Filter
	}
	q += "]"
	return "/pdb/query/v4/resources?query=" + url.QueryEscape(q)
}

func main() {
	vxmURL := flag.String("vx-muro", "https://localhost:8081", "vx-muro base URL")
	pdbURL := flag.String("openvoxdb", "https://openvoxdb:8081", "OpenVoxDB base URL")
	cert := flag.String("cert", "", "client certificate (PEM)")
	key := flag.String("key", "", "client key (PEM)")
	cacert := flag.String("cacert", "", "CA bundle (PEM)")
	report := flag.String("report", "", "write the Markdown report here")
	flag.Parse()

	hc, err := client(*cert, *key, *cacert)
	if err != nil {
		fmt.Fprintln(os.Stderr, "parity:", err)
		os.Exit(2)
	}
	pdb := backend{"openvoxdb", *pdbURL, hc}
	vxm := backend{"vx-muro", *vxmURL, hc}

	if err := deactivateGhost(pdb, vxm); err != nil {
		fmt.Fprintln(os.Stderr, "parity:", err)
		os.Exit(2)
	}

	var results []outcome
	for _, c := range resourceCases {
		expr := fmt.Sprintf("%s from %s: `%s`", c.Type, c.Exclude, c.Expr)
		if c.Filter != "" {
			expr += " → `" + c.Filter + "`"
		}
		results = append(results, compare("resources", expr, resourcesPath(c), c.MinRows, pdb, vxm, verdict.Resources, c.Diverge))
	}
	for _, c := range nodesCases {
		results = append(results, compare("nodes", "`"+c.Query+"`", "/pdb/query/v4/nodes?query="+url.QueryEscape(c.Query), c.MinRows, pdb, vxm, verdict.Nodes, c.Diverge))
	}
	for _, h := range []string{"web1", "mon1"} {
		results = append(results, compare("facts", h, "/pdb/query/v4/nodes/"+h+"/facts", 1, pdb, vxm, verdict.Facts, nil))
	}
	results = append(results,
		sameJSON("facts", "unknown host nosuch", "/pdb/query/v4/nodes/nosuch/facts", pdb, vxm),
		sameJSON("facts", "deactivated host ghost", "/pdb/query/v4/nodes/ghost/facts", pdb, vxm))

	var md strings.Builder
	md.WriteString("| # | query | OpenVoxDB | vx-muro | parity |\n|---|---|---|---|---|\n")
	failed := 0
	for i, r := range results {
		mark := "same"
		if r.Note != "" {
			how := "differs"
			if r.PDB == r.VXM {
				how = "same status"
			}
			mark = how + " as expected: " + r.Note
		}
		if !r.OK {
			mark = "**DIFFERENT**"
			failed++
		}
		fmt.Fprintf(&md, "| %d | %s %s | %s | %s | %s |\n", i+1, r.section, strings.ReplaceAll(r.expr, "|", "\\|"), r.PDB, r.VXM, mark)
	}
	for _, r := range results {
		if r.Detail != "" && (!r.OK || r.PDB != r.VXM) {
			fmt.Fprintf(&md, "\n%s %s:\n```\n%s\n```\n", r.section, r.expr, r.Detail)
		}
	}
	if *report != "" {
		if err := os.WriteFile(*report, []byte(md.String()), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "parity:", err)
			os.Exit(2)
		}
	}
	fmt.Print(md.String())
	fmt.Printf("\n%d compared, %d different\n", len(results), failed)
	if failed > 0 {
		os.Exit(1)
	}
}
