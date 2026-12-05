package schema

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	neturl "net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

// testDB is a throwaway database created for one test on the server named by
// ZENTORIS_TEST_DATABASE_URL, so emptiness checks and advisory locks see only that test.
type testDB struct {
	t     *testing.T
	db    *sql.DB // opened with Open; the one Apply uses
	other *sql.DB // a second pool, for another session's locks and for inspection
	admin *sql.DB // the server's database named by the test URL
	roles []string
}

func newTestDB(t *testing.T) *testDB {
	t.Helper()
	base := testDatabaseURL(t)
	ctx := context.Background()
	admin, err := Open(ctx, base)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "ztr_apply_" + hex.EncodeToString(b)
	d := &testDB{t: t, admin: admin}
	// Registered before anything can fail, so every path drops what it created.
	t.Cleanup(func() {
		for _, p := range []*sql.DB{d.db, d.other} {
			if p != nil {
				_ = p.Close()
			}
		}
		_, _ = admin.ExecContext(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		for _, role := range d.roles {
			_, _ = admin.ExecContext(context.Background(), "DROP ROLE IF EXISTS "+role)
		}
		_ = admin.Close()
	})
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	u, err := neturl.Parse(base)
	if err != nil {
		t.Fatalf("parse test URL: %v", err)
	}
	u.Path = "/" + name
	if d.db, err = Open(ctx, u.String()); err != nil {
		t.Fatalf("Open test database: %v", err)
	}
	if d.other, err = Open(ctx, u.String()); err != nil {
		t.Fatalf("Open test database: %v", err)
	}
	return d
}

// role creates a role that may create objects in public; it is dropped after the
// test database.
func (d *testDB) role() string {
	d.t.Helper()
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	name := "ztr_role_" + hex.EncodeToString(b)
	if _, err := d.admin.ExecContext(context.Background(), "CREATE ROLE "+name); err != nil {
		d.t.Fatalf("create role: %v", err)
	}
	d.roles = append(d.roles, name)
	d.exec("GRANT CREATE ON SCHEMA public TO " + name)
	return name
}

// exec runs setup SQL on the second pool.
func (d *testDB) exec(sql string, args ...any) {
	d.t.Helper()
	if _, err := d.other.ExecContext(context.Background(), sql, args...); err != nil {
		d.t.Fatalf("setup %q: %v", sql, err)
	}
}

// strings returns the first column of a query as text.
func (d *testDB) strings(q string, args ...any) []string {
	d.t.Helper()
	rows, err := d.other.QueryContext(context.Background(), q, args...)
	if err != nil {
		d.t.Fatalf("query %q: %v", q, err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s sql.NullString
		if err := rows.Scan(&s); err != nil {
			d.t.Fatalf("scan: %v", err)
		}
		out = append(out, s.String)
	}
	if err := rows.Err(); err != nil {
		d.t.Fatalf("rows: %v", err)
	}
	return out
}

// ledger returns "name kind status done" for every ledger row.
func (d *testDB) ledger() []string {
	d.t.Helper()
	return d.strings(`SELECT name || ' ' || kind || ' ' || status || ' ' || statements_done FROM zentoris.schema_migrations ORDER BY name`)
}

// exists reports whether a relation exists.
func (d *testDB) exists(rel string) bool {
	d.t.Helper()
	return d.strings(`SELECT to_regclass($1) IS NOT NULL`, rel)[0] == "true"
}

// fastHooks keeps lock-timeout tests quick.
func fastHooks() *applyHooks {
	return &applyHooks{lockTimeout: 200 * time.Millisecond, backoff: func(int) time.Duration { return 10 * time.Millisecond }}
}

type run struct {
	res Result
	err error
	log string
}

func (d *testDB) apply(in ApplyInput) run {
	d.t.Helper()
	var log bytes.Buffer
	in.Log = &log
	if in.Approval == "" {
		in.Approval = ApproveAll
	}
	if in.hooks == nil {
		in.hooks = fastHooks()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res, err := Apply(ctx, d.db, in)
	if (err != nil) != (res.Verdict == VerdictFailed || res.Verdict == VerdictRefused) {
		d.t.Fatalf("Apply error = %v with verdict %q; want an error exactly for failed and refused", err, res.Verdict)
	}
	return run{res: res, err: err, log: log.String()}
}

func files(kv ...string) map[string][]byte {
	m := map[string][]byte{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = []byte(kv[i+1])
	}
	return m
}

func stepNames(steps []StepResult) []string {
	out := []string{}
	for _, s := range steps {
		out = append(out, s.Name)
	}
	return out
}

func wantVerdict(t *testing.T, r run, want Verdict) {
	t.Helper()
	if r.res.Verdict != want {
		t.Fatalf("verdict = %q, want %q; errors %+v\nlog:\n%s", r.res.Verdict, want, r.res.Errors, r.log)
	}
}

func wantEqual[T any](t *testing.T, what string, got, want T) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

const (
	createT  = "CREATE TABLE t (id int PRIMARY KEY, a text, b text);"
	addValue = noTx + "CREATE TYPE mood AS ENUM ('sad');\nALTER TYPE mood ADD VALUE IF NOT EXISTS 'ok';\nCREATE INDEX CONCURRENTLY IF NOT EXISTS t_a ON t (a);\nVACUUM t;"
	dropCol  = "ALTER TABLE t DROP COLUMN b;"
)

func TestApplyEmptyDatabaseReplaysEveryFileOnce(t *testing.T) {
	d := newTestDB(t)
	set := files("001_t.sql", createT, "002_online.sql", addValue, "003_drop.sql", dropCol)
	// additive-only would hold 003, but an empty database replays everything.
	r := d.apply(ApplyInput{Files: set, Approval: ApproveAdditiveOnly})
	wantVerdict(t, r, VerdictApplied)
	if !r.res.EmptyDatabase {
		t.Fatal("EmptyDatabase = false, want true")
	}
	wantEqual(t, "steps", stepNames(r.res.Steps), []string{"001_t.sql", "002_online.sql", "003_drop.sql"})
	wantEqual(t, "ledger", d.ledger(), []string{"001_t.sql versioned applied 1", "002_online.sql versioned applied 4", "003_drop.sql versioned applied 1"})
	wantEqual(t, "valid index", d.strings(`SELECT indisvalid::text FROM pg_index WHERE indexrelid = 't_a'::regclass`), []string{"true"})
	wantEqual(t, "enum", d.strings(`SELECT unnest(enum_range(NULL::mood))::text`), []string{"sad", "ok"})
	if s := r.res.Steps[1]; s.Transactional || s.Statements != 4 || s.Retries != 0 {
		t.Fatalf("step 2 = %+v", s)
	}

	again := d.apply(ApplyInput{Files: set, Approval: ApproveNone})
	wantVerdict(t, again, VerdictUpToDate)
	if len(again.res.Steps) != 0 || again.res.EmptyDatabase {
		t.Fatalf("second run = %+v, want nothing applied", again.res)
	}
}

func TestApplyFailingTransactionalStepLeavesNothing(t *testing.T) {
	d := newTestDB(t)
	set := files("001_t.sql", createT,
		"002_bad.sql", "CREATE TABLE side (id int);\nINSERT INTO t VALUES (1, 'x', 'y');\nSELECT 1/0;",
		"003_later.sql", "CREATE TABLE later (id int);")
	r := d.apply(ApplyInput{Files: set})
	wantVerdict(t, r, VerdictFailed)
	wantEqual(t, "steps", stepNames(r.res.Steps), []string{"001_t.sql"})
	wantEqual(t, "errors", r.res.Errors, []RunError{{SQLState: "22012", Condition: "division_by_zero", File: "002_bad.sql", Statement: 3}})
	wantEqual(t, "pending", r.res.Pending, []PendingStep{{Name: "002_bad.sql", Approved: true}, {Name: "003_later.sql", Approved: true}})
	if d.exists("side") || d.exists("later") {
		t.Fatal("a failed transactional step left a table behind, or a later step ran")
	}
	wantEqual(t, "rows", d.strings(`SELECT count(*)::text FROM t`), []string{"0"})
	wantEqual(t, "ledger", d.ledger(), []string{"001_t.sql versioned applied 1"})
	var re RunError
	if !errors.As(r.err, &re) || re.SQLState != "22012" {
		t.Fatalf("error = %v, want a RunError with SQLSTATE 22012", r.err)
	}
}

func TestApplyResumesAfterCrashBetweenStatements(t *testing.T) {
	d := newTestDB(t)
	set := files("001_hits.sql", noTx+
		"CREATE TABLE IF NOT EXISTS hits (n int);\n"+
		"INSERT INTO hits VALUES (1);\n"+
		"CREATE INDEX CONCURRENTLY IF NOT EXISTS hits_n ON hits (n);\n"+
		"INSERT INTO hits VALUES (4);\n"+
		"VACUUM hits;")
	hooks := fastHooks()
	hooks.afterUnit = func(file string, done int, pid uint32) {
		if done == 3 {
			// The process dies after statement 3 committed: terminate its backend.
			d.exec(`SELECT pg_terminate_backend($1)`, int(pid))
		}
	}
	r := d.apply(ApplyInput{Files: set, hooks: hooks})
	wantVerdict(t, r, VerdictFailed)
	wantEqual(t, "ledger after crash", d.ledger(), []string{"001_hits.sql versioned running 3"})

	r = d.apply(ApplyInput{Files: set})
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "steps", stepNames(r.res.Steps), []string{"001_hits.sql"})
	if r.res.Steps[0].ResumedFrom != 3 {
		t.Fatalf("ResumedFrom = %d, want 3", r.res.Steps[0].ResumedFrom)
	}
	// Statements 1-3 ran once, statements 4-5 once: no duplicate rows.
	wantEqual(t, "hits", d.strings(`SELECT n::text FROM hits ORDER BY n`), []string{"1", "4"})
	wantEqual(t, "ledger", d.ledger(), []string{"001_hits.sql versioned applied 5"})
	if !strings.Contains(r.log, "resuming 001_hits.sql after statement 3 of 5") {
		t.Fatalf("log does not report the resume:\n%s", r.log)
	}
}

// holdLock opens a transaction on the second pool holding an ACCESS EXCLUSIVE lock on
// table until release is called.
func (d *testDB) holdLock(table string) (release func()) {
	d.t.Helper()
	tx, err := d.other.BeginTx(context.Background(), nil)
	if err != nil {
		d.t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec("LOCK TABLE " + table + " IN ACCESS EXCLUSIVE MODE"); err != nil {
		d.t.Fatalf("lock: %v", err)
	}
	var once sync.Once
	release = func() { once.Do(func() { _ = tx.Rollback() }) }
	d.t.Cleanup(release)
	return release
}

func TestApplyRetriesLockTimeout(t *testing.T) {
	d := newTestDB(t)
	base := files("001_t.sql", createT)
	wantVerdict(t, d.apply(ApplyInput{Files: base}), VerdictApplied)
	set := files("001_t.sql", createT, "002_col.sql", "ALTER TABLE t ADD COLUMN c int;")

	release := d.holdLock("t")
	hooks := fastHooks()
	hooks.onLockTimeout = func(file string, attempt int) {
		if attempt == 2 {
			release()
		}
	}
	r := d.apply(ApplyInput{Files: set, hooks: hooks})
	wantVerdict(t, r, VerdictApplied)
	if got := r.res.Steps[0].Retries; got != 2 {
		t.Fatalf("Retries = %d, want 2", got)
	}
	if !strings.Contains(r.log, "lock timeout in 002_col.sql statement 1 (attempt 1 of 6)") {
		t.Fatalf("log does not report the retry:\n%s", r.log)
	}
}

func TestApplyRestoresLockTimeoutAfterAMigrationChangesIt(t *testing.T) {
	d := newTestDB(t)
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictApplied)
	d.holdLock("t")
	hooks := fastHooks()
	hooks.maxAttempts = 2
	r := d.apply(ApplyInput{Files: files("001_t.sql", createT,
		"002_off.sql", "SET lock_timeout = 0;",
		"003_col.sql", "ALTER TABLE t ADD COLUMN c int;"), hooks: hooks})
	wantVerdict(t, r, VerdictFailed)
	wantEqual(t, "error", [2]string{r.res.Errors[0].SQLState, r.res.Errors[0].File}, [2]string{"55P03", "003_col.sql"})
}

func TestApplyFailsAfterBoundedLockRetries(t *testing.T) {
	d := newTestDB(t)
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictApplied)
	d.holdLock("t")
	hooks := fastHooks()
	hooks.maxAttempts = 3
	r := d.apply(ApplyInput{Files: files("001_t.sql", createT, "002_col.sql", "ALTER TABLE t ADD COLUMN c int;"), hooks: hooks})
	wantVerdict(t, r, VerdictFailed)
	wantEqual(t, "errors", r.res.Errors, []RunError{{SQLState: "55P03", Condition: "lock_not_available", File: "002_col.sql", Statement: 1}})
	if n := strings.Count(r.log, "lock timeout in"); n != 2 {
		t.Fatalf("%d retries logged, want 2 (3 attempts)", n)
	}
	wantEqual(t, "ledger", d.ledger(), []string{"001_t.sql versioned applied 1"})
}

func TestApplyWaitsForAnotherRun(t *testing.T) {
	d := newTestDB(t)
	conn, err := d.other.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), `SELECT pg_advisory_lock($1)`, advisoryLockKey); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	res, err := Apply(ctx, d.db, ApplyInput{Files: files("001_t.sql", createT), Approval: ApproveAll})
	if res.Verdict != VerdictFailed || err == nil {
		t.Fatalf("verdict %q, error %v; want failed while another run holds the lock", res.Verdict, err)
	}
	if d.exists("t") {
		t.Fatal("a run applied a file without the advisory lock")
	}
}

