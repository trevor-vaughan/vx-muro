//go:build chart

// Package chart renders charts/vx-muro with the pinned Helm (.tools/bin/helm,
// `task tools`) over the values matrix in testdata/ and checks the properties
// the chart promises: one writer, a drain-length grace period, the image's
// non-root hardening, a configuration vx-muro itself accepts, and a values
// schema that refuses what would break those. testdata/bad-*.yaml are the
// refused cases; every other file is a valid case (task chart:lint lints
// them). Run with `task chart:test`.
package chart

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.yaml.in/yaml/v3"
)

var (
	helmBin   string
	vxMuroBin string
	chartDir  string
)

// helm runs the pinned helm and returns stdout, or an error carrying stderr.
func helm(args ...string) (string, error) {
	cmd := exec.Command(helmBin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("helm %s: %v: %s", strings.Join(args, " "), err, stderr.String())
	}
	return stdout.String(), nil
}

type manifests map[string]map[string]any // "Kind" -> object (each kind at most once)

// render runs helm template over testdata/<valuesCase>.yaml and returns the
// objects by kind.
func render(valuesCase string) manifests {
	out, err := helm("template", "t", chartDir, "-f", filepath.Join("testdata", valuesCase+".yaml"))
	Expect(err).NotTo(HaveOccurred())
	objs := manifests{}
	dec := yaml.NewDecoder(strings.NewReader(out))
	for {
		var obj map[string]any
		if err := dec.Decode(&obj); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			Fail(fmt.Sprintf("decoding rendered manifests: %v\n%s", err, out))
		}
		if obj == nil {
			continue
		}
		kind, _ := obj["kind"].(string)
		_, dup := objs[kind]
		Expect(dup).To(BeFalse(), "two %s objects rendered", kind)
		objs[kind] = obj
	}
	return objs
}

// installNotes returns what `helm install` prints after NOTES: for
// testdata/<valuesCase>.yaml, as a client-side dry run of release vx-muro in
// namespace puppet.
func installNotes(valuesCase string) string {
	out, err := helm("install", "vx-muro", chartDir, "--dry-run=client", "-n", "puppet",
		"-f", filepath.Join("testdata", valuesCase+".yaml"))
	Expect(err).NotTo(HaveOccurred())
	_, notes, ok := strings.Cut(out, "NOTES:")
	Expect(ok).To(BeTrue(), "no NOTES in:\n%s", out)
	return notes
}

// get walks a decoded object by map keys and list indexes.
func get(v any, path ...any) any {
	for i, p := range path {
		switch k := p.(type) {
		case string:
			m, ok := v.(map[string]any)
			Expect(ok).To(BeTrue(), "at %v: %T is not a map", path[:i], v)
			v, ok = m[k]
			Expect(ok).To(BeTrue(), "at %v: no key %q", path[:i], k)
		case int:
			l, ok := v.([]any)
			Expect(ok && k < len(l)).To(BeTrue(), "at %v: no index %d in %v", path[:i], k, v)
			v = l[k]
		}
	}
	return v
}

func has(v any, key string) bool {
	m, ok := v.(map[string]any)
	if !ok {
		return false
	}
	_, ok = m[key]
	return ok
}

func want(what string, got, expected any) {
	Expect(got).To(Equal(expected), what)
}

func podSpec(m manifests) map[string]any {
	return get(m["Deployment"], "spec", "template", "spec").(map[string]any)
}

func container(m manifests) map[string]any {
	return get(podSpec(m), "containers", 0).(map[string]any)
}

// volume returns the pod volume mounted at path.
func volume(m manifests, path string) map[string]any {
	name := ""
	for _, vm := range get(container(m), "volumeMounts").([]any) {
		if vm := vm.(map[string]any); vm["mountPath"] == path {
			name = vm["name"].(string)
		}
	}
	for _, v := range get(podSpec(m), "volumes").([]any) {
		if v := v.(map[string]any); v["name"] == name && name != "" {
			return v
		}
	}
	Fail("no volume mounted at " + path)
	return nil
}

