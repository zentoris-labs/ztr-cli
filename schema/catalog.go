package schema

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
)

// CatalogHashAlgorithm is the version of the canonical catalog hash HashCatalog computes.
// Any change to what the hash reads or how it encodes it is a new algorithm version, so a
// stored hash never silently stops matching; adding a category whose rows are absent from
// every database hashed so far is not such a change (see HashCatalog).
const CatalogHashAlgorithm = 1

// defaultNamespaces are the namespaces HashCatalog reads when it is given none.
var defaultNamespaces = []string{"public"}

// The PostgreSQL majors the hash supports. A newer major renders the catalog differently
// (and may move objects between catalogs), so it is refused until it has been verified.
const (
	minCatalogMajor = 14
	maxCatalogMajor = 17
)

// catalogReadAttempts bounds how often HashCatalog reads the catalog while waiting for
// two reads in a row to agree.
const catalogReadAttempts = 5

// catalogReadHook, when set, runs after each category is read. It is a test seam for
// DDL that commits while the catalog is being read.
var catalogReadHook func(category string)

// ErrInvalidNamespace is returned by HashCatalog for a namespace list it cannot hash: an
// empty or over-long name, one that is not UTF-8, or a namespace that can never be owned
// (zentoris, which holds the migration ledger, information_schema and any pg_ name).
var ErrInvalidNamespace = errors.New("schema: invalid namespace")

// ErrUnsupportedServer is returned by HashCatalog when the server's major version is
// outside the supported range, minCatalogMajor to maxCatalogMajor.
var ErrUnsupportedServer = fmt.Errorf("schema: the catalog hash supports PostgreSQL %d to %d", minCatalogMajor, maxCatalogMajor)

// ErrCatalogUnstable is returned by HashCatalog when the catalog kept changing while it
// was read: no two reads in a row agreed within the bounded number of attempts.
var ErrCatalogUnstable = errors.New("schema: the catalog changed while it was read")

// CatalogHash is a canonical catalog hash, the algorithm version that produced it and the
// PostgreSQL major version of the server it was read from. Two hashes compare equal only
// when all three fields do.
type CatalogHash struct {
	// Algorithm is the CatalogHashAlgorithm the digest was computed with.
	Algorithm int `json:"algorithm"`
	// ServerMajor is the PostgreSQL major version the catalog was read from, e.g. 17.
	ServerMajor int `json:"serverMajor"`
	// Digest is "sha256:" and 64 lower-case hex digits.
	Digest string `json:"digest"`
}

