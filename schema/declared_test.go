package schema

import (
	"strings"
	"testing"
)

func TestParseDeclaredAdmitsObjectDDLInTheOwnedNamespaces(t *testing.T) {
	scope := newDeclaredScope([]string{"public", "app"})
	for _, sql := range []string{
		"CREATE TABLE public.orders (id bigint PRIMARY KEY, note text)",
		"CREATE TABLE IF NOT EXISTS orders (id int GENERATED ALWAYS AS IDENTITY)",
		"CREATE UNLOGGED TABLE app.queue (id int) PARTITION BY RANGE (id)",
		"CREATE TABLE app.queue_1 PARTITION OF app.queue FOR VALUES FROM (1) TO (10)",
		"CREATE SCHEMA app",
		"CREATE SCHEMA IF NOT EXISTS app AUTHORIZATION CURRENT_USER",
		"CREATE EXTENSION IF NOT EXISTS pgcrypto",
		"CREATE EXTENSION citext WITH SCHEMA app",
		`CREATE EXTENSION IF NOT EXISTS "uuid-ossp" SCHEMA public`,
		"CREATE EXTENSION IF NOT EXISTS vector",
		"CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS orders_note ON ONLY public.orders (note)",
		"CREATE INDEX ON app.queue (id)",
		"CREATE OR REPLACE VIEW app.v AS SELECT 1 AS one",
		"CREATE MATERIALIZED VIEW app.m AS SELECT 1 AS one WITH NO DATA",
		"CREATE SEQUENCE app.s",
		"CREATE TYPE app.mood AS ENUM ('ok', 'sad')",
		"CREATE DOMAIN app.posint AS int CHECK (VALUE > 0)",
		"CREATE OR REPLACE FUNCTION app.f(a int) RETURNS int LANGUAGE sql AS $$ SELECT a $$",
		"CREATE PROCEDURE app.p() LANGUAGE sql AS $$ SELECT 1 $$",
		"CREATE AGGREGATE app.agg (int) (SFUNC = int4pl, STYPE = int)",
		"CREATE COLLATION app.c (provider = libc, locale = 'C')",
		"CREATE TEXT SEARCH CONFIGURATION app.ts (COPY = simple)",
		"CREATE STATISTICS app.st ON id, note FROM public.orders",
		"CREATE TRIGGER t BEFORE UPDATE OF note ON public.orders FOR EACH ROW EXECUTE FUNCTION app.f()",
		"CREATE CONSTRAINT TRIGGER t AFTER INSERT ON app.queue FOR EACH ROW EXECUTE FUNCTION app.f()",
		"CREATE POLICY p ON app.queue USING (true)",
		"CREATE RULE r AS ON INSERT TO app.queue DO INSTEAD NOTHING",
		"ALTER TABLE public.orders ADD CONSTRAINT orders_note_check CHECK (note <> '')",
		"ALTER TABLE ONLY app.queue ENABLE ROW LEVEL SECURITY",
		"ALTER TABLE app.queue OWNER TO CURRENT_USER",
		"ALTER TABLE app.queue SET SCHEMA public",
		"ALTER MATERIALIZED VIEW app.m OWNER TO CURRENT_USER",
		"ALTER FUNCTION app.f(int) SET search_path = app",
		"ALTER SEQUENCE app.s OWNED BY public.orders.id",
		"ALTER SCHEMA app OWNER TO CURRENT_USER",
		"ALTER DEFAULT PRIVILEGES IN SCHEMA app, public GRANT SELECT ON TABLES TO PUBLIC",
		"ALTER TRIGGER t ON public.orders RENAME TO t2",
		"COMMENT ON TABLE public.orders IS 'x'",
		"COMMENT ON COLUMN orders.note IS 'x'",
		"COMMENT ON COLUMN app.queue.id IS 'x'",
		"COMMENT ON SCHEMA app IS 'x'",
		"COMMENT ON CONSTRAINT orders_note_check ON public.orders IS 'x'",
		"COMMENT ON CONSTRAINT posint_check ON DOMAIN app.posint IS 'x'",
		"COMMENT ON MATERIALIZED VIEW app.m IS 'x'",
		"COMMENT ON EXTENSION pgcrypto IS 'x'",
		"GRANT SELECT, UPDATE (note) ON public.orders TO PUBLIC",
		"GRANT ALL ON TABLE app.queue, public.orders TO PUBLIC WITH GRANT OPTION",
		"REVOKE EXECUTE ON FUNCTION app.f(int) FROM PUBLIC",
		"GRANT USAGE ON SCHEMA app TO PUBLIC",
		"GRANT SELECT ON ALL TABLES IN SCHEMA app TO PUBLIC",
	} {
		if _, msg := parseDeclared([]string{sql}, scope); msg != "" {
			t.Errorf("%s: refused: %s", sql, msg)
		}
	}
}

