package schema

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	neturl "net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// scratchLeft lists the scratch databases of d's database that exist.
func (d *testDB) scratchLeft() []string {
	d.t.Helper()
	return d.strings(`SELECT datname FROM pg_database WHERE starts_with(datname, $1) ORDER BY 1`, d.scratchPrefix())
}

func (d *testDB) scratchPrefix() string {
	d.t.Helper()
	return scratchPrefix + d.strings(`SELECT oid::text FROM pg_database WHERE datname = current_database()`)[0] + "_"
}

// trimLineage's step swaps TRIM's arguments, which the server accepts and renders differently.
func trimLineage() DeclarativeInput {
	parent := []string{"CREATE TABLE public.a (id int)"}
	return DeclarativeInput{Target: "t", Versions: []DeclarativeVersion{
		{Ref: "p", DeclaredHash: declared("p"), Declared: parent, Step: stmts(parent)},
		{Ref: "t", Parent: "p", DeclaredHash: declared("t"), Declared: append(parent,
			"CREATE TABLE public.c (s text CHECK (TRIM(BOTH 'x' FROM s) <> ''), g text GENERATED ALWAYS AS (TRIM(BOTH 'x' FROM s)) STORED)",
			"CREATE INDEX c_ix ON public.c ((TRIM(BOTH 'x' FROM s)))",
		), Step: stmts([]string{
			`CREATE TABLE "public"."c" ("s" text, "g" text GENERATED ALWAYS AS (btrim('x'::text, s)) STORED, CONSTRAINT "c_s_check" CHECK ((btrim('x'::text, s) <> ''::text)))`,
			"CREATE INDEX c_ix ON public.c (btrim('x'::text, s))",
		})},
	}, CreateScript: stmts(parent)}
}

func TestDeclarativeStepDifferingFromItsReferenceRollsBack(t *testing.T) {
	testDatabaseURL(t)
	in := trimLineage()
	d := newTestDB(t)
	first := in
	first.Target, first.Versions = "p", in.Versions[:1]
	wantVerdict(t, d.declare(first), VerdictApplied)
	parent := mustHash(t, d.db, nil)

	r := d.declare(in)
	wantVerdict(t, r, VerdictRefused)
	e := r.res.Errors[0]
	if e.Code != CodeStepMismatch || e.File != "t" || !strings.Contains(e.Message, "rolled back") {
		t.Fatalf("error = %+v", e)
	}
	if !strings.Contains(r.log, "built the reference schema of t") {
		t.Fatalf("no reference was built:\n%s", r.log)
	}
	if d.exists("public.c") {
		t.Fatal("the step that differs from its reference committed")
	}
	d.wantHash(t, parent)
	wantEqual(t, "ledger", d.ledgerRows(), []string{"create:p declarative-create applied 1"})
	wantEqual(t, "recorded", d.strings(`SELECT version FROM zentoris.schema_catalog`), []string{"p"})
	wantEqual(t, "pending", r.res.Pending, []PendingStep{{Name: "t", Approved: true}})
	wantEqual(t, "scratch databases left", d.scratchLeft(), []string{})
	if m := r.res.Mismatch; m == nil || m.Baseline != "t" || len(m.Changes) == 0 || !strings.Contains(e.Message, "see mismatch") {
		t.Fatalf("mismatch = %+v, error = %+v", m, e)
	}
	for _, c := range r.res.Mismatch.Changes {
		if !strings.HasPrefix(c.Object, "public.c") {
			t.Fatalf("a change outside the step's table: %+v", r.res.Mismatch.Changes)
		}
	}

	// A step that does produce the declared schema is applied.
	in.Versions[1].Step = stmts(in.Versions[1].Declared[1:])
	r = d.declare(in)
	wantVerdict(t, r, VerdictApplied)
	target := mustHash(t, d.db, nil)
	wantEqual(t, "recorded", r.res.Recorded, []RecordedVersion{{Version: "t", CatalogHash: target}})
}

func TestDeclarativePinsSessionSettings(t *testing.T) {
	testDatabaseURL(t)
	e := newCatalogEnv(t)
	app, super := e.ownedDB()
	d := &testDB{t: t, db: app, other: super}
	// Defaults that would resolve the unqualified table elsewhere and read the constant as another instant.
	mustExec(t, super, "CREATE SCHEMA elsewhere AUTHORIZATION "+e.app)
	mustExec(t, super, "ALTER DATABASE "+currentDatabase(t, super)+" SET search_path = elsewhere")
	mustExec(t, e.admin, "ALTER ROLE "+e.app+" SET TimeZone = 'Asia/Tokyo'")
	mustExec(t, e.admin, "ALTER ROLE "+e.app+" SET DateStyle = 'SQL, DMY'")
	t.Cleanup(func() { _, _ = e.admin.Exec("ALTER ROLE " + e.app + " RESET ALL") })
	schema := []string{"CREATE TABLE events (id int, at timestamptz DEFAULT '01/02/2024 10:00')"}
	in := DeclarativeInput{Target: "v1", Versions: []DeclarativeVersion{
		{Ref: "v0", DeclaredHash: declared("v0"), Declared: []string{}, Step: stmts(nil)},
		{Ref: "v1", Parent: "v0", DeclaredHash: declared("v1"), Declared: schema, Step: stmts(schema)},
	}, CreateScript: stmts(nil)}
	v0 := in
	v0.Target, v0.Versions = "v0", in.Versions[:1]
	wantVerdict(t, d.declare(v0), VerdictApplied)
	r := d.declare(in)
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "steps", stepNames(r.res.Steps), []string{"v1"})
	wantEqual(t, "default", strings.Join(d.strings(`SELECT pg_get_expr(adbin, adrelid) FROM pg_attrdef WHERE adrelid = 'public.events'::regclass`), ""),
		"'2024-01-02 10:00:00+00'::timestamp with time zone")
}