// TxBeginner is what HashCatalog reads through: a *sql.DB or a *sql.Conn.
type TxBeginner interface {
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

// HashCatalog computes the canonical catalog hash of the given namespaces of the database
// db is connected to. namespaces defaults to ["public"]; order and duplicates do not
// matter. A namespace that does not exist contributes nothing: it hashes like an empty
// one that was never created.
//
// It reads only the system catalogs, so any role that can connect may compute it; no
// superuser is needed, and the result does not depend on which role computes it. Every
// name is read schema-qualified, and every value the server renders is rendered with
// fixed settings (search_path pg_catalog then pg_temp, client_encoding UTF8, DateStyle
// ISO, TimeZone UTC, ...), so the hash does not depend on OIDs, catalog order, the
// session's or role's settings or the database's locale. It is deterministic for a given
// PostgreSQL major version, which it returns beside the digest; it is not meant to be
// compared across majors, whose catalogs render the same DDL differently. Servers outside
// PostgreSQL 14 to 17 are refused with ErrUnsupportedServer.
//
// The functions that render definitions read the latest committed catalog, not the
// transaction's snapshot, so a read that overlaps concurrent DDL can mix the states
// before and after it. HashCatalog therefore reads the catalog repeatedly, each time in
// a new read-only transaction, until two reads in a row yield the same digest; a read
// that fails is retried the same way. After a bounded number of attempts it returns the
// last read's error or ErrCatalogUnstable.
//
// Covered, for objects in the namespaces: the namespaces themselves; tables and foreign
// tables (kind, persistence, row security, replica identity, partitioning, inheritance,
// foreign server and options); columns (type, collation, default, nullability, identity,
// generated expression); constraints; indexes (and whether they are valid, the replica
// identity or clustered on); rules; enums and their labels in order; domains and their
// constraints; composite types and their attributes in order; the presence of every
// other type; views and materialized views; functions, procedures and aggregates;
// triggers and whether they are enabled; sequences and the column that owns them; row
// security policies; extended statistics; collations; the presence of operators,
// operator classes and families, conversions and text search objects; the publications
// that include a table or a namespace; extensions installed in the namespaces (name,
// version, namespace); the owners of namespaces, relations, functions and types; the
// privileges on all of these and on columns; comments on all of these; and the default
// privileges set IN SCHEMA for one of the namespaces.
//
// Owners: the role that owns the database (and the pg_database_owner role) is hashed as
// "database owner", the bootstrap superuser as "bootstrap superuser" and any other owner
// by name, so a schema loaded by the database owner hashes alike in every database it
// owns. A privilege granted by or to an object's own owner is hashed as granted by or to
// "owner". Default privileges are hashed with the name of the role they apply to.
//
// Extensions: an object that belongs to an extension is not hashed in its own category.
// Instead every extension installed in the namespaces, and every extension with a member
// in them, contributes the identity of each of its members, and the privileges of a
// member whose privileges differ from those the extension installed. Adding an object to
// an extension, or changing a member's privileges, therefore changes the hash.
//
// Not covered: column order of tables (a view defined with SELECT * records the column
// order of its tables at creation, so its definition still depends on it), data, sequence
// values and storage options.
//
// The hash is a SHA-256 over the canonical rows of each category, each row's fields
// length-prefixed, rows sorted byte-wise. A category with no rows contributes nothing,
// so the covered kinds can grow without moving the hash of a database that holds none of
// the new kind.
func HashCatalog(ctx context.Context, db TxBeginner, namespaces []string) (CatalogHash, error) {
	cat, err := readStableCatalog(ctx, db, namespaces)
	if err != nil {
		return CatalogHash{}, publicCatalogError(err)
	}
	return cat.hash(), nil
}

// StoredCatalog is the canonical rows of a catalog, the input of its hash: per category,
// its rows, each field a string or null (JSON null). It is the shape the ledger stores
// in zentoris.schema_catalog, and it can be JSON-encoded as it is. Together with the
// hash's ServerMajor it hashes to the same CatalogHash.
type StoredCatalog map[string][][]*string

// ReadCatalog reads the canonical rows of the namespaces, as HashCatalog does, and
// returns them with their hash. The rows hold definitions as the server renders them
// (view queries, function bodies, comments); they are the schema, not data.
func ReadCatalog(ctx context.Context, db TxBeginner, namespaces []string) (CatalogHash, StoredCatalog, error) {
	cat, err := readStableCatalog(ctx, db, namespaces)
	if err != nil {
		return CatalogHash{}, nil, publicCatalogError(err)
	}
	return cat.hash(), cat.stored(), nil
}

// catalogStepError is a catalog read's step that failed on an error of the driver or
// the server. Inside the package it keeps that error (a run tells a lock timeout by it);
// HashCatalog and ReadCatalog return it filtered (publicCatalogError).
type catalogStepError struct {
	step string
	err  error
}

func (e *catalogStepError) Error() string {
	return "schema: catalog hash: " + e.step + ": " + e.err.Error()
}
func (e *catalogStepError) Unwrap() error { return e.err }

// catalogError is an error of HashCatalog or ReadCatalog from the driver or the server,
// without its text: a server error keeps its SQLSTATE and condition name, any other
// error is "the connection to the database failed", as Apply and Open report them. It
// unwraps only to the context's error, when the context ended.
type catalogError struct {
	text string
	ctx  error
}

func (e *catalogError) Error() string { return e.text }
func (e *catalogError) Unwrap() error { return e.ctx }

// publicCatalogError filters an error of a catalog read for HashCatalog and ReadCatalog;
// the package's own errors (ErrInvalidNamespace, ErrUnsupportedServer,
// ErrCatalogUnstable, an unreadable server version) pass unchanged.
func publicCatalogError(err error) error {
	var step *catalogStepError
	if !errors.As(err, &step) {
		return err
	}
	out := &catalogError{text: "the connection to the database failed"}
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, context.Canceled):
		out.ctx = context.Canceled
		out.text = out.ctx.Error()
	case errors.Is(err, context.DeadlineExceeded):
		out.ctx = context.DeadlineExceeded
		out.text = out.ctx.Error()
	case errors.As(err, &pgErr):
		out.text = "SQLSTATE " + pgErr.Code
		if c := conditionNames[pgErr.Code]; c != "" {
			out.text += " (" + c + ")"
		}
	}
	out.text = "schema: catalog hash: " + step.step + ": " + out.text
	return out
}

// readStableCatalog reads the catalog in read-only transactions until two reads in a
// row hash alike.
func readStableCatalog(ctx context.Context, db TxBeginner, namespaces []string) (*catalog, error) {
	ns, err := ownedNamespaces(namespaces)
	if err != nil {
		return nil, err
	}
	return readUntilStable(ctx, func() (*catalog, error) { return readCatalogOnce(ctx, db, ns) }, ErrCatalogUnstable)
}