func TestParseDeclaredRefusesWhatReachesBeyondTheOwnedNamespaces(t *testing.T) {
	scope := newDeclaredScope([]string{"public", "app"})
	for _, c := range []struct{ sql, want string }{
		{"DROP DATABASE live WITH (FORCE)", "DROP DATABASE deletes"},
		{"ALTER DATABASE live SET search_path = elsewhere", "ALTER DATABASE does not alter"},
		{"ALTER DATABASE live OWNER TO someone", "ALTER DATABASE does not alter"},
		{"CREATE DATABASE other", "CREATE DATABASE does not create"},
		{"CREATE ROLE intruder SUPERUSER", "CREATE ROLE does not create"},
		{"CREATE USER intruder", "CREATE USER does not create"},
		{"ALTER ROLE CURRENT_USER SET search_path = x", "ALTER ROLE"},
		{"ALTER GROUP g ADD USER u", "ALTER GROUP"},
		{"GRANT pg_read_server_files TO CURRENT_USER", "GRANT of a role"},
		{"REVOKE intruders FROM CURRENT_USER", "REVOKE of a role"},
		{"CREATE TABLESPACE t LOCATION '/tmp'", "tablespace"},
		{"CREATE TABLE public.t (id int) TABLESPACE t", "tablespace"},
		{"ALTER SYSTEM SET work_mem = '1GB'", "ALTER SYSTEM"},
		{"COPY public.orders FROM PROGRAM 'true'", "COPY is not object DDL"},
		{"DO $$ BEGIN PERFORM pg_catalog.set_config('search_path', 'x', false); END $$", "DO"},
		{"CALL app.p()", "CALL is not object DDL"},
		{"LOAD 'plugin'", "LOAD is not object DDL"},
		{"SELECT pg_catalog.set_config('search_path', 'x', false)", "set_config"},
		{"SELECT 1", "SELECT is not object DDL"},
		{"INSERT INTO public.orders VALUES (1)", "INSERT is not object DDL"},
		{"CREATE TABLE public.copy AS SELECT * FROM public.orders", "CREATE TABLE ... AS runs a query"},
		{"CREATE TEMP TABLE t (id int)", "temporary"},
		{"CREATE TABLE elsewhere.t (id int)", "table elsewhere.t is not in an owned namespace"},
		{"CREATE TABLE otherdb.public.t (id int)", "otherdb.public.t is not in an owned namespace"},
		{"CREATE INDEX i ON elsewhere.t (id)", "table elsewhere.t"},
		{"CREATE SCHEMA elsewhere", "schema elsewhere"},
		{"CREATE SCHEMA AUTHORIZATION someone", "schema authorization"},
		{"CREATE SCHEMA app CREATE TABLE t (id int)", "may not create objects itself"},
		{"CREATE EXTENSION pgcrypto SCHEMA elsewhere", "schema elsewhere"},
		{"CREATE EVENT TRIGGER e ON ddl_command_start EXECUTE FUNCTION app.f()", "CREATE EVENT does not"},
		{"CREATE TRIGGER t BEFORE INSERT ON elsewhere.t FOR EACH ROW EXECUTE FUNCTION app.f()", "table elsewhere.t"},
		{"CREATE SERVER s FOREIGN DATA WRAPPER w", "CREATE SERVER"},
		{"CREATE PUBLICATION p FOR ALL TABLES", "CREATE PUBLICATION"},
		{"ALTER TABLE app.queue SET SCHEMA elsewhere", "schema elsewhere"},
		{"ALTER TABLE elsewhere.t ADD COLUMN c int", "table elsewhere.t"},
		{"ALTER SCHEMA app RENAME TO elsewhere", "schema elsewhere"},
		{"ALTER DEFAULT PRIVILEGES GRANT SELECT ON TABLES TO PUBLIC", "IN SCHEMA"},
		{"ALTER EXTENSION pgcrypto UPDATE", "ALTER EXTENSION"},
		{"ALTER TABLE public.orders DROP COLUMN note", "DROP COLUMN deletes"},
		{"COMMENT ON DATABASE live IS 'x'", "COMMENT ON DATABASE"},
		{"COMMENT ON ROLE CURRENT_USER IS 'x'", "COMMENT ON ROLE"},
		{"COMMENT ON COLUMN elsewhere.t.c IS 'x'", "column elsewhere.t.c"},
		{"GRANT CONNECT ON DATABASE live TO PUBLIC", "GRANT ON DATABASE"},
		{"GRANT SET ON PARAMETER work_mem TO PUBLIC", "GRANT ON PARAMETER"},
		{"GRANT SELECT ON elsewhere.t TO PUBLIC", "table elsewhere.t"},
		{"GRANT SELECT ON ALL TABLES IN SCHEMA elsewhere TO PUBLIC", "schema elsewhere"},
		{"SECURITY LABEL ON TABLE public.orders IS 'x'", "SECURITY is not object DDL"},
		{"VACUUM public.orders", "VACUUM"},
		{"BEGIN", "transaction"},
		{"CREATE EXTENSION dblink", "CREATE EXTENSION dblink is not one"},
		{"CREATE EXTENSION IF NOT EXISTS postgres_fdw SCHEMA app", "CREATE EXTENSION postgres_fdw is not one"},
		{"CREATE EXTENSION file_fdw", "CREATE EXTENSION file_fdw is not one"},
		{"CREATE EXTENSION adminpack", "CREATE EXTENSION adminpack is not one"},
		{"CREATE EXTENSION plpython3u", "CREATE EXTENSION plpython3u is not one"},
		{"CREATE EXTENSION tcn", "CREATE EXTENSION tcn is not one"},
		{`CREATE EXTENSION "PGCRYPTO"`, "CREATE EXTENSION PGCRYPTO is not one"},
		{"ALTER TABLE app.queue DETACH PARTITION app.queue_1 CONCURRENTLY", "cannot run in a transaction"},
		{"SET search_path = x", "SET"},
	} {
		_, msg := parseDeclared([]string{c.sql}, scope)
		if !strings.Contains(msg, c.want) {
			t.Errorf("%s: refusal %q, want it to contain %q", c.sql, msg, c.want)
		}
	}
	// Without public owned, an unqualified name is outside the owned namespaces.
	if _, msg := parseDeclared([]string{"CREATE TABLE t (id int)"}, newDeclaredScope([]string{"app"})); !strings.Contains(msg, "table t is not in an owned namespace") {
		t.Errorf("unqualified name with public not owned: %q", msg)
	}
}

