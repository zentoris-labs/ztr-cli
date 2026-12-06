package schema

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	neturl "net/url"
	"strings"
	"testing"
	"time"
)

// loginRole creates a role that may log in with a placeholder password; opts are more
// role options. It is dropped after the test database.
func (d *testDB) loginRole(opts string) string {
	d.t.Helper()
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	name := "ztr_login_" + hex.EncodeToString(b)
	if _, err := d.admin.ExecContext(context.Background(), "CREATE ROLE "+name+" LOGIN PASSWORD 'test-secret-not-real' "+opts); err != nil {
		d.t.Fatalf("create role: %v", err)
	}
	d.roles = append(d.roles, name)
	return name
}

// openAs opens the test database as role, with the placeholder password.
func (d *testDB) openAs(role string) *sql.DB {
	d.t.Helper()
	u, err := neturl.Parse(testDatabaseURL(d.t))
	if err != nil {
		d.t.Fatal(err)
	}
	u.Path = "/" + d.strings(`SELECT current_database()`)[0]
	u.User = neturl.UserPassword(role, "test-secret-not-real")
	db, err := Open(context.Background(), u.String())
	if err != nil {
		d.t.Fatalf("Open as %s: %v", role, err)
	}
	d.t.Cleanup(func() { _ = db.Close() })
	return db
}

// applyWith runs Apply on db and records the run like testDB.apply.
func applyWith(t *testing.T, db *sql.DB, in ApplyInput) run {
	t.Helper()
	var log strings.Builder
	in.Log = &log
	if in.Approval == "" {
		in.Approval = ApproveAll
	}
	if in.hooks == nil {
		in.hooks = fastHooks()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res, err := Apply(ctx, db, in)
	return run{res: res, err: err, log: log.String()}
}

// An extension's table brings indexes and owned sequences that are not extension members
// of their own (a primary key, a serial or identity column); a database holding only
// those is still empty. Membership is set with ALTER EXTENSION ... ADD, as an extension
// script would, so the test needs no extension files on the server.
func TestApplyEmptyDatabaseIgnoresAnExtensionsIndexedTable(t *testing.T) {
	member := func(d *testDB) {
		d.exec(`CREATE TABLE public.ref_sys (srid serial PRIMARY KEY, id2 int GENERATED ALWAYS AS IDENTITY, auth text UNIQUE, body text)`)
		d.exec(`CREATE INDEX ref_sys_body ON public.ref_sys (body)`)
		d.exec(`ALTER EXTENSION plpgsql ADD TABLE public.ref_sys`)
	}
	t.Run("only the extension's table", func(t *testing.T) {
		d := newTestDB(t)
		member(d)
		r := d.apply(ApplyInput{Files: files("001_t.sql", createT)})
		wantVerdict(t, r, VerdictApplied)
		wantEqual(t, "empty database", r.res.EmptyDatabase, true)
	})
	t.Run("and a table of its own", func(t *testing.T) {
		d := newTestDB(t)
		member(d)
		d.exec(`CREATE TABLE public.mine (id int PRIMARY KEY)`)
		wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictRefused)
	})
	t.Run("and a sequence of its own", func(t *testing.T) {
		d := newTestDB(t)
		member(d)
		d.exec(`CREATE SEQUENCE public.mine`)
		wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictRefused)
	})
}

