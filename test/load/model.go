package main

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

// The synthetic estate. Every host's own catalog is built from classesPerHost
// of numClasses shared classes, so most resource bodies are shared between
// hosts and content addressing is exercised. A host also has a few resources
// of its own, exports nagiosPerHost Nagios_host (tagged with its group of
// groupSize hosts, so collecting one group returns groupSize*nagiosPerHost =
// 50 rows) and one Sshkey, each also tagged with its title (tagIfValid),
// and collects one other group's Nagios_host and every other host's Sshkey
// into its catalog, as Puppet does.
const (
	numClasses     = 120
	classesPerHost = 40
	nagiosPerHost  = 5
	groupSize      = 10
	// ownResources is what a host has besides its classes' members:
	// Stage[main], Class[main], Class[Settings], File[/etc/hostname], its
	// Nagios_host and its Sshkey.
	ownResources = 4 + nagiosPerHost + 1
	// changedClasses of a host's classes take the new revision when its
	// catalog changes: about 10% of its resources.
	changedClasses = classesPerHost / 10
	environment    = "production"
)

// The estate's profiles, which differ only in what is exported and who
// collects it; every host's own catalog is the same in all three.
//
//   - a, all collect all: every host exports its Nagios_host and Sshkey,
//     collects one other group's Nagios_host (50 rows) and every other host's
//     Sshkey (hosts-squared).
//   - b, typical: every host exports the same, but only monitors (the first
//     few hosts) collect, every Nagios_host, and load balancers (1% of
//     hosts) each collect one group's Nagios_host (50 rows).
//   - c, regular catalogs: nothing exported (the same resources, exported
//     false) and nothing collected; the store holds facts and catalogs only.
const (
	profileAllCollect = "a"
	profileTypical    = "b"
	profileRegular    = "c"
	// monitors is how many hosts collect every Nagios_host in profile b.
	monitors = 2
	// lbEvery: in profile b, host h is a load balancer when h%lbEvery is
	// lbEvery/2.
	lbEvery = 100
)

// collection is one collection query a compile makes: the resource type and
// a filter term added to the terminus's query ("" for none).
type collection struct{ typ, filter string }

type model struct {
	profile         string
	hosts, perClass int
	// classes[h] is host h's class indexes, fixed for the run.
	classes [][]int
}

func newModel(hosts, resources int, profile string) (*model, error) {
	if profile != profileAllCollect && profile != profileTypical && profile != profileRegular {
		return nil, fmt.Errorf("profile must be %s, %s or %s, not %q", profileAllCollect, profileTypical, profileRegular, profile)
	}
	if hosts < 2*groupSize {
		return nil, fmt.Errorf("HOSTS (--hosts) must be at least %d", 2*groupSize)
	}
	perClass := (resources - ownResources) / classesPerHost
	if perClass < 2 {
		return nil, fmt.Errorf("RESOURCES (--resources) must be at least %d", ownResources+2*classesPerHost)
	}
	m := &model{profile: profile, hosts: hosts, perClass: perClass, classes: make([][]int, hosts)}
	for h := range hosts {
		r := rand.New(rand.NewPCG(uint64(h), 0x766f78))
		m.classes[h] = r.Perm(numClasses)[:classesPerHost]
	}
	return m, nil
}

func certname(h int) string { return fmt.Sprintf("host%05d.load.example", h) }

// hostIndex is the host whose certname is name, if it is one of m's.
func (m *model) hostIndex(name string) (int, bool) {
	digits, ok := strings.CutPrefix(name, "host")
	if !ok {
		return 0, false
	}
	if digits, ok = strings.CutSuffix(digits, ".load.example"); !ok {
		return 0, false
	}
	h, err := strconv.Atoi(digits)
	if err != nil || h < 0 || h >= m.hosts || certname(h) != name {
		return 0, false
	}
	return h, true
}

func className(k int) string { return fmt.Sprintf("Cls%03d", k) }

// group is host h's Nagios group; collectGroup is the group it collects,
// always a full group other than its own.
func (m *model) group(h int) int { return h / groupSize }

func (m *model) collectGroup(h int) int {
	full := m.hosts / groupSize
	return (m.group(h) + 1) % full
}

func groupTag(g int) string { return fmt.Sprintf("nagios_group_%d", g) }

// validTag is Puppet's tag pattern, Puppet::Util::Tagging::ValidTagRegex
// (lib/puppet/util/tagging.rb): /\A[[:alnum:]_][[:alnum:]_:.-]*\Z/u. Ruby's
// [[:alnum:]] is Unicode and its \Z also allows one trailing newline; Go's
// is ASCII and $ allows none. The model's titles are ASCII without
// newlines, so the two agree on them.
var validTag = regexp.MustCompile(`^[[:alnum:]_][[:alnum:]_:.-]*$`)