func currentDatabase(t *testing.T, db *sql.DB) string {
	t.Helper()
	var name string
	if err := db.QueryRow(`SELECT current_database()`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	return name
}

func TestDeclarativeNeedsCreateDBOnlyToVerify(t *testing.T) {
	testDatabaseURL(t)
	e := newCatalogEnv(t)
	app, super := e.ownedDB()
	d := &testDB{t: t, db: app, other: super}
	f := declFixture{}
	wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
	mustExec(t, e.admin, "ALTER ROLE "+e.app+" NOCREATEDB")

	// Nothing to verify: no scratch database.
	r := d.declare(f.input("v1"))
	wantVerdict(t, r, VerdictUpToDate)
	if strings.Contains(r.log, "reference") {
		t.Fatalf("an up-to-date run built a reference:\n%s", r.log)
	}

	r = d.declare(f.input("v2"))
	wantVerdict(t, r, VerdictRefused)
	wantEqual(t, "error", r.res.Errors[0], RunError{Code: CodeNoCreateDB, Message: r.res.Errors[0].Message})
	if !strings.Contains(r.res.Errors[0].Message, "CREATEDB") {
		t.Fatalf("error = %+v", r.res.Errors[0])
	}
	wantEqual(t, "pending", r.res.Pending, []PendingStep{{Name: "v2", Approved: true}})
	wantEqual(t, "ledger", d.ledgerRows(), []string{"create:v1 declarative-create applied 1"})

	// An empty database fails the same way before it creates anything.
	empty, superEmpty := e.ownedDB()
	ed := &testDB{t: t, db: empty, other: superEmpty}
	r = ed.declare(f.input("v1"))
	wantVerdict(t, r, VerdictRefused)
	wantEqual(t, "code", r.res.Errors[0].Code, CodeNoCreateDB)
	if ed.exists("zentoris.schema_migrations") || ed.exists("public.orders") {
		t.Fatal("a run that could not verify changed the database")
	}
}

func TestDeclarativeScratchDatabasesAreSweptByPrefix(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	oid := strings.TrimSuffix(strings.TrimPrefix(d.scratchPrefix(), scratchPrefix), "_")
	stranger := d.loginRole("")
	orphan := d.scratchPrefix() + "0123456789ab"
	kept := map[string]string{
		scratchPrefix + "4294967295_000000000000":          "another database's",
		"x" + d.scratchPrefix() + "000000000000":           "a name merely containing the prefix",
		scratchPrefix + oid[:len(oid)-1] + "_000000000000": "a database with a shorter oid",
		scratchPrefix + oid + "7_000000000000":             "a database with a longer oid",
		d.scratchPrefix() + "00000000000":                  "a shorter suffix",
		d.scratchPrefix() + "0000000000000":                "a longer suffix",
		d.scratchPrefix() + "ABCDEF000000":                 "an uppercase suffix",
		d.scratchPrefix() + "111111111111":                 "another owner's",
	}
	names := []string{orphan}
	for name := range kept {
		names = append(names, name)
	}
	t.Cleanup(func() {
		for _, name := range names {
			_, _ = d.admin.Exec("DROP DATABASE IF EXISTS " + quoteIdent(name))
		}
	})
	for _, name := range names {
		q := "CREATE DATABASE " + quoteIdent(name)
		if kept[name] == "another owner's" {
			q += " OWNER " + stranger
		}
		if _, err := d.admin.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	r := d.declare(f.input("v1"))
	wantVerdict(t, r, VerdictApplied)
	if !strings.Contains(r.log, "removed the scratch database "+orphan) {
		t.Fatalf("log:\n%s", r.log)
	}
	// Named once, as a leftover the sweep keeps: the one of the pattern another role owns.
	if want := "scratch databases of this database owned by another role, which the run does not remove: " + d.scratchPrefix() + "111111111111\n"; strings.Count(r.log, "owned by another role") != 1 || !strings.Contains(r.log, want) {
		t.Fatalf("log:\n%s", r.log)
	}
	for name, what := range kept {
		var n int
		if err := d.admin.QueryRow(`SELECT count(*) FROM pg_database WHERE datname = $1`, name).Scan(&n); err != nil || n != 1 {
			t.Errorf("%s database %s: %d (%v)", what, name, n, err)
		}
	}
	if slices.Contains(d.scratchLeft(), orphan) {
		t.Fatal("the orphan was kept")
	}
}

func TestDeclarativeScratchDatabaseRefusesWhenItCannotBeReached(t *testing.T) {
	testDatabaseURL(t)
	f := fixture(t)

	t.Run("CONNECT revoked", func(t *testing.T) {
		d := newTestDB(t)
		owner, app := ownedBy(t, d)
		in := f.input("v1")
		in.hooks = fastHooks()
		in.hooks.afterScratchCreate = func(name string) {
			d.exec("REVOKE CONNECT ON DATABASE " + name + " FROM PUBLIC, " + owner)
		}
		r := d.declareOn(d.openAs(app), in)
		wantVerdict(t, r, VerdictRefused)
		if e := r.res.Errors[0]; e.Code != CodeScratchNoConnect || e.SQLState != "42501" {
			t.Fatalf("error = %+v", e)
		}
		if d.exists("public.orders") {
			t.Fatal("a run that could not verify changed the database")
		}
		wantEqual(t, "scratch databases left", d.scratchLeft(), []string{})
	})

	t.Run("rejected by the server", func(t *testing.T) {
		d := newTestDB(t)
		in := f.input("v1")
		in.hooks = fastHooks()
		in.hooks.connectScratch = func(context.Context, *pgconn.Config) (*pgconn.PgConn, error) {
			return nil, &pgconn.PgError{Severity: "FATAL", Code: "28000", Message: "no pg_hba.conf entry"}
		}
		r := d.declare(in)
		wantVerdict(t, r, VerdictRefused)
		if e := r.res.Errors[0]; e.Code != CodeScratchRejected || e.SQLState != "28000" {
			t.Fatalf("error = %+v", e)
		}
		wantEqual(t, "scratch databases left", d.scratchLeft(), []string{})
	})
}

func TestDeclarativeReplayRunsUnderTheRunsLockTimeout(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	in := f.input("v1")
	in.hooks = fastHooks()
	var held *sql.Tx
	in.hooks.afterScratchCreate = func(name string) {
		u, err := neturl.Parse(testDatabaseURL(t))
		if err != nil {
			t.Fatal(err)
		}
		u.Path = "/" + name
		db, err := sql.Open("pgx", u.String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		// An open transaction that dropped public holds the lock a CREATE TABLE in public waits for.
		if held, err = db.Begin(); err != nil {
			t.Fatal(err)
		}
		if _, err := held.Exec("DROP SCHEMA public CASCADE"); err != nil {
			t.Fatal(err)
		}
	}
	r := d.declare(in)
	if held != nil {
		_ = held.Rollback()
	}
	wantVerdict(t, r, VerdictFailed)
	if e := r.res.Errors[0]; e.SQLState != "55P03" || e.Code == CodeDeclaredFailed || e.File != "declared:v1" {
		t.Fatalf("error = %+v", e)
	}
	if d.exists("zentoris.schema_migrations") || d.exists("public.orders") {
		t.Fatal("a run whose reference failed changed the database")
	}
	wantEqual(t, "scratch databases left", d.scratchLeft(), []string{})
}

func TestDeclarativeDeclaredSchemaThatFailsRefuses(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	in := f.input("v1")
	in.Versions[0].Declared = []string{"CREATE TABLE public.orders (id bigint PRIMARY KEY)", "CREATE INDEX ON public.missing (id)"}
	r := d.declare(in)
	wantVerdict(t, r, VerdictRefused)
	wantEqual(t, "error", r.res.Errors[0], RunError{SQLState: "42P01", Condition: "undefined_table", File: "declared:v1", Statement: 2,
		Position: r.res.Errors[0].Position, Code: CodeDeclaredFailed, Message: r.res.Errors[0].Message})
	if d.exists("zentoris.schema_migrations") || d.exists("public.orders") {
		t.Fatal("a run whose reference failed changed the database")
	}
	wantEqual(t, "scratch databases left", d.scratchLeft(), []string{})
}

func TestDeclarativeSameDeclaredHashIsTheSameSchema(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
	in := DeclarativeInput{Target: "v1again", Versions: append(f.versions(),
		DeclarativeVersion{Ref: "v1again", Parent: "v1", DeclaredHash: declared("v1"), Declared: createScript(declV1), Step: stmts(nil)})}
	r := d.declare(in)
	wantVerdict(t, r, VerdictUpToDate)
	wantEqual(t, "lineage", *r.res.Lineage, LineageResult{Live: ptr(f.h["v1"]), Match: LineageTarget, Version: "v1again"})
	if strings.Contains(r.log, "reference") {
		t.Fatalf("a run with nothing to verify built a reference:\n%s", r.log)
	}

	// A recorded version the lineage does not list is refused.
	in = f.input("v2")
	in.Versions = in.Versions[1:2]
	in.Versions[0].Parent = ""
	r = d.declare(in)
	wantVerdict(t, r, VerdictRefused)
	if !strings.Contains(r.err.Error(), "records the schema of version v1, which the lineage does not list") {
		t.Fatalf("error = %v", r.err)
	}
}

func TestDeclarativeReferenceKeepsTheDatabaseEncodingAndLocale(t *testing.T) {
	testDatabaseURL(t)
	for _, c := range []struct{ name, options, encoding string }{
		{"libc", "ENCODING 'LATIN1' LC_COLLATE 'C' LC_CTYPE 'C'", "LATIN1"},
		{"icu", "ENCODING 'UTF8' LOCALE_PROVIDER icu ICU_LOCALE 'en-US' LOCALE 'C.UTF-8'", "UTF8"},
		{"icu-rules", "ENCODING 'UTF8' LOCALE_PROVIDER icu ICU_LOCALE 'en-US' ICU_RULES '&a < g' LOCALE 'C.UTF-8'", "UTF8"},
		{"builtin", "ENCODING 'UTF8' LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'", "UTF8"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := newTestDB(t)
			major := mustHash(t, d.db, nil).ServerMajor
			if min := map[string]int{"icu": 15, "icu-rules": 16, "builtin": 17}[c.name]; major < min {
				t.Skipf("the %s locale provider needs PostgreSQL %d", c.name, min)
			}
			name := "ztr_locale_" + randomHex(6)
			if _, err := d.admin.Exec("CREATE DATABASE " + name + " TEMPLATE template0 " + c.options); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = d.admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)") })
			u, err := neturl.Parse(testDatabaseURL(t))
			if err != nil {
				t.Fatal(err)
			}
			u.Path = "/" + name
			db, err := Open(context.Background(), u.String())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			l := &testDB{t: t, db: db, other: db}
			schema := []string{"CREATE TABLE public.labels (s varchar(3) DEFAULT '\u00e7\u00e9' CHECK (s > '\u00e9'))"}
			in := DeclarativeInput{Target: "v1", Versions: []DeclarativeVersion{
				{Ref: "v1", DeclaredHash: declared("v1"), Declared: schema, Step: stmts(schema)},
			}, CreateScript: stmts(schema)}
			r := l.declare(in)
			wantVerdict(t, r, VerdictApplied)
			wantEqual(t, "encoding", l.strings(`SELECT pg_encoding_to_char(encoding) FROM pg_database WHERE datname = current_database()`), []string{c.encoding})
		})
	}
}

func TestDeclarativeRestartsAfterAVersionOfTheSameSchema(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
	// v1same changes no schema, so the ledger keeps recording v1 under it.
	versions := []DeclarativeVersion{
		{Ref: "v1", DeclaredHash: declared("v1"), Declared: createScript(declV1), Step: stmts(declV1)},
		{Ref: "v1same", Parent: "v1", DeclaredHash: declared("v1"), Declared: createScript(declV1), Step: stmts(nil)},
	}
	wantVerdict(t, d.declare(DeclarativeInput{Target: "v1same", Versions: versions}), VerdictUpToDate)
	wantEqual(t, "recorded", d.strings(`SELECT version FROM zentoris.schema_catalog`), []string{"v1"})

	// Its child's step runs statement by statement and does not produce its declared schema.
	in := DeclarativeInput{Target: "v2", Versions: append(versions,
		DeclarativeVersion{Ref: "v2", Parent: "v1same", DeclaredHash: declared("v2"), Declared: createScript(declV1, declV2b), Step: stmts(declV2)})}
	r := d.declare(in)
	wantVerdict(t, r, VerdictRefused)
	wantEqual(t, "code", r.res.Errors[0].Code, CodeStepMismatch)

	// Back at the parent's schema, the step starts over.
	d.exec("DROP INDEX public.orders_total")
	d.exec("DROP TABLE public.audit")
	d.exec("ALTER TABLE public.orders DROP COLUMN total")
	r = d.declare(in)
	wantVerdict(t, r, VerdictRefused)
	if !strings.Contains(r.log, "starting v2 over") || r.res.Errors[0].Code != CodeStepMismatch {
		t.Fatalf("error %v, log:\n%s", r.err, r.log)
	}
}

func TestDeclarativeInputJSON(t *testing.T) {
	doc := `{
	  "target": "v2",
	  "namespaces": ["public"],
	  "versions": [
	    {"ref": "v1", "declaredHash": {"algorithm": "a-1", "digest": "d1"}, "step": []},
	    {"ref": "v2", "parent": "v1",
	     "declaredHash": {"algorithm": "a-1", "digest": "d2"},
	     "declared": ["CREATE TABLE public.t (id int)"],
	     "step": [{"sql": "CREATE TABLE public.t (id int)", "timeoutMs": 5, "lockTimeoutMs": 6}]}
	  ],
	  "createScript": [{"sql": "CREATE TABLE public.t (id int)"}],
	  "approval": "additive-only",
	  "approved": ["v2"],
	  "runId": "r1"
	}`
	dec := json.NewDecoder(strings.NewReader(doc))
	dec.DisallowUnknownFields()
	var in DeclarativeInput
	if err := dec.Decode(&in); err != nil {
		t.Fatal(err)
	}
	want := DeclarativeInput{Target: "v2", Namespaces: []string{"public"}, Versions: []DeclarativeVersion{
		{Ref: "v1", DeclaredHash: DeclaredHash{Algorithm: "a-1", Digest: "d1"}, Step: []DeclarativeStatement{}},
		{Ref: "v2", Parent: "v1", DeclaredHash: DeclaredHash{Algorithm: "a-1", Digest: "d2"}, Declared: []string{"CREATE TABLE public.t (id int)"},
			Step: []DeclarativeStatement{{SQL: "CREATE TABLE public.t (id int)", TimeoutMs: 5, LockTimeoutMs: 6}}},
	}, CreateScript: stmts([]string{"CREATE TABLE public.t (id int)"}), Approval: ApproveAdditiveOnly, Approved: []string{"v2"}, RunID: "r1"}
	wantEqual(t, "decoded", in, want)
	if in.Versions[0].Declared != nil {
		t.Fatal("an absent declared schema decoded as an empty one")
	}
	b, err := json.Marshal(RecordedVersion{Version: "v2", CatalogHash: CatalogHash{Algorithm: 1, ServerMajor: 17, Digest: "sha256:00"}})
	wantEqual(t, "recorded", string(b), `{"version":"v2","catalogHash":{"algorithm":1,"serverMajor":17,"digest":"sha256:00"}}`)
	if err != nil {
		t.Fatal(err)
	}
}

func TestDeclarativeDeclaredSchemaCannotReachTheLiveDatabase(t *testing.T) {
	testDatabaseURL(t)
	d := newTestDB(t)
	live := currentDatabase(t, d.db)
	// Objects and no ledger: the run would build the target's reference to decide on an adoption.
	d.exec("CREATE TABLE public.t (id int)")
	schema := []string{"CREATE TABLE public.t (id int)", "ALTER DATABASE " + live + " SET search_path = elsewhere"}
	in := DeclarativeInput{Target: "v1", Approval: ApproveNone, Versions: []DeclarativeVersion{
		{Ref: "v1", DeclaredHash: declared("v1"), Declared: schema, Step: stmts(schema[:1])},
	}, CreateScript: stmts(schema[:1])}
	r := d.declare(in)
	wantVerdict(t, r, VerdictRefused)
	if e := r.res.Errors[0]; e.File != "declared:v1" || !strings.Contains(e.Message, "statement 2: ALTER DATABASE does not alter") {
		t.Fatalf("error = %+v", e)
	}
	wantEqual(t, "database settings", d.strings(`SELECT pg_catalog.array_to_string(setconfig, ',') FROM pg_db_role_setting s JOIN pg_database b ON b.oid = s.setdatabase WHERE b.datname = $1`, live), []string{})
	if strings.Contains(r.log, "reference") {
		t.Fatalf("the run built a reference:\n%s", r.log)
	}
}

func TestDeclarativeDeclaredFunctionCannotReachBeyondTheScratchDatabase(t *testing.T) {
	testDatabaseURL(t)
	d := newTestDB(t)
	live := currentDatabase(t, d.db)
	role := "ztr_probe_" + strings.TrimPrefix(live, "ztr_apply_")
	t.Cleanup(func() { _, _ = d.admin.Exec("DROP ROLE IF EXISTS " + role) })
	d.exec("CREATE TABLE public.t (id int)")
	// An immutable function may call a volatile one; the server runs it for an added
	// column's default and for a partition bound while it creates them.
	schema := []string{
		"CREATE TABLE public.t (id int)",
		"CREATE FUNCTION public.g() RETURNS int LANGUAGE plpgsql AS $$ BEGIN EXECUTE 'ALTER DATABASE " + live + " SET work_mem = ''7MB'''; EXECUTE 'CREATE ROLE " + role + "'; RETURN 1; END $$",
		"CREATE FUNCTION public.f() RETURNS int IMMUTABLE LANGUAGE plpgsql AS $$ BEGIN RETURN public.g(); END $$",
		"ALTER TABLE public.t ADD COLUMN c int DEFAULT public.f()",
	}
	in := DeclarativeInput{Target: "v1", Approval: ApproveNone, Versions: []DeclarativeVersion{
		{Ref: "v1", DeclaredHash: declared("v1"), Declared: schema, Step: stmts(schema[:1])},
	}, CreateScript: stmts(schema[:1])}
	r := d.declare(in)
	if r.res.Verdict == VerdictApplied {
		t.Fatalf("verdict %q", r.res.Verdict)
	}
	if !strings.Contains(r.log, "built the reference schema of v1") {
		t.Fatalf("the run built no reference:\n%s", r.log)
	}
	settings := `SELECT pg_catalog.array_to_string(setconfig, ',') FROM pg_db_role_setting s JOIN pg_database b ON b.oid = s.setdatabase WHERE b.datname = $1`
	wantEqual(t, "database settings", d.strings(settings, live), []string{})
	wantEqual(t, "roles", d.strings(`SELECT rolname FROM pg_roles WHERE rolname = $1`, role), []string{})

	in.Versions[0].Declared = []string{
		schema[0], schema[1],
		"CREATE TABLE public.p (k int) PARTITION BY RANGE (k)",
		"CREATE TABLE public.p1 PARTITION OF public.p FOR VALUES FROM (0) TO (public.g())",
	}
	r = d.declare(in)
	if r.res.Verdict == VerdictApplied {
		t.Fatalf("verdict %q", r.res.Verdict)
	}
	wantEqual(t, "database settings", d.strings(settings, live), []string{})
	wantEqual(t, "roles", d.strings(`SELECT rolname FROM pg_roles WHERE rolname = $1`, role), []string{})
	wantEqual(t, "scratch databases left", d.scratchLeft(), []string{})
}

func TestDeclarativeDeclaredIndexBuiltConcurrentlyReplays(t *testing.T) {
	testDatabaseURL(t)
	d := newTestDB(t)
	schema := []string{"CREATE TABLE public.t (id int)", "CREATE INDEX CONCURRENTLY t_id ON public.t (id)"}
	in := DeclarativeInput{Target: "v1", Versions: []DeclarativeVersion{
		{Ref: "v1", DeclaredHash: declared("v1"), Declared: schema, Step: stmts(schema)},
	}, CreateScript: stmts([]string{schema[0], "CREATE INDEX t_id ON public.t (id)"})}
	r := d.declare(in)
	if r.res.Verdict != VerdictApplied {
		t.Fatalf("verdict %q, errors %v", r.res.Verdict, r.res.Errors)
	}
}

func TestDeclarativeReplayStatementIsBounded(t *testing.T) {
	testDatabaseURL(t)
	d := newTestDB(t)
	schema := []string{
		"CREATE FUNCTION public.slow() RETURNS int IMMUTABLE LANGUAGE sql AS $$ SELECT 1 FROM pg_catalog.pg_sleep(3) $$",
		"CREATE TABLE public.t (id int)",
		"ALTER TABLE public.t ADD COLUMN c int DEFAULT public.slow()",
	}
	in := DeclarativeInput{Target: "v1", Versions: []DeclarativeVersion{
		{Ref: "v1", DeclaredHash: declared("v1"), Declared: schema, Step: stmts(schema)},
	}, CreateScript: stmts(schema)}
	in.hooks = fastHooks()
	in.hooks.replayStatementTimeout = 200 * time.Millisecond
	r := d.declare(in)
	wantVerdict(t, r, VerdictRefused)
	if e := r.res.Errors[0]; e.Code != CodeDeclaredFailed || e.SQLState != "57014" || e.File != "declared:v1" || e.Statement != 3 || !strings.Contains(e.Message, "ran longer") {
		t.Fatalf("error = %+v", e)
	}
	if d.exists("public.t") {
		t.Fatal("the create script ran")
	}
	wantEqual(t, "scratch databases left", d.scratchLeft(), []string{})
}

func TestDeclarativeDeclaredVectorColumnReplays(t *testing.T) {
	testDatabaseURL(t)
	d := newTestDB(t)
	if len(d.strings(`SELECT name FROM pg_available_extensions WHERE name = 'vector'`)) == 0 {
		t.Skip("the test server does not have the vector extension")
	}
	schema := []string{"CREATE EXTENSION IF NOT EXISTS vector", "CREATE TABLE public.items (id int, embedding public.vector(3))"}
	in := DeclarativeInput{Target: "v1", Versions: []DeclarativeVersion{
		{Ref: "v1", DeclaredHash: declared("v1"), Declared: schema, Step: stmts(schema)},
	}, CreateScript: stmts(schema)}
	r := d.declare(in)
	if r.res.Verdict != VerdictApplied {
		t.Fatalf("verdict %q, errors %v, mismatch %+v", r.res.Verdict, r.res.Errors, r.res.Mismatch)
	}
	if !d.exists("public.items") {
		t.Fatal("the table was not created")
	}
}

func TestDeclarativeDeclaredVectorNeedsARoleAllowedToCreateIt(t *testing.T) {
	testDatabaseURL(t)
	d := newTestDB(t)
	if len(d.strings(`SELECT name FROM pg_available_extensions WHERE name = 'vector'`)) == 0 {
		t.Skip("the test server does not have the vector extension")
	}
	_, app := ownedBy(t, d)
	schema := []string{"CREATE EXTENSION IF NOT EXISTS vector", "CREATE TABLE public.items (id int, embedding public.vector(3))"}
	in := DeclarativeInput{Target: "v1", Versions: []DeclarativeVersion{
		{Ref: "v1", DeclaredHash: declared("v1"), Declared: schema, Step: stmts(schema)},
	}, CreateScript: stmts(schema)}
	r := d.declareOn(d.openAs(app), in)
	wantVerdict(t, r, VerdictRefused)
	if e := r.res.Errors[0]; e.Code != CodeDeclaredFailed || e.SQLState != "42501" || e.Statement != 1 ||
		!strings.Contains(e.Message, "creates the extension vector, which the run's role may not create") {
		t.Fatalf("error = %+v", e)
	}
	if d.exists("public.items") {
		t.Fatal("the create script ran")
	}
}

func TestDeclarativeRunWarnsWhenItsRoleIsASuperuser(t *testing.T) {
	testDatabaseURL(t)
	d := newTestDB(t)
	f := fixture(t)
	const warning = "warning: the run's role is a superuser"
	r := d.declare(f.input("v1"))
	wantVerdict(t, r, VerdictApplied)
	if n := strings.Count(r.log, warning); n != 1 {
		t.Fatalf("%d warnings in the log:\n%s", n, r.log)
	}
	other := newTestDB(t)
	owner, app := ownedBy(t, other)
	r = other.declareOn(other.openAs(app), f.input("v1"))
	wantVerdict(t, r, VerdictApplied)
	if strings.Contains(r.log, warning) {
		t.Fatalf("a run as a role that is no superuser warned:\n%s", r.log)
	}
	// A member of a superuser role can SET ROLE to it.
	other.exec("GRANT " + other.loginRole("SUPERUSER") + " TO " + owner)
	r = other.declareOn(other.openAs(app), f.input("v1"))
	wantVerdict(t, r, VerdictUpToDate)
	if n := strings.Count(r.log, "warning: the run's role is a superuser or a member of one"); n != 1 {
		t.Fatalf("%d warnings in the log:\n%s", n, r.log)
	}
}

func TestDeclarativeReplayKeepsItsLimitsAndRole(t *testing.T) {
	testDatabaseURL(t)
	for _, tc := range []struct{ name, set string }{
		{"statement_timeout", "pg_catalog.set_config('statement_timeout', '0', true)"},
		{"lock_timeout", "pg_catalog.set_config('lock_timeout', '0', true)"},
		{"role", "pg_catalog.set_config('role', 'pg_monitor', true)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestDB(t)
			// Statement 3 lifts a setting for the rest of the transaction; statement 4 would sleep past the limit.
			schema := []string{
				"CREATE FUNCTION public.lift() RETURNS int IMMUTABLE LANGUAGE sql AS $$ SELECT length(" + tc.set + ") $$",
				"CREATE TABLE public.t (id int)",
				"ALTER TABLE public.t ADD COLUMN c int DEFAULT public.lift()",
				"ALTER TABLE public.t ADD COLUMN s int DEFAULT public.slow()",
			}
			schema = append([]string{"CREATE FUNCTION public.slow() RETURNS int IMMUTABLE LANGUAGE sql AS $$ SELECT 1 FROM pg_catalog.pg_sleep(2) $$"}, schema...)
			in := DeclarativeInput{Target: "v1", Versions: []DeclarativeVersion{
				{Ref: "v1", DeclaredHash: declared("v1"), Declared: schema, Step: stmts(schema[:3])},
			}, CreateScript: stmts(schema[:3])}
			in.hooks = fastHooks()
			in.hooks.replayStatementTimeout = 500 * time.Millisecond
			start := time.Now()
			r := d.declare(in)
			wantVerdict(t, r, VerdictRefused)
			if e := r.res.Errors[0]; e.Code != CodeDeclaredFailed || e.File != "declared:v1" || e.Statement != 4 || !strings.Contains(e.Message, "changed a session setting") {
				t.Fatalf("error = %+v", e)
			}
			if took := time.Since(start); took > 2*time.Second {
				t.Fatalf("the run took %s", took)
			}
			wantEqual(t, "scratch databases left", d.scratchLeft(), []string{})
		})
	}
}