// A server that refuses a session for now - here a role's CONNECTION LIMIT - is asked
// again with the run's backoff; when it keeps refusing, the run fails with the SQLSTATE
// and a message, and a later run resumes where it stopped.
func TestApplyRetriesASessionTheServerRefuses(t *testing.T) {
	setup := func(t *testing.T) (*testDB, string, *sql.DB) {
		d := newTestDB(t)
		role := d.loginRole("")
		d.exec(`ALTER DATABASE ` + d.strings(`SELECT current_database()`)[0] + ` OWNER TO ` + role)
		d.exec(`ALTER SCHEMA public OWNER TO ` + role)
		return d, role, d.openAs(role)
	}
	limit := func(d *testDB, role string, n int) {
		if _, err := d.admin.Exec(`ALTER ROLE ` + role + ` CONNECTION LIMIT ` + map[int]string{-1: "-1", 1: "1"}[n]); err != nil {
			d.t.Fatal(err)
		}
	}
	set := files("001_n.sql", noTx+"CREATE TABLE IF NOT EXISTS a (id int);\nVACUUM a;\nCREATE TABLE IF NOT EXISTS b (id int);")
	t.Run("the server accepts again", func(t *testing.T) {
		d, role, db := setup(t)
		hooks := fastHooks()
		// The run's lock connection uses the role's one connection until the limit lifts.
		hooks.afterUnit = func(file string, done int, pid uint32) {
			if done == 1 {
				limit(d, role, 1)
			}
		}
		hooks.backoff = func(attempt int) time.Duration {
			if attempt == 2 {
				limit(d, role, -1)
			}
			return 20 * time.Millisecond
		}
		r := applyWith(t, db, ApplyInput{Files: set, hooks: hooks})
		wantVerdict(t, r, VerdictApplied)
		if !strings.Contains(r.log, "refused a new session") {
			t.Errorf("log does not show the refused session:\n%s", r.log)
		}
	})
	t.Run("the server keeps refusing", func(t *testing.T) {
		d, role, db := setup(t)
		hooks := fastHooks()
		hooks.afterUnit = func(file string, done int, pid uint32) {
			if done == 1 {
				limit(d, role, 1)
			}
		}
		r := applyWith(t, db, ApplyInput{Files: set, hooks: hooks})
		wantVerdict(t, r, VerdictFailed)
		e := r.res.Errors[0]
		if e.SQLState != "53300" || !strings.Contains(e.Message, "refused a new session") {
			t.Fatalf("error = %+v; want SQLSTATE 53300 with the runner's message", e)
		}
		wantEqual(t, "ledger", d.ledger(), []string{"001_n.sql versioned running 1"})
		limit(d, role, -1)
		r = applyWith(t, db, ApplyInput{Files: set})
		wantVerdict(t, r, VerdictApplied)
		wantEqual(t, "resumed from", r.res.Steps[0].ResumedFrom, 1)
	})
}

// A database-level transaction_timeout does not cut a migration's transaction short.
func TestApplyTransactionTimeoutDoesNotEndTheFile(t *testing.T) {
	d := newTestDB(t)
	if v := d.strings(`SELECT current_setting('server_version_num')`)[0]; v < "170000" {
		t.Skipf("transaction_timeout exists from PostgreSQL 17 on; the server is %s", v)
	}
	d.exec(`ALTER DATABASE ` + d.strings(`SELECT current_database()`)[0] + ` SET transaction_timeout = '500ms'`)
	d.db.SetMaxIdleConns(0)
	r := d.apply(ApplyInput{Files: files("001_t.sql", createT+"\nSELECT pg_sleep(1.2);", "002_n.sql", noTx+"INSERT INTO t SELECT 1, 'a', 'b' FROM pg_sleep(1.2);\nVACUUM t;")})
	wantVerdict(t, r, VerdictApplied)
}