// tagIfValid returns tags with title added as Puppet tags every resource
// with its title (Puppet::Resource#initialize calls tag_if_valid(title),
// lib/puppet/resource.rb; Puppet::Util::Tagging#tag_if_valid): when title is
// a valid tag, it is added lower-cased, and if it holds "::" so are its
// segments; a tag already held is not repeated. Exported titles are
// host-specific, so this gives each export a tag of its own.
func tagIfValid(tags []string, title string) []string {
	if !validTag.MatchString(title) {
		return tags
	}
	name := strings.ToLower(title)
	add := []string{name}
	if strings.Contains(name, "::") {
		add = append(add, strings.Split(name, "::")...)
	}
	for _, tag := range add {
		if !slices.Contains(tags, tag) {
			tags = append(tags, tag)
		}
	}
	return tags
}

// exports reports whether hosts export their Nagios_host and Sshkey.
func (m *model) exports() bool { return m.profile != profileRegular }

// collections is what host h's compile collects, in order.
func (m *model) collections(h int) []collection {
	group := collection{typ: "Nagios_host", filter: fmt.Sprintf(`["=","tag",%q]`, groupTag(m.collectGroup(h)))}
	switch {
	case m.profile == profileAllCollect:
		return []collection{group, {typ: "Sshkey"}}
	case m.profile == profileTypical && h < monitors:
		return []collection{{typ: "Nagios_host"}}
	case m.profile == profileTypical && h%lbEvery == lbEvery/2:
		return []collection{group}
	}
	return nil
}

// revision is the revision the i-th of a host's classes carries at
// generation gen. Generation g moves the classes with (i+g) % period == 0 to
// revision g and leaves the rest where they were, so each new generation
// changes exactly changedClasses classes' members.
func revision(i, gen int) int {
	const period = classesPerHost / changedClasses
	rev := gen - (i+gen)%period
	if rev < 1 {
		return 0
	}
	return rev
}

func num(n int) json.Number { return json.Number(strconv.Itoa(n)) }

// mustParams is wire.ParamsOf for the model's literal parameters, which it
// can always canonicalise.
func mustParams(m map[string]any) wire.Params {
	p, err := wire.ParamsOf(m)
	if err != nil {
		panic(fmt.Sprintf("load model: parameters %v: %v", m, err))
	}
	return p
}

// member is the i-th resource of class k at revision rev, with a
// local_revision parameter when localRev is positive. Its body depends only
// on (k, i, rev, localRev), so hosts share it.
func member(k, i, rev, localRev int) wire.Resource {
	cls := strings.ToLower(className(k))
	var r wire.Resource
	var params map[string]any
	switch i % 5 {
	case 0:
		r = wire.Resource{Type: "File", Title: fmt.Sprintf("/etc/%s/file%03d.conf", cls, i)}
		params = map[string]any{
			"ensure": "file", "owner": "root", "group": "root", "mode": "0644",
			"content": fmt.Sprintf("# managed by %s\nsetting_%d = %s\n", cls, i, strings.Repeat("x", 120)),
		}
	case 1:
		r = wire.Resource{Type: "Package", Title: fmt.Sprintf("%s-pkg%03d", cls, i)}
		params = map[string]any{"ensure": "installed"}
	case 2:
		r = wire.Resource{Type: "Service", Title: fmt.Sprintf("%s-svc%03d", cls, i)}
		params = map[string]any{"ensure": "running", "enable": true}
	case 3:
		r = wire.Resource{Type: "Exec", Title: fmt.Sprintf("%s-exec%03d", cls, i)}
		params = map[string]any{
			"command": fmt.Sprintf("/usr/bin/true %s %d", cls, i), "refreshonly": true, "path": []any{"/usr/bin", "/bin"},
		}
	default:
		r = wire.Resource{Type: "User", Title: fmt.Sprintf("%s-user%03d", cls, i)}
		params = map[string]any{
			"ensure": "present", "uid": num(10000 + k*100 + i), "shell": "/bin/bash",
		}
	}
	if rev > 0 {
		params["revision"] = num(rev)
	}
	if localRev > 0 {
		params["local_revision"] = num(localRev)
	}
	r.Parameters = mustParams(params)
	r.Tags = []string{strings.ToLower(r.Type), cls, "class"}
	r.File = fmt.Sprintf("/etc/puppetlabs/code/environments/production/modules/%s/manifests/init.pp", cls)
	r.Line = i + 1
	return r
}

func ref(typ, title string) wire.Ref { return wire.Ref{Type: typ, Title: title} }