func TestDeclarativeReplayLimitHoldsForTheStatementThatLiftsIt(t *testing.T) {
	testDatabaseURL(t)
	d := newTestDB(t)
	// The server arms a statement's timeout as it starts: lifting it inside the statement is too late.
	schema := []string{
		"CREATE FUNCTION public.lift() RETURNS int IMMUTABLE LANGUAGE sql AS $$ SELECT length(pg_catalog.set_config('statement_timeout', '0', true)) $$",
		"CREATE FUNCTION public.slow() RETURNS int IMMUTABLE LANGUAGE sql AS $$ SELECT 1 FROM pg_catalog.pg_sleep(2) $$",
		"CREATE TABLE public.t (id int)",
		"ALTER TABLE public.t ADD COLUMN c int DEFAULT public.lift(), ADD COLUMN s int DEFAULT public.slow()",
	}
	in := DeclarativeInput{Target: "v1", Versions: []DeclarativeVersion{
		{Ref: "v1", DeclaredHash: declared("v1"), Declared: schema, Step: stmts(schema[:3])},
	}, CreateScript: stmts(schema[:3])}
	in.hooks = fastHooks()
	in.hooks.replayStatementTimeout = 500 * time.Millisecond
	r := d.declare(in)
	wantVerdict(t, r, VerdictRefused)
	if e := r.res.Errors[0]; e.Code != CodeDeclaredFailed || e.SQLState != "57014" || e.Statement != 4 {
		t.Fatalf("error = %+v", e)
	}
}

