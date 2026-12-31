-- vx-muro store schema, version 6. Applied on every Open; every statement is
-- idempotent. Bump SchemaVersion in store.go when this file changes shape.
--
-- Conventions:
--   * Every time is INTEGER unix milliseconds, UTC.
--   * Hosts are named by certname. hosts.id, refs.id and bodies.id are
--     internal integers that narrow host_resources and edges; no id leaves
--     the store. Tables read across hosts in certname order (facts,
--     collections) keep the certname, so those reads walk an index in the
--     order the API pages in.
--   * Digests (sha256) are 32-byte BLOBs; the store converts them to and
--     from the hex the rest of vx-muro uses.
--   * JSON columns hold canonical JSON (wire.Canonical): sorted keys, numbers
--     verbatim, so equal values are equal strings.
--   * Rows owned by a host cascade from hosts, so purging a host is one DELETE.

CREATE TABLE IF NOT EXISTS meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
) WITHOUT ROWID;

-- AUTOINCREMENT: a purged host's id is never given to a new host, even in
-- the same transaction.
CREATE TABLE IF NOT EXISTS hosts (
  id                  INTEGER PRIMARY KEY AUTOINCREMENT,
  certname            TEXT NOT NULL UNIQUE,
  facts_environment   TEXT,
  catalog_environment TEXT,
  facts_at            INTEGER,  -- when vx-muro stored the facts
  catalog_at          INTEGER,  -- when vx-muro stored the catalog
  facts_producer_ts   INTEGER,  -- producer_timestamp of the stored facts
  catalog_producer_ts INTEGER,  -- producer_timestamp of the stored catalog
  catalog_digest      BLOB,     -- storedCatalogDigest: ContentDigest, with the elision plan digested in when resources are elided
  last_seen           INTEGER NOT NULL,
  deactivated_at      INTEGER,  -- producer_timestamp of the deactivate command
  expired_at          INTEGER   -- when node_ttl expired the host
);

-- Fact leaves. path is the canonical JSON array of object keys (strings) and
-- array indices (numbers) from the top of the fact tree; path[0] is the fact
-- name. value is a scalar, or {} / [] for an empty object or array. No index
-- on path or value: every commit would rewrite most of it. Lookups by fact
-- walk hosts in certname order and seek this key once per host.
CREATE TABLE IF NOT EXISTS facts (
  certname TEXT NOT NULL REFERENCES hosts(certname) ON DELETE CASCADE,
  path     TEXT NOT NULL,
  value    TEXT NOT NULL,
  PRIMARY KEY (certname, path)
) WITHOUT ROWID;

-- Content-addressed resource bodies, shared by every host that has the same
-- resource. digest is wire.Resource.BodyDigest; body is its canonical JSON.
-- The digest covers the resource's type and title, so a body has exactly one
-- ref. exported copies the body's exported flag so the catalog diff and
-- Exports need not decode bodies to find exported resources. id never
-- leaves the store. AUTOINCREMENT: a body the sweep deletes never gives its
-- id to a new body, so a read across hosts that took body ids from here and
-- then their holders from the holders index cannot pair one body's ref with
-- another's holders.
CREATE TABLE IF NOT EXISTS bodies (
  id       INTEGER PRIMARY KEY AUTOINCREMENT,
  digest   BLOB NOT NULL UNIQUE,
  ref_id   INTEGER NOT NULL REFERENCES refs(id),
  exported INTEGER NOT NULL,
  body     TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS bodies_by_ref ON bodies(ref_id);
-- The exported bodies, few among all, which Exports reads at start.
CREATE INDEX IF NOT EXISTS bodies_exported ON bodies(id) WHERE exported = 1;

-- Each body's tags, written with the body, so a tag search starts from an
-- index instead of reading bodies. type copies the body's type so a search
-- by tag and type seeks body_tags_by_tag_type. Removed with the body by
-- cascade.
CREATE TABLE IF NOT EXISTS body_tags (
  digest BLOB NOT NULL REFERENCES bodies(digest) ON DELETE CASCADE,
  tag    TEXT NOT NULL,
  type   TEXT NOT NULL,
  PRIMARY KEY (digest, tag)
) WITHOUT ROWID;
CREATE UNIQUE INDEX IF NOT EXISTS body_tags_by_tag ON body_tags(tag, digest);
CREATE UNIQUE INDEX IF NOT EXISTS body_tags_by_tag_type ON body_tags(tag, type, digest);

-- Each host's resources: ref_id is the resource's refs row and body_id its
-- bodies row, whose ref is the same. Stored in host order only, with no
-- index ordered by body or ref: a catalog's rows are then written to a few
-- adjacent pages, not scattered across the table. Lookups across hosts use
-- the store's in-memory holders index instead (holders.go). No foreign key
-- names bodies: without an index by body_id, SQLite's check on each body
-- delete would scan this table. The body sweep deletes only bodies the
-- holders index says no host holds, on the single writer (gcBodiesBatch).
CREATE TABLE IF NOT EXISTS host_resources (
  host_id INTEGER NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
  ref_id  INTEGER NOT NULL,  -- refs.id
  body_id INTEGER NOT NULL,  -- bodies.id
  PRIMARY KEY (host_id, ref_id)
) WITHOUT ROWID;

-- Resource references (type, title): one row for every ref a body names,
-- which host_resources and edges name by id. A ref outlives its bodies until
-- purge's ref sweep finds no bodies row naming it; then no host_resources
-- row names it either (each row's body names the row's ref), and since every
-- edge joins two resources of its host's catalog, no edge does. No foreign
-- key from edges or host_resources: the sweep, not SQLite, decides when a
-- ref is unused.
CREATE TABLE IF NOT EXISTS refs (
  id    INTEGER PRIMARY KEY,
  type  TEXT NOT NULL,
  title TEXT NOT NULL,
  UNIQUE (type, title)
);

-- Relationships within one host's catalog, as sent by the terminus.
-- relationship is a fixed code (relCode in catalog.go): contains=1, before=2,
-- required-by=3, notifies=4, subscription-of=5.
CREATE TABLE IF NOT EXISTS edges (
  host_id      INTEGER NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
  source_id    INTEGER NOT NULL,  -- refs.id
  target_id    INTEGER NOT NULL,  -- refs.id
  relationship INTEGER NOT NULL,
  PRIMARY KEY (host_id, source_id, target_id, relationship)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS edges_by_target ON edges(host_id, target_id);

-- Collections a host made at its last compile: resource type, the canonical
-- filter, and the digest of the matching resources.
--
-- member_edges is NULL unless the record stands for what it collects (the
-- metagraph): its collected copies were not stored as host_resources rows
-- but are read from the export index. It then holds the edges each such
-- resource has in the host's catalog, the same for all of them, as the
-- JSON array of [relationship, end, other type, other title]
-- sorted, where end is "source" or "target" (the collected resource's
-- end) and the other end is one of the host's resource rows. Containment
-- (the class or stage the collector ran in) is one of them.
CREATE TABLE IF NOT EXISTS collections (
  certname     TEXT NOT NULL REFERENCES hosts(certname) ON DELETE CASCADE,
  type         TEXT NOT NULL,
  filter       TEXT NOT NULL,
  digest       BLOB NOT NULL,
  recorded_at  INTEGER NOT NULL,
  member_edges TEXT,
  PRIMARY KEY (certname, type, filter)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS collections_by_type ON collections(type);
