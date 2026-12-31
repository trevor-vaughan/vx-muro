package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/voxpupuli/vx-muro/internal/wire"
)

// CollectionRecord is one collection query a host made while compiling: the
// resource type, the canonical filter (collect.FilterString) and the digest of
// what matched. At is when the query was answered.
type CollectionRecord struct {
	Certname, Type, Filter, Digest string
	At                             time.Time
	// Matched is set on staged records only and never stored: each resource
	// the query returned (the asking host's own exports left out), mapped
	// to the body digest (hex) of the copy a collecting catalog holds
	// (wire.Resource.Collected), or to "" when exporters' copies of that
	// (type, title) differ. ReplaceCatalog elides a catalog resource only
	// on a match here.
	Matched map[wire.Ref]string
	// Materialises is true when the record stands for the resources it
	// collects: ReplaceCatalog elided at least one, and readers take its
	// members from the export index (the metagraph). MemberEdges, sorted,
	// are then the edges each member has in the host's catalog; nil
	// otherwise.
	Materialises bool
	MemberEdges  []MemberEdge
}

// MemberEdge is one edge that every member of a materialising collection
// record has: Relationship to or from Other, one of the host's stored
// resources. MemberIsSource tells which end the member is.
type MemberEdge struct {
	Relationship   string
	MemberIsSource bool
	Other          wire.Ref
}

// Edge is e for member m.
func (e MemberEdge) Edge(m wire.Ref) wire.Edge {
	if e.MemberIsSource {
		return wire.Edge{Source: m, Target: e.Other, Relationship: e.Relationship}
	}
	return wire.Edge{Source: e.Other, Target: m, Relationship: e.Relationship}
}

func memberEdgeLess(a, b MemberEdge) bool {
	if a.Relationship != b.Relationship {
		return a.Relationship < b.Relationship
	}
	if a.MemberIsSource != b.MemberIsSource {
		return a.MemberIsSource
	}
	return wire.RefLess(a.Other, b.Other)
}

// encodeMemberEdges is the member_edges column for edges (sorted): a JSON
// array of [relationship, "source"|"target", type, title] each.
func encodeMemberEdges(edges []MemberEdge) (string, error) {
	out := make([][]string, len(edges))
	for i, e := range edges {
		end := "target"
		if e.MemberIsSource {
			end = "source"
		}
		out[i] = []string{e.Relationship, end, e.Other.Type, e.Other.Title}
	}
	b, err := json.Marshal(out)
	return string(b), err
}

// decodeMemberEdges parses a member_edges column written by
// encodeMemberEdges.
func decodeMemberEdges(col string) ([]MemberEdge, error) {
	var raw [][]string
	if err := json.Unmarshal([]byte(col), &raw); err != nil {
		return nil, fmt.Errorf("member_edges %q: %w", wire.Clip(col), err)
	}
	out := make([]MemberEdge, 0, len(raw))
	for _, r := range raw {
		if len(r) != 4 || (r[1] != "source" && r[1] != "target") || r[0] == "" || r[2] == "" || r[3] == "" {
			return nil, fmt.Errorf("member_edges %q: malformed edge %s", wire.Clip(col), wire.Clip(fmt.Sprintf("%q", r)))
		}
		out = append(out, MemberEdge{Relationship: r[0], MemberIsSource: r[1] == "source", Other: wire.Ref{Type: r[2], Title: r[3]}})
	}
	return out, nil
}

// replaceCollections makes records the host's complete set of collection rows.
// An empty set clears them: a compile that collected nothing leaves nothing
// recorded. Records of other hosts in the slice are not expected and are
// stored under certname regardless.
func replaceCollections(ctx context.Context, tx *sql.Tx, certname string, records []CollectionRecord) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM collections WHERE certname = ?`, certname); err != nil {
		return err
	}
	for _, r := range records {
		digest, err := digestBytes(r.Digest)
		if err != nil {
			return fmt.Errorf("collection of %s %s: %w", wire.Clip(r.Type), wire.Clip(r.Filter), err)
		}
		var edges sql.NullString
		if r.Materialises {
			if edges.String, err = encodeMemberEdges(r.MemberEdges); err != nil {
				return fmt.Errorf("collection of %s %s: %w", wire.Clip(r.Type), wire.Clip(r.Filter), err)
			}
			edges.Valid = true
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO collections (certname, type, filter, digest, recorded_at, member_edges) VALUES (?, ?, ?, ?, ?, ?)`,
			certname, r.Type, r.Filter, digest, r.At.UnixMilli(), edges); err != nil {
			return err
		}
	}
	return nil
}

const collectionColumns = `certname, type, filter, digest, recorded_at, member_edges`

func scanCollections(rows *sql.Rows) ([]CollectionRecord, error) {
	defer func() { _ = rows.Close() }() // rows.Err reports iteration failures
	var out []CollectionRecord
	for rows.Next() {
		var r CollectionRecord
		var digest []byte
		var at int64
		var edges sql.NullString
		if err := rows.Scan(&r.Certname, &r.Type, &r.Filter, &digest, &at, &edges); err != nil {
			return nil, err
		}
		if edges.Valid {
			var err error
			if r.MemberEdges, err = decodeMemberEdges(edges.String); err != nil {
				return nil, fmt.Errorf("collection of %s %s by %s: %w", wire.Clip(r.Type), wire.Clip(r.Filter), wire.Clip(r.Certname), err)
			}
			r.Materialises = true
		}
		r.Digest = hex.EncodeToString(digest)
		r.At = time.UnixMilli(at).UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

// Collections returns the collections certname made at its last applied
// compile, ordered by (type, filter).
func (s *Store) Collections(ctx context.Context, certname string) ([]CollectionRecord, error) {
	conn, done, err := s.readConn(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := conn.QueryContext(ctx, `SELECT `+collectionColumns+` FROM collections
		WHERE certname = ? ORDER BY type, filter`, certname)
	if err != nil {
		return nil, err
	}
	return scanCollections(rows)
}

// CollectorsOf returns active hosts' collections of resource type typ,
// ordered by (certname, filter). A deactivated or expired host no longer
// compiles, so its records describe nothing current.
func (s *Store) CollectorsOf(ctx context.Context, typ string) ([]CollectionRecord, error) {
	conn, done, err := s.readConn(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := conn.QueryContext(ctx, `
		SELECT c.certname, c.type, c.filter, c.digest, c.recorded_at, c.member_edges FROM collections c
		JOIN hosts h ON h.certname = c.certname
		WHERE c.type = ? AND h.deactivated_at IS NULL AND h.expired_at IS NULL
		ORDER BY c.certname, c.filter`, typ)
	if err != nil {
		return nil, err
	}
	return scanCollections(rows)
}