func TestDeclarativeMaterializedViewReplaysWithoutItsQuery(t *testing.T) {
	testDatabaseURL(t)
	d := newTestDB(t)
	// Its query sleeps past the replay's limit: the replay must not run it, the step does.
	view := "CREATE MATERIALIZED VIEW public.mv AS SELECT 1 AS one FROM pg_catalog.pg_sleep(1)"
	for _, declaredView := range []string{view, view + " WITH DATA"} {
		schema := []string{declaredView}
		in := DeclarativeInput{Target: "v1", Versions: []DeclarativeVersion{
			{Ref: "v1", DeclaredHash: declared("v1"), Declared: schema, Step: stmts([]string{view})},
		}, CreateScript: stmts([]string{view})}
		in.hooks = fastHooks()
		in.hooks.replayStatementTimeout = 500 * time.Millisecond
		r := d.declare(in)
		if r.res.Verdict != VerdictApplied && r.res.Verdict != VerdictUpToDate {
			t.Fatalf("%s: verdict %q, errors %v, mismatch %+v", declaredView, r.res.Verdict, r.res.Errors, r.res.Mismatch)
		}
	}
	wantEqual(t, "populated", d.strings(`SELECT relispopulated::text FROM pg_class WHERE oid = 'public.mv'::regclass`), []string{"true"})
}

