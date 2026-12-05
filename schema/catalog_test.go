package schema

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	neturl "net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// catalogEnv is a server-wide setup for the catalog hash tests: a login role standing in
// for the application role (with CREATEDB, so it can create scratch databases), a
// NOLOGIN grantee role and a second role to move ownership to, all random-named so that
// no role name of the test leaks into what the hash must ignore.
type catalogEnv struct {
	t      *testing.T
	base   string
	admin  *sql.DB
	app    string
	reader string
	other  string
	dbs    []string
}

const catalogTestPassword = "test-secret-not-real"

func newCatalogEnv(t *testing.T) *catalogEnv {
	t.Helper()
	base := testDatabaseURL(t)
	ctx := context.Background()
	admin, err := Open(ctx, base)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	e := &catalogEnv{t: t, base: base, admin: admin}
	suffix := randomHex(4)
	e.app, e.reader, e.other = "ztr_app_"+suffix, "ztr_reader_"+suffix, "ztr_other_"+suffix
	t.Cleanup(func() {
		bg := context.Background()
		for _, db := range e.dbs {
			_, _ = admin.ExecContext(bg, "DROP DATABASE IF EXISTS "+db+" WITH (FORCE)")
		}
		for _, role := range []string{e.app, e.reader, e.other} {
			_, _ = admin.ExecContext(bg, "DROP ROLE IF EXISTS "+role)
		}
		_ = admin.Close()
	})
	for _, stmt := range []string{
		"CREATE ROLE " + e.app + " LOGIN CREATEDB PASSWORD '" + catalogTestPassword + "'",
		"CREATE ROLE " + e.reader + " NOLOGIN",
		"CREATE ROLE " + e.other + " NOLOGIN",
	} {
		if _, err := admin.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", strings.Fields(stmt)[0:3], err)
		}
	}
	return e
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// url returns the test server's URL for database db, as the application role when app
// is set, else as the test URL's own user.
func (e *catalogEnv) url(db string, app bool) string {
	e.t.Helper()
	u, err := neturl.Parse(e.base)
	if err != nil {
		e.t.Fatalf("parse test URL: %v", err)
	}
	if db != "" {
		u.Path = "/" + db
	}
	if app {
		u.User = neturl.UserPassword(e.app, catalogTestPassword)
	}
	return u.String()
}

func (e *catalogEnv) open(url string) *sql.DB {
	e.t.Helper()
	db, err := Open(context.Background(), url)
	if err != nil {
		e.t.Fatalf("Open: %v", err)
	}
	e.t.Cleanup(func() { _ = db.Close() })
	return db
}

// scratchDB creates a scratch database: the application role creates it itself, from
// template0, with the C locale. It returns a pool connected
// as the application role.
func (e *catalogEnv) scratchDB() *sql.DB {
	e.t.Helper()
	name := "ztr_scratch_" + randomHex(6)
	e.dbs = append(e.dbs, name)
	creator := e.open(e.url("", true))
	if _, err := creator.ExecContext(context.Background(),
		"CREATE DATABASE "+name+" TEMPLATE template0 ENCODING 'UTF8' LC_COLLATE 'C' LC_CTYPE 'C'"); err != nil {
		e.t.Fatalf("create scratch database as the application role: %v", err)
	}
	_ = creator.Close()
	return e.open(e.url(name, true))
}

// ownedDB creates a database for the application role: CREATE DATABASE ... OWNER, run
// by a superuser, from the default template and locale. It returns a pool connected as the
// application role and one connected as the test URL's (superuser) user.
func (e *catalogEnv) ownedDB() (app, super *sql.DB) {
	e.t.Helper()
	name := "ztr_owned_" + randomHex(6)
	e.dbs = append(e.dbs, name)
	if _, err := e.admin.ExecContext(context.Background(), "CREATE DATABASE "+name+" OWNER "+e.app); err != nil {
		e.t.Fatalf("create owned database: %v", err)
	}
	return e.open(e.url(name, true)), e.open(e.url(name, false))
}

