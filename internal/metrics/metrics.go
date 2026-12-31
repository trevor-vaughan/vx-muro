// Package metrics defines every Prometheus collector vx-muro exports. Each
// component updates the collectors it owns; the serve command registers them
// all on one registry.
package metrics

import (
	"slices"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/voxpupuli/vx-muro/internal/config"
)

// Metrics holds vx-muro's collectors.
type Metrics struct {
	// CommandDuration is the time to decode and commit one command, by
	// command name (replace_facts, replace_catalog, deactivate_node,
	// replace_catalog_inputs); under command_ack queued, from its
	// acceptance into the spool to its commit.
	CommandDuration *prometheus.HistogramVec
	// CommandsRefused counts commands answered 4xx, by reason.
	CommandsRefused *prometheus.CounterVec
	// CommandsIgnored counts commands answered 200 and then not applied, as
	// older than what the store holds, by command. New creates the series of
	// every command that can be, so that increase() sees the first.
	CommandsIgnored *prometheus.CounterVec
	// WriteTimeouts counts commands answered 503 because the write did not
	// commit, or the command did not arrive in full, within write_timeout.
	WriteTimeouts prometheus.Counter
	// CommandMemoryWait is the time commands waited for memory that others
	// held, one observation for each that had to.
	CommandMemoryWait prometheus.Histogram
	// CommandMemoryFull counts commands answered 503 because that memory was
	// not free within write_timeout.
	CommandMemoryFull prometheus.Counter
	// RoleRefusals counts requests answered 403 because the client's
	// certificate does not hold the role its path needs, by that role: never
	// by client, whose names would grow the label set. New creates the series
	// of every role, so that increase() sees the first refusal.
	RoleRefusals *prometheus.CounterVec
	// PurgeFailures counts lifecycle sweep steps that failed: an expiry, or a
	// purge left incomplete. The sweep retries both on its next tick.
	PurgeFailures prometheus.Counter
	// IndexStale is 1 once the export index may have missed a committed
	// write (a store after hook panicked), until restart rebuilds it from the
	// store; else 0.
	IndexStale prometheus.Gauge
	// DatabaseDamaged is 1, by database (store or spool), once SQLite has
	// found the file damaged while serving, until restart; else 0.
	DatabaseDamaged *prometheus.GaugeVec
	// HoldersIndexRebuilds counts the panics while updating the store's
	// holders index, each of which started a rebuild; retries of a failed
	// rebuild are not counted.
	HoldersIndexRebuilds prometheus.Counter
	// CollectionDuration is the time to answer one collection query.
	CollectionDuration prometheus.Histogram
	// CollectionErrors counts collection queries that were refused or failed.
	CollectionErrors prometheus.Counter
	// CollectionsStaged is the number of collection records staged in
	// memory (collect.Staging), waiting for their host's catalog or for
	// collection_staging_timeout.
	CollectionsStaged prometheus.Gauge
	// ExportIndexEncodedBytes is the size of the collection rows the export
	// index holds encoded (collect.Index.EncodedBytes).
	ExportIndexEncodedBytes prometheus.Gauge
	// CatalogsUnchanged counts catalogs whose content matched the stored one.
	CatalogsUnchanged prometheus.Counter
	// Hosts is the number of hosts by state (active, deactivated, expired).
	Hosts *prometheus.GaugeVec
	// Resources is the number of stored resources across all hosts.
	Resources prometheus.Gauge
	// StoreAge is the time since the store was first created.
	StoreAge prometheus.Gauge
	// CRLAge is the time since the CA issued the oldest CRL in use
	// (ThisUpdate). It says how old the CA's CRL is, not whether refreshes
	// succeed; CRLLastRefreshSuccess and CRLRefreshFailures say that.
	CRLAge prometheus.Gauge
	// CRLLastRefreshSuccess is the unix time of the last successful CRL
	// refresh.
	CRLLastRefreshSuccess prometheus.Gauge
	// CRLRefreshFailures counts CRL refreshes that failed and kept the last
	// good CRL.
	CRLRefreshFailures prometheus.Counter
	// CRLStale is 1 while the CRL in use is past its next update, else 0.
	CRLStale prometheus.Gauge
	// ServerCertificateExpiry is the unix time the service certificate in use
	// expires (its NotAfter).
	ServerCertificateExpiry prometheus.Gauge
	// InsecureSettings is the number of security-relaxing settings in effect.
	InsecureSettings prometheus.Gauge
	// CommandQueueDepth is, with command_ack queued, the number of commands
	// answered 200 and not yet applied; CommandQueueOldest is how long the
	// oldest of them has waited, in seconds. Both are 0 otherwise.
	CommandQueueDepth  prometheus.Gauge
	CommandQueueOldest prometheus.Gauge
	// CommandQueueBytes is the size of their spool rows (certnames,
	// senders, bodies as received and staged collection records), which
	// command_queue_size bounds.
	CommandQueueBytes prometheus.Gauge
	// CommandQueueFull counts commands answered 503 because the command
	// queue stayed full (command_queue_size bytes) for write_timeout.
	CommandQueueFull prometheus.Counter
	// QueuedCommandRetries counts writes of queued commands that failed for
	// a reason not of their document's making and were retried (the
	// command stays spooled); each is logged at WARN.
	QueuedCommandRetries prometheus.Counter
	// CommandSpoolReadFailing is 1 while the command spool cannot be read
	// (queued commands are held), else 0.
	CommandSpoolReadFailing prometheus.Gauge
	// QueuedCommandsReplayed counts commands found in the command spool at
	// start (answered 200 before the last stop and not yet stored), which
	// are applied first.
	QueuedCommandsReplayed prometheus.Counter
	// QueuedCommandsRejected counts commands answered 200 (queued) and then
	// dropped, by reason: a refused document (the reasons of
	// CommandsRefused), a spool row that cannot be read back (unreadable), a
	// panic (internal) or a write over write_timeout even alone
	// (write_timeout). Each is logged, at WARN or, for a damaged spool row or
	// a write that would fail again, at ERROR.
	QueuedCommandsRejected *prometheus.CounterVec
	// BuildInfo is 1 with this build's identity as labels: version, commit,
	// Go version, store schema, spool format, FIPS 140-3 module and mode.
	BuildInfo *prometheus.GaugeVec
	// TLSHandshakes counts TLS handshakes on the API listener, by negotiated
	// version (1.0 to 1.3) and key-exchange group (a tls_groups name, none
	// or other), whether or not the client was then authorised.
	TLSHandshakes *prometheus.CounterVec
}