// dbupJournal creates a DbUp journal in the shape DbUp creates it, with rows.
func (d *testDB) dbupJournal(table string, scripts ...string) {
	d.exec(`CREATE TABLE ` + table + ` (schemaversionsid serial NOT NULL, scriptname character varying(255) NOT NULL, applied timestamp without time zone NOT NULL, CONSTRAINT "PK_app_schemaversions_Id" PRIMARY KEY (schemaversionsid))`)
	for _, s := range scripts {
		d.exec(`INSERT INTO `+table+` (scriptname, applied) VALUES ($1, now())`, s)
	}
}

func TestApplyAdoptsDbUpJournal(t *testing.T) {
	d := newTestDB(t)
	// The database as DbUp left it: 001 and 002 applied and journaled by bare file name,
	// plus a journal entry for a file the set no longer has.
	d.exec(createT)
	d.exec(`CREATE TABLE u (id int)`)
	d.dbupJournal("public.app_schemaversions", "001_t.sql", "002_u.sql", "000_gone.sql")
	set := files("001_t.sql", createT, "002_u.sql", "CREATE TABLE u (id int);", "003_v.sql", "CREATE TABLE v (id int);")
	adopt := &Adoption{Tool: AdoptToolDbUp, Table: "public.app_schemaversions"}

	r := d.apply(ApplyInput{Files: set, Adopt: adopt})
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "steps", stepNames(r.res.Steps), []string{"003_v.sql"})
	wantEqual(t, "adopted", *r.res.Adopted, AdoptionResult{Tool: "dbup", Table: "public.app_schemaversions", Files: 2})
	wantEqual(t, "notes", r.res.Notes, []Finding{{Rule: noteJournalExtra, File: "000_gone.sql", Message: r.res.Notes[0].Message}})
	wantEqual(t, "ledger", d.ledger(), []string{"001_t.sql adopted applied 0", "002_u.sql adopted applied 0", "003_v.sql versioned applied 1"})

	// The journal is read once, while the ledger is empty: gone now, nothing changes.
	d.exec(`DROP TABLE public.app_schemaversions`)
	wantVerdict(t, d.apply(ApplyInput{Files: set, Adopt: adopt}), VerdictUpToDate)
}