// readUntilStable calls read until two reads in a row hash alike, at most
// catalogReadAttempts times, and returns unstable when they never do. A failed read is
// retried unless the context ended, the server is unsupported or a lock outlasted its
// retries; when every read failed, the last error is returned.
func readUntilStable(ctx context.Context, read func() (*catalog, error), unstable error) (*catalog, error) {
	var lastErr error
	var prev *catalog
	for range catalogReadAttempts {
		cat, err := read()
		if err != nil {
			var lockErr *catalogLockError
			if errors.Is(err, ErrUnsupportedServer) || errors.As(err, &lockErr) || ctx.Err() != nil {
				return nil, err
			}
			lastErr, prev = err, nil
			continue
		}
		if prev != nil && prev.hash() == cat.hash() {
			return cat, nil
		}
		lastErr, prev = nil, cat
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, unstable
}

// readCatalogOnce reads the catalog in one read-only transaction.
func readCatalogOnce(ctx context.Context, db TxBeginner, ns []string) (*catalog, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, &catalogStepError{"begin", err}
	}
	defer func() { _ = tx.Rollback() }()
	return readCatalog(ctx, sqlCatalogQuery(tx), ns)
}

// ownedNamespaces validates namespaces and returns them sorted and without duplicates,
// or defaultNamespaces when there are none.
func ownedNamespaces(namespaces []string) ([]string, error) {
	if len(namespaces) == 0 {
		namespaces = defaultNamespaces
	}
	out := make([]string, 0, len(namespaces))
	for _, n := range namespaces {
		switch {
		case n == "":
			return nil, fmt.Errorf("%w: an empty name", ErrInvalidNamespace)
		case len(n) > 63:
			return nil, fmt.Errorf("%w: a name longer than 63 bytes", ErrInvalidNamespace)
		case !utf8.ValidString(n) || strings.ContainsRune(n, 0):
			return nil, fmt.Errorf("%w: a name that is not UTF-8 text", ErrInvalidNamespace)
		case n == "zentoris" || n == "information_schema" || strings.HasPrefix(n, "pg_"):
			return nil, fmt.Errorf("%w: %q can never be owned", ErrInvalidNamespace, n)
		}
		out = append(out, n)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// catalogRow is one canonical row; an invalid field is SQL NULL.
type catalogRow []sql.NullString

// catalog holds the canonical rows of each category, the input of the hash, and the
// server major they were read from.
type catalog struct {
	major int
	rows  map[string][]catalogRow
}

// catalogQuery runs one catalog query and returns its rows as text, an invalid field
// for NULL. namespaces, when not nil, is the query's only parameter, $1 (a text[]).
type catalogQuery func(ctx context.Context, q string, namespaces []string) ([]catalogRow, error)

// sqlCatalogQuery reads through tx.
func sqlCatalogQuery(tx *sql.Tx) catalogQuery {
	return func(ctx context.Context, q string, namespaces []string) ([]catalogRow, error) {
		var args []any
		if namespaces != nil {
			args = append(args, namespaces)
		}
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		cols, err := rows.Columns()
		if err != nil {
			return nil, err
		}
		var out []catalogRow
		for rows.Next() {
			row := make(catalogRow, len(cols))
			dest := make([]any, len(cols))
			for i := range row {
				dest[i] = &row[i]
			}
			if err := rows.Scan(dest...); err != nil {
				return nil, err
			}
			out = append(out, row)
		}
		return out, rows.Err()
	}
}

// catalogSettings fixes every setting that changes how the server renders a name,
// expression or constant, for the rest of the transaction. pg_temp is named last so that
// a temporary table can never shadow a catalog. Every call is schema-qualified: the
// statement runs before search_path is fixed, on a caller's session for HashCatalog and
// ReadCatalog.
const catalogSettings = `SELECT
	pg_catalog.set_config('search_path', 'pg_catalog, pg_temp', true),
	pg_catalog.set_config('client_encoding', 'UTF8', true),
	pg_catalog.set_config('DateStyle', 'ISO, YMD', true),
	pg_catalog.set_config('IntervalStyle', 'postgres', true),
	pg_catalog.set_config('TimeZone', 'UTC', true),
	pg_catalog.set_config('extra_float_digits', '1', true),
	pg_catalog.set_config('bytea_output', 'hex', true),
	pg_catalog.set_config('quote_all_identifiers', 'off', true),
	pg_catalog.set_config('standard_conforming_strings', 'on', true),
	pg_catalog.set_config('lc_monetary', 'C', true),
	pg_catalog.set_config('lc_numeric', 'C', true)`

// readCatalog reads the canonical rows of namespaces (already validated) inside the
// transaction q runs in, whose settings it changes for the rest of that transaction.
func readCatalog(ctx context.Context, q catalogQuery, namespaces []string) (*catalog, error) {
	rows, err := q(ctx, `SELECT pg_catalog.current_setting('server_version_num')`, nil)
	if err != nil {
		return nil, &catalogStepError{"read the server version", err}
	}
	version := 0
	if len(rows) == 1 && len(rows[0]) == 1 {
		version, err = strconv.Atoi(rows[0][0].String)
	}
	if err != nil || version == 0 {
		return nil, fmt.Errorf("schema: catalog hash: read the server version: unreadable")
	}
	major := version / 10000
	if major < minCatalogMajor || major > maxCatalogMajor {
		return nil, fmt.Errorf("%w: the server is version %d", ErrUnsupportedServer, version)
	}
	if _, err := q(ctx, catalogSettings, nil); err != nil {
		return nil, &catalogStepError{"fix the session settings", err}
	}
	cat := &catalog{major: major, rows: map[string][]catalogRow{}}
	for _, cq := range catalogQueries {
		if major < cq.minMajor {
			continue
		}
		got, err := q(ctx, catalogCTEs+cq.query, namespaces)
		if err != nil {
			return nil, &catalogStepError{"read " + cq.category, err}
		}
		if len(got) > 0 {
			cat.rows[cq.category] = got
		}
		if catalogReadHook != nil {
			catalogReadHook(cq.category)
		}
	}
	return cat, nil
}

// catalogHashTag starts every digest's input.
const catalogHashTag = "zentoris-catalog-hash/1"

// hash computes the digest of the catalog. The encoding is part of CatalogHashAlgorithm:
// changing it means a new version.
//
// Input: the tag as a field; then, for each category with at least one row, in byte-wise
// order of the names: "c", the name as a field, the row count and ":", then the rows,
// each encoded as "r", its field count, ":" and its fields, in byte-wise order of those
// encodings. A field is "n" for NULL, else "s", its length in bytes, ":" and its bytes.
// The server major is not part of the digest; it is returned beside it.
func (c *catalog) hash() CatalogHash {
	h := sha256.New()
	var b strings.Builder
	writeField(&b, sql.NullString{String: catalogHashTag, Valid: true})
	names := make([]string, 0, len(c.rows))
	for name, rows := range c.rows {
		if len(rows) > 0 {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		rows := c.rows[name]
		b.WriteString("c")
		writeField(&b, sql.NullString{String: name, Valid: true})
		b.WriteString(strconv.Itoa(len(rows)))
		b.WriteString(":")
		encoded := make([]string, len(rows))
		for i, row := range rows {
			encoded[i] = encodeRow(row)
		}
		slices.Sort(encoded)
		for _, e := range encoded {
			b.WriteString(e)
		}
	}
	h.Write([]byte(b.String()))
	return CatalogHash{
		Algorithm:   CatalogHashAlgorithm,
		ServerMajor: c.major,
		Digest:      "sha256:" + hex.EncodeToString(h.Sum(nil)),
	}
}

func encodeRow(row catalogRow) string {
	var b strings.Builder
	b.WriteString("r")
	b.WriteString(strconv.Itoa(len(row)))
	b.WriteString(":")
	for _, f := range row {
		writeField(&b, f)
	}
	return b.String()
}

func writeField(b *strings.Builder, f sql.NullString) {
	if !f.Valid {
		b.WriteString("n")
		return
	}
	b.WriteString("s")
	b.WriteString(strconv.Itoa(len(f.String)))
	b.WriteString(":")
	b.WriteString(f.String)
}

// notMember is the condition that the object oid of the system catalog cat does not
// belong to an extension.
func notMember(cat, oid string) string {
	return "NOT EXISTS (SELECT 1 FROM pg_depend e WHERE e.classid = '" + cat + "'::regclass AND e.objid = " +
		oid + " AND e.deptype = 'e')"
}

// catalogCTEs selects the objects every query starts from: the owned namespaces ($1), and
// in them the relations, functions, types and extensions that do not belong to an
// extension, and the extension members that belong to the hash. An unreferenced CTE is
// never evaluated.
//
// typ holds every type except the implicit array types and the row types of relations
// other than composite types; each of those follows from another object.
var catalogCTEs = `WITH
ns AS (SELECT n.oid, n.nspname, n.nspowner, n.nspacl FROM pg_namespace n WHERE n.nspname = ANY($1::text[])),
rel AS (
	SELECT c.* FROM pg_class c JOIN ns ON ns.oid = c.relnamespace
	WHERE c.relkind IN ('r', 'p', 'v', 'm', 'S', 'f') AND ` + notMember("pg_class", "c.oid") + `
),
fn AS (SELECT p.* FROM pg_proc p JOIN ns ON ns.oid = p.pronamespace WHERE ` + notMember("pg_proc", "p.oid") + `),
typ AS (
	SELECT t.* FROM pg_type t JOIN ns ON ns.oid = t.typnamespace
	WHERE ` + notMember("pg_type", "t.oid") + `
	AND NOT EXISTS (SELECT 1 FROM pg_type el WHERE el.typarray = t.oid)
	AND (t.typrelid = 0 OR EXISTS (SELECT 1 FROM pg_class tc WHERE tc.oid = t.typrelid AND tc.relkind = 'c'))
),
ext AS (SELECT x.* FROM pg_extension x JOIN ns ON ns.oid = x.extnamespace),
member AS (
	SELECT x.extname, d.classid, d.objid, o.type, o.identity
	FROM pg_depend d
	JOIN pg_extension x ON x.oid = d.refobjid
	CROSS JOIN LATERAL pg_identify_object(d.classid, d.objid, 0) o
	WHERE d.deptype = 'e' AND d.refclassid = 'pg_extension'::regclass AND d.objsubid = 0
	AND (x.extnamespace IN (SELECT oid FROM ns) OR o.schema = ANY($1::text[]))
),
other AS (
	SELECT 'pg_operator'::regclass AS classid, o.oid AS objid FROM pg_operator o JOIN ns ON ns.oid = o.oprnamespace
	UNION ALL SELECT 'pg_opclass'::regclass, o.oid FROM pg_opclass o JOIN ns ON ns.oid = o.opcnamespace
	UNION ALL SELECT 'pg_opfamily'::regclass, o.oid FROM pg_opfamily o JOIN ns ON ns.oid = o.opfnamespace
	UNION ALL SELECT 'pg_conversion'::regclass, o.oid FROM pg_conversion o JOIN ns ON ns.oid = o.connamespace
	UNION ALL SELECT 'pg_ts_config'::regclass, o.oid FROM pg_ts_config o JOIN ns ON ns.oid = o.cfgnamespace
	UNION ALL SELECT 'pg_ts_dict'::regclass, o.oid FROM pg_ts_dict o JOIN ns ON ns.oid = o.dictnamespace
	UNION ALL SELECT 'pg_ts_parser'::regclass, o.oid FROM pg_ts_parser o JOIN ns ON ns.oid = o.prsnamespace
	UNION ALL SELECT 'pg_ts_template'::regclass, o.oid FROM pg_ts_template o JOIN ns ON ns.oid = o.tmplnamespace
),
stx AS (SELECT s.* FROM pg_statistic_ext s JOIN ns ON ns.oid = s.stxnamespace WHERE ` + notMember("pg_statistic_ext", "s.oid") + `),
coll AS (SELECT c.* FROM pg_collation c JOIN ns ON ns.oid = c.collnamespace WHERE ` + notMember("pg_collation", "c.oid") + `)
`

// ownerName renders the owner role oid owner: "database owner" for the database's owner
// and the pg_database_owner role, "bootstrap superuser" for the bootstrap superuser
// (whose name differs between installations), else "role " and the quoted name.
func ownerName(owner string) string {
	return `CASE
		WHEN ` + owner + ` = (SELECT datdba FROM pg_database WHERE datname = current_database())
			OR ` + owner + ` = (SELECT oid FROM pg_roles WHERE rolname = 'pg_database_owner') THEN 'database owner'
		WHEN ` + owner + ` = 10 THEN 'bootstrap superuser'
		ELSE 'role ' || quote_ident(pg_get_userbyid(` + owner + `)) END`
}

// aclColumns renders one aclexplode row (alias a) of an object owned by owner: the
// grantor and the grantee, each as a kind (owner, public or role) and a role name for a
// role, then the privilege and whether it is grantable.
func aclColumns(owner string) string {
	return `CASE WHEN a.grantor = ` + owner + ` THEN 'owner' ELSE 'role' END,
	CASE WHEN a.grantor = ` + owner + ` THEN NULL ELSE pg_get_userbyid(a.grantor)::text END,
	CASE WHEN a.grantee = ` + owner + ` THEN 'owner' WHEN a.grantee = 0 THEN 'public' ELSE 'role' END,
	CASE WHEN a.grantee = ` + owner + ` OR a.grantee = 0 THEN NULL ELSE pg_get_userbyid(a.grantee)::text END,
	a.privilege_type, a.is_grantable::text`
}

// sortedText renders a text[] expression sorted byte-wise, NULL when it is NULL.
func sortedText(expr string) string {
	return `(SELECT array_agg(o ORDER BY o COLLATE "C") FROM unnest(` + expr + `) o)::text`
}

// catalogQueries are the categories of the hash, each a query over catalogCTEs whose
// columns are all text, read only from minMajor on. Renaming a category or changing a
// query's columns is a new CatalogHashAlgorithm; a new category is not, as long as no
// database already hashed has rows in it.
var catalogQueries = []struct {
	category string
	minMajor int
	query    string
}{
	{"namespace", 0, `SELECT ns.nspname::text, ` + ownerName("ns.nspowner") + ` FROM ns`},
	{"table", 0, `SELECT r.oid::regclass::text, r.relkind::text, r.relpersistence::text,
		r.relrowsecurity::text, r.relforcerowsecurity::text, r.relreplident::text,
		CASE WHEN r.relkind = 'p' THEN pg_get_partkeydef(r.oid) END,
		CASE WHEN r.relispartition THEN pg_get_expr(r.relpartbound, r.oid) END,
		(SELECT string_agg(i.inhparent::regclass::text, ', ' ORDER BY i.inhseqno) FROM pg_inherits i WHERE i.inhrelid = r.oid),
		` + ownerName("r.relowner") + `
		FROM rel r WHERE r.relkind IN ('r', 'p', 'f')`},
	{"foreign-table", 0, `SELECT r.oid::regclass::text, s.srvname::text, ` + sortedText("f.ftoptions") + `
		FROM rel r JOIN pg_foreign_table f ON f.ftrelid = r.oid JOIN pg_foreign_server s ON s.oid = f.ftserver`},
	{"column", 0, `SELECT r.oid::regclass::text, a.attname::text, format_type(a.atttypid, a.atttypmod),
		CASE WHEN a.attcollation <> t.typcollation THEN a.attcollation::regcollation::text END,
		a.attnotnull::text, a.attidentity::text, a.attgenerated::text, pg_get_expr(d.adbin, d.adrelid)
		FROM rel r JOIN pg_attribute a ON a.attrelid = r.oid
		JOIN pg_type t ON t.oid = a.atttypid
		LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
		WHERE r.relkind IN ('r', 'p', 'f') AND a.attnum > 0 AND NOT a.attisdropped`},
	{"constraint", 0, `SELECT r.oid::regclass::text, co.conname::text, co.contype::text, pg_get_constraintdef(co.oid)
		FROM rel r JOIN pg_constraint co ON co.conrelid = r.oid`},
	{"index", 0, `SELECT i.oid::regclass::text, pg_get_indexdef(i.oid), x.indisvalid::text,
		x.indisreplident::text, x.indisclustered::text
		FROM rel r JOIN pg_index x ON x.indrelid = r.oid JOIN pg_class i ON i.oid = x.indexrelid`},
	{"rule", 0, `SELECT r.oid::regclass::text, w.rulename::text, pg_get_ruledef(w.oid), w.ev_enabled::text
		FROM rel r JOIN pg_rewrite w ON w.ev_class = r.oid
		WHERE NOT (w.rulename = '_RETURN' AND r.relkind IN ('v', 'm'))`},
	{"type", 0, `SELECT t.oid::regtype::text, t.typtype::text, ` + ownerName("t.typowner") + ` FROM typ t`},
	{"enum", 0, `SELECT t.oid::regtype::text,
		(SELECT array_agg(e.enumlabel ORDER BY e.enumsortorder) FROM pg_enum e WHERE e.enumtypid = t.oid)::text
		FROM typ t WHERE t.typtype = 'e'`},
	{"domain", 0, `SELECT t.oid::regtype::text, format_type(t.typbasetype, t.typtypmod), t.typnotnull::text,
		pg_get_expr(t.typdefaultbin, 0),
		CASE WHEN t.typcollation <> b.typcollation THEN t.typcollation::regcollation::text END
		FROM typ t JOIN pg_type b ON b.oid = t.typbasetype WHERE t.typtype = 'd'`},
	{"domain-constraint", 0, `SELECT t.oid::regtype::text, co.conname::text, pg_get_constraintdef(co.oid)
		FROM typ t JOIN pg_constraint co ON co.contypid = t.oid`},
	{"composite", 0, `SELECT t.oid::regtype::text,
		(SELECT array_agg(quote_ident(a.attname) || ' ' || format_type(a.atttypid, a.atttypmod) ||
			CASE WHEN a.attcollation <> at.typcollation THEN ' COLLATE ' || a.attcollation::regcollation::text ELSE '' END
			ORDER BY a.attnum)
			FROM pg_attribute a JOIN pg_type at ON at.oid = a.atttypid
			WHERE a.attrelid = t.typrelid AND a.attnum > 0 AND NOT a.attisdropped)::text
		FROM typ t WHERE t.typtype = 'c'`},
	{"view", 0, `SELECT r.oid::regclass::text, r.relkind::text, pg_get_viewdef(r.oid), ` + sortedText("r.reloptions") + `,
		` + ownerName("r.relowner") + `
		FROM rel r WHERE r.relkind IN ('v', 'm')`},
	{"function", 0, `SELECT p.oid::regprocedure::text, p.prokind::text, pg_get_function_arguments(p.oid),
		pg_get_function_result(p.oid), l.lanname::text, p.prosrc, p.probin, pg_get_function_sqlbody(p.oid),
		p.provolatile::text, p.proparallel::text, p.prosecdef::text, p.proisstrict::text, p.proleakproof::text,
		p.procost::text, p.prorows::text, ` + sortedText("p.proconfig") + `, p.prosupport::oid::regprocedure::text,
		(SELECT row(g.aggkind, g.aggnumdirectargs, g.aggtransfn::oid::regprocedure, g.aggfinalfn::oid::regprocedure,
			g.aggcombinefn::oid::regprocedure, g.aggserialfn::oid::regprocedure, g.aggdeserialfn::oid::regprocedure,
			g.aggmtransfn::oid::regprocedure, g.aggminvtransfn::oid::regprocedure, g.aggmfinalfn::oid::regprocedure,
			g.aggfinalextra, g.aggmfinalextra, g.aggfinalmodify, g.aggmfinalmodify, g.aggsortop::regoperator,
			g.aggtranstype::regtype, g.aggtransspace, g.aggmtranstype::regtype, g.aggmtransspace,
			g.agginitval, g.aggminitval)::text
			FROM pg_aggregate g WHERE g.aggfnoid = p.oid),
		` + ownerName("p.proowner") + `
		FROM fn p JOIN pg_language l ON l.oid = p.prolang`},
	{"trigger", 0, `SELECT r.oid::regclass::text, t.tgname::text, pg_get_triggerdef(t.oid), t.tgenabled::text
		FROM rel r JOIN pg_trigger t ON t.tgrelid = r.oid WHERE NOT t.tgisinternal`},
	{"sequence", 0, `SELECT r.oid::regclass::text, r.relpersistence::text, format_type(s.seqtypid, NULL),
		s.seqstart::text, s.seqincrement::text, s.seqmax::text, s.seqmin::text, s.seqcache::text, s.seqcycle::text,
		(SELECT d.refobjid::regclass::text || '.' || quote_ident(a.attname) || ' ' || d.deptype::text
			FROM pg_depend d JOIN pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
			WHERE d.classid = 'pg_class'::regclass AND d.objid = r.oid AND d.refclassid = 'pg_class'::regclass
			AND d.refobjsubid > 0 AND d.deptype IN ('a', 'i')),
		` + ownerName("r.relowner") + `
		FROM rel r JOIN pg_sequence s ON s.seqrelid = r.oid`},
	{"policy", 0, `SELECT r.oid::regclass::text, p.polname::text, p.polcmd::text, p.polpermissive::text,
		(SELECT array_agg(CASE WHEN o = 0 THEN NULL ELSE pg_get_userbyid(o)::text END
			ORDER BY CASE WHEN o = 0 THEN NULL ELSE pg_get_userbyid(o)::text END COLLATE "C" NULLS FIRST)
			FROM unnest(p.polroles) o)::text,
		pg_get_expr(p.polqual, p.polrelid), pg_get_expr(p.polwithcheck, p.polrelid)
		FROM rel r JOIN pg_policy p ON p.polrelid = r.oid`},
	{"statistics", 0, `SELECT quote_ident(ns.nspname) || '.' || quote_ident(s.stxname), pg_get_statisticsobjdef(s.oid),
		` + ownerName("s.stxowner") + `
		FROM stx s JOIN ns ON ns.oid = s.stxnamespace`},
	{"collation", 0, `SELECT c.oid::regcollation::text, c.collprovider::text, c.collisdeterministic::text,
		` + ownerName("c.collowner") + `
		FROM coll c`},
	{"other-object", 0, `SELECT o.type, o.identity
		FROM other w CROSS JOIN LATERAL pg_identify_object(w.classid, w.objid, 0) o
		WHERE NOT EXISTS (SELECT 1 FROM pg_depend e WHERE e.classid = w.classid AND e.objid = w.objid AND e.deptype = 'e')`},
	{"publication-table", 0, `SELECT r.oid::regclass::text, p.pubname::text
		FROM rel r JOIN pg_publication_rel pr ON pr.prrelid = r.oid JOIN pg_publication p ON p.oid = pr.prpubid`},
	{"publication-namespace", 15, `SELECT quote_ident(ns.nspname), p.pubname::text
		FROM ns JOIN pg_publication_namespace pn ON pn.pnnspid = ns.oid JOIN pg_publication p ON p.oid = pn.pnpubid`},
	{"extension", 0, `SELECT x.extname::text, x.extversion, ns.nspname::text FROM ext x JOIN ns ON ns.oid = x.extnamespace`},
	{"extension-member", 0, `SELECT m.extname::text, m.type, m.identity FROM member m`},
	{"extension-member-acl", 0, `SELECT m.extname::text, m.type, m.identity, ` + aclColumns("o.owner") + `
		FROM member m
		JOIN (
			SELECT 'pg_class'::regclass AS classid, c.oid AS objid, c.relowner AS owner,
				coalesce(c.relacl, acldefault(CASE WHEN c.relkind = 'S' THEN 's' ELSE 'r' END::"char", c.relowner)) AS acl,
				acldefault(CASE WHEN c.relkind = 'S' THEN 's' ELSE 'r' END::"char", c.relowner) AS dflt
				FROM pg_class c
			UNION ALL SELECT 'pg_proc'::regclass, p.oid, p.proowner, coalesce(p.proacl, acldefault('f', p.proowner)),
				acldefault('f', p.proowner) FROM pg_proc p
			UNION ALL SELECT 'pg_type'::regclass, t.oid, t.typowner, coalesce(t.typacl, acldefault('T', t.typowner)),
				acldefault('T', t.typowner) FROM pg_type t
		) o ON o.classid = m.classid AND o.objid = m.objid
		LEFT JOIN pg_init_privs ip ON ip.classoid = o.classid AND ip.objoid = o.objid AND ip.objsubid = 0
		CROSS JOIN LATERAL aclexplode(o.acl) a
		WHERE o.acl IS DISTINCT FROM coalesce(ip.initprivs, o.dflt)`},
	{"acl", 0, `SELECT o.kind, o.name, ` + aclColumns("o.owner") + `
		FROM (
			SELECT 'namespace' AS kind, quote_ident(ns.nspname) AS name, ns.nspowner AS owner,
				coalesce(ns.nspacl, acldefault('n', ns.nspowner)) AS acl FROM ns
			UNION ALL
			SELECT CASE WHEN r.relkind = 'S' THEN 'sequence' ELSE 'relation' END, r.oid::regclass::text, r.relowner,
				coalesce(r.relacl, acldefault(CASE WHEN r.relkind = 'S' THEN 's' ELSE 'r' END::"char", r.relowner))
				FROM rel r
			UNION ALL
			SELECT 'function', p.oid::regprocedure::text, p.proowner, coalesce(p.proacl, acldefault('f', p.proowner)) FROM fn p
			UNION ALL
			SELECT 'type', t.oid::regtype::text, t.typowner, coalesce(t.typacl, acldefault('T', t.typowner)) FROM typ t
		) o CROSS JOIN LATERAL aclexplode(o.acl) a`},
	{"column-acl", 0, `SELECT r.oid::regclass::text, c.attname::text, ` + aclColumns("r.relowner") + `
		FROM rel r JOIN pg_attribute c ON c.attrelid = r.oid CROSS JOIN LATERAL aclexplode(c.attacl) a
		WHERE c.attnum > 0 AND NOT c.attisdropped AND c.attacl IS NOT NULL`},
	{"comment", 0, `SELECT o.type, o.identity, d.description
		FROM (
			SELECT 'pg_namespace'::regclass AS classid, ns.oid AS objid FROM ns
			UNION ALL SELECT 'pg_class'::regclass, r.oid FROM rel r
			UNION ALL SELECT 'pg_class'::regclass, x.indexrelid FROM rel r JOIN pg_index x ON x.indrelid = r.oid
			UNION ALL SELECT 'pg_proc'::regclass, p.oid FROM fn p
			UNION ALL SELECT 'pg_type'::regclass, t.oid FROM typ t
			UNION ALL SELECT 'pg_constraint'::regclass, co.oid FROM rel r JOIN pg_constraint co ON co.conrelid = r.oid
			UNION ALL SELECT 'pg_constraint'::regclass, co.oid FROM typ t JOIN pg_constraint co ON co.contypid = t.oid
			UNION ALL SELECT 'pg_trigger'::regclass, t.oid FROM rel r JOIN pg_trigger t ON t.tgrelid = r.oid WHERE NOT t.tgisinternal
			UNION ALL SELECT 'pg_policy'::regclass, p.oid FROM rel r JOIN pg_policy p ON p.polrelid = r.oid
			UNION ALL SELECT 'pg_rewrite'::regclass, w.oid FROM rel r JOIN pg_rewrite w ON w.ev_class = r.oid
				WHERE NOT (w.rulename = '_RETURN' AND r.relkind IN ('v', 'm'))
			UNION ALL SELECT 'pg_statistic_ext'::regclass, s.oid FROM stx s
			UNION ALL SELECT 'pg_collation'::regclass, c.oid FROM coll c
			UNION ALL SELECT w.classid, w.objid FROM other w
			UNION ALL SELECT 'pg_extension'::regclass, x.oid FROM ext x
		) w
		JOIN pg_description d ON d.classoid = w.classid AND d.objoid = w.objid
		CROSS JOIN LATERAL pg_identify_object(d.classoid, d.objoid, d.objsubid) o`},
	{"default-acl", 0, `SELECT pg_get_userbyid(d.defaclrole)::text, quote_ident(ns.nspname), d.defaclobjtype::text, ` +
		aclColumns("d.defaclrole") + `
		FROM pg_default_acl d JOIN ns ON ns.oid = d.defaclnamespace CROSS JOIN LATERAL aclexplode(d.defaclacl) a`},
}
