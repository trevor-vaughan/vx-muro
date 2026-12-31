package graphapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.yaml.in/yaml/v3"

	"github.com/voxpupuli/vx-muro/internal/config"
	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

// node is a mapping of the OpenAPI document.
type node = map[string]any

// apiDoc is docs/api/openapi.yaml.
type apiDoc struct{ root node }

func loadAPIDoc() apiDoc {
	GinkgoHelper()
	raw, err := os.ReadFile("../../docs/api/openapi.yaml")
	Expect(err).NotTo(HaveOccurred())
	var d apiDoc
	Expect(yaml.Unmarshal(raw, &d.root)).To(Succeed())
	return d
}

// deref follows n's $ref, if it has one. Keywords beside a $ref (a
// description, say) constrain nothing here.
func (d apiDoc) deref(n node) node {
	GinkgoHelper()
	for n["$ref"] != nil {
		ref := n["$ref"].(string)
		Expect(ref).To(HavePrefix("#/"))
		var at any = d.root
		for _, key := range strings.Split(ref[2:], "/") {
			at = at.(node)[key]
			Expect(at).NotTo(BeNil(), "%s: no %s", ref, key)
		}
		n = at.(node)
	}
	return n
}

// operation returns the GET of path, the only method the API has.
func (d apiDoc) operation(path string) node {
	GinkgoHelper()
	item := d.root["paths"].(node)[path].(node)
	Expect(slices.Collect(maps.Keys(item))).To(Equal([]string{"get"}), path)
	return item["get"].(node)
}

// params returns the names of op's parameters that are in where.
func (d apiDoc) params(op node, where string) []string {
	GinkgoHelper()
	return slices.Sorted(maps.Keys(d.paramSchemas(op, where)))
}

// paramSchemas returns the schema of each of op's parameters that are in
// where, by name.
func (d apiDoc) paramSchemas(op node, where string) map[string]node {
	GinkgoHelper()
	schemas := map[string]node{}
	ps, _ := op["parameters"].([]any)
	for _, p := range ps {
		if p := d.deref(p.(node)); p["in"] == where {
			schemas[p["name"].(string)] = d.deref(p["schema"].(node))
		}
	}
	return schemas
}

// schemaKeywords are those violations checks, or that constrain nothing. It
// reports any other, so that the document cannot say more than is checked.
var schemaKeywords = []string{"$ref", "allOf", "type", "enum", "minimum", "required", "properties",
	"additionalProperties", "items", "format", "description", "example"}

// violations returns how v differs from schema s, each with where in v. An
// object with documented properties may have no others, unless
// additionalProperties gives them a schema.
func (d apiDoc) violations(s node, v any, at string) []string {
	GinkgoHelper()
	// Flatten allOf: its parts constrain the same value, and a property that
	// one of them documents is documented.
	parts := []node{}
	var flatten func(n node)
	flatten = func(n node) {
		n = d.deref(n)
		parts = append(parts, n)
		all, _ := n["allOf"].([]any)
		for _, p := range all {
			flatten(p.(node))
		}
	}
	flatten(s)
	var out []string
	bad := func(format string, args ...any) { out = append(out, at+": "+fmt.Sprintf(format, args...)) }
	documented := map[string]bool{}
	// closed: some part documents properties; sealed: some part says there
	// are no others; rest: the schemas the others must match.
	closed, sealed := false, false
	var rest []node
	for _, p := range parts {
		for k := range p {
			if !slices.Contains(schemaKeywords, k) {
				bad("schema keyword %s is not checked", k)
			}
		}
		switch ap := p["additionalProperties"].(type) {
		case nil:
		case node:
			rest = append(rest, ap)
		case bool:
			if ap {
				bad("schema keyword additionalProperties: true is not checked")
			}
			sealed = sealed || !ap
		default:
			bad("additionalProperties %v is not a schema", ap)
		}
		if t := p["type"]; t != nil {
			types, many := t.([]any)
			if !many {
				types = []any{t}
			}
			if !slices.ContainsFunc(types, func(t any) bool { return isType(v, t.(string)) }) {
				bad("%v is not of type %v", v, types)
				continue
			}
		}
		if enum, ok := p["enum"].([]any); ok && !slices.Contains(enum, v) {
			bad("%v is not one of %v", v, enum)
		}
		if low, ok := p["minimum"].(int); ok && v.(float64) < float64(low) {
			bad("%v is below %d", v, low)
		}
		if s, ok := v.(string); ok && p["format"] != nil {
			if p["format"] != "date-time" {
				bad("format %v is not checked", p["format"])
			} else if _, err := time.Parse(time.RFC3339, s); err != nil {
				bad("%q is not a date-time", s)
			}
		}
		if items, ok := v.([]any); ok && p["items"] != nil {
			for i, it := range items {
				out = append(out, d.violations(p["items"].(node), it, at+"["+strconv.Itoa(i)+"]")...)
			}
		}
		o, ok := v.(node)
		if !ok {
			continue
		}
		required, _ := p["required"].([]any)
		for _, k := range required {
			if _, has := o[k.(string)]; !has {
				bad("required %s is missing", k)
			}
		}
		props, has := p["properties"].(node)
		closed = closed || has
		for k, ps := range props {
			documented[k] = true
			if pv, has := o[k]; has {
				out = append(out, d.violations(ps.(node), pv, at+"."+k)...)
			}
		}
	}
	o, _ := v.(node)
	for k, pv := range o {
		if documented[k] {
			continue
		}
		for _, ap := range rest {
			out = append(out, d.violations(ap, pv, at+"."+k)...)
		}
		if sealed || (closed && rest == nil) {
			bad("%s is not documented", k)
		}
	}
	return out
}