func TestApplyEmptyLedger(t *testing.T) {
	set := files("001_t.sql", createT, "002_u.sql", "CREATE TABLE u (id int);", "003_v.sql", "CREATE TABLE v (id int);")
	adopt := &Adoption{Tool: AdoptToolDbUp, Table: "public.app_schemaversions"}

	t.Run("non-empty database without adopt or baseline is refused", func(t *testing.T) {
		d := newTestDB(t)
		d.exec(`CREATE TABLE existing (id int)`)
		r := d.apply(ApplyInput{Files: set})
		wantVerdict(t, r, VerdictRefused)
		if d.exists("t") || d.strings(`SELECT count(*)::text FROM pg_namespace WHERE nspname = 'zentoris'`)[0] != "0" {
			t.Fatal("a refused run changed the database")
		}
	})
	t.Run("non-empty database whose journal is missing is refused", func(t *testing.T) {
		d := newTestDB(t)
		d.exec(`CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'SELECT 1'`)
		wantVerdict(t, d.apply(ApplyInput{Files: set, Adopt: adopt}), VerdictRefused)
	})
	t.Run("a journal naming none of the files is refused", func(t *testing.T) {
		d := newTestDB(t)
		d.dbupJournal("public.app_schemaversions", "Scripts.001_t.sql")
		wantVerdict(t, d.apply(ApplyInput{Files: set, Adopt: adopt}), VerdictRefused)
	})
	t.Run("adopt on an empty database replays every file", func(t *testing.T) {
		d := newTestDB(t)
		r := d.apply(ApplyInput{Files: set, Adopt: adopt})
		wantVerdict(t, r, VerdictApplied)
		if !r.res.EmptyDatabase || len(r.res.Steps) != 3 || r.res.Adopted != nil {
			t.Fatalf("result = %+v, want a replay of 3 files", r.res)
		}
	})
	t.Run("baseline records the files up to it", func(t *testing.T) {
		d := newTestDB(t)
		d.exec(createT)
		d.exec(`CREATE TABLE u (id int)`)
		r := d.apply(ApplyInput{Files: set, Baseline: "002_u.sql"})
		wantVerdict(t, r, VerdictApplied)
		wantEqual(t, "steps", stepNames(r.res.Steps), []string{"003_v.sql"})
		wantEqual(t, "ledger", d.ledger(), []string{"001_t.sql baseline applied 0", "002_u.sql baseline applied 0", "003_v.sql versioned applied 1"})
	})
	t.Run("baseline on an empty database replays every file", func(t *testing.T) {
		d := newTestDB(t)
		r := d.apply(ApplyInput{Files: set, Baseline: "002_u.sql"})
		wantVerdict(t, r, VerdictApplied)
		if !r.res.EmptyDatabase || len(r.res.Steps) != 3 || r.res.Adopted != nil {
			t.Fatalf("result = %+v, want a replay of 3 files", r.res)
		}
		wantEqual(t, "ledger", d.ledger(), []string{"001_t.sql versioned applied 1", "002_u.sql versioned applied 1", "003_v.sql versioned applied 1"})
	})
	t.Run("adoption is not reported when nothing was recorded", func(t *testing.T) {
		d := newTestDB(t)
		d.exec(createT)
		d.exec(`CREATE TABLE u (id int)`)
		r := d.apply(ApplyInput{Files: set, Baseline: "001_t.sql", Approval: ApproveNone})
		wantVerdict(t, r, VerdictNeedsApproval)
		if r.res.Adopted != nil || d.exists("zentoris.schema_migrations") {
			t.Fatalf("needs-approval recorded or reported an adoption: %+v", r.res.Adopted)
		}
	})
	t.Run("an extension alone leaves the database empty", func(t *testing.T) {
		d := newTestDB(t)
		d.exec(`CREATE EXTENSION IF NOT EXISTS pg_trgm`)
		r := d.apply(ApplyInput{Files: set})
		wantVerdict(t, r, VerdictApplied)
		wantEqual(t, "steps", stepNames(r.res.Steps), []string{"001_t.sql", "002_u.sql", "003_v.sql"})
	})
	t.Run("an object beside an extension makes the database non-empty", func(t *testing.T) {
		d := newTestDB(t)
		d.exec(`CREATE EXTENSION IF NOT EXISTS pg_trgm`)
		d.exec(`CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'SELECT 1'`)
		wantVerdict(t, d.apply(ApplyInput{Files: set}), VerdictRefused)
	})
}