func mount(m manifests, path string) map[string]any {
	for _, vm := range get(container(m), "volumeMounts").([]any) {
		if vm := vm.(map[string]any); vm["mountPath"] == path {
			return vm
		}
	}
	Fail("nothing mounted at " + path)
	return nil
}

// secretFiles returns, for the Secret volume mounted at dir, each key's file
// path in the container.
func secretFiles(m manifests, dir string) map[string]string {
	files := map[string]string{}
	for _, item := range get(volume(m, dir), "secret", "items").([]any) {
		files[get(item, "key").(string)] = path.Join(dir, get(item, "path").(string))
	}
	return files
}

// vxMuroConfig returns the ConfigMap's vx-muro.yaml, raw and decoded.
func vxMuroConfig(m manifests) (string, map[string]any) {
	raw := get(m["ConfigMap"], "data", "vx-muro.yaml").(string)
	var cfg map[string]any
	Expect(yaml.Unmarshal([]byte(raw), &cfg)).To(Succeed(), "vx-muro.yaml:\n%s", raw)
	return raw, cfg
}

// configCheck runs `vx-muro config check` on a rendered vx-muro.yaml.
func configCheck(raw string) {
	path := filepath.Join(GinkgoT().TempDir(), "vx-muro.yaml")
	Expect(os.WriteFile(path, []byte(raw), 0o600)).To(Succeed())
	out, err := exec.Command(vxMuroBin, "config", "check", path).CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "vx-muro config check: %s\nconfig:\n%s", out, raw)
}

func grace(valuesCase string) any {
	return podSpec(render(valuesCase))["terminationGracePeriodSeconds"]
}

func checksum(m manifests) string {
	sum, _ := get(m["Deployment"], "spec", "template", "metadata", "annotations", "checksum/config").(string)
	Expect(sum).To(HaveLen(64), "checksum/config = %q, want a sha256 hex digest", sum)
	return sum
}

// ingress returns the NetworkPolicy's ingress rules as port -> peers.
func ingress(m manifests) map[int][]any {
	rules := map[int][]any{}
	for _, r := range get(m["NetworkPolicy"], "spec", "ingress").([]any) {
		ports := get(r, "ports").([]any)
		Expect(ports).To(HaveLen(1), "ingress rule with %d ports, want 1: %v", len(ports), r)
		from, _ := r.(map[string]any)["from"].([]any)
		Expect(from).NotTo(BeEmpty(), "ingress rule for %v admits every source: %v", ports, r)
		rules[get(ports[0], "port").(int)] = from
	}
	return rules
}

// schemaCases: the message fragments helm's schema error must carry for each
// testdata/bad-*.yaml.
var schemaCases = map[string][]string{
	"bad-missing-site":            {"missing property 'site'"},
	"bad-empty-identity-map":      {"at '/identityMap'", "minProperties: got 0, want 1"},
	"bad-role-admin":              {"at '/identityMap/ops.example.com'", "value must be one of 'compiler', 'reader'"},
	"bad-missing-tls":             {"missing property 'tls'"},
	"bad-crl-neither":             {"missing property 'crl'"},
	"bad-crl-both":                {"at '/crl'", "'oneOf' failed, subschemas 0, 1 matched"},
	"bad-tls-empty":               {"at '/tls'", "missing property 'existingSecret'"},
	"bad-crl-empty":               {"at '/crl'", "'oneOf' failed, none matched"},
	"bad-crl-http":                {"at '/crl/source'", "does not match pattern"},
	"bad-crl-userinfo":            {"at '/crl/source'", "does not match pattern"},
	"bad-crl-query":               {"at '/crl/source'", "does not match pattern"},
	"bad-pod-annotation-checksum": {"at '/podAnnotations/checksum~1config'", "false schema"},
	"bad-replicas":                {"additional properties 'replicas' not allowed"},
	"bad-digest":                  {"at '/image/digest'", "does not match pattern"},
	"bad-pull-policy":             {"at '/image/pullPolicy'", "value must be one of 'Always', 'IfNotPresent', 'Never'"},
	"bad-peer-ipblock":            {"at '/networkPolicy/readerSelector'", "additional properties 'ipBlock' not allowed"},
	"bad-write-timeout-zero":      {"at '/writeTimeoutSeconds'", "minimum: got 0, want 1"},
}