// A login role whose settings switch it to the owner role, without inheriting that
// role's privileges, creates and writes the ledger as the owner role - also after a file
// switched to yet another role. The login role is NOINHERIT, so a plain GRANT (the form
// every supported server accepts) gives it SET without inheriting.
func TestApplyLedgerIsWrittenAsTheRoleTheSessionStartsAs(t *testing.T) {
	d := newTestDB(t)
	name := d.strings(`SELECT current_database()`)[0]
	owner := d.role()
	other := d.role()
	login := d.loginRole("NOINHERIT")
	for _, s := range []string{
		`GRANT ` + owner + ` TO ` + login,
		`GRANT ` + other + ` TO ` + login,
		`ALTER ROLE ` + login + ` IN DATABASE ` + name + ` SET role = ` + owner,
		`ALTER DATABASE ` + name + ` OWNER TO ` + owner,
		`ALTER SCHEMA public OWNER TO ` + owner,
		`GRANT CREATE ON SCHEMA public TO ` + other,
	} {
		d.exec(s)
	}
	db := d.openAs(login)
	r := applyWith(t, db, ApplyInput{Files: files("001_t.sql", createT)})
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "ledger owners", d.strings(`SELECT pg_get_userbyid(nspowner) FROM pg_namespace WHERE nspname = 'zentoris'
	UNION ALL SELECT pg_get_userbyid(relowner) FROM pg_class WHERE oid IN ('zentoris.schema_migrations'::regclass, 'zentoris.schema_state'::regclass)`),
		[]string{owner, owner, owner})

	// Who writes the ledger: a trigger the test adds records it.
	d.exec(`CREATE TABLE public.writers (who text)`)
	d.exec(`GRANT INSERT ON public.writers TO PUBLIC`)
	d.exec(`CREATE FUNCTION public.note_writer() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN INSERT INTO public.writers VALUES (current_user); RETURN NEW; END'`)
	d.exec(`CREATE TRIGGER note_writer BEFORE INSERT OR UPDATE ON zentoris.schema_migrations FOR EACH ROW EXECUTE FUNCTION public.note_writer()`)
	set := files("001_t.sql", createT,
		"002_as_other.sql", "SET ROLE "+other+";\nCREATE TABLE public.made_by_other (id int);",
		"003_n.sql", noTx+"CREATE TABLE IF NOT EXISTS public.n (id int);\nVACUUM public.n;")
	r = applyWith(t, db, ApplyInput{Files: set})
	wantVerdict(t, r, VerdictApplied)
	wantEqual(t, "made by", d.strings(`SELECT pg_get_userbyid(relowner) FROM pg_class WHERE oid = 'public.made_by_other'::regclass`), []string{other})
	writers := d.strings(`SELECT DISTINCT who FROM public.writers`)
	wantEqual(t, "ledger writers", writers, []string{owner})
}

// An error in the runner's own ledger SQL is reported with its SQLSTATE, but not with a
// position, which would point into the runner's SQL and read as one in the file.
func TestApplyRunnerSQLErrorHasNoPositionInTheFile(t *testing.T) {
	d := newTestDB(t)
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictApplied)
	d.exec(`ALTER TABLE zentoris.schema_migrations RENAME COLUMN run_id TO run_id_renamed`)
	r := d.apply(ApplyInput{Files: files("001_t.sql", createT, "002_x.sql", "SELECT 1;")})
	wantVerdict(t, r, VerdictFailed)
	e := r.res.Errors[0]
	if e.SQLState != "42703" || e.Position != 0 || e.Statement != 0 || e.Message == "" {
		t.Fatalf("error = %+v; want SQLSTATE 42703 with a message and no statement or position", e)
	}
}

// A concurrent index build blocked by an open writer transaction fails on its concurrent
// lock timeout; the cleanup that then cannot drop the INVALID index either leaves a note, not
// the run's error.
func TestApplyBlockedConcurrentBuildReportsTheFileStatement(t *testing.T) {
	d := newTestDB(t)
	wantVerdict(t, d.apply(ApplyInput{Files: files("001_t.sql", createT)}), VerdictApplied)
	tx, err := d.other.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`INSERT INTO t VALUES (1, 'a', 'b')`); err != nil {
		t.Fatal(err)
	}
	r := d.apply(ApplyInput{Files: files("001_t.sql", createT, "002_i.sql", noTx+"SELECT 1;\nCREATE INDEX CONCURRENTLY IF NOT EXISTS t_a ON t (a);"),
		hooks: &applyHooks{concurrentLockTimeout: 300 * time.Millisecond}})
	wantVerdict(t, r, VerdictFailed)
	e := r.res.Errors[0]
	if len(r.res.Errors) != 1 || e.File != "002_i.sql" || e.Statement != 2 || e.SQLState != "55P03" || e.Message != "the statement exceeded its lock timeout of 300ms" {
		t.Fatalf("errors = %+v; want only the file statement's 55P03 on its concurrent lock timeout", r.res.Errors)
	}
	notes := 0
	for _, f := range r.res.Notes {
		if f.Rule == noteInvalidIndex {
			notes++
		}
	}
	wantEqual(t, "invalid-index notes", notes, 1)
}