func TestApplyRefusesChecksumDrift(t *testing.T) {
	d := newTestDB(t)
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictApplied)
	r := d.apply(ApplyInput{Files: files("001_t.sql", createT+"\n-- edited", "002_u.sql", "CREATE TABLE u (id int);")})
	wantVerdict(t, r, VerdictRefused)
	wantEqual(t, "error file", r.res.Errors[0].File, "001_t.sql")
	if d.exists("u") {
		t.Fatal("a refused run applied a later file")
	}
}

func TestApplyNotesFilesMissingFromTheSet(t *testing.T) {
	d := newTestDB(t)
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictApplied)
	r := d.apply(ApplyInput{Files: files("002_u.sql", "CREATE TABLE u (id int);")})
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "notes", len(r.res.Notes), 1)
	wantEqual(t, "note", [2]string{r.res.Notes[0].Rule, r.res.Notes[0].File}, [2]string{noteMissing, "001_t.sql"})
}

func TestApplyNeedsApproval(t *testing.T) {
	d := newTestDB(t)
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictApplied)
	set := files("001_t.sql", createT, "002_drop.sql", dropCol, "003_u.sql", "CREATE TABLE u (id int);")

	r := d.apply(ApplyInput{Files: set, Approval: ApproveAdditiveOnly})
	wantVerdict(t, r, VerdictNeedsApproval)
	wantEqual(t, "pending", r.res.Pending, []PendingStep{{Name: "002_drop.sql", Destructive: true}, {Name: "003_u.sql", Approved: true}})
	if r.err != nil || len(r.res.Steps) != 0 || d.exists("u") {
		t.Fatalf("needs-approval applied something or failed: %+v, %v", r.res, r.err)
	}

	r = d.apply(ApplyInput{Files: set, Approval: ApproveNone, Approved: []string{"002_drop.sql"}})
	wantVerdict(t, r, VerdictNeedsApproval)
	wantEqual(t, "pending", r.res.Pending, []PendingStep{{Name: "002_drop.sql", Destructive: true, Approved: true}, {Name: "003_u.sql"}})

	r = d.apply(ApplyInput{Files: set, Approval: ApproveAdditiveOnly, Approved: []string{"002_drop.sql"}})
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "steps", stepNames(r.res.Steps), []string{"002_drop.sql", "003_u.sql"})
}