var _ = Describe("charts/vx-muro", func() {
	It("renders the defaults", func() {
		m := render("defaults")
		for _, kind := range []string{"Deployment", "ConfigMap", "Service", "PersistentVolumeClaim"} {
			Expect(m[kind]).NotTo(BeNil(), "no %s rendered", kind)
		}
		Expect(m["NetworkPolicy"]).To(BeNil(), "a NetworkPolicy rendered by default")
		dep := m["Deployment"]
		want("replicas", get(dep, "spec", "replicas"), 1)
		want("strategy.type", get(dep, "spec", "strategy", "type"), "Recreate")

		pod := podSpec(m)
		want("terminationGracePeriodSeconds", pod["terminationGracePeriodSeconds"], 120)
		want("automountServiceAccountToken", pod["automountServiceAccountToken"], false)
		psc := pod["securityContext"]
		want("pod runAsNonRoot", get(psc, "runAsNonRoot"), true)
		want("pod runAsUser", get(psc, "runAsUser"), 65532)
		want("pod runAsGroup", get(psc, "runAsGroup"), 65532)
		want("pod fsGroup", get(psc, "fsGroup"), 65532)
		want("pod fsGroupChangePolicy", get(psc, "fsGroupChangePolicy"), "OnRootMismatch")
		want("pod seccompProfile.type", get(psc, "seccompProfile", "type"), "RuntimeDefault")

		c := container(m)
		want("image", c["image"], "ghcr.io/voxpupuli/vx-muro:dev")
		want("args", c["args"], []any{"serve", "--config", "/etc/vx-muro/vx-muro.yaml"})
		want("startupProbe port", get(c, "startupProbe", "tcpSocket", "port"), 9150)
		want("readinessProbe port", get(c, "readinessProbe", "tcpSocket", "port"), 9150)
		// Ten minutes for the export-index load on a large store.
		sp := c["startupProbe"].(map[string]any)
		p, f := sp["periodSeconds"].(int), sp["failureThreshold"].(int)
		Expect(p*f).To(BeNumerically(">=", 600), "startupProbe allows %d s, want at least 600", p*f)
		Expect(has(c, "livenessProbe")).To(BeFalse(), "container has a livenessProbe")
		csc := c["securityContext"]
		want("readOnlyRootFilesystem", get(csc, "readOnlyRootFilesystem"), true)
		want("allowPrivilegeEscalation", get(csc, "allowPrivilegeEscalation"), false)
		want("capabilities.drop", get(csc, "capabilities", "drop"), []any{"ALL"})
		want("resources", c["resources"], map[string]any{
			"requests": map[string]any{"cpu": "500m", "memory": "1Gi"},
			"limits":   map[string]any{"memory": "4Gi"},
		})

		Expect(has(volume(m, "/tmp"), "emptyDir")).To(BeTrue(), "/tmp is not an emptyDir")
		tls := volume(m, "/etc/vx-muro/tls")
		want("tls secretName", get(tls, "secret", "secretName"), "vx-muro-tls")
		want("tls defaultMode", get(tls, "secret", "defaultMode"), 0o400)
		want("tls mount readOnly", mount(m, "/etc/vx-muro/tls")["readOnly"], true)
		cfgVol := volume(m, "/etc/vx-muro/vx-muro.yaml")
		want("config volume", get(cfgVol, "configMap", "name"), get(m["ConfigMap"], "metadata", "name"))
		want("config defaultMode", get(cfgVol, "configMap", "defaultMode"), 0o400)
		want("data claim", get(volume(m, "/var/lib/vx-muro"), "persistentVolumeClaim", "claimName"),
			get(m["PersistentVolumeClaim"], "metadata", "name"))
		want("pvc accessModes", get(m["PersistentVolumeClaim"], "spec", "accessModes"), []any{"ReadWriteOnce"})
		want("pvc size", get(m["PersistentVolumeClaim"], "spec", "resources", "requests", "storage"), "20Gi")

		svc := m["Service"]
		want("service name", get(svc, "metadata", "name"), "t-vx-muro")
		want("service type", get(svc, "spec", "type"), "ClusterIP")
		ports := map[string]any{}
		for _, p := range get(svc, "spec", "ports").([]any) {
			ports[p.(map[string]any)["name"].(string)] = p.(map[string]any)["port"]
		}
		want("service ports", ports, map[string]any{"https": 8081, "metrics": 9150})
		want("service selector", get(svc, "spec", "selector"), get(dep, "spec", "selector", "matchLabels"))
		want("pod labels", get(dep, "spec", "template", "metadata", "labels"), get(dep, "spec", "selector", "matchLabels"))
		containerPorts := map[any]any{}
		for _, p := range c["ports"].([]any) {
			containerPorts[get(p, "name")] = get(p, "containerPort")
		}
		for _, p := range get(svc, "spec", "ports").([]any) {
			target := get(p, "targetPort")
			want(fmt.Sprintf("containerPort named %v", target), containerPorts[target], get(p, "port"))
		}

		raw, cfg := vxMuroConfig(m)
		for k, v := range map[string]any{
			"site":           "puppet.example.com",
			"listen":         "0.0.0.0:8081",
			"metrics_listen": "0.0.0.0:9150",
			"data_dir":       "/var/lib/vx-muro/store",
			"write_timeout":  "20s",
			"cert":           "/etc/vx-muro/tls/tls.crt",
			"key":            "/etc/vx-muro/tls/tls.key",
			"trust_bundle":   "/etc/vx-muro/tls/ca.crt",
			"crl_source":     "https://puppetserver-ca.puppet.svc:8140/puppet-ca/v1/certificate_revocation_list/ca",
			"identity_map":   map[string]any{"compiler.example.com": "compiler", "reader.example.com": "reader"},
		} {
			want("config "+k, cfg[k], v)
		}
		// The chart leaves TLS at vx-muro's defaults (1.3, hybrid ML-KEM first).
		for _, k := range []string{"tls_min_version", "tls_groups"} {
			Expect(has(cfg, k)).To(BeFalse(), "config sets %s by default", k)
		}
		// The config names the files where the Secret's keys are mounted.
		files := secretFiles(m, "/etc/vx-muro/tls")
		for key, file := range map[string]string{"cert": "tls.crt", "key": "tls.key", "trust_bundle": "ca.crt"} {
			want("config "+key, cfg[key], files[file])
		}
		configCheck(raw)
	})

	It("makes the grace period follow the write timeout", func() {
		m := render("write-timeout-45")
		_, cfg := vxMuroConfig(m)
		want("write_timeout", cfg["write_timeout"], "45s")
		want("grace at writeTimeoutSeconds 45", podSpec(m)["terminationGracePeriodSeconds"], 170)
		want("grace at terminationGracePeriodSeconds 300", grace("grace-300"), 300)
		want("grace at terminationGracePeriodSeconds 30", grace("grace-30"), 120)
	})

	It("changes the config checksum with the config", func() {
		a, b := checksum(render("defaults")), checksum(render("identity-map-other"))
		Expect(a).NotTo(Equal(b), "checksum/config is %s for two identity maps", a)
		again := checksum(render("defaults"))
		Expect(again).To(Equal(a), "checksum/config differs between two renders of the same values")
	})

	It("renders the NetworkPolicy only when enabled", func() {
		Expect(render("defaults")).NotTo(HaveKey("NetworkPolicy"), "NetworkPolicy rendered by default")
		m := render("networkpolicy")
		np := m["NetworkPolicy"]
		Expect(np).NotTo(BeNil(), "no NetworkPolicy with networkPolicy.enabled")
		want("policyTypes", get(np, "spec", "policyTypes"), []any{"Ingress"})
		want("podSelector", get(np, "spec", "podSelector", "matchLabels"),
			get(m["Deployment"], "spec", "selector", "matchLabels"))
		rules := ingress(m)
		Expect(len(rules[8081]) == 2 && len(rules[9150]) == 1 && len(rules) == 2).To(BeTrue(), "ingress = %v, want 8081 from compilers and readers, 9150 from metrics", rules)
		want("compiler peer", rules[8081][0], map[string]any{
			"namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": "puppet"}},
			"podSelector":       map[string]any{"matchLabels": map[string]any{"app": "puppetserver"}},
		})
		want("reader peer", rules[8081][1], map[string]any{
			"podSelector": map[string]any{"matchLabels": map[string]any{"app": "vx-muro-reader"}},
		})
		want("metrics peer", rules[9150][0], map[string]any{
			"namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": "monitoring"}},
		})

		// No metrics peer: no rule for 9150 at all, so nothing reaches it.
		rules = ingress(render("networkpolicy-compilers-only"))
		Expect(len(rules) == 1 && len(rules[8081]) == 1).To(BeTrue(), "ingress = %v, want only 8081 from the compiler peer", rules)
	})

	It("admits only the metrics peer to 9150 when there is no API peer", func() {
		rules := ingress(render("networkpolicy-metrics-only"))
		Expect(rules).To(HaveLen(1), "ingress = %v", rules)
		want("metrics peers", rules[9150], []any{map[string]any{
			"namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": "monitoring"}},
		}})
	})

	It("honours overrides", func() {
		m := render("overrides")
		c := container(m)
		want("image (digest wins over tag)", c["image"],
			"localhost/vx-muro@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
		want("imagePullPolicy", c["imagePullPolicy"], "Never")
		Expect(m["PersistentVolumeClaim"]).To(BeNil(), "a PVC rendered with persistence.existingClaim")
		want("data claim", get(volume(m, "/var/lib/vx-muro"), "persistentVolumeClaim", "claimName"), "vx-muro-data")
		crl := volume(m, "/etc/vx-muro/crl")
		want("crl secretName", get(crl, "secret", "secretName"), "vx-muro-crl")
		want("crl mount readOnly", mount(m, "/etc/vx-muro/crl")["readOnly"], true)
		raw, cfg := vxMuroConfig(m)
		want("crl_source", cfg["crl_source"], secretFiles(m, "/etc/vx-muro/crl")["crl.pem"])
		want("memory_limit passed through", cfg["memory_limit"], "3435973836")
		want("command_ack passed through", cfg["command_ack"], "queued")
		want("identity_map", cfg["identity_map"], map[string]any{"compiler.example.com": "compiler"})
		configCheck(raw)
		ann := get(m["Deployment"], "spec", "template", "metadata", "annotations").(map[string]any)
		want("pod annotation", ann["example.com/team"], "puppet")
		checksum(m)
		want("resources", c["resources"], map[string]any{
			"requests": map[string]any{"cpu": "250m", "memory": "512Mi"},
			"limits":   map[string]any{"memory": "2Gi"},
		})

		m = render("snapshot-image")
		want("snapshot image", container(m)["image"], "ghcr.io/voxpupuli/vx-muro:0.0.0-SNAPSHOT-abc1234-amd64")
		want("pvc size", get(m["PersistentVolumeClaim"], "spec", "resources", "requests", "storage"), "5Gi")
		want("pvc storageClassName", get(m["PersistentVolumeClaim"], "spec", "storageClassName"), "standard")
		Expect(has(get(render("defaults")["PersistentVolumeClaim"], "spec"), "storageClassName")).To(BeFalse(), "storageClassName set by default (the cluster's default class should apply)")
	})

	// The FIPS image is chosen by its tag alone (no chart value), and the rest
	// of the rendering, which the defaults rendering checks, is the defaults'
	// unchanged.
	It("chooses the FIPS image by tag alone", func() {
		fips, defaults := render("fips"), render("defaults")
		want("fips image", container(fips)["image"], "ghcr.io/voxpupuli/vx-muro:0.0.0-SNAPSHOT-abc1234-fips-amd64")
		delete(container(fips), "image")
		delete(container(defaults), "image")
		want("fips rendering less the image", fips, defaults)
	})

	// The certificate must carry the Service's names, and the compilers'
	// server_urls one of them.
	It("names the certificate SANs in the notes", func() {
		notes := installNotes("defaults")
		for _, s := range []string{
			"vx-muro,vx-muro.puppet.svc,vx-muro.puppet.svc.cluster.local",
			"puppetserver ca generate --certname ",
			"--subject-alt-names vx-muro,vx-muro.puppet.svc,vx-muro.puppet.svc.cluster.local",
			"https://vx-muro.puppet.svc:8081",
		} {
			Expect(notes).To(ContainSubstring(s), "NOTES")
		}
	})

	It("warns in the notes that a static CRL goes stale", func() {
		const warning = "certificates revoked after it was written still connect"
		Expect(installNotes("overrides")).To(ContainSubstring(warning), "crl.existingSecret")
		Expect(installNotes("defaults")).NotTo(ContainSubstring(warning), "crl.source")
	})

	// Without it, helm uninstall and a later persistence.existingClaim delete the store.
	It("has Helm keep the claim it created", func() {
		want("resource policy", get(render("defaults")["PersistentVolumeClaim"], "metadata", "annotations", "helm.sh/resource-policy"), "keep")
	})

	It("says in the notes how to delete a chart-created store, which Helm keeps", func() {
		const deletion = "kubectl -n puppet delete pvc vx-muro"
		Expect(installNotes("defaults")).To(ContainSubstring(deletion), "the chart's claim")
		Expect(installNotes("overrides")).NotTo(ContainSubstring("delete pvc"), "persistence.existingClaim")
	})

	It("admits nothing when the NetworkPolicy has no peers", func() {
		np := render("networkpolicy-no-peers")["NetworkPolicy"]
		Expect(np).NotTo(BeNil(), "no NetworkPolicy with networkPolicy.enabled")
		want("policyTypes", get(np, "spec", "policyTypes"), []any{"Ingress"})
		want("ingress", get(np, "spec", "ingress"), []any{})
	})

	// each testdata/bad-*.yaml fails helm template with the schema's message,
	// and the files are exactly schemaCases' keys.
	Describe("the values schema refuses", func() {
		refused := func(messages []string, args ...string) {
			_, err := helm(append([]string{"template", "t", chartDir}, args...)...)
			Expect(err).To(HaveOccurred(), "rendered, want a schema error")
			Expect(err.Error()).To(ContainSubstring("values don't meet the specifications of the schema"), "not a schema error")
			for _, msg := range messages {
				Expect(err.Error()).To(ContainSubstring(msg))
			}
		}

		files, err := filepath.Glob("testdata/bad-*.yaml")
		if err != nil {
			panic(err) // the pattern is constant and well formed
		}
		names := make([]string, 0, len(files))
		cases := make([]TableEntry, 0, len(files))
		for _, f := range files {
			name := strings.TrimSuffix(filepath.Base(f), ".yaml")
			names = append(names, name)
			cases = append(cases, Entry(nil, name))
		}
		It("has a testdata/bad-*.yaml for every schema case and a case for every file", func() {
			Expect(names).To(ConsistOf(slices.Collect(maps.Keys(schemaCases))))
		})
		DescribeTable("a bad case",
			func(name string) {
				Expect(schemaCases[name]).NotTo(BeEmpty(), "no schemaCases entry for testdata/%s.yaml", name)
				refused(schemaCases[name], "-f", filepath.Join("testdata", name+".yaml"))
			},
			func(name string) string { return name },
			cases,
		)

		// The keys configmap.yaml sets itself: without the refusal it would
		// silently overwrite the operator's value.
		DescribeTable("a chart-owned key under config",
			func(key string) {
				refused([]string{"at '/config/" + key + "'", "false schema"},
					"-f", filepath.Join("testdata", "defaults.yaml"), "--set-string", "config."+key+"=x")
			},
			Entry(nil, "site"), Entry(nil, "identity_map"), Entry(nil, "crl_source"),
			Entry(nil, "listen"), Entry(nil, "metrics_listen"), Entry(nil, "data_dir"),
			Entry(nil, "cert"), Entry(nil, "key"), Entry(nil, "trust_bundle"),
			Entry(nil, "write_timeout"),
		)
	})
})