// New creates the collectors and registers them on reg. It panics if any is
// already registered there, as promauto does.
func New(reg prometheus.Registerer) *Metrics {
	f := promauto.With(reg)
	m := &Metrics{
		CommandDuration: f.NewHistogramVec(prometheus.HistogramOpts{
			Name: "vx_muro_command_duration_seconds",
			Help: "Time to decode and commit one PuppetDB command, by command; with command_ack queued, from its acceptance into the spool to its commit, queue wait included.",
			// Past the default write_timeout (20s), and far enough for the
			// queue wait that command_ack queued includes.
			Buckets: append(slices.Clone(prometheus.DefBuckets), 20, 30, 60, 120, 300),
		}, []string{"command"}),
		CommandsRefused: f.NewCounterVec(prometheus.CounterOpts{
			Name: "vx_muro_commands_refused_total",
			Help: "PuppetDB commands refused with a 4xx, by reason.",
		}, []string{"reason"}),
		CommandsIgnored: f.NewCounterVec(prometheus.CounterOpts{
			Name: "vx_muro_commands_ignored_total",
			Help: "PuppetDB commands answered 200 and not applied, as older than the stored data, by command.",
		}, []string{"command"}),
		WriteTimeouts: f.NewCounter(prometheus.CounterOpts{
			Name: "vx_muro_write_timeouts_total",
			Help: "Commands answered 503 because they did not commit, or did not arrive in full, within write_timeout.",
		}),
		CommandMemoryWait: f.NewHistogram(prometheus.HistogramOpts{
			Name: "vx_muro_command_memory_wait_seconds",
			Help: "Time a command waited, before it was decoded or spooled, for memory held by other commands in progress; only commands that had to wait are observed.",
			// Up to the default write_timeout (20s) and past it.
			Buckets: append(slices.Clone(prometheus.DefBuckets), 20, 30, 60),
		}),
		CommandMemoryFull: f.NewCounter(prometheus.CounterOpts{
			Name: "vx_muro_command_memory_full_total",
			Help: "Commands answered 503 because the commands in progress left no memory for them within write_timeout.",
		}),
		RoleRefusals: f.NewCounterVec(prometheus.CounterOpts{
			Name: "vx_muro_role_refusals_total",
			Help: "Requests answered 403 because the client certificate does not hold the role the path needs, by that role.",
		}, []string{"required_role"}),
		PurgeFailures: f.NewCounter(prometheus.CounterOpts{
			Name: "vx_muro_purge_failures_total",
			Help: "Lifecycle sweep failures: node_ttl expiries that failed and node_purge_ttl purges left incomplete; both are retried next tick.",
		}),
		IndexStale: f.NewGauge(prometheus.GaugeOpts{
			Name: "vx_muro_index_stale",
			Help: "1 once the export index missed a committed write (a store after hook panicked), until restart rebuilds it; else 0.",
		}),
		DatabaseDamaged: f.NewGaugeVec(prometheus.GaugeOpts{
			Name: "vx_muro_database_damaged",
			Help: "1 once SQLite has found the database's file damaged while serving, until restart; else 0. By database: store, or spool (the command spool of command_ack: queued).",
		}, []string{"database"}),
		HoldersIndexRebuilds: f.NewCounter(prometheus.CounterOpts{
			Name: "vx_muro_holders_index_rebuilds_total",
			Help: "Panics while updating the store's holders index, each of which started a rebuild from host_resources; retries of a failed rebuild are not counted.",
		}),
		CollectionDuration: f.NewHistogram(prometheus.HistogramOpts{
			Name: "vx_muro_collection_duration_seconds",
			Help: "Time to answer one exported-resource collection query.",
			// A large filter over many rows takes seconds.
			Buckets: []float64{.0005, .001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30},
		}),
		CollectionErrors: f.NewCounter(prometheus.CounterOpts{
			Name: "vx_muro_collection_errors_total",
			Help: "Collection queries refused or failed.",
		}),
		CollectionsStaged: f.NewGauge(prometheus.GaugeOpts{
			Name: "vx_muro_collections_staged",
			Help: "Collection records staged in memory, waiting for their host's catalog or for collection_staging_timeout.",
		}),
		ExportIndexEncodedBytes: f.NewGauge(prometheus.GaugeOpts{
			Name: "vx_muro_export_index_encoded_bytes",
			Help: "Bytes of collection rows the export index holds encoded, one per exported resource.",
		}),
		CatalogsUnchanged: f.NewCounter(prometheus.CounterOpts{
			Name: "vx_muro_catalogs_unchanged_total",
			Help: "Catalogs whose content matched the stored catalog, so only the check-in was recorded.",
		}),
		Hosts: f.NewGaugeVec(prometheus.GaugeOpts{
			Name: "vx_muro_hosts",
			Help: "Hosts by state (active, deactivated, expired).",
		}, []string{"state"}),
		Resources: f.NewGauge(prometheus.GaugeOpts{
			Name: "vx_muro_resources",
			Help: "Resource rows stored across all hosts (collected resources their collection records stand for are not rows).",
		}),
		StoreAge: f.NewGauge(prometheus.GaugeOpts{
			Name: "vx_muro_store_age_seconds",
			Help: "Seconds since the store was first created.",
		}),
		CRLAge: f.NewGauge(prometheus.GaugeOpts{
			Name: "vx_muro_crl_age_seconds",
			Help: "Seconds since the CA issued the oldest CRL in use (ThisUpdate).",
		}),
		CRLLastRefreshSuccess: f.NewGauge(prometheus.GaugeOpts{
			Name: "vx_muro_crl_last_refresh_success_timestamp_seconds",
			Help: "Unix time of the last successful CRL refresh.",
		}),
		CRLRefreshFailures: f.NewCounter(prometheus.CounterOpts{
			Name: "vx_muro_crl_refresh_failures_total",
			Help: "CRL refreshes that failed; the last good CRL stayed in use.",
		}),
		CRLStale: f.NewGauge(prometheus.GaugeOpts{
			Name: "vx_muro_crl_stale",
			Help: "1 while the CRL in use is past its next update, else 0.",
		}),
		ServerCertificateExpiry: f.NewGauge(prometheus.GaugeOpts{
			Name: "vx_muro_server_certificate_expiry_timestamp_seconds",
			Help: "Unix time the service certificate vx-muro loaded at start expires.",
		}),
		CommandQueueDepth: f.NewGauge(prometheus.GaugeOpts{
			Name: "vx_muro_command_queue_depth",
			Help: "With command_ack queued: commands answered 200 and not yet applied.",
		}),
		CommandQueueOldest: f.NewGauge(prometheus.GaugeOpts{
			Name: "vx_muro_command_queue_oldest_seconds",
			Help: "With command_ack queued: how long the oldest command not yet applied has waited.",
		}),
		CommandQueueBytes: f.NewGauge(prometheus.GaugeOpts{
			Name: "vx_muro_command_queue_bytes",
			Help: "With command_ack queued: bytes in the spool (certnames, senders, bodies as received, and staged collection records) of commands answered 200 and not yet stored; command_queue_size bounds it.",
		}),
		QueuedCommandsRejected: f.NewCounterVec(prometheus.CounterOpts{
			Name: "vx_muro_queued_commands_rejected_total",
			Help: "Commands answered 200 (queued) and then dropped, by reason.",
		}, []string{"reason"}),
		CommandQueueFull: f.NewCounter(prometheus.CounterOpts{
			Name: "vx_muro_command_queue_full_total",
			Help: "Commands answered 503 because the command queue stayed full (command_queue_size bytes) for write_timeout.",
		}),
		QueuedCommandRetries: f.NewCounter(prometheus.CounterOpts{
			Name: "vx_muro_queued_command_retries_total",
			Help: "Writes of queued commands that failed for a reason not of their document's making (not committed in time, disk full, I/O error) and were retried; the command stays spooled.",
		}),
		CommandSpoolReadFailing: f.NewGauge(prometheus.GaugeOpts{
			Name: "vx_muro_command_spool_read_failing",
			Help: "1 while the command spool cannot be read and queued commands are held, else 0.",
		}),
		QueuedCommandsReplayed: f.NewCounter(prometheus.CounterOpts{
			Name: "vx_muro_queued_commands_replayed_total",
			Help: "Commands found in the command spool at start (answered 200 before the last stop, not yet stored), applied first.",
		}),
		InsecureSettings: f.NewGauge(prometheus.GaugeOpts{
			Name: "vx_muro_insecure_settings",
			Help: "Number of security-relaxing settings in effect.",
		}),
		BuildInfo: f.NewGaugeVec(prometheus.GaugeOpts{
			Name: "vx_muro_build_info",
			Help: "Always 1; the labels identify the build: version, commit, Go version, store schema, spool format, FIPS 140-3 module (none for the standard build) and mode (off, on or only).",
		}, []string{"version", "commit", "goversion", "store_schema", "spool_format", "fips140_module", "fips140_mode"}),
		TLSHandshakes: f.NewCounterVec(prometheus.CounterOpts{
			Name: "vx_muro_tls_handshakes_total",
			Help: "TLS handshakes by negotiated version and key-exchange group; counted before the client is authorised, resumed sessions included; handshakes that fail before that (untrusted CA, no client certificate, no common version or group) are not counted and appear in the error log.",
		}, []string{"version", "group"}),
	}
	for _, role := range []config.Role{config.RoleCompiler, config.RoleReader} {
		m.RoleRefusals.WithLabelValues(string(role))
	}
	for _, command := range []string{"replace_facts", "replace_catalog", "deactivate_node"} {
		m.CommandsIgnored.WithLabelValues(command)
	}
	for _, database := range []string{"store", "spool"} {
		m.DatabaseDamaged.WithLabelValues(database)
	}
	return m
}