func contains(src, dst wire.Ref) wire.Edge {
	return wire.Edge{Source: src, Target: dst, Relationship: "contains"}
}

// catalog is host h's catalog at generation gen, holding the collected
// resources (collectedFrom) contained by Class[main]. touch is the host's
// small changes so far (the paced phase's): each gives three of its own
// resources new parameters, File[/etc/hostname]'s content and a
// local_revision on its first class's first two members, as a changed
// template variable or host setting would.
func (m *model) catalog(h, gen int, collected []wire.Resource, ts time.Time, touch int) wire.Catalog {
	name := certname(h)
	stage, main := ref("Stage", "main"), ref("Class", "main")
	c := wire.Catalog{
		Certname: name, Environment: environment, Producer: "puppet.load.example",
		Version: strconv.FormatInt(ts.UnixNano(), 10), ProducerTimestamp: ts,
	}
	add := func(r wire.Resource, parent wire.Ref) {
		c.Resources = append(c.Resources, r)
		c.Edges = append(c.Edges, contains(parent, r.Ref()))
	}
	c.Resources = append(c.Resources, wire.Resource{Type: "Stage", Title: "main", Tags: []string{"stage"}})
	add(wire.Resource{Type: "Class", Title: "main", Tags: []string{"class"}, Parameters: mustParams(map[string]any{"name": "main"})}, stage)
	add(wire.Resource{Type: "Class", Title: "Settings", Tags: []string{"class", "settings"}}, stage)
	hostname := name + "\n"
	if touch > 0 {
		hostname += fmt.Sprintf("# revision %d\n", touch)
	}
	add(wire.Resource{Type: "File", Title: "/etc/hostname", Tags: []string{"file", "class"},
		Parameters: mustParams(map[string]any{"ensure": "file", "content": hostname})}, main)
	g := m.group(h)
	nagios, ssh := scopes["Nagios_host"], scopes["Sshkey"]
	for i := range nagiosPerHost {
		title := fmt.Sprintf("%s-check%d", name, i)
		add(wire.Resource{Type: "Nagios_host", Title: title, Exported: m.exports(),
			Tags: tagIfValid([]string{"nagios_host", groupTag(g), "class", nagios.exporter}, title),
			File: manifest(nagios.exporter), Line: 3 + i,
			Parameters: mustParams(map[string]any{"address": fmt.Sprintf("10.%d.%d.%d", h/65536, h/256%256, h%256), "check_command": fmt.Sprintf("check_%d", i)}),
		}, main)
	}
	add(wire.Resource{Type: "Sshkey", Title: name, Exported: m.exports(), Tags: tagIfValid([]string{"sshkey", "class", ssh.exporter}, name),
		File: manifest(ssh.exporter), Line: 2,
		Parameters: mustParams(map[string]any{"type": "ssh-ed25519", "key": fmt.Sprintf("AAAAC3NzaC1lZDI1NTE5AAAA%040d", h)})}, main)
	for ci, k := range m.classes[h] {
		cls := ref("Class", className(k))
		add(wire.Resource{Type: "Class", Title: className(k), Tags: []string{"class", strings.ToLower(className(k))}}, main)
		rev := revision(ci, gen)
		var prev wire.Ref
		for i := 1; i < m.perClass; i++ {
			localRev := 0
			if ci == 0 && i <= 2 {
				localRev = touch
			}
			r := member(k, i, rev, localRev)
			add(r, cls)
			if i > 1 {
				c.Edges = append(c.Edges, wire.Edge{Source: prev, Target: r.Ref(), Relationship: "before"})
			}
			prev = r.Ref()
		}
	}
	for _, r := range collected {
		add(r, main)
	}
	return c
}

// hostFacts is what one run of a host sends in replace_facts.
type hostFacts struct {
	certname          string
	producerTimestamp time.Time
	values            map[string]any
}

// facts is host h's facts; uptime moves every run, as real facts do.
func (m *model) facts(h int, ts time.Time) hostFacts {
	v := map[string]any{
		"kernel": "Linux", "osfamily": "RedHat",
		"os":             map[string]any{"family": "RedHat", "name": "CentOS", "release": map[string]any{"major": "10", "full": "10.0"}},
		"networking":     map[string]any{"hostname": certname(h), "ip": fmt.Sprintf("10.%d.%d.%d", h/65536, h/256%256, h%256), "fqdn": certname(h)},
		"processors":     map[string]any{"count": num(4 + h%4), "models": []any{"x86_64", "x86_64"}},
		"memory":         map[string]any{"system": map[string]any{"total_bytes": num(8 << 30)}},
		"uptime_seconds": num(int(ts.Unix() % 1000000)),
		"nagios_group":   num(m.group(h)),
	}
	for i := range 50 {
		v[fmt.Sprintf("custom_fact_%02d", i)] = fmt.Sprintf("value-%d-%d", i, h%7)
	}
	return hostFacts{certname: certname(h), producerTimestamp: ts, values: v}
}

