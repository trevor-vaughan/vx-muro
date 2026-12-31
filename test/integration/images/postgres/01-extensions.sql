-- OpenVoxDB needs pg_trgm for its fact indexes.
CREATE EXTENSION IF NOT EXISTS pg_trgm;
