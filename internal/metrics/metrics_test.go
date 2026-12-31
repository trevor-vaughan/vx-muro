package metrics

import (
	"cmp"
	"slices"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/voxpupuli/vx-muro/internal/config"
)

// family gathers reg and returns the named metric family, failing the spec if it is absent.
func family(reg *prometheus.Registry, name string) *dto.MetricFamily {
	GinkgoHelper()
	families, err := reg.Gather()
	Expect(err).NotTo(HaveOccurred())
	for _, f := range families {
		if f.GetName() == name {
			return f
		}
	}
	Fail(name + " not registered")
	return nil
}

var _ = Describe("New", func() {
	var (
		reg *prometheus.Registry
		m   *Metrics
	)
	BeforeEach(func() {
		reg = prometheus.NewRegistry()
		m = New(reg)
	})

	It("registers every collector", func() {
		// Vectors export nothing until a label value is used; New uses those of RoleRefusals and DatabaseDamaged.
		m.CommandDuration.WithLabelValues("replace_facts").Observe(0.1)
		m.CommandsRefused.WithLabelValues("invalid").Inc()
		m.Hosts.WithLabelValues("active").Set(1)
		m.QueuedCommandsRejected.WithLabelValues("invalid").Inc()
		m.TLSHandshakes.WithLabelValues("1.3", "X25519MLKEM768").Inc()

		families, err := reg.Gather()
		Expect(err).NotTo(HaveOccurred())
		var got []string
		for _, f := range families {
			got = append(got, f.GetName())
		}
		Expect(got).To(ContainElements(
			"vx_muro_command_duration_seconds", "vx_muro_commands_refused_total", "vx_muro_commands_ignored_total",
			"vx_muro_role_refusals_total", "vx_muro_write_timeouts_total", "vx_muro_command_memory_wait_seconds", "vx_muro_command_memory_full_total", "vx_muro_purge_failures_total", "vx_muro_index_stale", "vx_muro_database_damaged", "vx_muro_holders_index_rebuilds_total",
			"vx_muro_collection_duration_seconds",
			"vx_muro_collection_errors_total", "vx_muro_catalogs_unchanged_total",
			"vx_muro_hosts", "vx_muro_resources", "vx_muro_store_age_seconds",
			"vx_muro_crl_age_seconds", "vx_muro_crl_last_refresh_success_timestamp_seconds", "vx_muro_crl_refresh_failures_total", "vx_muro_crl_stale", "vx_muro_server_certificate_expiry_timestamp_seconds", "vx_muro_insecure_settings",
			"vx_muro_command_queue_depth", "vx_muro_command_queue_oldest_seconds", "vx_muro_command_queue_full_total",
			"vx_muro_queued_command_retries_total", "vx_muro_command_spool_read_failing", "vx_muro_queued_commands_replayed_total",
			"vx_muro_queued_commands_rejected_total", "vx_muro_command_queue_bytes",
			"vx_muro_tls_handshakes_total", "vx_muro_collections_staged", "vx_muro_export_index_encoded_bytes",
		))
	})

	// increase() does not see the refusal that creates a series.
	It("starts the role refusals of every role at 0", func() {
		got := map[string]float64{}
		for _, s := range family(reg, "vx_muro_role_refusals_total").GetMetric() {
			Expect(s.GetLabel()).To(HaveLen(1))
			got[s.GetLabel()[0].GetValue()] = s.GetCounter().GetValue()
		}
		Expect(got).To(Equal(map[string]float64{string(config.RoleCompiler): 0, string(config.RoleReader): 0}))
	})

	It("starts the ignored commands of every command that can be at 0", func() {
		got := map[string]float64{}
		for _, s := range family(reg, "vx_muro_commands_ignored_total").GetMetric() {
			Expect(s.GetLabel()).To(HaveLen(1))
			Expect(s.GetLabel()[0].GetName()).To(Equal("command"))
			got[s.GetLabel()[0].GetValue()] = s.GetCounter().GetValue()
		}
		Expect(got).To(Equal(map[string]float64{"replace_facts": 0, "replace_catalog": 0, "deactivate_node": 0}))
	})

	// An alert on == 1 needs the series of a healthy database too, to resolve.
	It("starts the damage of every database at 0", func() {
		got := map[string]float64{}
		for _, s := range family(reg, "vx_muro_database_damaged").GetMetric() {
			Expect(s.GetLabel()).To(HaveLen(1))
			Expect(s.GetLabel()[0].GetName()).To(Equal("database"))
			got[s.GetLabel()[0].GetValue()] = s.GetGauge().GetValue()
		}
		Expect(got).To(Equal(map[string]float64{"store": 0, "spool": 0}))
	})

	It("labels the build info metric", func() {
		m.BuildInfo.WithLabelValues("1.2.3", "abc", "go1.27.4", "5", "1", "v1.26.0", "on").Set(1)

		got := map[string]string{}
		for _, l := range family(reg, "vx_muro_build_info").GetMetric()[0].GetLabel() {
			got[l.GetName()] = l.GetValue()
		}
		Expect(got).To(Equal(map[string]string{"version": "1.2.3", "commit": "abc", "goversion": "go1.27.4", "store_schema": "5", "spool_format": "1",
			"fips140_module": "v1.26.0", "fips140_mode": "on"}))
	})

	// A command can take longer than write_timeout (20s by default) and,
	// under command_ack queued, wait minutes in the queue: the histogram must
	// still tell those apart rather than put them all in +Inf.
	// A large collection takes seconds.
	DescribeTable("separates slow observations into finite buckets", func(name string, slow ...float64) {
		m.CommandDuration.WithLabelValues("replace_facts").Observe(0)
		buckets := family(reg, name).GetMetric()[0].GetHistogram().GetBucket()
		// bucket is the index of the bucket that counts an observation of seconds.
		bucket := func(seconds float64) int {
			i, _ := slices.BinarySearchFunc(buckets, seconds, func(b *dto.Bucket, s float64) int {
				return cmp.Compare(b.GetUpperBound(), s)
			})
			return i
		}
		for i, s := range slow {
			Expect(bucket(s)).To(BeNumerically("<", len(buckets)), "%vs falls in +Inf", s)
			if i > 0 {
				Expect(bucket(s)).To(BeNumerically(">", bucket(slow[i-1])), "%vs shares a bucket with %vs", s, slow[i-1])
			}
		}
	},
		Entry("commands", "vx_muro_command_duration_seconds", 9.0, 19.0, 25.0, 45.0, 90.0, 200.0),
		Entry("collections", "vx_muro_collection_duration_seconds", 0.9, 2.0, 4.0, 9.0, 25.0),
	)
})