func TestApplyNeverReportsRowValues(t *testing.T) {
	const probe = "PROBE-ROW-VALUE-7f3a"
	d := newTestDB(t)
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_u.sql", "CREATE TABLE u (v text UNIQUE);")}), VerdictApplied)
	d.exec(`INSERT INTO u VALUES ($1)`, probe)
	tests := []struct {
		name, sql, state string
	}{
		{"unique violation", "INSERT INTO u VALUES ('" + probe + "');", "23505"},
		{"bad cast of a row value", "SELECT v::int FROM u;", "22P02"},
		{"RAISE EXCEPTION", "DO $$ BEGIN RAISE EXCEPTION 'row %', (SELECT v FROM u); END $$;", "P0001"},
		{"RAISE with another SQLSTATE", "DO $$ BEGIN RAISE EXCEPTION USING ERRCODE = '42P01', MESSAGE = (SELECT v FROM u); END $$;", "42P01"},
		{"NOTICE and WARNING, then a unique violation", "DO $$ BEGIN RAISE NOTICE 'n %', (SELECT v FROM u); RAISE WARNING 'w %', (SELECT v FROM u); END $$;\nINSERT INTO u SELECT v FROM u;", "23505"},
		{"txmode none", noTx + "INSERT INTO u SELECT v FROM u;", "23505"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := d.apply(ApplyInput{Files: files("001_u.sql", "CREATE TABLE u (v text UNIQUE);", "002_x.sql", tt.sql)})
			wantVerdict(t, r, VerdictFailed)
			doc, _ := json.Marshal(r.res)
			for what, text := range map[string]string{"result": string(doc), "log": r.log, "error": r.err.Error()} {
				if strings.Contains(text, probe) {
					t.Fatalf("the %s carries a row value:\n%s", what, text)
				}
			}
			if e := r.res.Errors[0]; e.SQLState != tt.state || e.File != "002_x.sql" || e.Statement == 0 || e.Message != "" {
				t.Fatalf("error = %+v, want SQLSTATE %s, the file and statement, no message", e, tt.state)
			}
		})
	}

	t.Run("notices are severity and SQLSTATE only", func(t *testing.T) {
		d := newTestDB(t)
		r := d.apply(ApplyInput{Files: files("001_u.sql", "CREATE TABLE u (v text UNIQUE);",
			"002_n.sql", "DROP TABLE IF EXISTS not_there;\nDO $$ BEGIN RAISE WARNING 'w %', (SELECT v FROM u); END $$;")})
		wantVerdict(t, r, VerdictApplied)
		for _, want := range []string{
			"notice in 002_n.sql statement 1: SQLSTATE 00000\n",
			"warning in 002_n.sql statement 2: SQLSTATE 01000\n",
		} {
			if !strings.Contains(r.log, want) {
				t.Fatalf("log lacks %q:\n%s", want, r.log)
			}
		}
		if strings.Contains(r.log, "not_there") {
			t.Fatalf("the log carries server text:\n%s", r.log)
		}
	})
}