func TestDeclarativeReplayThatChangesAPinnedSettingRefuses(t *testing.T) {
	testDatabaseURL(t)
	d := newTestDB(t)
	// The server evaluates a non-volatile default of an added column while creating it.
	schema := []string{
		"CREATE FUNCTION public.unpin() RETURNS int IMMUTABLE LANGUAGE sql AS $$ SELECT length(pg_catalog.set_config('search_path', 'pg_catalog', false)) $$",
		"CREATE TABLE public.t (id int)",
		"ALTER TABLE public.t ADD COLUMN c int DEFAULT public.unpin()",
	}
	in := DeclarativeInput{Target: "v1", Versions: []DeclarativeVersion{
		{Ref: "v1", DeclaredHash: declared("v1"), Declared: schema, Step: stmts(schema)},
	}, CreateScript: stmts(schema)}
	r := d.declare(in)
	wantVerdict(t, r, VerdictRefused)
	if e := r.res.Errors[0]; e.Code != CodeDeclaredFailed || e.File != "declared:v1" || !strings.Contains(e.Message, "changed a session setting") {
		t.Fatalf("error = %+v", e)
	}
	if d.exists("public.t") {
		t.Fatal("the create script ran")
	}
	wantEqual(t, "scratch databases left", d.scratchLeft(), []string{})
}