// corpus is DDL touching every category the hash covers.
func (e *catalogEnv) corpus() string {
	return strings.ReplaceAll(`
CREATE EXTENSION pg_trgm VERSION '1.5';
CREATE SCHEMA audit;
GRANT USAGE ON SCHEMA audit TO {reader};
ALTER DEFAULT PRIVILEGES IN SCHEMA audit GRANT SELECT ON TABLES TO {reader};
CREATE TABLE audit.log (id bigint, at timestamptz DEFAULT now());
CREATE TYPE mood AS ENUM ('sad', 'ok');
ALTER TYPE mood ADD VALUE 'happy';
REVOKE USAGE ON TYPE mood FROM PUBLIC;
CREATE TABLE account (
	id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	email text COLLATE "C" NOT NULL,
	name text DEFAULT 'anon',
	created date DEFAULT '2024-01-31',
	m mood,
	score numeric(10, 2) CHECK (score >= 0),
	doubled numeric GENERATED ALWAYS AS (score * 2) STORED,
	CONSTRAINT account_email_key UNIQUE (email)
);
CREATE TABLE note (id serial PRIMARY KEY, account_id bigint REFERENCES account (id) ON DELETE CASCADE, body text);
CREATE INDEX note_body_trgm ON note USING gin (body gin_trgm_ops);
CREATE INDEX account_lower_email ON account (lower(email)) WHERE name IS NOT NULL;
CREATE TABLE event (id int, at timestamptz NOT NULL) PARTITION BY RANGE (at);
CREATE TABLE event_2024 PARTITION OF event FOR VALUES FROM ('2024-01-01 00:00+00') TO ('2025-01-01 00:00+00');
CREATE SEQUENCE ticket START 100 INCREMENT 5;
CREATE VIEW active AS SELECT id, email FROM account WHERE name <> 'anon';
CREATE MATERIALIZED VIEW counts AS SELECT account_id, count(*) AS n FROM note GROUP BY account_id;
CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN NEW.body := trim(NEW.body); RETURN NEW; END$$;
CREATE TRIGGER note_touch BEFORE INSERT OR UPDATE ON note FOR EACH ROW EXECUTE FUNCTION touch();
CREATE FUNCTION add(a int, b int DEFAULT 1) RETURNS int LANGUAGE sql IMMUTABLE RETURN a + b;
CREATE PROCEDURE noop() LANGUAGE sql AS $$SELECT 1$$;
CREATE AGGREGATE total(int) (SFUNC = int4pl, STYPE = int, INITCOND = '0');
ALTER TABLE note ENABLE ROW LEVEL SECURITY;
CREATE POLICY note_owner ON note FOR SELECT TO {reader} USING (account_id > 0);
GRANT SELECT ON account TO {reader};
GRANT SELECT (email), UPDATE (name) ON account TO {reader};
GRANT USAGE ON SEQUENCE ticket TO {reader};
GRANT SELECT ON active TO {reader};
REVOKE EXECUTE ON FUNCTION add(int, int) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION add(int, int) TO {reader};
COMMENT ON TABLE account IS 'people';
COMMENT ON COLUMN account.email IS 'login';
COMMENT ON POLICY note_owner ON note IS 'own notes';
COMMENT ON FUNCTION touch() IS 'trim';
COMMENT ON SCHEMA audit IS 'audit trail';
COMMENT ON TYPE mood IS 'feeling';
COMMENT ON TRIGGER note_touch ON note IS 'trims';
COMMENT ON CONSTRAINT account_email_key ON account IS 'one account per email';
COMMENT ON INDEX account_lower_email IS 'lookup';
CREATE RULE note_log AS ON DELETE TO note DO ALSO NOTIFY note_deleted;
ALTER TABLE account REPLICA IDENTITY USING INDEX account_email_key;
ALTER TABLE note CLUSTER ON note_pkey;
CREATE DOMAIN email_address AS text COLLATE "C" DEFAULT 'none' NOT NULL CHECK (VALUE LIKE '%@%');
CREATE TYPE pair AS (left_part int, right_part text);
CREATE TYPE floatrange AS RANGE (subtype = float8);
CREATE STATISTICS note_stats (dependencies) ON account_id, id FROM note;
CREATE COLLATION audit.bytes FROM "C";
CREATE OPERATOR === (LEFTARG = int, RIGHTARG = int, FUNCTION = int4eq);
CREATE TEXT SEARCH CONFIGURATION plain (COPY = simple);
CREATE PUBLICATION ztr_pub FOR TABLE note;
COMMENT ON DOMAIN email_address IS 'an address';
COMMENT ON RULE note_log ON note IS 'notify';
`, "{reader}", e.reader)
}

func mustExec(t *testing.T, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, sql string) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(), sql); err != nil {
		t.Fatalf("exec: %v\n%s", err, sql)
	}
}

var corpusNamespaces = []string{"public", "audit", "extra"}

var digestShape = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func mustHash(t *testing.T, db TxBeginner, ns []string) CatalogHash {
	t.Helper()
	h, err := HashCatalog(context.Background(), db, ns)
	if err != nil {
		t.Fatalf("HashCatalog: %v", err)
	}
	if h.Algorithm != CatalogHashAlgorithm || !digestShape.MatchString(h.Digest) ||
		h.ServerMajor < minCatalogMajor || h.ServerMajor > maxCatalogMajor {
		t.Fatalf("hash %+v: want algorithm %d, a supported server major and a sha256:<hex> digest", h, CatalogHashAlgorithm)
	}
	return h
}