// isType reports whether v, as encoding/json decodes it, is of JSON Schema
// type t.
func isType(v any, t string) bool {
	switch v := v.(type) {
	case nil:
		return t == "null"
	case string:
		return t == "string"
	case bool:
		return t == "boolean"
	case float64:
		return t == "number" || (t == "integer" && v == float64(int64(v)))
	case []any:
		return t == "array"
	case node:
		return t == "object"
	}
	return false
}

// The published document and the handler describe the same API: what it
// documents is served, and responses hold what it says and nothing else.
var _ = Describe("docs/api/openapi.yaml", Ordered, ContinueOnFailure, func() {
	var (
		doc apiDoc
		e   *env
		// base is the server expectDocumented asks.
		base string
	)
	// requests has, for every documented path, requests that are answered
	// 200 and between them give each documented query parameter.
	requests := map[string][]string{
		"/v1": {"/v1"},
		"/v1/hosts": {"/v1/hosts?limit=1", "/v1/hosts?after=" + encodeCursor([]string{"a"}),
			"/v1/hosts?fact=os.family&value=RedHat", "/v1/hosts?class=main", "/v1/hosts?state=deactivated"},
		"/v1/hosts/{certname}":       {"/v1/hosts/c", "/v1/hosts/a", "/v1/hosts/facts-only", "/v1/hosts/gone"},
		"/v1/hosts/{certname}/facts": {"/v1/hosts/facts-only/facts"},
		"/v1/hosts/{certname}/resources": {"/v1/hosts/c/resources?limit=1", "/v1/hosts/c/resources?type=Sshkey&tag=ssh",
			"/v1/hosts/c/resources?after=" + encodeCursor([]string{"File", ""})},
		"/v1/hosts/{certname}/resources/{ref}": {"/v1/hosts/c/resources/" + esc("Sshkey[a]"), "/v1/hosts/c/resources/" + esc("File[/x]"),
			"/v1/hosts/a/resources/" + esc("Sshkey[a]")},
		"/v1/hosts/{certname}/resources/{ref}/dependents":   {"/v1/hosts/c/resources/" + esc("Sshkey[a]") + "/dependents?depth=2"},
		"/v1/hosts/{certname}/resources/{ref}/dependencies": {"/v1/hosts/c/resources/" + esc("File[/x]") + "/dependencies?depth=2"},
		"/v1/hosts/{certname}/collected-from":               {"/v1/hosts/c/collected-from?limit=1", "/v1/hosts/c/collected-from?after=" + encodeCursor([]string{"a"})},
		"/v1/hosts/{certname}/collected-by":                 {"/v1/hosts/a/collected-by?limit=1", "/v1/hosts/a/collected-by?after=" + encodeCursor([]string{"c"})},
		"/v1/resources": {"/v1/resources?type=Sshkey&title=a&limit=1", "/v1/resources?tag=ssh",
			"/v1/resources?type=Sshkey&after=" + encodeCursor([]string{"a", "c"})},
	}
	byPath := func(check func(path string)) []any {
		entries := []any{check}
		for _, path := range slices.Sorted(maps.Keys(requests)) {
			entries = append(entries, Entry(path, path))
		}
		return entries
	}

	BeforeAll(func() {
		doc = loadAPIDoc()
		// A checker that could not fail would prove nothing below.
		Expect(doc.violations(node{"$ref": "#/components/schemas/HostItem"}, node{}, "body")).To(ContainElement("body: required site is missing"))
		e = metagraphEnv()
		e.facts("facts-only", `{"os":{"family":"RedHat"}}`)
		e.catalog("main", []wire.Resource{rsrc("Class", "main", false)}, nil)
		e.catalog("gone", nil, nil)
		e.deactivate("gone")
		base = e.srv.URL
	})

	// expectDocumented fetches href and checks the answer against what op
	// documents for its status, which must be want.
	expectDocumented := func(op node, href string, want int) node {
		GinkgoHelper()
		resp, err := http.Get(base + href)
		Expect(err).NotTo(HaveOccurred())
		defer func() { Expect(resp.Body.Close()).To(Succeed()) }()
		raw, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode).To(Equal(want), "%s: %s", href, raw)
		documented, ok := op["responses"].(node)[strconv.Itoa(want)].(node)
		Expect(ok).To(BeTrue(), "%s: status %d is not documented", href, want)
		content := doc.deref(documented)["content"].(node)
		media, ok := content[resp.Header.Get("Content-Type")].(node)
		Expect(ok).To(BeTrue(), "%s: Content-Type %q is not documented", href, resp.Header.Get("Content-Type"))
		var body any
		Expect(json.Unmarshal(raw, &body)).To(Succeed())
		Expect(doc.violations(media["schema"].(node), body, "body")).To(BeEmpty(), "%s: %s", href, raw)
		return body.(node)
	}

	It("documents the paths these specs request", func() {
		Expect(slices.Sorted(maps.Keys(doc.root["paths"].(node)))).To(Equal(slices.Sorted(maps.Keys(requests))))
	})

	DescribeTable("answers as documented", byPath(func(path string) {
		op := doc.operation(path)
		used := map[string]bool{}
		for _, href := range requests[path] {
			body := expectDocumented(op, href, http.StatusOK)
			if lists, ok := body["_embedded"].(node); ok {
				for key, items := range lists {
					Expect(items).NotTo(BeEmpty(), "%s: no %s to check", href, key)
				}
			}
			u, err := url.Parse(href)
			Expect(err).NotTo(HaveOccurred())
			for k := range u.Query() {
				used[k] = true
			}
		}
		Expect(slices.Sorted(maps.Keys(used))).To(Equal(doc.params(op, "query")), "query parameters requested, and documented")
	})...)

	// Any read can fail in the store, and any request can end before it is
	// answered. The root reads nothing.
	DescribeTable("answers a failed read as documented", byPath(func(path string) {
		op := doc.operation(path)
		if path == "/v1" {
			Expect(op["responses"]).NotTo(Or(HaveKey("500"), HaveKey("503")))
			return
		}
		ended := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithCancel(r.Context())
			cancel()
			e.api.ServeHTTP(w, r.WithContext(ctx))
		}))
		DeferCleanup(ended.Close)
		closed, err := store.Open(GinkgoT().TempDir(), 1, e.api.log)
		Expect(err).NotTo(HaveOccurred())
		Expect(closed.Close()).To(Succeed())
		DeferCleanup(func(st *store.Store, url string) { e.api.st, base = st, url }, e.api.st, base)

		base = ended.URL
		expectDocumented(op, requests[path][0], http.StatusServiceUnavailable)
		base, e.api.st = e.srv.URL, closed
		expectDocumented(op, requests[path][0], http.StatusInternalServerError)
	})...)

	// The checker itself: what additionalProperties says is checked.
	DescribeTable("checks additionalProperties",
		func(schema node, body node, want ...string) {
			Expect(doc.violations(schema, body, "body")).To(ConsistOf(want))
		},
		Entry("false closes an object without properties",
			node{"type": "object", "additionalProperties": false}, node{"x": "y"}, "body: x is not documented"),
		Entry("a subschema applies to each undocumented property",
			node{"additionalProperties": node{"type": "string"}}, node{"a": "s", "b": 1.0}, "body.b: 1 is not of type [string]"),
		Entry("a subschema beside properties leaves those to their own",
			node{"properties": node{"a": node{"type": "integer"}}, "additionalProperties": node{"type": "string"}},
			node{"a": 1.0, "b": "s"}),
		Entry("false beside a subschema of another part still closes",
			node{"allOf": []any{node{"additionalProperties": false}, node{"additionalProperties": node{"type": "string"}}}},
			node{"b": "s"}, "body: b is not documented"),
		Entry("true is reported",
			node{"additionalProperties": true}, node{}, "body: schema keyword additionalProperties: true is not checked"),
	)

	DescribeTable("takes exactly the documented parameters", byPath(func(path string) {
		op := doc.operation(path)
		inPath := []string{}
		for _, m := range regexp.MustCompile(`\{(\w+)\}`).FindAllStringSubmatch(path, -1) {
			inPath = append(inPath, m[1])
		}
		Expect(doc.params(op, "path")).To(ConsistOf(inPath))

		// A refused parameter's error lists the ones the path supports.
		href, _, _ := strings.Cut(requests[path][0], "?")
		body := expectDocumented(op, href+"?undocumented=1", http.StatusBadRequest)
		m := regexp.MustCompile(`\(supported: (.*)\)$`).FindStringSubmatch(body["error"].(string))
		Expect(m).NotTo(BeNil(), "%v", body)
		supported := []string{}
		if m[1] != "" {
			supported = strings.Split(m[1], ", ")
		}
		Expect(supported).To(ConsistOf(doc.params(op, "query")))
	})...)

	DescribeTable("refuses a parameter below its documented minimum", byPath(func(path string) {
		op := doc.operation(path)
		for name, schema := range doc.paramSchemas(op, "query") {
			low, bounded := schema["minimum"].(int)
			short, nonEmpty := schema["minLength"].(int)
			if !bounded && !nonEmpty {
				continue
			}
			// A request that gives the parameter a value it takes.
			i := slices.IndexFunc(requests[path], func(href string) bool { return strings.Contains(href, name+"=") })
			Expect(i).To(BeNumerically(">=", 0), "no request gives %s", name)
			u, err := url.Parse(requests[path][i])
			Expect(err).NotTo(HaveOccurred())
			with := func(v string) string {
				q := u.Query()
				q.Set(name, v)
				return u.EscapedPath() + "?" + q.Encode()
			}
			if nonEmpty {
				Expect(short).To(Equal(1), name)
				expectDocumented(op, with(""), http.StatusBadRequest)
				continue
			}
			expectDocumented(op, with(strconv.Itoa(low-1)), http.StatusBadRequest)
			expectDocumented(op, with(strconv.Itoa(low)), http.StatusOK)
		}
	})...)

	It("documents the page size a list has without limit", func() {
		op := doc.operation("/v1/hosts/{certname}/resources")
		size, ok := doc.paramSchemas(op, "query")["limit"]["default"].(int)
		Expect(ok).To(BeTrue(), "limit has no default")
		var files []wire.Resource
		for i := range 2*size + 1 {
			files = append(files, rsrc("File", fmt.Sprintf("/f/%d", i), false))
		}
		e.catalog("many", files, nil)
		Expect(embedded(e.mustGet("/v1/hosts/many/resources"), "resources")).To(HaveLen(size))
	})

	// These limits are settings, so the document gives their defaults in prose.
	DescribeTable("documents a setting's default",
		func(param, setting string) {
			text := doc.root["components"].(node)["parameters"].(node)[param].(node)["description"].(string)
			m := regexp.MustCompile("`" + setting + "` \\(default (\\d+)\\)").FindStringSubmatch(text)
			Expect(m).NotTo(BeNil(), text)
			settings := config.Settings()
			i := slices.IndexFunc(settings, func(s config.Setting) bool { return s.Key == setting })
			Expect(i).To(BeNumerically(">=", 0), setting)
			Expect(m[1]).To(Equal(settings[i].Default))
		},
		Entry("limit", "limit", "max_page_size"),
		Entry("depth", "depth", "max_walk_depth"),
	)

	DescribeTable("answers 404 as documented exactly where a path names a host", byPath(func(path string) {
		op := doc.operation(path)
		if !strings.Contains(path, "{certname}") {
			Expect(op["responses"]).NotTo(HaveKey("404"))
			return
		}
		expectDocumented(op, strings.NewReplacer("{certname}", "nobody", "{ref}", esc("File[/x]")).Replace(path), http.StatusNotFound)
	})...)
})