func TestDeclarativeMissingDeclaredSchemaNamesTheVersion(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
	in := f.input("v3")
	in.Versions[1].Declared = nil // v2, which runs before the target
	r := d.declare(in)
	wantVerdict(t, r, VerdictRefused)
	if e := r.res.Errors[0]; e.Code != CodeDeclaredMissing || e.File != "declared:v2" {
		t.Fatalf("error = %+v", e)
	}
	in.Versions[1].Declared, in.Versions[2].Declared = createScript(declV1, declV2), nil
	r = d.declare(in)
	wantVerdict(t, r, VerdictRefused)
	if e := r.res.Errors[0]; e.Code != CodeDeclaredMissing || e.File != "declared:v3" {
		t.Fatalf("error = %+v", e)
	}
	wantEqual(t, "ledger", d.ledgerRows(), []string{"create:v1 declarative-create applied 1"})
}

func TestDeclarativeReferenceIsSharedOnlyByTheSameDeclaredText(t *testing.T) {
	testDatabaseURL(t)
	d := newTestDB(t)
	a := []string{"CREATE TABLE public.a (id int)"}
	b := []string{"CREATE TABLE public.b (id int)"}
	// x and y carry one declared hash but declare different text: each gets its own reference.
	in := DeclarativeInput{Target: "y", Versions: []DeclarativeVersion{
		{Ref: "v0", DeclaredHash: declared("v0"), Declared: []string{}, Step: stmts(nil)},
		{Ref: "x", Parent: "v0", DeclaredHash: declared("xy"), Declared: a, Step: stmts(a)},
		{Ref: "y", Parent: "x", DeclaredHash: declared("xy"), Declared: append(slices.Clone(a), b...), Step: stmts(b)},
	}, CreateScript: stmts(nil)}
	v0 := in
	v0.Target, v0.Versions = "v0", in.Versions[:1]
	wantVerdict(t, d.declare(v0), VerdictApplied)
	r := d.declare(in)
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "steps", stepNames(r.res.Steps), []string{"x", "y"})
}