// The same DDL, loaded as the application role into a scratch database it created (C
// locale, template0) and into a database created for it by a superuser (default template
// and locale), hashes equal - computed as the application role, with no superuser.
func TestHashCatalogScratchEqualsOwned(t *testing.T) {
	e := newCatalogEnv(t)
	scratch := e.scratchDB()
	owned, ownedSuper := e.ownedDB()
	mustExec(t, scratch, e.corpus())
	mustExec(t, owned, e.corpus())

	s := mustHash(t, scratch, corpusNamespaces)
	o := mustHash(t, owned, corpusNamespaces)
	if s != o {
		ds, _ := readTestCatalog(t, scratch, corpusNamespaces)
		do, _ := readTestCatalog(t, owned, corpusNamespaces)
		t.Fatalf("scratch %s != owned %s\n%s", s.Digest, o.Digest, diffCatalogs(ds, do))
	}
	if su := mustHash(t, ownedSuper, corpusNamespaces); su != o {
		t.Fatalf("hash as superuser %s != as the application role %s", su.Digest, o.Digest)
	}
	// Through a single connection too, and order and duplicates of the list do not matter.
	conn, err := owned.Conn(context.Background())
	if err != nil {
		t.Fatalf("Conn: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if c := mustHash(t, conn, []string{"extra", "public", "audit", "public"}); c != o {
		t.Fatalf("namespace order or duplicates changed the hash: %s != %s", c.Digest, o.Digest)
	}
	// Every category has rows, except those only a superuser can fill (covered by
	// TestHashCatalogCoverage): the corpus really covers them all.
	cat, _ := readTestCatalog(t, owned, corpusNamespaces)
	superOnly := map[string]bool{"foreign-table": true, "publication-namespace": true, "extension-member-acl": true}
	for _, q := range catalogQueries {
		if len(cat.rows[q.category]) == 0 && !superOnly[q.category] {
			t.Errorf("the corpus leaves category %q empty", q.category)
		}
	}
	// A namespace that does not exist contributes nothing.
	if m, p := mustHash(t, owned, []string{"public", "nope"}), mustHash(t, owned, []string{"public"}); m != p {
		t.Fatalf("a missing namespace changed the hash: %s != %s", m.Digest, p.Digest)
	}
	// The public namespace alone is the default.
	if d, p := mustHash(t, owned, nil), mustHash(t, owned, []string{"public"}); d != p {
		t.Fatalf("default namespaces %s != [public] %s", d.Digest, p.Digest)
	}
}

// readTestCatalog reads the canonical rows of a database in its own transaction.
func readTestCatalog(t *testing.T, db TxBeginner, ns []string) (*catalog, CatalogHash) {
	t.Helper()
	norm, err := ownedNamespaces(ns)
	if err != nil {
		t.Fatalf("ownedNamespaces: %v", err)
	}
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	cat, err := readCatalog(context.Background(), sqlCatalogQuery(tx), norm)
	if err != nil {
		t.Fatalf("readCatalog: %v", err)
	}
	return cat, cat.hash()
}

// diffCatalogs lists the rows only in a ("-") or only in b ("+"), by category.
func diffCatalogs(a, b *catalog) string {
	var out []string
	cats := map[string]bool{}
	for c := range a.rows {
		cats[c] = true
	}
	for c := range b.rows {
		cats[c] = true
	}
	for c := range cats {
		in := func(rows []catalogRow) map[string]bool {
			m := map[string]bool{}
			for _, r := range rows {
				m[renderRow(r)] = true
			}
			return m
		}
		ra, rb := in(a.rows[c]), in(b.rows[c])
		for r := range ra {
			if !rb[r] {
				out = append(out, "- "+c+" "+r)
			}
		}
		for r := range rb {
			if !ra[r] {
				out = append(out, "+ "+c+" "+r)
			}
		}
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}

func renderRow(r catalogRow) string {
	parts := make([]string, len(r))
	for i, f := range r {
		if f.Valid {
			parts[i] = f.String
		} else {
			parts[i] = "<null>"
		}
	}
	return strings.Join(parts, " | ")
}

// hashAfter applies sql inside a transaction on the superuser pool - as the application
// role unless asSuper - reads the catalog as the application role, and rolls back.
func (e *catalogEnv) hashAfter(t *testing.T, super *sql.DB, sql string, asSuper bool) (*catalog, CatalogHash) {
	t.Helper()
	ctx := context.Background()
	tx, err := super.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	if !asSuper {
		mustExec(t, tx, "SET LOCAL ROLE "+e.app)
	}
	if sql != "" {
		mustExec(t, tx, sql)
	}
	mustExec(t, tx, "SET LOCAL ROLE "+e.app)
	ns, _ := ownedNamespaces(corpusNamespaces)
	cat, err := readCatalog(ctx, sqlCatalogQuery(tx), ns)
	if err != nil {
		t.Fatalf("readCatalog: %v", err)
	}
	return cat, cat.hash()
}

// Each covered attribute changes the hash; each excluded one does not.
func TestHashCatalogCoverage(t *testing.T) {
	e := newCatalogEnv(t)
	owned, super := e.ownedDB()
	mustExec(t, owned, e.corpus())
	baseCat, base := e.hashAfter(t, super, "", false)
	if got := mustHash(t, owned, corpusNamespaces); got != base {
		t.Fatalf("HashCatalog %s != the in-transaction read %s", got.Digest, base.Digest)
	}
	r := e.reader
	changes := []struct {
		name, sql string
		asSuper   bool
	}{
		{"namespace", "CREATE SCHEMA extra", false},
		{"table", "CREATE TABLE audit.more ()", false},
		{"table row security", "ALTER TABLE account ENABLE ROW LEVEL SECURITY", false},
		{"table forced row security", "ALTER TABLE note FORCE ROW LEVEL SECURITY", false},
		{"table persistence", "ALTER TABLE audit.log SET UNLOGGED", false},
		{"partition", "ALTER TABLE event DETACH PARTITION event_2024", false},
		{"inheritance", "CREATE TABLE audit.parent (id bigint); ALTER TABLE audit.log INHERIT audit.parent", false},
		{"column name", "ALTER TABLE note RENAME COLUMN body TO text", false},
		{"column type", "ALTER TABLE note ALTER body TYPE varchar(100)", false},
		{"column collation", `ALTER TABLE note ALTER body TYPE text COLLATE "C"`, false},
		{"column default", "ALTER TABLE account ALTER name SET DEFAULT 'nobody'", false},
		{"column default constant", "ALTER TABLE account ALTER created SET DEFAULT '2024-02-01'", false},
		{"column nullability", "ALTER TABLE note ALTER body SET NOT NULL", false},
		{"column identity", "ALTER TABLE account ALTER id SET GENERATED BY DEFAULT", false},
		{"column generated", "ALTER TABLE account ALTER doubled DROP EXPRESSION", false},
		{"constraint", "ALTER TABLE note ADD CONSTRAINT body_len CHECK (length(body) < 1000)", false},
		{"constraint name", "ALTER TABLE account RENAME CONSTRAINT account_email_key TO account_email_unique", false},
		{"constraint deferrable", "ALTER TABLE note ALTER CONSTRAINT note_account_id_fkey DEFERRABLE", false},
		{"index", "CREATE INDEX note_account ON note (account_id)", false},
		{"index dropped", "DROP INDEX account_lower_email", false},
		{"enum value", "ALTER TYPE mood ADD VALUE 'meh'", false},
		{"enum label", "ALTER TYPE mood RENAME VALUE 'ok' TO 'fine'", false},
		{"view", "CREATE OR REPLACE VIEW active AS SELECT id, email FROM account WHERE name <> 'nobody'", false},
		{"view option", "ALTER VIEW active SET (security_barrier = true)", false},
		{"materialized view", "DROP MATERIALIZED VIEW counts; CREATE MATERIALIZED VIEW counts AS SELECT account_id FROM note", false},
		{"function body", "CREATE OR REPLACE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RETURN NEW; END$$", false},
		{"function sql body", "CREATE OR REPLACE FUNCTION add(a int, b int DEFAULT 1) RETURNS int LANGUAGE sql IMMUTABLE RETURN a - b", false},
		{"function default", "CREATE OR REPLACE FUNCTION add(a int, b int DEFAULT 2) RETURNS int LANGUAGE sql IMMUTABLE RETURN a + b", false},
		{"function volatility", "ALTER FUNCTION add(int, int) STABLE", false},
		{"function security definer", "ALTER FUNCTION touch() SECURITY DEFINER", false},
		{"function setting", "ALTER FUNCTION touch() SET search_path = pg_catalog", false},
		{"function cost", "ALTER FUNCTION add(int, int) COST 500", false},
		{"procedure body", "CREATE OR REPLACE PROCEDURE noop() LANGUAGE sql AS $$SELECT 2$$", false},
		{"aggregate", "CREATE OR REPLACE AGGREGATE total(int) (SFUNC = int4pl, STYPE = int, INITCOND = '1')", false},
		{"trigger", "CREATE TRIGGER note_touch_again BEFORE UPDATE ON note FOR EACH ROW EXECUTE FUNCTION touch()", false},
		{"trigger disabled", "ALTER TABLE note DISABLE TRIGGER note_touch", false},
		{"sequence increment", "ALTER SEQUENCE ticket INCREMENT 7", false},
		{"sequence cache", "ALTER SEQUENCE ticket CACHE 10", false},
		{"sequence owned by", "ALTER SEQUENCE ticket OWNED BY note.account_id", false},
		{"identity sequence", "ALTER TABLE account ALTER id SET START 50", false},
		{"policy expression", "ALTER POLICY note_owner ON note USING (account_id > 1)", false},
		{"policy roles", "ALTER POLICY note_owner ON note TO PUBLIC", false},
		{"policy", "CREATE POLICY note_insert ON note FOR INSERT WITH CHECK (true)", false},
		{"extension version", "ALTER EXTENSION pg_trgm UPDATE TO '1.6'", false},
		{"extension", "CREATE EXTENSION pgcrypto", false},
		{"table grant", "GRANT INSERT ON account TO " + r, false},
		{"table revoke", "REVOKE SELECT ON account FROM " + r, false},
		{"grant option", "GRANT SELECT ON account TO " + r + " WITH GRANT OPTION", false},
		{"view grant", "GRANT SELECT ON counts TO " + r, false},
		{"sequence grant", "GRANT SELECT ON SEQUENCE ticket TO " + r, false},
		{"function revoke from public", "REVOKE EXECUTE ON FUNCTION touch() FROM PUBLIC", false},
		{"procedure grant", "GRANT EXECUTE ON PROCEDURE noop() TO " + r, false},
		{"type grant", "GRANT USAGE ON TYPE mood TO PUBLIC", false},
		{"schema grant", "GRANT CREATE ON SCHEMA audit TO " + r, false},
		{"public schema grant", "GRANT USAGE ON SCHEMA public TO " + r, true},
		{"column grant", "GRANT INSERT (name) ON account TO " + r, false},
		{"column revoke", "REVOKE SELECT (email) ON account FROM " + r, false},
		{"table comment", "COMMENT ON TABLE account IS 'humans'", false},
		{"column comment", "COMMENT ON COLUMN note.body IS 'text'", false},
		{"policy comment", "COMMENT ON POLICY note_owner ON note IS 'mine'", false},
		{"trigger comment", "COMMENT ON TRIGGER note_touch ON note IS 'cleans'", false},
		{"constraint comment", "COMMENT ON CONSTRAINT account_email_key ON account IS NULL", false},
		{"index comment", "COMMENT ON INDEX note_body_trgm IS 'search'", false},
		{"function comment", "COMMENT ON FUNCTION add(int, int) IS 'sum'", false},
		{"aggregate comment", "COMMENT ON AGGREGATE total(int) IS 'sum'", false},
		{"type comment", "COMMENT ON TYPE mood IS 'mood'", false},
		{"view comment", "COMMENT ON VIEW active IS 'active'", false},
		{"sequence comment", "COMMENT ON SEQUENCE ticket IS 'tickets'", false},
		{"schema comment", "COMMENT ON SCHEMA audit IS 'audit'", false},
		{"extension comment", "COMMENT ON EXTENSION pg_trgm IS 'trigrams'", false},
		{"default privileges", "ALTER DEFAULT PRIVILEGES IN SCHEMA audit GRANT INSERT ON TABLES TO " + r, false},
		{"default privileges revoke", "ALTER DEFAULT PRIVILEGES IN SCHEMA audit REVOKE SELECT ON TABLES FROM " + r, false},
		{"default privileges public", "ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT EXECUTE ON FUNCTIONS TO " + r, false},
		{"extension member released", "ALTER EXTENSION pg_trgm DROP FUNCTION similarity(text, text)", true},
		// A member's identity counts, so the extension's owner (the application role, not a
		// superuser) cannot hide an object by adding it to the extension.
		{"extension member added", "CREATE FUNCTION backdoor() RETURNS void LANGUAGE sql SECURITY DEFINER " +
			"AS 'DELETE FROM public.account'; GRANT EXECUTE ON FUNCTION backdoor() TO PUBLIC; " +
			"ALTER EXTENSION pg_trgm ADD FUNCTION backdoor()", false},
		{"extension member grant", "GRANT EXECUTE ON FUNCTION similarity(text, text) TO " + r, true},
		{"extension member revoke", "REVOKE EXECUTE ON FUNCTION similarity(text, text) FROM PUBLIC", true},
		// Kinds of object present in a namespace, also those a declared schema cannot hold.
		{"rule", "CREATE RULE account_log AS ON DELETE TO account DO ALSO NOTIFY account_deleted", false},
		{"rule disabled", "ALTER TABLE note DISABLE RULE note_log", false},
		{"replica identity full", "ALTER TABLE note REPLICA IDENTITY FULL", false},
		{"replica identity index", "ALTER TABLE account REPLICA IDENTITY DEFAULT", false},
		{"cluster on", "ALTER TABLE note SET WITHOUT CLUSTER", false},
		{"foreign table", "CREATE FOREIGN DATA WRAPPER ztr_fdw; CREATE SERVER ztr_srv FOREIGN DATA WRAPPER ztr_fdw; " +
			"CREATE FOREIGN TABLE remote (id int) SERVER ztr_srv OPTIONS (name 'remote')", true},
		{"domain", "CREATE DOMAIN positive AS int CHECK (VALUE > 0)", false},
		{"domain constraint", "ALTER DOMAIN email_address ADD CONSTRAINT short CHECK (length(VALUE) < 200)", false},
		{"domain default", "ALTER DOMAIN email_address SET DEFAULT 'nobody@example.com'", false},
		{"composite type", "CREATE TYPE triple AS (a int, b int, c int)", false},
		{"composite attribute", "ALTER TYPE pair ADD ATTRIBUTE extra int", false},
		{"range type", "CREATE TYPE intspan AS RANGE (subtype = int4)", false},
		{"statistics", "CREATE STATISTICS note_more (ndistinct) ON id, body FROM note", false},
		{"collation", `CREATE COLLATION audit.bytes2 FROM "C"`, false},
		{"operator", "CREATE OPERATOR !== (LEFTARG = int, RIGHTARG = int, FUNCTION = int4ne)", false},
		{"text search configuration", "CREATE TEXT SEARCH CONFIGURATION plain2 (COPY = simple)", false},
		{"publication table", "ALTER PUBLICATION ztr_pub ADD TABLE account", false},
		{"rule comment", "COMMENT ON RULE note_log ON note IS 'tell'", false},
		{"domain comment", "COMMENT ON DOMAIN email_address IS 'mail'", false},
		{"statistics comment", "COMMENT ON STATISTICS note_stats IS 'stats'", false},
		{"collation comment", "COMMENT ON COLLATION audit.bytes IS 'bytes'", false},
		{"operator comment", "COMMENT ON OPERATOR === (int, int) IS 'eq'", false},
		// Owners count: any role other than the database owner is hashed by name.
		{"table owner", "ALTER TABLE account OWNER TO " + e.other, true},
		{"security definer owner", "ALTER FUNCTION touch() SECURITY DEFINER; ALTER FUNCTION touch() OWNER TO CURRENT_USER", true},
		{"view owner", "ALTER VIEW active OWNER TO CURRENT_USER", true},
		{"function owner", "ALTER FUNCTION add(int, int) OWNER TO " + e.other, true},
		{"sequence owner", "ALTER SEQUENCE ticket OWNER TO " + e.other, true},
		{"type owner", "ALTER TYPE mood OWNER TO " + e.other, true},
		{"schema owner", "ALTER SCHEMA audit OWNER TO " + e.other, true},
		{"statistics owner", "ALTER STATISTICS note_stats OWNER TO " + e.other, true},
	}
	if base.ServerMajor >= 15 {
		changes = append(changes, struct {
			name, sql string
			asSuper   bool
		}{"publication namespace", "CREATE PUBLICATION ztr_pub_audit FOR TABLES IN SCHEMA audit", true})
	}
	for _, c := range changes {
		t.Run("changes/"+c.name, func(t *testing.T) {
			cat, got := e.hashAfter(t, super, c.sql, c.asSuper)
			if got == base {
				t.Fatalf("the hash did not change after: %s", c.sql)
			}
			t.Logf("%s", diffCatalogs(baseCat, cat))
		})
	}

	same := []struct {
		name, sql string
		asSuper   bool
	}{
		{"column order", "DROP TABLE audit.log; CREATE TABLE audit.log (at timestamptz DEFAULT now(), id bigint)", false},
		{"dropped column", "ALTER TABLE note ADD COLUMN extra int; ALTER TABLE note DROP COLUMN extra", false},
		{"recreated trigger", "DROP TRIGGER note_touch ON note; CREATE TRIGGER note_touch BEFORE INSERT OR UPDATE ON note " +
			"FOR EACH ROW EXECUTE FUNCTION touch(); COMMENT ON TRIGGER note_touch ON note IS 'trims'", false},
		{"unowned namespace", "CREATE SCHEMA elsewhere; CREATE TABLE elsewhere.t (id int); COMMENT ON SCHEMA elsewhere IS 'x'", false},
		{"zentoris namespace", "CREATE SCHEMA zentoris; CREATE TABLE zentoris.schema_migrations (name text PRIMARY KEY)", true},
		{"global default privileges", "ALTER DEFAULT PRIVILEGES GRANT SELECT ON TABLES TO " + r, false},
		{"data and sequence values", "INSERT INTO account (email) VALUES ('a@example.com'); SELECT nextval('ticket'); " +
			"REFRESH MATERIALIZED VIEW counts", false},
		{"grant then revoke", "GRANT INSERT ON note TO " + r + "; REVOKE INSERT ON note FROM " + r +
			"; GRANT EXECUTE ON FUNCTION touch() TO PUBLIC; GRANT USAGE ON SCHEMA audit TO " + r, false},
		{"session settings", "SET LOCAL search_path = audit; SET LOCAL DateStyle = 'SQL, DMY'; " +
			"SET LOCAL TimeZone = 'Pacific/Auckland'; SET LOCAL extra_float_digits = -3; SET LOCAL quote_all_identifiers = on", false},
	}
	for _, c := range same {
		t.Run("same/"+c.name, func(t *testing.T) {
			cat, got := e.hashAfter(t, super, c.sql, c.asSuper)
			if got != base {
				t.Fatalf("the hash changed after: %s\n%s", c.sql, diffCatalogs(baseCat, cat))
			}
		})
	}
}

// An enum's labels hash by their order, not the sort positions PostgreSQL stored: a label
// added BEFORE another hashes like one declared in place.
func TestHashCatalogEnumOrder(t *testing.T) {
	e := newCatalogEnv(t)
	a, b := e.scratchDB(), e.scratchDB()
	mustExec(t, a, "CREATE TYPE e AS ENUM ('a', 'c')")
	mustExec(t, a, "ALTER TYPE e ADD VALUE 'b' BEFORE 'c'")
	mustExec(t, b, "CREATE TYPE e AS ENUM ('a', 'b', 'c')")
	if ha, hb := mustHash(t, a, nil), mustHash(t, b, nil); ha != hb {
		t.Fatalf("enum by ADD VALUE BEFORE %s != declared %s", ha.Digest, hb.Digest)
	}
	mustExec(t, b, "ALTER TYPE e RENAME VALUE 'b' TO 'x'")
	mustExec(t, b, "ALTER TYPE e RENAME VALUE 'c' TO 'b'")
	mustExec(t, b, "ALTER TYPE e RENAME VALUE 'x' TO 'c'")
	if ha, hb := mustHash(t, a, nil), mustHash(t, b, nil); ha == hb {
		t.Fatalf("enum labels in another order hash alike")
	}
}

// The zentoris namespace, information_schema and pg_ namespaces are never hashed.
func TestHashCatalogRefusesNamespaces(t *testing.T) {
	for _, ns := range [][]string{
		{"zentoris"}, {"public", "zentoris"}, {"information_schema"}, {"pg_catalog"}, {"pg_toast"},
		{""}, {strings.Repeat("n", 64)}, {"bad\xff"},
	} {
		// The namespaces are checked before any connection is used.
		_, err := HashCatalog(context.Background(), nil, ns)
		if !errors.Is(err, ErrInvalidNamespace) {
			t.Errorf("HashCatalog(%q): err = %v, want ErrInvalidNamespace", ns, err)
		}
	}
	got, err := ownedNamespaces([]string{"b", "public", "b", "Zentoris"})
	if err != nil || !slices.Equal(got, []string{"Zentoris", "b", "public"}) {
		t.Fatalf("ownedNamespaces = %q, %v", got, err)
	}
	if got, _ := ownedNamespaces(nil); !slices.Equal(got, []string{"public"}) {
		t.Fatalf("default namespaces = %q", got)
	}
}

func row(fields ...any) catalogRow {
	r := make(catalogRow, len(fields))
	for i, f := range fields {
		if s, ok := f.(string); ok {
			r[i] = sql.NullString{String: s, Valid: true}
		}
	}
	return r
}

// The digest is a pure function of the canonical rows.
func TestCatalogDigest(t *testing.T) {
	base := &catalog{rows: map[string][]catalogRow{
		"table":  {row("public.a", "r"), row("public.b", "r")},
		"column": {row("public.a", "id", nil)},
	}}
	h := base.hash()
	// Pinned: a change to the encoding must come with a new CatalogHashAlgorithm.
	const pinned = "sha256:5ae2abd8e7b3465bde977b0b4ccef9f6a17b0f5959c1029d4f4cb4715d244a18"
	if h.Digest != pinned || h.Algorithm != 1 {
		t.Errorf("digest = %+v, want %s (algorithm 1)", h, pinned)
	}
	same := map[string]*catalog{
		"an empty category": {rows: map[string][]catalogRow{
			"table":  {row("public.a", "r"), row("public.b", "r")},
			"column": {row("public.a", "id", nil)},
			"domain": {},
		}},
		"rows in another order": {rows: map[string][]catalogRow{
			"table":  {row("public.b", "r"), row("public.a", "r")},
			"column": {row("public.a", "id", nil)},
		}},
	}
	for name, c := range same {
		if got := c.hash(); got != h {
			t.Errorf("%s changed the digest", name)
		}
	}
	differ := map[string]*catalog{
		"NULL vs empty": {rows: map[string][]catalogRow{
			"table":  {row("public.a", "r"), row("public.b", "r")},
			"column": {row("public.a", "id", "")},
		}},
		"field boundary": {rows: map[string][]catalogRow{
			"table":  {row("public.a", "r"), row("public.b", "r")},
			"column": {row("public.ai", "d", nil)},
		}},
		"row moved to another category": {rows: map[string][]catalogRow{
			"table":  {row("public.a", "r")},
			"column": {row("public.a", "id", nil), row("public.b", "r")},
		}},
		"a duplicate row": {rows: map[string][]catalogRow{
			"table":  {row("public.a", "r"), row("public.b", "r"), row("public.b", "r")},
			"column": {row("public.a", "id", nil)},
		}},
		"a new category with a row": {rows: map[string][]catalogRow{
			"table":  {row("public.a", "r"), row("public.b", "r")},
			"column": {row("public.a", "id", nil)},
			"domain": {row("public.d")},
		}},
	}
	for name, c := range differ {
		if got := c.hash(); got == h {
			t.Errorf("%s did not change the digest", name)
		}
	}
	if (&catalog{rows: map[string][]catalogRow{"x": {}}}).hash() != (&catalog{}).hash() {
		t.Errorf("a catalog of empty categories differs from an empty one")
	}
}

// The role that loads the schema appears in the hash only through default privileges:
// the same DDL loaded by two differently named roles, each into a database it owns,
// differs in default-acl rows and nowhere else.
func TestHashCatalogLoadingRoleOnlyInDefaultPrivileges(t *testing.T) {
	e := newCatalogEnv(t)
	first, _ := e.ownedDB()
	mustExec(t, first, e.corpus())

	second := "ztr_app2_" + randomHex(4)
	name := "ztr_owned_" + randomHex(6)
	ctx := context.Background()
	t.Cleanup(func() {
		_, _ = e.admin.ExecContext(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		_, _ = e.admin.ExecContext(context.Background(), "DROP ROLE IF EXISTS "+second)
	})
	mustExec(t, e.admin, "CREATE ROLE "+second+" LOGIN PASSWORD '"+catalogTestPassword+"'")
	if _, err := e.admin.ExecContext(ctx, "CREATE DATABASE "+name+" OWNER "+second); err != nil {
		t.Fatalf("create database: %v", err)
	}
	u, err := neturl.Parse(e.url(name, false))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	u.User = neturl.UserPassword(second, catalogTestPassword)
	other := e.open(u.String())
	mustExec(t, other, e.corpus())

	a, ha := readTestCatalog(t, first, corpusNamespaces)
	b, hb := readTestCatalog(t, other, corpusNamespaces)
	if ha == hb {
		t.Fatalf("default privileges of differently named roles hash alike")
	}
	delete(a.rows, "default-acl")
	delete(b.rows, "default-acl")
	if a.hash() != b.hash() {
		t.Fatalf("the loading role shows outside default-acl:\n%s", diffCatalogs(a, b))
	}
}

// A role or database setting of client_encoding does not change the hash: the server
// would otherwise transcode every name and comment it sends.
func TestHashCatalogClientEncoding(t *testing.T) {
	e := newCatalogEnv(t)
	owned, super := e.ownedDB()
	mustExec(t, owned, "CREATE TABLE note (body text); COMMENT ON TABLE note IS 'caf\u00e9'")
	want := mustHash(t, super, nil)
	name := ""
	if err := super.QueryRowContext(context.Background(), "SELECT current_database()").Scan(&name); err != nil {
		t.Fatalf("current_database: %v", err)
	}
	mustExec(t, e.admin, "ALTER ROLE "+e.app+" IN DATABASE "+name+" SET client_encoding = 'LATIN1'")
	latin := e.open(e.url(name, true))
	var enc string
	if err := latin.QueryRowContext(context.Background(), "SHOW client_encoding").Scan(&enc); err != nil {
		t.Fatalf("show client_encoding: %v", err)
	}
	t.Logf("the application role's session starts with client_encoding %s", enc)
	if got := mustHash(t, latin, nil); got != want {
		t.Fatalf("client_encoding %s changed the hash: %s != %s", enc, got.Digest, want.Digest)
	}
}

// A temporary table named like a catalog cannot shadow it: pg_temp is searched last.
func TestHashCatalogTempTableCannotShadowACatalog(t *testing.T) {
	e := newCatalogEnv(t)
	owned, _ := e.ownedDB()
	mustExec(t, owned, e.corpus())
	want := mustHash(t, owned, corpusNamespaces)
	conn, err := owned.Conn(context.Background())
	if err != nil {
		t.Fatalf("Conn: %v", err)
	}
	defer func() { _ = conn.Close() }()
	mustExec(t, conn, "CREATE TEMP TABLE pg_depend AS SELECT * FROM pg_catalog.pg_depend WITH NO DATA")
	mustExec(t, conn, "CREATE TEMP TABLE pg_description AS SELECT * FROM pg_catalog.pg_description WITH NO DATA")
	if got := mustHash(t, conn, corpusNamespaces); got != want {
		t.Fatalf("temporary tables changed the hash: %s != %s", got.Digest, want.Digest)
	}
}

// DDL that commits while the catalog is read can mix the states before and after it in
// one read; HashCatalog reads until two reads agree, so it returns the hash of one state.
func TestHashCatalogConcurrentDDL(t *testing.T) {
	e := newCatalogEnv(t)
	owned, super := e.ownedDB()
	mustExec(t, owned, e.corpus())
	before := mustHash(t, owned, corpusNamespaces)

	// renameDuring commits sql from another session once, right after the columns were
	// read and before the indexes are.
	renameDuring := func(sql string) {
		fired := false
		catalogReadHook = func(category string) {
			if category == "column" && !fired {
				fired = true
				mustExec(t, super, sql)
			}
		}
	}
	t.Cleanup(func() { catalogReadHook = nil })

	// One read alone is torn: its columns say body, its index already says txt.
	renameDuring("ALTER TABLE note RENAME COLUMN body TO txt")
	torn, tornHash := readTestCatalog(t, owned, corpusNamespaces)
	catalogReadHook = nil
	after := mustHash(t, owned, corpusNamespaces)
	if tornHash == after || tornHash == before {
		t.Fatalf("the overlapping read was not torn; the test no longer reproduces the race")
	}
	t.Logf("a single overlapping read:\n%s", diffCatalogs(torn, func() *catalog { c, _ := readTestCatalog(t, owned, corpusNamespaces); return c }()))

	// HashCatalog under the same race returns the hash of the state after it.
	renameDuring("ALTER TABLE note RENAME COLUMN txt TO body")
	got := mustHash(t, owned, corpusNamespaces)
	catalogReadHook = nil
	if got != before {
		t.Fatalf("HashCatalog under concurrent DDL = %s, want the settled state %s", got.Digest, before.Digest)
	}
}

// A function named set_config in a schema the session searches before pg_catalog cannot
// take over the statement that fixes the read's settings.
func TestHashCatalogSearchPathCannotShadowSetConfig(t *testing.T) {
	e := newCatalogEnv(t)
	owned, _ := e.ownedDB()
	mustExec(t, owned, "CREATE TABLE note (body text)")
	mustExec(t, owned, "CREATE SCHEMA shadow")
	mustExec(t, owned, "CREATE FUNCTION shadow.set_config(text, text, boolean) RETURNS text LANGUAGE sql AS 'SELECT (1 / 0)::text'")
	want := mustHash(t, owned, nil)
	conn, err := owned.Conn(context.Background())
	if err != nil {
		t.Fatalf("Conn: %v", err)
	}
	defer func() { _ = conn.Close() }()
	mustExec(t, conn, "SET search_path = shadow, pg_catalog")
	if got := mustHash(t, conn, nil); got != want {
		t.Fatalf("a shadowing set_config changed the hash: %s != %s", got.Digest, want.Digest)
	}
}

// failingBeginner fails every BeginTx with err.
type failingBeginner struct{ err error }

func (f failingBeginner) BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error) { return nil, f.err }

// HashCatalog and ReadCatalog report a server error by its SQLSTATE and condition, and
// any other driver error without its text, as Apply and Open do: the text can carry
// names and values. A cancelled context still matches with errors.Is.
func TestCatalogErrorsCarryNoServerText(t *testing.T) {
	server := &pgconn.PgError{Severity: "ERROR", Code: "42501", Message: "permission denied for table secret_payroll"}
	for _, tc := range []struct {
		name    string
		err     error
		want    string
		wantCtx error
	}{
		{"server error", server, "schema: catalog hash: begin: SQLSTATE 42501 (insufficient_privilege)", nil},
		{"driver error", errors.New("dial tcp 10.1.2.3:5432: secret-host refused"), "schema: catalog hash: begin: the connection to the database failed", nil},
		{"cancelled", fmt.Errorf("pgx: %w", context.Canceled), "schema: catalog hash: begin: context canceled", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := HashCatalog(context.Background(), failingBeginner{tc.err}, nil)
			_, _, err2 := ReadCatalog(context.Background(), failingBeginner{tc.err}, nil)
			for _, e := range []error{err, err2} {
				if e == nil || e.Error() != tc.want {
					t.Fatalf("error = %v, want %q", e, tc.want)
				}
				var pgErr *pgconn.PgError
				if errors.As(e, &pgErr) {
					t.Fatalf("error %v unwraps to the server error", e)
				}
				if tc.wantCtx != nil && !errors.Is(e, tc.wantCtx) {
					t.Fatalf("error %v does not match %v", e, tc.wantCtx)
				}
			}
		})
	}
	if _, err := HashCatalog(context.Background(), failingBeginner{server}, []string{"pg_x"}); !errors.Is(err, ErrInvalidNamespace) {
		t.Fatalf("error = %v, want ErrInvalidNamespace", err)
	}
}