func TestApplyDropsInvalidIndexLeftByFailure(t *testing.T) {
	d := newTestDB(t)
	base := files("001_d.sql", "CREATE TABLE d (v int);")
	wantVerdict(t, d.apply(ApplyInput{Files: base}), VerdictApplied)
	d.exec(`INSERT INTO d VALUES (1), (1)`)
	set := files("001_d.sql", "CREATE TABLE d (v int);", "002_idx.sql", noTx+"CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS d_v ON d (v);")
	invalid := `SELECT c.relname FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE NOT i.indisvalid`

	r := d.apply(ApplyInput{Files: set})
	wantVerdict(t, r, VerdictFailed)
	wantEqual(t, "invalid indexes after the failure", d.strings(invalid), []string{})
	wantEqual(t, "ledger", d.ledger(), []string{"001_d.sql versioned applied 1", "002_idx.sql versioned running 0"})

	// A crash after the snapshot leaves an INVALID index the next run must drop before
	// IF NOT EXISTS would skip over it.
	if _, err := d.other.ExecContext(context.Background(), `CREATE UNIQUE INDEX CONCURRENTLY d_v ON d (v)`); err == nil {
		t.Fatal("building the unique index on duplicates succeeded")
	}
	d.exec(`UPDATE zentoris.schema_migrations SET invalid_indexes_before = '{}' WHERE name = '002_idx.sql'`)
	wantEqual(t, "invalid indexes after the crash", d.strings(invalid), []string{"d_v"})
	d.exec(`DELETE FROM d WHERE ctid = (SELECT max(ctid) FROM d)`)

	r = d.apply(ApplyInput{Files: set})
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "d_v valid", d.strings(`SELECT indisvalid::text FROM pg_index WHERE indexrelid = 'd_v'::regclass`), []string{"true"})
	if !strings.Contains(r.log, "dropped the INVALID index public.d_v left by 002_idx.sql statement 1") {
		t.Fatalf("log does not report the cleanup:\n%s", r.log)
	}
}