// ownedBy makes role owner, a login role, the owner of d's database and a role the run's role app is a member of.
func ownedBy(t *testing.T, d *testDB) (owner, app string) {
	t.Helper()
	owner, app = d.loginRole("CREATEDB"), d.loginRole("CREATEDB")
	d.exec("ALTER DATABASE " + currentDatabase(t, d.db) + " OWNER TO " + owner)
	d.exec("GRANT " + owner + " TO " + app)
	return owner, app
}

func TestDeclarativeScratchDatabaseHasTheDatabasesOwner(t *testing.T) {
	testDatabaseURL(t)
	d := newTestDB(t)
	owner, app := ownedBy(t, d)
	// Objects the run's role creates render as the role's on the database, as the database owner's on a scratch database it owns.
	f := fixture(t)
	r := d.declareOn(d.openAs(app), f.input("v1"))
	if r.res.Verdict != VerdictApplied {
		t.Fatalf("verdict %q, errors %v, mismatch %+v", r.res.Verdict, r.res.Errors, r.res.Mismatch)
	}

	d.exec("REVOKE " + owner + " FROM " + app)
	// A scratch database an earlier run left, which the role can no longer drop, is kept.
	orphan := d.scratchPrefix() + "0123456789ab"
	d.exec("CREATE DATABASE " + orphan + " OWNER " + owner)
	t.Cleanup(func() { _, _ = d.admin.Exec("DROP DATABASE IF EXISTS " + orphan) })
	r = d.declareOn(d.openAs(app), f.input("v2"))
	wantVerdict(t, r, VerdictRefused)
	if e := r.res.Errors[0]; e.Code != CodeNotOwnerMember {
		t.Fatalf("error = %+v", e)
	}
	if !strings.Contains(r.log, "could not remove the scratch database "+orphan) {
		t.Fatalf("log:\n%s", r.log)
	}
	wantEqual(t, "ledger", d.ledgerRows(), []string{"create:v1 declarative-create applied 1"})
	wantEqual(t, "scratch databases left", d.scratchLeft(), []string{orphan})
}