// scope is the class (its lower-case name, the tag Puppet gives the
// resources declared in it) that exports a type and the class that collects
// it. Sshkeys follow the usual all-collect-all pattern, one class that both
// exports and collects; Nagios_hosts are exported by a monitored-host class
// and collected by the monitoring class.
type scope struct{ exporter, collector string }

var scopes = map[string]scope{
	"Sshkey":      {exporter: "ssh_keys", collector: "ssh_keys"},
	"Nagios_host": {exporter: "monitored", collector: "monitor"},
}

func manifest(class string) string {
	return fmt.Sprintf("/etc/puppetlabs/code/environments/production/modules/%s/manifests/init.pp", class)
}

// collectedFrom turns collection rows into the resources Puppet adds to the
// collecting catalog. OpenVox builds each one afresh from the row's type,
// title and parameters in the collecting class's scope
// (indirector/resource/puppetdb.rb, exported_collector.rb): file and line
// are null, exported is false, and the exporting class's tag gives way to
// the collecting class's. The row's other tags (type, explicit tags) are
// kept, as Puppet derives the same ones again.
func collectedFrom(rows []map[string]any) ([]wire.Resource, error) {
	out := make([]wire.Resource, 0, len(rows))
	for i, row := range rows {
		r := wire.Resource{}
		var ok bool
		if r.Type, ok = row["type"].(string); !ok {
			return nil, fmt.Errorf("row %d: type %v", i, row["type"])
		}
		if r.Title, ok = row["title"].(string); !ok {
			return nil, fmt.Errorf("row %d: title %v", i, row["title"])
		}
		params, ok := row["parameters"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("row %d: parameters %v", i, row["parameters"])
		}
		var err error
		if r.Parameters, err = wire.ParamsOf(params); err != nil {
			return nil, fmt.Errorf("row %d: parameters: %w", i, err)
		}
		sc, ok := scopes[r.Type]
		if !ok {
			return nil, fmt.Errorf("row %d: the model exports no %s", i, r.Type)
		}
		tags, ok := row["tags"].([]any)
		if !ok {
			return nil, fmt.Errorf("row %d: tags %v", i, row["tags"])
		}
		for _, t := range tags {
			s, ok := t.(string)
			if !ok {
				return nil, fmt.Errorf("row %d: tag %v", i, t)
			}
			if s == sc.exporter {
				s = sc.collector
			}
			r.Tags = append(r.Tags, s)
		}
		out = append(out, r)
	}
	return out, nil
}

// wireTime is the terminus's timestamp form (Ruby Time#iso8601(3) in UTC).
func wireTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// catalogJSON is the replace_catalog v9 body the terminus sends for c.
func catalogJSON(c wire.Catalog) ([]byte, error) {
	resources := make([]any, len(c.Resources))
	for i, r := range c.Resources {
		var line any
		if r.Line != 0 {
			line = r.Line
		}
		params, err := r.Parameters.Map()
		if err != nil {
			return nil, fmt.Errorf("parameters of %s: %w", r.Ref(), err)
		}
		resources[i] = map[string]any{
			"type": r.Type, "title": r.Title, "tags": r.Tags, "exported": r.Exported,
			"file": nullable(r.File), "line": line, "parameters": params,
		}
	}
	edges := make([]any, len(c.Edges))
	for i, e := range c.Edges {
		edges[i] = map[string]any{
			"source":       map[string]any{"type": e.Source.Type, "title": e.Source.Title},
			"target":       map[string]any{"type": e.Target.Type, "title": e.Target.Title},
			"relationship": e.Relationship,
		}
	}
	return wire.Canonical(map[string]any{
		"certname": c.Certname, "version": c.Version, "environment": c.Environment,
		"transaction_uuid": nullable(c.TransactionUUID), "catalog_uuid": nullable(c.CatalogUUID),
		"code_id": nullable(c.CodeID), "job_id": nullable(c.JobID),
		"producer_timestamp": wireTime(c.ProducerTimestamp), "producer": c.Producer,
		"resources": resources, "edges": edges,
	})
}

// factsJSON is the replace_facts v5 body the terminus sends for f.
func factsJSON(f hostFacts) ([]byte, error) {
	return wire.Canonical(map[string]any{
		"certname": f.certname, "environment": environment, "producer": "puppet.load.example",
		"producer_timestamp": wireTime(f.producerTimestamp), "values": f.values,
	})
}