// pinnedRunner returns a runner on one connection of d.db with the ledger created, for
// tests that drive a step directly.
func pinnedRunner(t *testing.T, d *testDB, fn func(r *runner)) {
	t.Helper()
	ctx := context.Background()
	conn, err := d.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.Raw(func(dc any) error {
		r := &runner{in: ApplyInput{RunID: "test-run"}, expect: map[string]bool{}}
		r.settings()
		sc := dc.(*stdlib.Conn)
		r.lc = sc.Conn().PgConn()
		r.connect = r.directSessions(sc.Conn().Config().Config.Copy())
		if _, err := r.lockQuery(ctx, `SELECT pg_catalog.pg_advisory_lock($1::pg_catalog.int8)`, fmt.Sprint(advisoryLockKey)); err != nil {
			return err
		}
		defer r.releaseLock()
		if !r.recordServer(ctx) {
			return fmt.Errorf("record the server: %v", r.res.Errors)
		}
		if err := r.unit(ctx, true, func() error { return r.initLedger(ctx, true, nil, false) }); err != nil {
			return err
		}
		fn(r)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestApplyStatementsUseTheExtendedProtocol(t *testing.T) {
	d := newTestDB(t)
	// A statement text the splitter wrongly glued together: the server must refuse it
	// and run neither command.
	glued := Statement{SQL: "CREATE TABLE a (id int); CREATE TABLE b (id int)"}
	for _, m := range []migration{
		{Name: "001_glued.sql", Transactional: true, Statements: []Statement{glued}},
		{Name: "002_glued.sql", Transactional: false, Statements: []Statement{glued}},
		{Name: "003_glued.sql", Transactional: false, Statements: []Statement{{SQL: glued.SQL, RunsAlone: true}}},
	} {
		pinnedRunner(t, d, func(r *runner) {
			var err error
			if m.Transactional {
				err = r.applyTransactional(context.Background(), m, false)
			} else {
				err = r.applyStepwise(context.Background(), pendingStep{mig: m}, false)
			}
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "42601" {
				t.Fatalf("%s: error = %v, want SQLSTATE 42601 (multiple commands in a prepared statement)", m.Name, err)
			}
		})
		if d.exists("a") || d.exists("b") {
			t.Fatalf("%s: a glued statement ran a command", m.Name)
		}
	}
	wantEqual(t, "ledger", d.ledger(), []string{"002_glued.sql versioned running 0", "003_glued.sql versioned running 0"})
}

func TestApplyRejectsBadInput(t *testing.T) {
	ok := files("001_t.sql", createT)
	tests := []struct {
		name string
		in   ApplyInput
		want string
	}{
		{"no approval rule", ApplyInput{Files: ok}, "approval rule"},
		{"bad file name", ApplyInput{Files: files("../x.sql", ""), Approval: ApproveAll}, "1 file names"},
		{"adopt and baseline", ApplyInput{Files: ok, Approval: ApproveAll, Baseline: "001_t.sql", Adopt: &Adoption{Tool: "dbup", Table: "public.j"}}, "exclude each other"},
		{"unknown tool", ApplyInput{Files: ok, Approval: ApproveAll, Adopt: &Adoption{Tool: "othertool", Table: "public.j"}}, "only adoptable tool"},
		{"bad table", ApplyInput{Files: ok, Approval: ApproveAll, Adopt: &Adoption{Tool: "dbup", Table: `public."j"; DROP`}}, "<schema>.<table>"},
		{"baseline not in set", ApplyInput{Files: ok, Approval: ApproveAll, Baseline: "002_x.sql"}, "baseline must name"},
		{"bad run id", ApplyInput{Files: ok, Approval: ApproveAll, RunID: "a b"}, "run id"},
		{"negative concurrent lock timeout", ApplyInput{Files: ok, Approval: ApproveAll, ConcurrentLockTimeout: -time.Second}, "concurrent lock timeout"},
		{"concurrent lock timeout too long", ApplyInput{Files: ok, Approval: ApproveAll, ConcurrentLockTimeout: 1 << 31 * time.Millisecond}, "concurrent lock timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A nil *sql.DB: validation must fail before any connection is made.
			res, err := Apply(context.Background(), nil, tt.in)
			if res.Verdict != VerdictRefused || err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("verdict %q, error %v; want refused mentioning %q", res.Verdict, err, tt.want)
			}
			if strings.Contains(err.Error(), "../x.sql") {
				t.Fatalf("error echoes a refused name: %v", err)
			}
		})
	}
}

// TestApplyRefusesASetOverTheTotalLimit: Apply refuses a set over MaxTotalBytes with the
// same message as the compile, though every file is within MaxFileBytes.
func TestApplyRefusesASetOverTheTotalLimit(t *testing.T) {
	set := map[string][]byte{}
	strs := map[string]string{}
	body := "SELECT 1;\n" + strings.Repeat("-- padding\n", (MaxFileBytes-16)/11)
	for i := range MaxTotalBytes/len(body) + 1 {
		name := fmt.Sprintf("%03d_pad.sql", i)
		set[name], strs[name] = []byte(body), body
	}
	rep := CompileVersioned(VersionedInput{Files: strs})
	if rep.Accepted || len(rep.Refusals) != 1 {
		t.Fatalf("compile accepted %v with refusals %+v, want one limits refusal", rep.Accepted, rep.Refusals)
	}
	// A nil *sql.DB: the limit must refuse the run before any connection is made.
	res, err := Apply(context.Background(), nil, ApplyInput{Files: set, Approval: ApproveAll})
	if res.Verdict != VerdictRefused || err == nil || !strings.Contains(err.Error(), rep.Refusals[0].Message) {
		t.Fatalf("verdict %q, error %v; want refused with %q", res.Verdict, err, rep.Refusals[0].Message)
	}
}

func TestFilterError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want RunError
	}{
		{"unique violation", &pgconn.PgError{Code: "23505", Message: "duplicate key", Detail: "Key (v)=(x)"}, RunError{SQLState: "23505", Condition: "unique_violation", File: "f.sql", Statement: 2}},
		{"data exception", &pgconn.PgError{Code: "22P02", Message: `invalid input syntax for type integer: "x"`, Position: 12}, RunError{SQLState: "22P02", Condition: "invalid_text_representation", File: "f.sql", Statement: 2, Position: 12}},
		{"raise", &pgconn.PgError{Code: "P0001", Message: "x"}, RunError{SQLState: "P0001", Condition: "raise_exception", File: "f.sql", Statement: 2}},
		{"raised in a routine", &pgconn.PgError{Code: "42P01", Message: "x", Where: "PL/pgSQL function inline_code_block line 1 at RAISE"}, RunError{SQLState: "42P01", Condition: "undefined_table", File: "f.sql", Statement: 2}},
		{"undefined table", &pgconn.PgError{Code: "42P01", Message: `relation "t" does not exist`, Hint: "h", Detail: "d"}, RunError{SQLState: "42P01", Condition: "undefined_table", File: "f.sql", Statement: 2}},
		{"unknown code", &pgconn.PgError{Code: "ZZ999", Message: "x"}, RunError{SQLState: "ZZ999", File: "f.sql", Statement: 2}},
		{"wrapped", fmt.Errorf("exec: %w", &pgconn.PgError{Code: "23503", Message: "fk"}), RunError{SQLState: "23503", Condition: "foreign_key_violation", File: "f.sql", Statement: 2}},
		{"runner", fmt.Errorf("x: %w", runnerErrorf("own text")), RunError{File: "f.sql", Statement: 2, Message: "own text"}},
		{"cancelled", fmt.Errorf("x: %w", context.Canceled), RunError{File: "f.sql", Statement: 2, Message: "the run was cancelled", ctx: context.Canceled}},
		{"deadline", fmt.Errorf("x: %w", context.DeadlineExceeded), RunError{File: "f.sql", Statement: 2, Message: "the run's deadline passed", ctx: context.DeadlineExceeded}},
		{"other", errors.New("server said: rowprobevalue"), RunError{File: "f.sql", Statement: 2, Message: "the connection to the database failed"}},
		{"other server", ErrOtherServer, RunError{File: "f.sql", Statement: 2, Code: CodeOtherServer, Message: otherServerMessage}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wantEqual(t, "filtered", filterError(tt.err, "f.sql", 2), tt.want)
		})
	}
	wantEqual(t, "text", RunError{SQLState: "42P01", Condition: "undefined_table", File: "f.sql", Statement: 2, Position: 15}.Error(), "schema: f.sql statement 2: SQLSTATE 42P01 (undefined_table) at position 15")
	wantEqual(t, "text", RunError{SQLState: "23505", File: "f.sql", Statement: 2}.Error(), "schema: f.sql statement 2: SQLSTATE 23505")
	wantEqual(t, "text", RunError{Message: "m"}.Error(), "schema: m")
}