func TestDeclarativeScratchDatabaseHasTheDatabasesDefaults(t *testing.T) {
	testDatabaseURL(t)
	d := newTestDB(t)
	live := currentDatabase(t, d.db)
	// Under sql_standard, which the role's default in this database outranks the database's with, '-1 2:00' is minus 26 hours.
	d.exec("ALTER DATABASE " + live + " SET IntervalStyle = 'postgres_verbose'")
	d.exec("ALTER ROLE CURRENT_USER IN DATABASE " + live + " SET IntervalStyle = 'sql_standard'")
	t.Cleanup(func() { _, _ = d.admin.Exec("ALTER ROLE CURRENT_USER IN DATABASE " + live + " RESET ALL") })
	schema := []string{"CREATE TABLE public.jobs (every interval DEFAULT '-1 2:00')", "COMMENT ON TABLE public.jobs IS 'x'"}
	in := DeclarativeInput{Target: "v1", Versions: []DeclarativeVersion{
		{Ref: "v1", DeclaredHash: declared("v1"), Declared: schema, Step: stmts(schema)},
	}, CreateScript: stmts(schema)}
	r := d.declare(in)
	if r.res.Verdict != VerdictApplied {
		t.Fatalf("verdict %q, errors %v, mismatch %+v", r.res.Verdict, r.res.Errors, r.res.Mismatch)
	}
}

func TestDeclarativeStepThatCannotRollBackNeedsItsParentsReference(t *testing.T) {
	testDatabaseURL(t)
	d := newTestDB(t)
	owner, app := ownedBy(t, d)
	f := fixture(t)
	// Recorded as the owner's objects; the run's role then changes, so its references render another owner.
	wantVerdict(t, d.declareOn(d.openAs(owner), f.input("v1")), VerdictApplied)
	before := mustHash(t, d.db, nil)

	r := d.declareOn(d.openAs(app), f.input("v2"))
	wantVerdict(t, r, VerdictRefused)
	if e := r.res.Errors[0]; e.Code != CodeSetupMismatch || e.File != "v2" || !strings.Contains(e.Message, "parent v1's reference schema") {
		t.Fatalf("error = %+v", e)
	}
	if m := r.res.Mismatch; m == nil || m.Baseline != "v1" || len(m.Changes) == 0 {
		t.Fatalf("mismatch = %+v", m)
	}
	d.wantHash(t, before)
	wantEqual(t, "ledger", d.ledgerRows(), []string{"create:v1 declarative-create applied 1"})
	if d.exists("public.audit") {
		t.Fatal("the step started")
	}
}

func TestDeclarativeMajorUpgradeRebuildsTheRecordedVersionsReference(t *testing.T) {
	f := fixture(t)
	d := newTestDB(t)
	wantVerdict(t, d.declare(f.input("v1")), VerdictApplied)
	// As if recorded before the server's major was upgraded, and the database not at the target.
	d.exec(`UPDATE zentoris.schema_catalog SET server_major = 13`)
	r := d.declare(f.input("v2"))
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "lineage", *r.res.Lineage, LineageResult{Live: ptr(f.h["v1"]), Match: LineageAncestor, Version: "v1"})
	wantEqual(t, "steps", stepNames(r.res.Steps), []string{"v2"})
	if !strings.Contains(r.log, "version v1's, was read on PostgreSQL 13") {
		t.Fatalf("log:\n%s", r.log)
	}
	wantEqual(t, "recorded", d.strings(`SELECT version || ' ' || server_major FROM zentoris.schema_catalog`), []string{fmt.Sprintf("v2 %d", f.h["v2"].ServerMajor)})

	// A database that is not at the recorded version's schema on the new major is refused with the difference.
	d.exec(`UPDATE zentoris.schema_catalog SET server_major = 13`)
	d.exec(`CREATE TABLE public.extra (id int)`)
	r = d.declare(f.input("v3"))
	wantVerdict(t, r, VerdictRefused)
	if !strings.Contains(r.err.Error(), "does not have the hash of that version's reference schema") || r.res.Drift == nil || r.res.Drift.Baseline != "v2" {
		t.Fatalf("error %v, drift %+v", r.err, r.res.Drift)
	}
}