func TestParseDeclaredReplaysEachStatementInOneTransaction(t *testing.T) {
	scope := newDeclaredScope([]string{"public"})
	got, msg := parseDeclared([]string{
		"CREATE UNIQUE INDEX /* c */ CONCURRENTLY IF NOT EXISTS orders_note ON public.orders (note)",
		"ALTER TYPE public.mood ADD VALUE 'meh'",
	}, scope)
	if msg != "" {
		t.Fatal(msg)
	}
	if want := "CREATE UNIQUE INDEX /* c */  IF NOT EXISTS orders_note ON public.orders (note)"; got[0].SQL != want {
		t.Errorf("index: %q, want %q", got[0].SQL, want)
	}
	if want := "ALTER TYPE public.mood ADD VALUE 'meh'"; got[1].SQL != want {
		t.Errorf("enum label: %q, want %q", got[1].SQL, want)
	}
}

func TestParseDeclaredReplaysAMaterializedViewWithNoData(t *testing.T) {
	scope := newDeclaredScope([]string{"public"})
	for in, want := range map[string]string{
		"CREATE MATERIALIZED VIEW public.m AS SELECT 1 AS one":                               "CREATE MATERIALIZED VIEW public.m AS SELECT 1 AS one WITH NO DATA",
		"CREATE MATERIALIZED VIEW public.m AS SELECT 1 AS one WITH DATA":                     "CREATE MATERIALIZED VIEW public.m AS SELECT 1 AS one WITH NO DATA",
		"CREATE MATERIALIZED VIEW public.m AS SELECT 1 AS one with /* c */ data":             "CREATE MATERIALIZED VIEW public.m AS SELECT 1 AS one with /* c */ NO data",
		"CREATE MATERIALIZED VIEW public.m AS SELECT 1 AS one WITH NO DATA":                  "CREATE MATERIALIZED VIEW public.m AS SELECT 1 AS one WITH NO DATA",
		"CREATE MATERIALIZED VIEW IF NOT EXISTS public.m WITH (fillfactor = 70) AS SELECT 1": "CREATE MATERIALIZED VIEW IF NOT EXISTS public.m WITH (fillfactor = 70) AS SELECT 1 WITH NO DATA",
		"CREATE MATERIALIZED VIEW public.m AS WITH x AS (SELECT 1 AS one) SELECT one FROM x": "CREATE MATERIALIZED VIEW public.m AS WITH x AS (SELECT 1 AS one) SELECT one FROM x WITH NO DATA",
	} {
		got, msg := parseDeclared([]string{in}, scope)
		if msg != "" {
			t.Errorf("%s: refused: %s", in, msg)
			continue
		}
		if got[0].SQL != want {
			t.Errorf("%s:\n got %q\nwant %q", in, got[0].SQL, want)
		}
	}
}