func TestRunErrorIsOtherServer(t *testing.T) {
	other := filterError(ErrOtherServer, "", 0)
	wantEqual(t, "is other server", errors.Is(other, ErrOtherServer), true)
	wantEqual(t, "wrapped", errors.Is(fmt.Errorf("apply: %w", other), ErrOtherServer), true)
	wantEqual(t, "text", other.Error(), ErrOtherServer.Error())
	wantEqual(t, "sentinel text", ErrOtherServer.Error(), "schema: a session of the run reached another server than the one holding the run's lock; name one server in the connection settings")
	for _, e := range []RunError{{Message: otherServerMessage}, {Code: "something-else"}, filterError(runnerErrorf("refused"), "", 0)} {
		if errors.Is(e, ErrOtherServer) {
			t.Errorf("%+v matches ErrOtherServer", e)
		}
	}
}

func TestNoticeLine(t *testing.T) {
	// Severity is localized; SeverityUnlocalized is not and is the one used.
	wantEqual(t, "server notice", noticeLine(&pgconn.Notice{Severity: "HINWEIS", SeverityUnlocalized: "NOTICE", Code: "00000", Message: "skipping"}, "f.sql", 1), "notice in f.sql statement 1: SQLSTATE 00000")
	wantEqual(t, "warning", noticeLine(&pgconn.Notice{Severity: "WARNUNG", SeverityUnlocalized: "WARNING", Code: "01000", Message: "row", Detail: "row"}, "", 0), "warning: SQLSTATE 01000")
	wantEqual(t, "no severity", noticeLine(&pgconn.Notice{Code: "00000"}, "f.sql", 0), "notice in f.sql: SQLSTATE 00000")
}

// A ledger row whose name is not a valid migration name (written by hand, holding a
// double quote and a backslash) is only noted as missing from the set; the check that
// every expected ledger row still exists quotes it like any other.
func TestApplyLedgerNameWithQuoteAndBackslash(t *testing.T) {
	d := newTestDB(t)
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictApplied)
	d.exec(`INSERT INTO zentoris.schema_migrations (name, checksum, kind, status, run_id) VALUES ($1, $2, 'versioned', 'applied', 'by-hand')`,
		`000_a"b\c.sql`, Checksum([]byte("SELECT 1;")))
	r := d.apply(ApplyInput{Files: files("001_t.sql", createT, "002_col.sql", "ALTER TABLE t ADD COLUMN c int;")})
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "steps", stepNames(r.res.Steps), []string{"002_col.sql"})
}

// A cancelled or timed-out run's error matches the context's error with errors.Is; no
// RunError unwraps to a driver or server error, whose text it never carries.
func TestRunErrorMatchesTheContext(t *testing.T) {
	cancelled := filterError(fmt.Errorf("x: %w", context.Canceled), "f.sql", 2)
	deadline := filterError(fmt.Errorf("x: %w", context.DeadlineExceeded), "f.sql", 2)
	server := filterError(&pgconn.PgError{Code: "57014", Message: "canceling statement due to user request"}, "f.sql", 2)
	wantEqual(t, "cancelled is context.Canceled", errors.Is(cancelled, context.Canceled), true)
	wantEqual(t, "deadline is context.DeadlineExceeded", errors.Is(deadline, context.DeadlineExceeded), true)
	wantEqual(t, "cancelled is context.DeadlineExceeded", errors.Is(cancelled, context.DeadlineExceeded), false)
	wantEqual(t, "server error is context.Canceled", errors.Is(server, context.Canceled), false)
	var pgErr *pgconn.PgError
	wantEqual(t, "server error unwraps to the server's", errors.As(server, &pgErr), false)
	wantEqual(t, "cancelled is other server", errors.Is(cancelled, ErrOtherServer), false)
}

// Apply's returned error matches context.Canceled after the caller cancelled the run.
func TestApplyCancelledRunErrorIsContextCanceled(t *testing.T) {
	d := newTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := Apply(ctx, d.db, ApplyInput{Files: files("001_t.sql", createT), Approval: ApproveAll})
	if res.Verdict != VerdictFailed || !errors.Is(err, context.Canceled) {
		t.Fatalf("verdict %q, error %v; want failed matching context.Canceled", res.Verdict, err)
	}
}
